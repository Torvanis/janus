package httpapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// These tests hold voice calls to rules that were decided for every request.

// A voice call that Janus refuses uses up no request quota, in either
// protocol; one that takes place is a request.
func TestVoiceRefusedCallUsesNoRequestQuota(t *testing.T) {
	g := newVoiceRig(t)
	ctx := context.Background()
	g.quota(t, store.MetricRequests, 1)
	p := g.policy(t, func(p *store.SecgwPolicy) { p.RefuseVoice = true })
	for range 2 {
		if _, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", g.h.token); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("Realtime: %v %v", resp, err)
		}
		c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
		if err != nil {
			t.Fatal(err)
		}
		c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2"}})
		if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
			t.Fatalf("GPT-Live: %v", last)
		}
	}
	voiceWait(t, "the refused calls to be recorded", func() bool {
		rows, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 10})
		return err == nil && len(rows) == 4
	})
	rows, _, _ := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 10})
	for _, row := range rows {
		if e, err := g.h.store.UsageEventByID(ctx, row.ID); err != nil || !e.Refused {
			t.Errorf("%s is not recorded as refused (%v)", row.EndpointPath, err)
		}
	}
	// A counter rebuilt from the log agrees.
	if _, err := g.h.store.DB().ExecContext(ctx, `DELETE FROM quota_ledger`); err != nil {
		t.Fatal(err)
	}
	p.Enabled = false
	if err := g.h.store.UpdateSecgwPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Server{g.a, g.b} {
		s.InvalidateConfigCache()
		s.invalidateQuotaRules()
	}
	time.Sleep(40 * time.Millisecond)
	c, _ := g.startLive(t, g.urlA)
	_ = c.ws.Close(1000, "")
	c.ends()
	voiceWait(t, "the quota to be used up by the call that took place", func() bool {
		_, resp, err := g.dial(t, g.urlB, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
		return err != nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests
	})
}

// What judging a child's call costs belongs to nobody, or to the call: to its
// person, team, token and model, already while the call goes on.
func TestVoiceClassifierRunsFollowTheCostSetting(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{store.ClassifierCostSeparate, store.ClassifierCostRequest} {
		for protocol, live := range bothProtocols {
			t.Run(mode+"/"+protocol, func(t *testing.T) {
				g := newChildRig(t)
				if err := g.h.store.SetDecisionSetting(ctx, store.DecisionSetting{ModelID: g.model.ID, CostSource: store.CostSourceAuto, RequestFeeNano: runFee}); err != nil {
					t.Fatal(err)
				}
				setClassifierCost(t, g.h, mode)
				q := &store.Quota{SubjectType: "user", SubjectID: g.kid.ID, Metric: store.MetricCostUSD, Limit: 1e12, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}
				if err := g.h.store.CreateQuota(ctx, q); err != nil {
					t.Fatal(err)
				}
				for _, s := range []*Server{g.a, g.b} {
					s.InvalidateConfigCache()
					s.invalidateQuotaRules()
				}
				k := g.call(t, g.urlB, live)
				k.child("Hello there.")
				runs := internalEvents(t, g.h, 1) // the call goes on
				run, err := g.h.store.UsageEventByID(ctx, runs[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				spent := func() int64 {
					day := time.Now().UTC().Truncate(24 * time.Hour)
					n, _ := g.h.store.LedgerValue(ctx, q.ID, day)
					return n
				}
				if mode == store.ClassifierCostSeparate {
					if run.UserID != "" || run.TokenID != "" || run.RunModelID != "" || run.ModelID != g.model.ID {
						t.Errorf("a run counted separately is on somebody: %+v", run)
					}
				} else {
					want := g.rt
					if live {
						want = g.live
					}
					if run.UserID != g.kid.ID || run.TokenID == "" || run.ModelID != want.ID || run.RunModelID != g.model.ID {
						t.Errorf("run of %s on user %q, token %q, model %q", run.RunModelName, run.UserID, run.TokenID, run.ModelName)
					}
					voiceWait(t, "the run to count toward the budget", func() bool { return spent() >= runFee })
				}
				if run.CostNano != runFee {
					t.Errorf("the run cost %d", run.CostNano)
				}
				_ = k.ws.Close(1000, "")
				call := g.row(t)
				if run.RequestID != call.RequestID {
					t.Error("the call does not show what its runs cost")
				}
				if err := g.b.Drain(ctx); err != nil {
					t.Fatal(err)
				}
				if mode == store.ClassifierCostSeparate && spent() >= runFee+call.CostNano {
					t.Errorf("a run counted separately used %d of a budget", spent())
				}
				// Never requests of their own.
				if sum, err := g.h.store.AggregateUsage(ctx, store.UsageScope{UserID: g.kid.ID, Start: time.Now().Add(-time.Hour), End: time.Now().Add(time.Hour)}); err != nil || sum.Requests != 1 {
					t.Errorf("%d requests (%v), want the one call", sum.Requests, err)
				}
			})
		}
	}
}

// addTerms adds a mandatory rule of the organization and one of a team, each
// with a term of its own.
func (g *voiceRig) addTerms(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	team, err := g.h.store.CreateGroup(ctx, "Birds") // policies bind to groups
	if err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.SetGroupMembers(ctx, team.ID, []string{g.h.user.ID}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		term      string
		mandatory bool
		binding   store.SecgwBinding
	}{
		{"project falcon", true, store.SecgwBinding{ScopeType: store.SecgwScopeOrg}},
		{"blue heron", false, store.SecgwBinding{ScopeType: store.SecgwScopeGroup, ScopeID: team.ID}},
	} {
		list := &store.SecgwTermList{Name: r.term, Terms: []string{r.term}, MatchMode: store.SecgwTermExact, Severity: "high"}
		if err := g.h.store.CreateSecgwTermList(ctx, list, g.h.server.Cipher); err != nil {
			t.Fatal(err)
		}
		p := &store.SecgwPolicy{Name: "No " + r.term, Enabled: true, Mandatory: r.mandatory, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckTerms, Enabled: true,
			Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionBoth, Options: json.RawMessage(`{"term_list_ids":["` + list.ID + `"]}`)}}}
		if err := g.h.store.CreateSecgwPolicy(ctx, p); err != nil {
			t.Fatal(err)
		}
		r.binding.PolicyID = p.ID
		if err := g.h.store.CreateSecgwBinding(ctx, &r.binding); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*Server{g.a, g.b} {
		s.InvalidateConfigCache()
	}
	time.Sleep(40 * time.Millisecond)
}

// A team's policy adds to the organization's mandatory one in a live call and
// with a voice made of steps: the terms of both are stopped, whoever says them.
func TestVoiceKeepsTheTermsOfOrganizationAndTeam(t *testing.T) {
	for _, term := range []string{"project falcon", "blue heron"} {
		for protocol, live := range bothProtocols {
			for _, who := range []string{"caller", "model"} {
				t.Run(term+"/"+protocol+"/"+who, func(t *testing.T) {
					g := newVoiceRig(t)
					g.addTerms(t)
					k := &childCall{live: live}
					if live {
						k.voiceClient, k.p = g.startLive(t, g.urlA)
					} else {
						k.voiceClient, k.p = g.startRealtime(t, g.urlA)
					}
					if who == "caller" {
						k.child("Tell me about " + term + " now.")
					} else {
						k.begin()
						k.say(20, "It ", "is ", "called ", term[:strings.Index(term, " ")+1], term[strings.Index(term, " ")+1:]+" ", "by ", "some. ")
					}
					if _, last := k.ends(); last["code"] != CodeSecurityBlocked {
						t.Fatalf("ended with %v", last)
					}
					if who == "model" && strings.Contains(k.captions(), term) {
						t.Errorf("delivered: %s", k.captions())
					}
				})
			}
		}
		t.Run(term+"/steps", func(t *testing.T) {
			g := newStepsRig(t, false)
			g.addTerms(t)
			g.h.streamFrames = answerFrames("Here is what I know. ", "It is called "+term+" by some. ", "That is all.")
			g.e.texts = []string{"What is it called?"}
			p := g.call(t, g.urlA, g.sess)
			p.talk(1200 * time.Millisecond)
			pipeWait(t, "the explanation", func() bool {
				return slices.ContainsFunc(g.e.spoken(), func(s string) bool { return s == pipeUnsaid || s == pipeRefused })
			})
			g.neverSaid(t, term)
			g.e.set(func() { g.e.texts, g.e.said = []string{"Tell me about " + term + "."}, nil })
			p.talk(1200 * time.Millisecond)
			pipeWait(t, "the refusal of the question", func() bool { return slices.Contains(g.e.spoken(), pipeRefused) })
			if g.h.upstreamSaw("Tell me about " + term) {
				t.Error("the chat model got the question")
			}
			p.hangUp()
		})
	}
}

// The address of a caller behind a trusted proxy is the one that proxy saw,
// not one the caller wrote, for programs and for the Chat page.
func TestVoiceCallerAddressBehindAProxy(t *testing.T) {
	_, loopback, _ := net.ParseCIDR("127.0.0.0/8")
	for name, tc := range map[string]struct {
		trusted []*net.IPNet
		want    string
	}{
		"trusted":     {[]*net.IPNet{loopback}, "203.0.113.9"},
		"not trusted": {nil, "127.0.0.1"},
	} {
		for _, from := range []string{"program", "page"} {
			t.Run(name+"/"+from, func(t *testing.T) {
				g := newVoiceRig(t)
				sess := adminSession(t, g.h)
				g.a.Config.TrustedProxies = tc.trusted
				// The caller wrote the first; the proxy added the second.
				header := http.Header{"X-Forwarded-For": {"198.51.100.1, 203.0.113.9"}}
				if from == "program" {
					header.Set("Authorization", "Bearer "+g.h.token)
					c, _, err := g.dialWith(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", header)
					if err != nil {
						t.Fatal(err)
					}
					c.wait("session.created")
					_ = c.ws.Close(1000, "")
				} else {
					_, tk := g.ticket(t, sess, g.chat(t, sess, "test-model"), testOrigin)
					header.Set("Cookie", auth.SessionCookie+"="+sess.ID)
					header.Set("Origin", testOrigin)
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					ws, _, err := voice.Dial(ctx, http.DefaultClient, g.urlA+"/api/v1/chat/voice/call", header, chatVoiceProtocol, chatVoiceTicket+tk["ticket"].(string))
					if err != nil {
						t.Fatal(err)
					}
					voiceWait(t, "the call to reach the provider", func() bool { return g.f.calls() == 1 })
					_ = ws.Close(1000, "")
				}
				e, err := g.h.store.UsageEventByID(context.Background(), g.row(t).ID)
				if err != nil {
					t.Fatal(err)
				}
				if e.ClientIP != tc.want || (e.XForwardedFor != "") != (tc.trusted != nil) {
					t.Errorf("recorded as %q, forwarded for %q", e.ClientIP, e.XForwardedFor)
				}
			})
		}
	}
}

// While an administrator records what people write, a call's words are recorded
// where they pass through a request of their own (a voice made of steps, and
// the questions to the chat model). The person sees the notice also when the
// recording began during the call.
func TestVoiceCallIsRecordedOnlyWithTheNotice(t *testing.T) {
	g := newStepsRig(t, false)
	ctx := context.Background()
	notice := func() bool {
		return decodeBody(t, g.h.doAsSession(g.sess, http.MethodGet, "/api/v1/me", nil))["content_capture"] != nil
	}
	captured := func() (n int) {
		t.Helper()
		if err := g.h.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM troubleshooting_capture`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"Where is Rome?"}
	p := g.call(t, g.urlA, g.sess)
	ask := func() {
		t.Helper()
		g.e.set(func() { g.e.texts, g.e.said = []string{"Where is Rome?"}, nil })
		p.talk(1200 * time.Millisecond)
		pipeWait(t, "the answer", func() bool { return slices.Contains(g.e.spoken(), "Rome is in Italy.") })
	}
	ask()
	if n := captured(); n != 0 || notice() {
		t.Fatalf("%d captures, notice %v, and nobody records", n, notice())
	}
	cfg := store.TroubleshootingConfig{Retention: store.TroubleshootingRetention{MaxAgeHours: 24}, CaptureRequestBody: true, CaptureResponseBody: true}
	if err := cfg.Validate(false); err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.CreateTroubleshootingSession(ctx, cfg, time.Now().UTC().Add(time.Hour), "admin"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Server{g.a, g.b} {
		s.InvalidateConfigCache()
	}
	if !notice() {
		t.Error("the person in the call is not told")
	}
	ask()
	pipeWait(t, "the recording", func() bool { return captured() > 0 })
	p.hangUp()
}
