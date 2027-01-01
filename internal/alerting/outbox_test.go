package alerting

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/torvanis/janus/internal/store"
)

// fastRetries removes the waits between delivery attempts.
func fastRetries(t *testing.T) {
	old := retryDelay
	retryDelay = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryDelay = old })
}

// mailServer accepts mail. It answers RCPT with refuse[address] when set, and
// refuses every recipient with a temporary error busy times first.
type mailServer struct {
	addr   *net.TCPAddr
	refuse map[string]string
	mu     sync.Mutex
	busy   int
	to     []string // recipients of accepted messages, one entry per message
	bodies []string
}

func startMailServer(t *testing.T, busy int, refuse map[string]string) *mailServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s := &mailServer{addr: l.Addr().(*net.TCPAddr), busy: busy, refuse: refuse}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *mailServer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	say := func(v string) { _, _ = fmt.Fprint(c, v+"\r\n") }
	say("220 fake")
	var rcpt []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch up := strings.ToUpper(line); {
		case strings.HasPrefix(up, "RCPT"):
			to := strings.Trim(strings.TrimSpace(line[len("RCPT TO:"):]), "<>")
			s.mu.Lock()
			busy := s.busy > 0
			if busy {
				s.busy--
			}
			s.mu.Unlock()
			switch {
			case busy:
				say("451 4.7.1 try again later")
			case s.refuse[to] != "":
				say(s.refuse[to])
			default:
				rcpt = append(rcpt, to)
				say("250 ok")
			}
		case strings.HasPrefix(up, "DATA"):
			say("354 go")
			var body strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				body.WriteString(l)
			}
			s.mu.Lock()
			s.to = append(s.to, strings.Join(rcpt, ","))
			s.bodies = append(s.bodies, body.String())
			s.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(up, "QUIT"):
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (s *mailServer) recipients() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.to)
	slices.Sort(out)
	return out
}

func (s *mailServer) cfg() SMTPConfig {
	return SMTPConfig{Host: "127.0.0.1", Port: s.addr.Port, From: "janus@example.com", Timeout: 3 * time.Second}
}

func (f *fixture) rule(t *testing.T, r store.AlertRule) *store.AlertRule {
	t.Helper()
	r.Trigger, r.Severity, r.Enabled = "all", "info", true
	if err := f.db.CreateAlertRule(context.Background(), &r); err != nil {
		t.Fatal(err)
	}
	return &r
}

func (f *fixture) logged(smtp SMTPConfig) (*Dispatcher, *bytes.Buffer) {
	d, buf := f.dispatcher(smtp), &bytes.Buffer{}
	d.logger = slog.New(slog.NewJSONHandler(buf, nil))
	return d, buf
}

func TestSendTestEmailsTheAdminWhoAskedForIt(t *testing.T) {
	f := newFixture(t)
	if _, _, err := f.db.UpsertUserFromIdentity(context.Background(), "sub-2", "other@example.com", "Other", true, false); err != nil {
		t.Fatal(err)
	}
	m := startMailServer(t, 0, nil)
	r := f.rule(t, store.AlertRule{Channels: []string{"email"}})
	if err := f.dispatcher(m.cfg()).SendTest(context.Background(), r, "admin@example.com"); err != nil {
		t.Fatal(err)
	}
	if got := m.recipients(); !slices.Equal(got, []string{"admin@example.com"}) {
		t.Fatalf("test email went to %q, want only the admin who pressed the button", got)
	}
}

func TestSendTestReportsWhyTheEmailFailed(t *testing.T) {
	f := newFixture(t)
	r := f.rule(t, store.AlertRule{Channels: []string{"email"}})
	m := startMailServer(t, 0, map[string]string{"admin@example.com": "550 5.1.1 user unknown"})
	if err := f.dispatcher(m.cfg()).SendTest(context.Background(), r, "admin@example.com"); err == nil || !strings.Contains(err.Error(), "user unknown") {
		t.Errorf("refused recipient: %v, want the server's answer", err)
	}
	down := SMTPConfig{Host: "127.0.0.1", Port: 1, From: "janus@example.com", Timeout: time.Second}
	if err := f.dispatcher(down).SendTest(context.Background(), r, "admin@example.com"); err == nil {
		t.Error("SendTest reports success although nothing listens on the mail port")
	}
	if err := f.dispatcher(m.cfg()).SendTest(context.Background(), r, ""); err == nil || !strings.Contains(err.Error(), "no email address") {
		t.Errorf("admin without an address: %v", err)
	}
}

func TestOneRefusedAddressDoesNotStopTheAlertForTheOthers(t *testing.T) {
	fastRetries(t)
	f := newFixture(t)
	for _, name := range []string{"gone", "zoe"} {
		if _, _, err := f.db.UpsertUserFromIdentity(context.Background(), "sub-"+name, name+"@example.com", name, true, false); err != nil {
			t.Fatal(err)
		}
	}
	m := startMailServer(t, 0, map[string]string{"gone@example.com": "550 5.1.1 user unknown"})
	f.rule(t, store.AlertRule{Channels: []string{"email"}})
	d, log := f.logged(m.cfg())
	d.Dispatch(context.Background(), Event{Trigger: TriggerSystem, Title: "x", NotifyAdmins: true})
	d.Drain(context.Background())
	if got := m.recipients(); !slices.Equal(got, []string{"admin@example.com", "zoe@example.com"}) {
		t.Fatalf("delivered to %q, want one message for each working address", got)
	}
	for _, b := range m.bodies {
		if strings.Contains(b, "admin@example.com") && strings.Contains(b, "zoe@example.com") {
			t.Error("a message shows one administrator's address to another")
		}
	}
	if n := strings.Count(log.String(), "to gone@example.com: 550"); n != 1 {
		t.Errorf("the refused address is logged %d times, want once (a 550 is not retried):\n%s", n, log)
	}
}

func TestTemporaryMailRefusalIsRetried(t *testing.T) {
	fastRetries(t)
	f := newFixture(t)
	m := startMailServer(t, 2, nil)
	f.rule(t, store.AlertRule{Channels: []string{"email"}})
	d := f.dispatcher(m.cfg())
	d.Dispatch(context.Background(), Event{Trigger: TriggerSystem, Title: "x", NotifyAdmins: true})
	d.Drain(context.Background())
	if got := m.recipients(); len(got) != 1 {
		t.Fatalf("delivered %q, want one message on the third attempt", got)
	}
}

// Model discovery and the quota step after a request call Dispatch: a webhook
// that never answers must hold up neither them nor the other destinations.
func TestAWebhookThatNeverAnswersHoldsNobodyUp(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hanging.Close()
	defer close(release)
	got := make(chan struct{}, 10)
	working := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got <- struct{}{} }))
	defer working.Close()
	f.rule(t, store.AlertRule{Channels: []string{"webhook"}, WebhookURL: hanging.URL})
	f.rule(t, store.AlertRule{Channels: []string{"webhook"}, WebhookURL: working.URL})
	d, log := f.logged(SMTPConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	d.Dispatch(ctx, Event{Trigger: TriggerSystem, Title: "first"})
	d.Dispatch(ctx, Event{Trigger: TriggerSystem, Title: "second"})
	cancel() // the caller is done; its deliveries are not
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("Dispatch held its caller for %s", el)
	}
	for range 2 {
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the working webhook waits behind the one that hangs")
		}
	}
	// Shutdown is bounded, and what could not be delivered is named.
	stop, cancelStop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelStop()
	start = time.Now()
	d.Drain(stop)
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("Drain took %s after its limit of 100 ms", el)
	}
	for _, title := range []string{"first", "second"} {
		if !strings.Contains(log.String(), `"msg":"deliver webhook alert","title":"`+title+`"`) {
			t.Errorf("alert %q was lost without an error in the log:\n%s", title, log)
		}
	}
	if n := testutil.ToFloat64(f.metrics.AlertDispatch.WithLabelValues("webhook", "error")); n != 2 {
		t.Errorf("failed deliveries counted = %v, want 2", n)
	}
}

func TestWebhookOutageShorterThanTheRetriesLosesNothing(t *testing.T) {
	fastRetries(t)
	f := newFixture(t)
	var calls atomic.Int64
	var titles sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		titles.Store(n, true)
	}))
	defer srv.Close()
	f.rule(t, store.AlertRule{Channels: []string{"webhook"}, WebhookURL: srv.URL})
	d := f.dispatcher(SMTPConfig{})
	d.Dispatch(context.Background(), Event{Trigger: TriggerSystem, Title: "x"})
	d.Drain(context.Background())
	if calls.Load() != 3 || testutil.ToFloat64(f.metrics.AlertDispatch.WithLabelValues("webhook", "ok")) != 1 {
		t.Fatalf("attempts = %d, want delivery on the third", calls.Load())
	}
}

func TestAFullOutboxSaysWhatItDrops(t *testing.T) {
	f := newFixture(t)
	d, log := f.logged(SMTPConfig{})
	hold := make(chan struct{})
	job := func(title string) delivery {
		return delivery{ctx: context.Background(), channel: "webhook", title: title, send: func(context.Context) (bool, error) { <-hold; return false, nil }}
	}
	d.enqueue("x", job("running"))
	for i := 0; i < outboxLimit+2; i++ {
		d.enqueue("x", job(fmt.Sprintf("n%d", i)))
	}
	if !strings.Contains(log.String(), "too many alerts") {
		t.Error("an alert beyond the limit was dropped without a word")
	}
	close(hold)
	d.Drain(context.Background())
	ok := testutil.ToFloat64(f.metrics.AlertDispatch.WithLabelValues("webhook", "ok"))
	dropped := testutil.ToFloat64(f.metrics.AlertDispatch.WithLabelValues("webhook", "error"))
	if ok+dropped != outboxLimit+3 || dropped == 0 {
		t.Errorf("sent %v + dropped %v, want %d in all", ok, dropped, outboxLimit+3)
	}
}

// Slack, Teams and Discord put the secret in the path of the address.
func TestWebhookSecretStaysOutOfTheLog(t *testing.T) {
	fastRetries(t)
	f := newFixture(t)
	const secret = "FAKESECRETPATH"
	redirect := httptest.NewServer(http.RedirectHandler("/elsewhere/"+secret, http.StatusTemporaryRedirect))
	defer redirect.Close()
	d, log := f.logged(SMTPConfig{})
	for _, u := range []string{"http://127.0.0.1:1/services/T0/B0/" + secret, "http://127.0.0.1:bad/" + secret, redirect.URL + "/" + secret} {
		r := f.rule(t, store.AlertRule{Channels: []string{"webhook"}, WebhookURL: u})
		if err := d.SendTest(context.Background(), r, ""); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("SendTest error = %v, want one without the secret", err)
		}
	}
	d.Dispatch(context.Background(), Event{Trigger: TriggerSystem, Title: "x"})
	d.Drain(context.Background())
	if strings.Contains(log.String(), secret) {
		t.Errorf("the webhook secret is in the log:\n%s", log)
	}
	if !strings.Contains(log.String(), "http://127.0.0.1:1/…") {
		t.Errorf("the log does not say which webhook failed:\n%s", log)
	}
}

func TestMaskWebhookURL(t *testing.T) {
	for in, want := range map[string]string{
		"":                                 "",
		"https://hooks.slack.com":          "https://hooks.slack.com",
		"https://hooks.slack.com/T0/B0/xx": "https://hooks.slack.com/…",
		"https://u:p@example.com?key=x":    "https://example.com/…",
		"not a url":                        "(hidden)",
	} {
		if got := MaskWebhookURL(in); got != want {
			t.Errorf("MaskWebhookURL(%q) = %q, want %q", in, got, want)
		}
	}
}
