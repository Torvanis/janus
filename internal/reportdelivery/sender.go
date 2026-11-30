// Package reportdelivery sends scheduled report runs to people (in-app and
// email) and to administrator-approved webhook destinations (Slack,
// Microsoft Teams, generic JSON).
//
// Access is checked at send time, per person: if a person's own current
// access does not cover all of the run's data (store.ReportScopeCovers),
// they get a short notice ("You no longer have access to this report's
// data") instead of the data, and the delivery is recorded as no_access.
// This was chosen over re-running the report under each person's own
// scope: it never sends data someone cannot see, it costs no extra report
// runs, and the person can still ask the owner for access. Webhook
// destinations are channels, not people: what they receive is checked
// against the schedule owner's current access, and an administrator
// approved the destination.
package reportdelivery

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/crypto"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/revocation"
	"github.com/torvanis/janus/internal/safehttp"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/truststore"
)

// NoAccessNotice is what a person whose access no longer covers a run's
// data is told instead of the data.
const NoAccessNotice = "You no longer have access to this report's data"

// Sender delivers one report_delivery row at a time.
type Sender struct {
	Store  *store.Store
	Cipher *crypto.Cipher
	// SMTP returns the outbound email settings (JANUS_SMTP_*).
	SMTP func() alerting.SMTPConfig
	// SendMail sends a prepared message; nil uses alerting.SendMail (tests
	// substitute a fake server through SMTP instead, or a func).
	SendMail func(cfg alerting.SMTPConfig, to []string, msg []byte) error
	// HTTP posts webhooks; nil builds the guarded client (no private
	// networks unless the delivery setting allows them, never this host,
	// link-local or metadata addresses, no redirects).
	HTTP *http.Client
	// PublicURL is the address people open Janus at (JANUS_PUBLIC_URL).
	PublicURL string
	LocalOnly bool
	// SummaryTotals is how many headline totals a summary shows (default 4).
	SummaryTotals int
}

// Result is the outcome of one send.
type Result struct {
	// Status is sent or no_access when Err is nil.
	Status string
	Detail string
	Err    error
	// Retry: Err is worth another try later (network, server busy).
	Retry bool
}

// message is an error whose text is shown to people as written.
func message(format string, a ...any) error { return fmt.Errorf(format, a...) }

func fail(retry bool, format string, a ...any) Result {
	return Result{Err: fmt.Errorf(format, a...), Retry: retry}
}

// databaseUnavailable is the retryable result for a delivery whose recipient
// or access could not be read because the database is unreachable (for
// example during a PostgreSQL switchover). It must never be reported as an
// inactive account or missing access: that is a permanent answer.
func databaseUnavailable() Result {
	return fail(true, "The database was temporarily unreachable; it will be tried again")
}

// Deliver sends one delivery.
func (s *Sender) Deliver(ctx context.Context, d *store.ReportDeliveryRow) Result {
	run, err := s.Store.ReportRunByID(ctx, d.RunID)
	if errors.Is(err, store.ErrNotFound) {
		return fail(false, "The report run was removed before it could be sent")
	}
	if err != nil {
		return fail(true, "The report could not be read; it will be tried again")
	}
	if run.Status != "complete" || run.Result == nil || !run.ExpiresAt.After(time.Now()) {
		return fail(false, "The report result expired before it could be sent")
	}
	switch d.Channel {
	case store.ReportChannelInApp:
		return s.deliverInApp(ctx, d, run)
	case store.ReportChannelEmail:
		return s.deliverEmail(ctx, d, run)
	case store.ReportChannelWebhook:
		return s.deliverWebhook(ctx, d, run)
	}
	return fail(false, "Unknown delivery channel %q", d.Channel)
}

// Link is the address of a run in the app.
func (s *Sender) Link(runID string) string {
	return strings.TrimRight(s.PublicURL, "/") + "/reports?run=" + url.QueryEscape(runID)
}

func (s *Sender) summary(run *store.ReportRun) reporting.DeliverySummary {
	r := *run.Result
	if s.LocalOnly {
		r = reporting.RedactCosts(r)
	}
	if r.Definition.Name == "" {
		r.Definition = run.Definition
	}
	n := s.SummaryTotals
	if n <= 0 {
		n = 4
	}
	return reporting.Summarize(r, n)
}

func (s *Sender) ownerName(ctx context.Context, run *store.ReportRun) string {
	if u, err := s.Store.UserByID(ctx, run.OwnerUserID); err == nil {
		if u.Name != "" {
			return u.Name
		}
		return u.Email
	}
	return "the report owner"
}

func (s *Sender) deliverInApp(ctx context.Context, d *store.ReportDeliveryRow, run *store.ReportRun) Result {
	sum := s.summary(run)
	n := &store.Notification{UserID: d.RecipientID, Severity: "info", Title: "Report ready: " + sum.Name,
		Body: sum.Name + " for " + sum.Period + " is ready: /reports?run=" + run.ID}
	status := store.ReportDeliverySent
	covered, err := s.Store.ReportScopeCheck(ctx, d.RecipientID, run)
	if err != nil {
		return databaseUnavailable()
	}
	if !covered {
		n.Severity, n.Title = "warning", "Report not shared: "+sum.Name
		n.Body = NoAccessNotice + ", so it was not shared with you. Ask " + s.ownerName(ctx, run) + " if you still need it."
		status = store.ReportDeliveryNoAccess
	}
	if err := s.Store.CreateNotification(ctx, n); err != nil {
		return fail(true, "The in-app notice could not be saved; it will be tried again")
	}
	return Result{Status: status}
}

// Attachment is a file attached to an email.
type Attachment struct {
	Name        string
	ContentType string
	Data        []byte
}

// errTooLarge stops an export once it passes the attachment limit.
var errTooLarge = errors.New("attachment too large")

type limitWriter struct {
	buf   bytes.Buffer
	limit int
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.limit {
		return 0, errTooLarge
	}
	return w.buf.Write(p)
}

func (s *Sender) attachment(ctx context.Context, run *store.ReportRun, format string, maxMB int) (*Attachment, string, error) {
	if format == "" || format == "link" {
		return nil, "", nil
	}
	if format == "pdf" && !reporting.PDFAvailable {
		return nil, "Linked: PDF files are not available on this server.", nil
	}
	full, err := s.Store.ReportRunFullResult(ctx, run)
	if err != nil {
		return nil, "", err
	}
	r := *full
	if s.LocalOnly {
		r = reporting.RedactCosts(r)
	}
	att, err := exportLimited(r, format, maxMB<<20)
	if errors.Is(err, errTooLarge) {
		return nil, fmt.Sprintf("Linked: the file was larger than %d MB, so it was not attached.", maxMB), nil
	}
	if err != nil {
		return nil, "", err
	}
	return att, "Attached " + strings.ToUpper(format) + ".", nil
}

// exportLimited renders the file, stopping with errTooLarge past maxBytes.
func exportLimited(r reporting.Result, format string, maxBytes int) (*Attachment, error) {
	w := &limitWriter{limit: maxBytes}
	if err := reporting.Export(w, r, format); err != nil {
		if errors.Is(err, errTooLarge) {
			return nil, errTooLarge
		}
		return nil, err
	}
	return &Attachment{Name: reporting.DownloadName(r, format), ContentType: reporting.ContentType(format), Data: w.buf.Bytes()}, nil
}

func (s *Sender) smtp() alerting.SMTPConfig {
	if s.SMTP == nil {
		return alerting.SMTPConfig{}
	}
	return s.SMTP()
}

func (s *Sender) send(cfg alerting.SMTPConfig, to []string, msg []byte) error {
	if s.SendMail != nil {
		return s.SendMail(cfg, to, msg)
	}
	return alerting.SendMail(cfg, to, msg)
}

func (s *Sender) deliverEmail(ctx context.Context, d *store.ReportDeliveryRow, run *store.ReportRun) Result {
	cfg := s.smtp()
	if !cfg.Configured() {
		return fail(false, "Email is not set up on this server. Ask an administrator to set the JANUS_SMTP settings")
	}
	u, err := s.Store.UserByID(ctx, d.RecipientID)
	if store.IsUnavailableError(err) {
		return databaseUnavailable()
	}
	if err != nil || !u.IsActive {
		return fail(false, "This person's account is no longer active")
	}
	if !strings.Contains(u.Email, "@") {
		return fail(false, "This person has no email address")
	}
	sum := s.summary(run)
	covered, err := s.Store.ReportScopeCheck(ctx, u.ID, run)
	if err != nil {
		return databaseUnavailable()
	}
	if !covered {
		body := NoAccessNotice + ", so it was not included in this email.\r\n\r\nIf you still need it, ask " + s.ownerName(ctx, run) + " to check your access.\r\n"
		msg := BuildEmail(cfg.From, u.Email, sum.Name+": not sent", body, nil)
		if err := s.send(cfg, []string{u.Email}, msg); err != nil {
			return fail(true, "The email server did not accept the message: %s", shortErr(err))
		}
		return Result{Status: store.ReportDeliveryNoAccess, Detail: NoAccessNotice + "; a notice was sent instead."}
	}
	maxMB := s.Store.ReportDeliveryLimits(ctx).AttachmentMaxMB
	att, detail, err := s.attachment(ctx, run, d.EmailFormat, maxMB)
	if err != nil {
		return fail(true, "The file could not be made; it will be tried again")
	}
	if detail == "" {
		detail = "Link only."
	}
	body := EmailText(sum, s.Link(run.ID), s.ownerName(ctx, run))
	if att == nil && d.EmailFormat != "" && d.EmailFormat != "link" {
		body += "\r\n" + strings.TrimPrefix(detail, "Linked: ") + " Use the link to download it.\r\n"
	}
	msg := BuildEmail(cfg.From, u.Email, sum.Name+" – "+sum.Period, body, att)
	if err := s.send(cfg, []string{u.Email}, msg); err != nil {
		return fail(true, "The email server did not accept the message: %s", shortErr(err))
	}
	return Result{Status: store.ReportDeliverySent, Detail: detail}
}

// EmailText is the plain-text body of a delivery email.
func EmailText(sum reporting.DeliverySummary, link, owner string) string {
	var b strings.Builder
	b.WriteString(sum.Name + "\r\n")
	b.WriteString("Period: " + sum.Period + "\r\n")
	for _, t := range sum.Totals {
		b.WriteString(t.Label + ": " + t.Value + "\r\n")
	}
	if sum.DataThrough != "" {
		b.WriteString("Data through " + sum.DataThrough + "\r\n")
	}
	b.WriteString("\r\nOpen the report: " + link + "\r\n")
	b.WriteString("\r\nYou get this email because " + owner + " added you to this report's schedule.\r\n")
	return b.String()
}

func headerSafe(v string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, v)
}

// BuildEmail returns an RFC 5322 message: a UTF-8 plain-text body
// (quoted-printable) and, when att is set, a base64 attachment.
func BuildEmail(from, to, subject, text string, att *Attachment) []byte {
	var b bytes.Buffer
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	domain := "janus"
	if i := strings.LastIndex(from, "@"); i >= 0 {
		domain = strings.Trim(from[i+1:], "<> ")
	}
	b.WriteString("From: " + headerSafe(from) + "\r\n")
	b.WriteString("To: " + headerSafe(to) + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", headerSafe(subject)) + "\r\n")
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + hex.EncodeToString(id) + "@" + headerSafe(domain) + ">\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	boundary := "janus-" + hex.EncodeToString(id)
	if att != nil {
		b.WriteString("Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n\r\n")
		b.WriteString("--" + boundary + "\r\n")
	}
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	qp := quotedprintable.NewWriter(&b)
	_, _ = io.WriteString(qp, text)
	_ = qp.Close()
	b.WriteString("\r\n")
	if att != nil {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: " + att.ContentType + "\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n")
		b.WriteString("Content-Disposition: attachment; filename=\"" + strings.ReplaceAll(headerSafe(att.Name), `"`, "") + "\"\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString(att.Data)
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
		b.WriteString("--" + boundary + "--\r\n")
	}
	return b.Bytes()
}

func shortErr(err error) string {
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	return msg
}

// --- webhooks --------------------------------------------------------------

func (s *Sender) client(ctx context.Context) *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return safehttp.GuardedClient(func() bool { return s.Store.ReportDeliveryLimits(ctx).WebhookAllowPrivate }, 15*time.Second,
		revocation.Wrap(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: truststore.Pool()}))
}

func (s *Sender) deliverWebhook(ctx context.Context, d *store.ReportDeliveryRow, run *store.ReportRun) Result {
	dest, err := s.Store.ReportWebhookDestinationByID(ctx, d.RecipientID)
	if errors.Is(err, store.ErrNotFound) {
		return fail(false, "This webhook destination was removed by an administrator")
	}
	if err != nil {
		return fail(true, "The webhook destination could not be read; it will be tried again")
	}
	covered, err := s.Store.ReportScopeCheck(ctx, run.OwnerUserID, run)
	if err != nil {
		return databaseUnavailable()
	}
	if !covered {
		return fail(false, "The schedule owner no longer has access to this report's data, so nothing was sent")
	}
	sum := s.summary(run)
	return s.post(ctx, dest, Payload(dest.Kind, sum, s.Link(run.ID), run.ID, false))
}

func (s *Sender) post(ctx context.Context, dest *store.ReportWebhookDestination, payload any) Result {
	if s.Cipher == nil {
		return fail(false, "Webhook addresses cannot be read on this server")
	}
	raw, err := s.Cipher.Decrypt(dest.URLEnc)
	if err != nil {
		return fail(false, "The webhook address cannot be read; remove the destination and add it again")
	}
	if s.HTTP == nil {
		// The guarded client checks every dialled address too; this
		// refuses bad addresses before any lookup.
		if _, err := safehttp.CheckDestinationURL(raw, s.Store.ReportDeliveryLimits(ctx).WebhookAllowPrivate); err != nil {
			return fail(false, "The webhook address is not allowed: %s", err.Error())
		}
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, raw, bytes.NewReader(body))
	if err != nil {
		return fail(false, "The webhook address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Janus-Reports")
	resp, err := s.client(ctx).Do(req)
	if err != nil {
		for _, blocked := range []error{safehttp.ErrDestinationThisHost, safehttp.ErrDestinationPrivate, safehttp.ErrDestinationReserved, safehttp.ErrRedirectRefused} {
			if errors.Is(err, blocked) {
				return fail(false, "The webhook address is not allowed: %s", blocked.Error())
			}
		}
		return fail(true, "The webhook could not be reached; it will be tried again")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		retry := resp.StatusCode >= 500 || resp.StatusCode == 429 || resp.StatusCode == 408
		return fail(retry, "The webhook answered HTTP %d", resp.StatusCode)
	}
	return Result{Status: store.ReportDeliverySent}
}

// Payload builds the message for a destination kind: Slack (text with a
// link), Microsoft Teams (MessageCard with facts and an Open action) or
// generic JSON.
func Payload(kind string, sum reporting.DeliverySummary, link, runID string, test bool) any {
	lines := []string{"Period: " + sum.Period}
	for _, t := range sum.Totals {
		lines = append(lines, t.Label+": "+t.Value)
	}
	if sum.DataThrough != "" {
		lines = append(lines, "Data through "+sum.DataThrough)
	}
	title := sum.Name
	if test {
		title = "Test from Janus: " + sum.Name
	}
	switch kind {
	case store.ReportWebhookSlack:
		return map[string]any{"text": "*" + title + "*\n" + strings.Join(lines, "\n") + "\n<" + link + "|Open the report>"}
	case store.ReportWebhookTeams:
		facts := []map[string]string{{"name": "Period", "value": sum.Period}}
		for _, t := range sum.Totals {
			facts = append(facts, map[string]string{"name": t.Label, "value": t.Value})
		}
		if sum.DataThrough != "" {
			facts = append(facts, map[string]string{"name": "Data through", "value": sum.DataThrough})
		}
		return map[string]any{"@type": "MessageCard", "@context": "https://schema.org/extensions", "summary": title, "title": title,
			"sections":        []any{map[string]any{"facts": facts}},
			"potentialAction": []any{map[string]any{"@type": "OpenUri", "name": "Open the report", "targets": []any{map[string]string{"os": "default", "uri": link}}}}}
	}
	event := "report.delivered"
	if test {
		event = "report.test"
	}
	return map[string]any{"event": event, "report": sum.Name, "run_id": runID, "period": sum.Period, "totals": sum.Totals,
		"data_through": sum.DataThrough, "link": link, "sent_at": time.Now().UTC().Format(time.RFC3339)}
}

// TestWebhook posts a sample message to a destination.
func (s *Sender) TestWebhook(ctx context.Context, dest *store.ReportWebhookDestination) error {
	sum := reporting.DeliverySummary{Name: "Sample report", Period: "Last 7 days", Totals: []reporting.SummaryTotal{{Key: "requests", Label: "Requests", Value: "1,234"}}}
	r := s.post(ctx, dest, Payload(dest.Kind, sum, strings.TrimRight(s.PublicURL, "/")+"/reports", "", true))
	return r.Err
}

// TestEmail sends a short test message to one address.
func (s *Sender) TestEmail(_ context.Context, to string) error {
	cfg := s.smtp()
	if !cfg.Configured() {
		return message("Email is not set up on this server. Set JANUS_SMTP_HOST and the other JANUS_SMTP settings, then restart Janus")
	}
	if !strings.Contains(to, "@") {
		return message("Your account has no email address to send the test to")
	}
	msg := BuildEmail(cfg.From, to, "Janus test email", "This is a test email from Janus. Report delivery by email works.\r\n", nil)
	if err := s.send(cfg, []string{to}, msg); err != nil {
		return message("The email server did not accept the message: %s", shortErr(err))
	}
	return nil
}
