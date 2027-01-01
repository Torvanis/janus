// Package alerting fans quota and system events out to the configured
// channels. In-app delivery is always on; email requires SMTP configuration and
// webhooks require a URL on the matching alert rule.
package alerting

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/torvanis/janus/internal/safehttp"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	neturl "net/url"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/revocation"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
	"github.com/torvanis/janus/internal/truststore"
)

// Event is one alert-worthy occurrence.
type Event struct {
	Trigger      string
	Severity     string
	Title        string
	Body         string
	UserID       string
	NotifyAdmins bool
	// Recovery marks the all-clear for an earlier alert: it passes every
	// rule's severity floor, so whoever was paged also hears it is over.
	Recovery bool
	Data     map[string]any
}

// Triggers understood by the dispatcher.
const (
	TriggerQuota80      = "quota_80"
	TriggerQuota95      = "quota_95"
	TriggerQuotaBreach  = "quota_breach"
	TriggerUpstreamDown = "upstream_down"
	TriggerSystem       = "system"
	// TriggerFamilySafety fires when the Family safety policy blocks a
	// covered user's message or reply, or answers one with support.
	TriggerFamilySafety = "family_safety"
	// TriggerPoolMemberDown fires when a load-balanced pool takes a member
	// out of rotation (once per ejection, cluster-wide).
	TriggerPoolMemberDown = "pool_member_down"
	// TriggerSubscriptionReauth fires, to its owner, when a personal
	// subscription needs reconnecting.
	TriggerSubscriptionReauth = "subscription_reauth"
	// TriggerLicenseExpiring fires when the license is about to expire, is
	// in its grace period, or has expired.
	TriggerLicenseExpiring = "license_expiring"
	// TriggerChatFailure fires when Janus Chat replies fail on the
	// provider's side (rate-limited per model).
	TriggerChatFailure = "chat_failure"
)

// severityRank orders severities for a rule's floor; unknown values rank
// as warning, the default.
func severityRank(s string) int {
	switch s {
	case "info":
		return 0
	case "critical":
		return 2
	}
	return 1
}

// RuleMatches reports whether a rule delivers an event: enabled, the same
// trigger (or "all"), and the event at or above the rule's severity. A
// recovery passes any severity floor.
func RuleMatches(rule *store.AlertRule, ev Event) bool {
	if !rule.Enabled || (rule.Trigger != ev.Trigger && rule.Trigger != "all") {
		return false
	}
	return ev.Recovery || severityRank(eventSeverity(ev)) >= severityRank(rule.Severity)
}

func eventSeverity(ev Event) string {
	if ev.Severity == "" {
		return "warning"
	}
	return ev.Severity
}

// SMTPConfig holds outbound email settings; an empty Host disables email.
type SMTPConfig struct {
	Host string
	Port int
	User string
	Pass string
	From string
	// Timeout bounds the entire SMTP conversation (dial through QUIT).
	// Zero means the 15-second default. Alert emails are sent from
	// post-response goroutines, so an unresponsive server must never pin
	// them indefinitely.
	Timeout time.Duration
}

// timeout returns the effective conversation bound.
func (c SMTPConfig) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 15 * time.Second
}

// Configured reports whether email delivery is possible.
func (c SMTPConfig) Configured() bool { return c.Host != "" }

// Dispatcher delivers events to in-app, email, and webhook channels.
type Dispatcher struct {
	store   *store.Store
	smtp    SMTPConfig
	client  *http.Client
	metrics *telemetry.Metrics
	logger  *slog.Logger
	outbox  outbox
}

// New builds a dispatcher.
func New(s *store.Store, smtpCfg SMTPConfig, client *http.Client, metrics *telemetry.Metrics, logger *slog.Logger) *Dispatcher {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: safehttp.CheckRedirect(nil)}
	}
	return &Dispatcher{store: s, smtp: smtpCfg, client: client, metrics: metrics, logger: logger}
}

// EmailEnabled reports whether SMTP is configured, so the admin UI can explain
// why the email channel is unavailable instead of silently dropping messages.
func (d *Dispatcher) EmailEnabled() bool { return d.smtp.Configured() }

// Dispatch delivers one event. In-app notifications are written first and
// synchronously so the inbox is authoritative even if an external channel
// fails. Webhooks and emails are handed to the outbox (outbox.go): the caller
// is model discovery or the quota step after a request, and an endpoint that
// does not answer must not hold it up.
func (d *Dispatcher) Dispatch(ctx context.Context, ev Event) {
	recipients := map[string]bool{}
	if ev.UserID != "" {
		recipients[ev.UserID] = true
	}
	if ev.NotifyAdmins {
		admins, err := d.store.AdminUserIDs(ctx)
		if err != nil {
			d.logger.ErrorContext(ctx, "resolve alert recipients", "error", err.Error())
		}
		for _, id := range admins {
			recipients[id] = true
		}
	}
	severity := eventSeverity(ev)
	for userID := range recipients {
		if err := d.store.CreateNotification(ctx, &store.Notification{
			UserID: userID, Severity: severity, Title: ev.Title, Body: ev.Body,
		}); err != nil {
			d.logger.ErrorContext(ctx, "write in-app notification", "error", err.Error())
			d.metrics.AlertDispatch.WithLabelValues("in_app", "error").Inc()
			continue
		}
		d.metrics.AlertDispatch.WithLabelValues("in_app", "ok").Inc()
	}

	rules, err := d.store.ListAlertRules(ctx)
	if err != nil {
		d.logger.ErrorContext(ctx, "load alert rules", "error", err.Error())
		return
	}
	for _, rule := range rules {
		if !RuleMatches(rule, ev) {
			continue
		}
		for _, channel := range rule.Channels {
			switch strings.TrimSpace(channel) {
			case "webhook":
				d.queueWebhook(ctx, rule.WebhookURL, ev)
			case "email":
				d.queueEmail(ctx, recipients, ev)
			}
		}
	}
}

// SendTest delivers a synthetic event through one rule so an admin can verify
// wiring without waiting for a real breach. The email goes to emailTo, the
// admin who asked for the test, and nobody else. It waits for the result and
// does not retry, so the admin sees the server's own answer.
func (d *Dispatcher) SendTest(ctx context.Context, rule *store.AlertRule, emailTo string) error {
	ev := Event{
		Trigger:  rule.Trigger,
		Severity: rule.Severity,
		Title:    "Janus test alert",
		Body:     "This is a test alert dispatched from the Janus admin panel. No action is required.",
		Data:     map[string]any{"test": true},
	}
	var failures []string
	for _, channel := range rule.Channels {
		switch strings.TrimSpace(channel) {
		case "webhook":
			if err := d.postWebhook(ctx, rule.WebhookURL, ev); err != nil {
				failures = append(failures, "webhook: "+err.Error())
			}
		case "email":
			if !d.smtp.Configured() {
				failures = append(failures, "email: SMTP is not configured (JANUS_SMTP_HOST is unset)")
			} else if !strings.Contains(emailTo, "@") {
				failures = append(failures, "email: your account has no email address to send the test to")
			} else if err := SendMail(d.smtp, []string{emailTo}, alertMessage(d.smtp.From, []string{emailTo}, ev, time.Now())); err != nil {
				failures = append(failures, "email: "+err.Error())
			}
		case "in_app":
			admins, err := d.store.AdminUserIDs(ctx)
			if err != nil {
				failures = append(failures, "in_app: "+err.Error())
				continue
			}
			for _, id := range admins {
				if err := d.store.CreateNotification(ctx, &store.Notification{
					UserID: id, Severity: ev.Severity, Title: ev.Title, Body: ev.Body,
				}); err != nil {
					failures = append(failures, "in_app: "+err.Error())
				}
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%s", strings.Join(failures, "; "))
	}
	return nil
}

func (d *Dispatcher) postWebhook(ctx context.Context, url string, ev Event) error {
	if url == "" {
		return fmt.Errorf("no webhook URL is configured on this rule")
	}
	payload := map[string]any{
		"trigger": ev.Trigger, "severity": ev.Severity, "title": ev.Title,
		"text": ev.Title + " — " + ev.Body, "body": ev.Body, "data": ev.Data,
		"sent_at": time.Now().UTC().Format(time.RFC3339),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode webhook payload: %w", err)
	}
	// The shared client's own timeout is the one for model calls (minutes).
	ctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("the webhook URL is not a valid address")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("deliver webhook to %s: %w", MaskWebhookURL(url), safehttp.WithoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return &webhookStatusError{status: resp.StatusCode}
	}
	return nil
}

// webhookTimeout bounds one attempt to deliver a webhook.
const webhookTimeout = 10 * time.Second

type webhookStatusError struct{ status int }

func (e *webhookStatusError) Error() string {
	return fmt.Sprintf("webhook endpoint returned HTTP %d", e.status)
}

// MaskWebhookURL keeps the scheme and host of a webhook address. Slack, Teams
// and Discord put the secret in the path, so the rest never reaches a log or
// an audit entry.
func MaskWebhookURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := neturl.Parse(raw)
	if err != nil || u.Host == "" {
		return "(hidden)"
	}
	if u.Path == "" && u.RawQuery == "" && u.Fragment == "" && u.User == nil {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// alertMessage builds the RFC 5322 alert email. Date, Message-ID and
// MIME-Version are required or strongly expected by receiving servers (a
// message without them scores as spam), and a non-ASCII title must be
// encoded rather than sent raw in the Subject header.
func alertMessage(from string, to []string, ev Event, now time.Time) []byte {
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	domain := "janus"
	if a, err := EnvelopeFrom(from); err == nil {
		if i := strings.LastIndex(a, "@"); i >= 0 {
			domain = a[i+1:]
		}
	}
	oneLine := func(v string) string { return strings.NewReplacer("\r", " ", "\n", " ").Replace(v) }
	var b strings.Builder
	b.WriteString("From: " + oneLine(from) + "\r\n")
	b.WriteString("To: " + oneLine(strings.Join(to, ", ")) + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", "[Janus] "+oneLine(ev.Title)) + "\r\n")
	b.WriteString("Date: " + now.UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + hex.EncodeToString(id) + "@" + domain + ">\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
	b.WriteString(strings.ReplaceAll(strings.ReplaceAll(ev.Body, "\r\n", "\n"), "\n", "\r\n") + "\r\n")
	return []byte(b.String())
}

// EnvelopeFrom returns the bare address of a configured From value, which
// may carry a display name ("Janus <janus@example.com>"). The SMTP envelope
// (MAIL FROM) takes only the address: real servers answer a display-name
// form with "553 Invalid email address".
func EnvelopeFrom(from string) (string, error) {
	a, err := mail.ParseAddress(from)
	if err != nil {
		return "", fmt.Errorf("JANUS_SMTP_FROM %q is not a valid email address (use name@example.com or Name <name@example.com>)", from)
	}
	return a.Address, nil
}

// SMTP returns the outbound email settings (report delivery shares them).
func (d *Dispatcher) SMTP() SMTPConfig { return d.smtp }

// SendMail delivers one prepared RFC 5322 message (headers and body) to the
// given addresses through the configured server: STARTTLS when the server
// offers it, implicit TLS on port 465, AUTH PLAIN when a user is set (Go's
// PlainAuth refuses to send credentials without TLS except to localhost).
// The whole conversation is bounded by cfg's timeout.
func SendMail(cfg SMTPConfig, to []string, msg []byte) error {
	if !cfg.Configured() {
		return fmt.Errorf("email is not set up on this server (JANUS_SMTP_HOST is unset)")
	}
	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	var auth smtp.Auth
	if cfg.User != "" {
		auth = smtp.PlainAuth("", cfg.User, cfg.Pass, cfg.Host)
	}
	return sendMailWithDeadline(addr, cfg, auth, to, msg)
}

// smtpTLSConfig is the client TLS used for STARTTLS and implicit TLS: the
// shared trust store and the revocation check, TLS 1.2 or later.
func smtpTLSConfig(host string) *tls.Config {
	return revocation.Wrap(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: truststore.Pool()})
}

// sendMailWithDeadline is smtp.SendMail with an explicit dial timeout and a
// deadline covering the whole conversation. net/smtp.SendMail accepts no
// context and sets no deadlines, so a black-holed SMTP host would pin the
// calling goroutine forever (alert emails run on post-response quota-record
// goroutines tracked by Server.pending).
func sendMailWithDeadline(addr string, cfg SMTPConfig, auth smtp.Auth, to []string, msg []byte) error {
	var conn net.Conn
	var err error
	if cfg.Port == 465 {
		// Implicit TLS (SMTPS): the connection is TLS from the first byte.
		conn, err = tls.DialWithDialer(&net.Dialer{Timeout: cfg.timeout()}, "tcp", addr, smtpTLSConfig(cfg.Host))
	} else {
		conn, err = net.DialTimeout("tcp", addr, cfg.timeout())
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(cfg.timeout())); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if ok, _ := c.Extension("STARTTLS"); ok && cfg.Port != 465 {
		if err := c.StartTLS(smtpTLSConfig(cfg.Host)); err != nil {
			return err
		}
	}
	if auth != nil {
		if ok, _ := c.Extension("AUTH"); !ok {
			return fmt.Errorf("smtp server %s does not advertise AUTH but credentials are configured", addr)
		} else if err := c.Auth(auth); err != nil {
			return err
		}
	}
	envelope, err := EnvelopeFrom(cfg.From)
	if err != nil {
		return err
	}
	if err := c.Mail(envelope); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	// The server has accepted the message: a failed goodbye is not a failed
	// delivery, and reporting one would send the message a second time.
	_ = c.Quit()
	return nil
}
