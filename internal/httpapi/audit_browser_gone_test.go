package httpapi

import (
	"context"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Browsers that disconnect at random moments of an admin change: every change
// that was made is in the audit log, and nothing else is. Over real
// connections, with and without the STIG profile's transaction.
func TestEveryChangeIsAuditedWhenTheBrowserLeaves(t *testing.T) {
	for _, profile := range []string{"standard", "stig"} {
		t.Run(profile, func(t *testing.T) {
			h := newHarness(t)
			promote(t, h)
			if profile == "stig" {
				withSTIGProfile(t)
			}
			srv := httptest.NewServer(h.handler)
			defer srv.Close()
			ctx := context.Background()
			const n = 600
			ids := make([]string, n)
			for i := range ids {
				r := &store.AlertRule{Trigger: "system", Severity: "info", Channels: []string{"in_app"}, Enabled: true}
				if err := h.store.CreateAlertRule(ctx, r); err != nil {
					t.Fatal(err)
				}
				ids[i] = r.ID
			}
			left := 0
			for i, id := range ids {
				wait := time.Duration(200+rand.Intn(2500)) * time.Microsecond
				if i%6 == 0 {
					wait = time.Minute // this one stays
				}
				c, cancel := context.WithTimeout(ctx, wait)
				req, _ := http.NewRequestWithContext(c, http.MethodDelete, srv.URL+"/api/v1/admin/alerts/"+id, nil)
				req.Header.Set("Authorization", "Bearer "+h.token)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					left++
				} else {
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						t.Fatalf("delete = %d", resp.StatusCode)
					}
				}
				cancel()
			}
			srv.Close() // waits for the handlers still running
			rules, err := h.store.ListAlertRules(ctx)
			if err != nil {
				t.Fatal(err)
			}
			alive := map[string]bool{}
			for _, r := range rules {
				alive[r.ID] = true
			}
			audited := map[string]int{}
			for off := 0; off < n; off += 200 {
				es, _, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "alert_deleted", Limit: 200, Offset: off})
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range es {
					audited[e.ResourceID]++
				}
			}
			for i, id := range ids {
				switch {
				case i%6 == 0 && alive[id]:
					t.Errorf("rule %d is still there although its browser waited", i)
				case !alive[id] && audited[id] != 1:
					t.Errorf("rule %d is gone and has %d audit entries, want 1", i, audited[id])
				case alive[id] && audited[id] != 0:
					t.Errorf("rule %d is still there but its deletion is in the audit log", i)
				}
			}
			if left == 0 {
				t.Fatal("no browser left, so this run proves nothing")
			}
			t.Logf("%d of %d browsers left; %d rules deleted, %d audited", left, n, n-len(alive), len(audited))
		})
	}
}

func TestAFailedChangeIsNotAudited(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	r := &store.AlertRule{Trigger: "system", Severity: "info", Channels: []string{"in_app"}, Enabled: true}
	if err := h.store.CreateAlertRule(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`CREATE TRIGGER janus_test_no_delete BEFORE DELETE ON alert_rule BEGIN SELECT RAISE(ABORT, 'storage unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if rec := h.do(http.MethodDelete, "/api/v1/admin/alerts/"+r.ID, nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("delete = %d", rec.Code)
	}
	if _, n, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: "alert_deleted", Limit: 5}); err != nil || n != 0 {
		t.Fatalf("audit entries for a change that failed: %d, %v", n, err)
	}
}

// The extra time is bounded, and ends with the handler.
func TestOutliveCaller(t *testing.T) {
	caller, leave := context.WithCancel(context.WithValue(context.Background(), ctxRequestID, "r1"))
	ctx, done := outliveCaller(caller, 50*time.Millisecond)
	if RequestIDFrom(ctx) != "r1" {
		t.Error("the request's values are lost")
	}
	leave()
	if ctx.Err() != nil {
		t.Fatal("canceled together with the caller")
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("never canceled after the caller left")
	}
	done()
	ctx, done = outliveCaller(context.Background(), time.Minute)
	done()
	if ctx.Err() == nil {
		t.Error("still running after the handler returned")
	}
}

func TestSigningOutEverywhereIsAudited(t *testing.T) {
	h := newHarness(t)
	if rec := h.do(http.MethodPost, "/api/v1/me/sessions/revoke", nil); rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body)
	}
	es, _, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: "sign_out_everywhere", Limit: 5})
	if err != nil || len(es) != 1 || es[0].ActorUserID != h.user.ID || es[0].ResourceID != h.user.ID {
		t.Fatalf("audit entries = %+v, %v; want one naming the person", es, err)
	}
}

// Slack, Teams and Discord put the secret in the path of a webhook address.
func TestWebhookSecretStaysOutOfTheAuditLog(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	const secret = "FAKESECRETPATH"
	body := func(suffix string) map[string]any {
		return map[string]any{"trigger": "system", "severity": "info", "channels": []string{"webhook"},
			"webhook_url": "https://hooks.example.com/services/" + secret + suffix, "enabled": true}
	}
	rec := h.do(http.MethodPost, "/api/v1/admin/alerts", body(""))
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Code, rec.Body)
	}
	id := decodeBody(t, rec)["alert"].(map[string]any)["id"].(string)
	if rec := h.do(http.MethodPut, "/api/v1/admin/alerts/"+id, body("2")); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), secret) {
		t.Fatal("the editor needs the full address", rec.Code, rec.Body)
	}
	es, _, err := h.store.ListAudit(context.Background(), store.AuditFilter{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	updated := false
	for _, e := range es {
		if strings.Contains(e.OldValue+e.NewValue, secret) {
			t.Errorf("%s holds the webhook secret: %s", e.Action, e.NewValue)
		}
		if e.Action == "alert_updated" {
			updated = strings.Contains(e.NewValue, "https://hooks.example.com/…") && strings.Contains(e.NewValue, `"webhook_url_changed":true`)
		}
	}
	if !updated {
		t.Error("the entry does not say which webhook was changed")
	}
}

func TestDeletingAnUnknownGroupOrTeamIsNotFound(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	for _, kind := range []string{"groups", "teams"} {
		if rec := h.do(http.MethodDelete, "/api/v1/admin/"+kind+"/does-not-exist", nil); rec.Code != http.StatusNotFound {
			t.Errorf("DELETE %s/does-not-exist = %d, want 404", kind, rec.Code)
		}
	}
	if _, n, err := h.store.ListAudit(context.Background(), store.AuditFilter{Limit: 5, Query: "does-not-exist"}); err != nil || n != 0 {
		t.Errorf("audit entries = %d, %v; want none", n, err)
	}
}
