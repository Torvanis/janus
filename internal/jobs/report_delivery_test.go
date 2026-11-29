package jobs

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/crypto"
	"github.com/torvanis/janus/internal/reportdelivery"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// fakeSMTP is a minimal SMTP server (no TLS, no AUTH) that keeps every
// message it accepts.
type fakeSMTP struct {
	addr string
	mu   sync.Mutex
	msgs []fakeMail
	ln   net.Listener
}

type fakeMail struct {
	to   []string
	data string
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{addr: ln.Addr().String(), ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 fake ESMTP")
	var m fakeMail
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250-fake")
			say("250 8BITMIME")
		case strings.HasPrefix(cmd, "MAIL FROM"):
			m = fakeMail{}
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO"):
			m.to = append(m.to, strings.Trim(strings.TrimSpace(line)[8:], "<> "))
			say("250 ok")
		case cmd == "DATA":
			say("354 go ahead")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				l = strings.TrimPrefix(l, ".") // dot-unstuffing
				b.WriteString(l)
			}
			m.data = b.String()
			f.mu.Lock()
			f.msgs = append(f.msgs, m)
			f.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (f *fakeSMTP) cfg() alerting.SMTPConfig {
	host, port, _ := net.SplitHostPort(f.addr)
	p := 0
	for _, ch := range port {
		p = p*10 + int(ch-'0')
	}
	return alerting.SMTPConfig{Host: host, Port: p, From: "reports@janus.test", Timeout: 5 * time.Second}
}

func (f *fakeSMTP) mailTo(addr string) []fakeMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []fakeMail{}
	for _, m := range f.msgs {
		for _, to := range m.to {
			if to == addr {
				out = append(out, m)
			}
		}
	}
	return out
}

type deliveryRig struct {
	s        *store.Store
	cipher   *crypto.Cipher
	owner    *store.User
	bob      *store.User
	smtp     *fakeSMTP
	hookHits atomic.Int32
	hookBody atomic.Value
	hookFail atomic.Int32 // answer 500 this many times first
	hookURL  string
	worker   *ReportDeliveryWorker
	clock    time.Time
}

func newDeliveryRig(t *testing.T) *deliveryRig {
	t.Helper()
	ctx := context.Background()
	s, err := store.OpenMigratedSQLite(ctx, filepath.Join(t.TempDir(), "j.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	c, err := crypto.New(key)
	if err != nil {
		t.Fatal(err)
	}
	g := &deliveryRig{s: s, cipher: c, smtp: startFakeSMTP(t), clock: time.Now().UTC()}
	g.owner, _, _ = s.UpsertUserFromIdentity(ctx, "owner", "owner@example.com", "Olivia Owner", false, false)
	g.bob, _, _ = s.UpsertUserFromIdentity(ctx, "bob", "bob@example.com", "Bob", false, false)
	hook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.hookHits.Add(1)
		if g.hookFail.Load() > 0 {
			g.hookFail.Add(-1)
			w.WriteHeader(500)
			return
		}
		g.hookBody.Store(string(b))
		w.WriteHeader(200)
	}))
	t.Cleanup(hook.Close)
	g.hookURL = hook.URL
	sender := &reportdelivery.Sender{Store: s, Cipher: c, SMTP: g.smtp.cfg, PublicURL: "https://janus.example.com", HTTP: hook.Client()}
	g.worker = NewReportDeliveryWorker(s, sender, nil)
	g.worker.Now = func() time.Time { return g.clock }
	return g
}

func (g *deliveryRig) destination(t *testing.T, kind, rawURL string) string {
	t.Helper()
	enc, err := g.cipher.Encrypt(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	d := &store.ReportWebhookDestination{Name: "Hook " + kind, Kind: kind, URLEnc: enc, URLHint: "test"}
	if err := g.s.CreateReportWebhookDestination(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	return d.ID
}

// runSchedule saves a self-scope report with the plan, fires it and
// publishes a small result.
func (g *deliveryRig) runSchedule(t *testing.T, plan store.ReportScheduleDelivery) *store.ReportRun {
	t.Helper()
	ctx := context.Background()
	d := reporting.GetCatalog().Templates[0]
	d.Name = "Weekly spend"
	def := &store.ReportDefinition{OwnerUserID: g.owner.ID, Definition: d}
	if err := g.s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	sch := &store.ReportSchedule{ReportID: def.ID, OwnerUserID: g.owner.ID, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true, Delivery: plan}
	if err := g.s.SaveReportSchedule(ctx, sch); err != nil {
		t.Fatal(err)
	}
	if n, err := g.s.EnqueueDueReports(ctx, sch.NextRunAt.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("enqueue %d %v", n, err)
	}
	run, err := g.s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	requests := 1234.0
	start := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	res := &reporting.Result{Version: 1, Definition: run.Definition, Start: start, End: start.AddDate(0, 0, 7),
		DataCutoff: start.AddDate(0, 0, 7), Columns: []reporting.Column{{Key: "model", Label: "Model"}, {Key: "requests", Label: "Requests", Unit: "count"}},
		Rows:   []reporting.Row{{Dimensions: map[string]string{"model": "gpt-x"}, Values: map[string]*float64{"requests": &requests}}},
		Totals: map[string]*float64{"requests": &requests}}
	if err := g.s.FinishReportRun(ctx, run.ID, run.LeaseToken, res, ""); err != nil {
		t.Fatal(err)
	}
	g.clock = time.Now().UTC().Add(time.Second)
	return run
}

func (g *deliveryRig) drain(t *testing.T) {
	t.Helper()
	for i := 0; i < 50; i++ {
		worked, err := g.worker.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			return
		}
	}
	t.Fatal("deliveries did not drain")
}

func (g *deliveryRig) deliveries(t *testing.T, runID string) map[string]store.ReportDeliveryRow {
	t.Helper()
	hist, err := g.s.ReportScheduleHistory(context.Background(), mustRun(t, g.s, runID).ScheduleID, 10)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]store.ReportDeliveryRow{}
	for _, h := range hist {
		if h.RunID != runID {
			continue
		}
		for _, d := range h.Deliveries {
			out[d.Channel+":"+d.RecipientID] = d
		}
	}
	return out
}

func mustRun(t *testing.T, s *store.Store, id string) *store.ReportRun {
	t.Helper()
	r, err := s.ReportRunByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReportDeliveryEmailChecksEachRecipientsAccessAtSendTime(t *testing.T) {
	g := newDeliveryRig(t)
	run := g.runSchedule(t, store.ReportScheduleDelivery{
		Recipients: []store.ReportRecipient{{Type: "user", ID: g.owner.ID}, {Type: "user", ID: g.bob.ID}},
		InApp:      true, Email: true, EmailFormat: "csv",
	})
	began := time.Now()
	g.drain(t)
	t.Logf("drained in %v", time.Since(began))
	got := g.deliveries(t, run.ID)
	if d := got["email:"+g.owner.ID]; d.Status != store.ReportDeliverySent || d.Detail != "Attached CSV." {
		t.Fatalf("owner email %+v", d)
	}
	// Bob's own access does not cover the owner's personal report: he gets
	// the notice, never the data.
	if d := got["email:"+g.bob.ID]; d.Status != store.ReportDeliveryNoAccess {
		t.Fatalf("bob email %+v", d)
	}
	if d := got["in_app:"+g.bob.ID]; d.Status != store.ReportDeliveryNoAccess {
		t.Fatalf("bob in-app %+v", d)
	}
	owner := g.smtp.mailTo("owner@example.com")
	if len(owner) != 1 {
		t.Fatalf("owner mails %d", len(owner))
	}
	body := strings.ReplaceAll(strings.ReplaceAll(owner[0].data, "=\r\n", ""), "=3D", "=")
	if !strings.Contains(owner[0].data, "Subject: =?utf-8?q?Weekly_spend_=E2=80=93_Nov_16_=E2=80=93_Nov_22,_2026?=") {
		t.Fatalf("subject:\n%s", body)
	}
	for _, want := range []string{"Requests: 1,234", "Data through Nov 23, 2026", "https://janus.example.com/reports?run=" + run.ID, "Content-Disposition: attachment", "text/csv"} {
		if !strings.Contains(body, want) {
			t.Fatalf("owner mail lacks %q:\n%s", want, body)
		}
	}
	bob := g.smtp.mailTo("bob@example.com")
	if len(bob) != 1 {
		t.Fatalf("bob mails %d", len(bob))
	}
	for _, leak := range []string{"1,234", "attachment", "gpt-x", "/reports?run="} {
		if strings.Contains(bob[0].data, leak) {
			t.Fatalf("notice leaked %q:\n%s", leak, bob[0].data)
		}
	}
	if !strings.Contains(strings.ReplaceAll(bob[0].data, "=\r\n", ""), "You no longer have access to this report's data") {
		t.Fatalf("notice text missing:\n%s", bob[0].data)
	}
	hist, _ := g.s.ReportScheduleHistory(context.Background(), run.ScheduleID, 5)
	if hist[0].DeliveryStatus != store.ReportDeliverySent {
		t.Fatalf("run delivery %q", hist[0].DeliveryStatus)
	}
}

func TestReportDeliveryLinkOnlyEmail(t *testing.T) {
	g := newDeliveryRig(t)
	// (Over-limit files are covered by reportdelivery's exportLimited test.)
	run := g.runSchedule(t, store.ReportScheduleDelivery{Recipients: []store.ReportRecipient{{Type: "user", ID: g.owner.ID}}, Email: true, EmailFormat: "link"})
	g.drain(t)
	if d := g.deliveries(t, run.ID)["email:"+g.owner.ID]; d.Status != store.ReportDeliverySent || d.Detail != "Link only." {
		t.Fatalf("link-only %+v", d)
	}
	if strings.Contains(g.smtp.mailTo("owner@example.com")[0].data, "Content-Disposition: attachment") {
		t.Fatal("link-only email has an attachment")
	}
}

func TestReportDeliveryWebhookRetriesWithBackoff(t *testing.T) {
	g := newDeliveryRig(t)
	g.hookFail.Store(2)
	slack := g.destination(t, store.ReportWebhookSlack, g.hookURL)
	run := g.runSchedule(t, store.ReportScheduleDelivery{Webhooks: []string{slack}})
	g.drain(t)
	d := g.deliveries(t, run.ID)["webhook:"+slack]
	if d.Status != store.ReportDeliveryPending || d.Attempts != 1 || d.NextAttemptAt == nil || !strings.Contains(d.Error, "HTTP 500") {
		t.Fatalf("after first failure %+v", d)
	}
	// Not due until the backoff passes.
	g.drain(t)
	if g.hookHits.Load() != 1 {
		t.Fatalf("retried before backoff: %d hits", g.hookHits.Load())
	}
	g.clock = d.NextAttemptAt.Add(time.Second)
	g.drain(t)
	d = g.deliveries(t, run.ID)["webhook:"+slack]
	if d.Attempts != 2 || d.Status != store.ReportDeliveryPending {
		t.Fatalf("second try %+v", d)
	}
	g.clock = d.NextAttemptAt.Add(time.Second)
	g.drain(t)
	d = g.deliveries(t, run.ID)["webhook:"+slack]
	if d.Status != store.ReportDeliverySent || d.Attempts != 3 {
		t.Fatalf("third try %+v", d)
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(g.hookBody.Load().(string)), &payload)
	text, _ := payload["text"].(string)
	if !strings.Contains(text, "*Weekly spend*") || !strings.Contains(text, "Requests: 1,234") || !strings.Contains(text, "<https://janus.example.com/reports?run="+run.ID+"|Open the report>") {
		t.Fatalf("slack payload %q", text)
	}
}

func TestReportDeliveryWebhookRefusesThisHostAndPrivateNetworks(t *testing.T) {
	g := newDeliveryRig(t)
	g.worker.Sender.HTTP = nil // the real guarded client
	loop := g.destination(t, store.ReportWebhookJSON, g.hookURL)
	private := g.destination(t, store.ReportWebhookTeams, "https://10.20.30.40/hook")
	run := g.runSchedule(t, store.ReportScheduleDelivery{Webhooks: []string{loop, private}})
	g.drain(t)
	got := g.deliveries(t, run.ID)
	for id, want := range map[string]string{loop: "this server itself", private: "private network"} {
		d := got["webhook:"+id]
		if d.Status != store.ReportDeliveryFailed || d.Attempts != 1 || !strings.Contains(d.Error, want) {
			t.Fatalf("%s: %+v", want, d)
		}
	}
	if g.hookHits.Load() != 0 {
		t.Fatal("the loopback hook was called")
	}
	// Every delivery failed: one failed run counted on the schedule.
	sch, _ := g.s.ReportScheduleByID(context.Background(), run.ScheduleID)
	if sch.ConsecutiveFailures != 1 {
		t.Fatalf("failures %d", sch.ConsecutiveFailures)
	}
}
