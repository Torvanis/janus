package httpapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/balancer"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// startLiveAs is startLive for another caller.
func (g *voiceRig) startLiveAs(t *testing.T, base, token string) (*voiceClient, *fakeVoiceConn) {
	t.Helper()
	saved := g.h.token
	g.h.token = token
	defer func() { g.h.token = saved }()
	return g.startLive(t, base)
}

// refusedBoth opens a call of each protocol and returns what each was told.
func (g *voiceRig) refusedBoth(t *testing.T, base, token string) (realtime, live map[string]any) {
	t.Helper()
	_, resp, err := g.dial(t, base, "/v1/realtime?model=gpt-realtime-2.1", token)
	if err == nil || resp == nil {
		t.Fatalf("a Realtime call was opened: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	realtime = map[string]any{"status": resp.StatusCode, "body": string(raw)}
	c, _, err := g.dial(t, base, "/v1/live/sessions", token)
	if err != nil {
		t.Fatal(err)
	}
	c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2"}})
	_, live = c.ends()
	return realtime, live
}

// Child Safety judges a reply before a child sees it, which live speech does
// not allow: whoever it covers, directly or through a team, gets no call.
func TestVoiceChildSafetyRefusesCalls(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"user", "team"} {
		t.Run(how, func(t *testing.T) {
			g := newVoiceRig(t)
			admin := adminSession(t, g.h)
			judge := g.h.familyModel(t, newFamilyDecider(t))
			kid, token := g.h.otherUser(t, "kid", "kid@example.com")
			scope := kid.ID
			if how == "team" {
				team, err := g.h.store.CreateTeam(ctx, "Children", "")
				if err != nil {
					t.Fatal(err)
				}
				if err := g.h.store.SetTeamMembers(ctx, team.ID, []string{kid.ID}); err != nil {
					t.Fatal(err)
				}
				scope = team.ID
			}
			g.h.putFamily(t, admin, map[string]any{"enabled": true, "classifier_model_id": judge.ID,
				"assignments": []map[string]string{{"scope_type": how, "scope_id": scope, "profile_id": store.ChildProfileTeens}}})
			time.Sleep(40 * time.Millisecond)
			for _, base := range []string{g.urlA, g.urlB} {
				rt, live := g.refusedBoth(t, base, token)
				if rt["status"] != http.StatusForbidden || !strings.Contains(rt["body"].(string), familyVoiceNotice) {
					t.Errorf("realtime: %v", rt)
				}
				if live["code"] != CodeSecurityBlocked || live["message"] != familyVoiceNotice {
					t.Errorf("live: %v", live)
				}
				assertKindNotice(t, rt["body"].(string))
			}
			if g.f.calls() != 0 {
				t.Error("the provider was called for a child")
			}
			if running, _ := g.h.store.RunningVoiceSessions(ctx); len(running) != 0 {
				t.Error("a refused call is recorded as running")
			}
			voiceWait(t, "four refused rows of the child", func() bool {
				events, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 50, UserID: kid.ID})
				n := 0
				for _, e := range events {
					if e.HTTPStatus == http.StatusForbidden && e.SecgwAction == store.SecgwActionBlocked && e.CostNano == 0 {
						n++
					}
				}
				return err == nil && n == 4
			})
			// Someone who is not covered still can.
			g.startLive(t, g.urlA)
		})
	}
}

// An assignment made while a call runs ends it, on whichever replica it runs.
func TestVoiceChildSafetyAssignedDuringACallEndsIt(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"user", "team", "joins a covered team"} {
		t.Run(how, func(t *testing.T) {
			g := newVoiceRig(t)
			admin := adminSession(t, g.h)
			judge := g.h.familyModel(t, newFamilyDecider(t))
			kid, token := g.h.otherUser(t, "kid", "kid@example.com")
			team, err := g.h.store.CreateTeam(ctx, "Children", "")
			if err != nil {
				t.Fatal(err)
			}
			cover := func(scopeType, id string) {
				g.h.putFamily(t, admin, map[string]any{"enabled": true, "classifier_model_id": judge.ID,
					"assignments": []map[string]string{{"scope_type": scopeType, "scope_id": id, "profile_id": store.ChildProfileKids}}})
			}
			join := func() {
				if err := g.h.store.SetTeamMembers(ctx, team.ID, []string{kid.ID}); err != nil {
					t.Fatal(err)
				}
			}
			switch how {
			case "team":
				join()
			case "joins a covered team":
				cover("team", team.ID)
			}
			// The call runs on the replica that does not make the change.
			c, p := g.startLiveAs(t, g.urlB, token)
			other, _ := g.startLive(t, g.urlB)
			time.Sleep(150 * time.Millisecond)
			if len(c.events("error")) != 0 {
				t.Fatalf("ended early: %v", c.events("error"))
			}
			switch how {
			case "user":
				cover("user", kid.ID)
			case "team":
				cover("team", team.ID)
			default:
				join()
			}
			code, last := c.ends()
			if code != websocket.StatusPolicyViolation || last["code"] != CodeSecurityBlocked || last["message"] != familyVoiceNotice {
				t.Errorf("ended with %d %v", code, last)
			}
			if len(p.heard("session.close")) != 1 {
				t.Error("the provider's session was not closed")
			}
			if e := g.row(t); e.UserID != kid.ID || e.FinishReason != "policy_changed" || e.SecgwAction != store.SecgwActionBlocked {
				t.Errorf("row: %s %s %s", e.UserID, e.FinishReason, e.SecgwAction)
			}
			if len(other.events("error")) != 0 {
				t.Error("the call of someone who is not covered ended too")
			}
		})
	}
}

func (g *voiceRig) serviceToken(t *testing.T, name string, expires time.Time) (*store.ServiceToken, string) {
	t.Helper()
	svc, plain, err := g.h.store.CreateServiceToken(context.Background(), name, "", g.h.user.ID, expires)
	if err != nil {
		t.Fatal(err)
	}
	return svc, plain
}

func (g *voiceRig) grantTo(t *testing.T, modelID, kind, granteeType, id string) *store.Grant {
	t.Helper()
	gr, err := g.h.store.CreateGrant(context.Background(), modelID, kind, granteeType, id)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	return gr
}

func TestVoiceServiceTokenCalls(t *testing.T) {
	ctx := context.Background()
	t.Run("needs its own grant, and the call is the token's", func(t *testing.T) {
		g := newVoiceRig(t)
		svc, plain := g.serviceToken(t, "phone-line", time.Time{})
		// The models are granted to every person, which is not a token.
		rt, live := g.refusedBoth(t, g.urlA, plain)
		if rt["status"] != http.StatusForbidden || !strings.Contains(rt["body"].(string), CodeModelNotGranted) || live["code"] != CodeModelNotGranted {
			t.Fatalf("without a grant: %v %v", rt, live)
		}
		if g.f.calls() != 0 {
			t.Fatal("the provider was called")
		}
		g.grantTo(t, g.live.ID, store.ModelKindModel, store.GranteeServiceToken, svc.ID)
		c, _ := g.startLiveAs(t, g.urlA, plain)
		running, err := g.h.store.RunningVoiceSessions(ctx)
		if err != nil || len(running) != 1 || running[0].ServiceTokenID != svc.ID || running[0].UserID != "" {
			t.Errorf("session record: %+v %v", running, err)
		}
		c.send(map[string]any{"type": "session.close"})
		c.ends()
		e := g.row(t)
		if e.ServiceTokenID != svc.ID || e.UserID != "" || e.TokenID != "" || e.TeamIDs != "" || !near(e.CostNano, 5_833_333) {
			t.Errorf("row: %+v", e)
		}
	})
	t.Run("counts toward its quota, not its creator's", func(t *testing.T) {
		g := newVoiceRig(t)
		svc, plain := g.serviceToken(t, "phone-line", time.Time{})
		g.grantTo(t, g.rt.ID, store.ModelKindModel, store.GranteeServiceToken, svc.ID)
		for typ, id := range map[string]string{"service_token": svc.ID, "user": g.h.user.ID} {
			if err := g.h.store.CreateQuota(ctx, &store.Quota{SubjectType: typ, SubjectID: id, Metric: store.MetricTokensOut, Limit: 80, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}); err != nil {
				t.Fatal(err)
			}
		}
		for _, s := range []*Server{g.a, g.b} {
			s.InvalidateConfigCache()
			s.invalidateQuotaRules()
		}
		c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", plain)
		if err != nil {
			t.Fatal(err)
		}
		c.wait("session.created")
		mine, _ := g.startRealtime(t, g.urlA)
		p := g.f.call(0)
		p.respond()
		p.done("completed", 26, 38, 0, 0, 30, 60)
		if _, last := c.ends(); last["code"] != CodeQuotaExceeded {
			t.Fatalf("ended with %v", last)
		}
		voiceWait(t, "the next call to be refused", func() bool {
			_, resp, err := g.dial(t, g.urlB, "/v1/realtime?model=gpt-realtime-2.1", plain)
			return err != nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests
		})
		time.Sleep(150 * time.Millisecond)
		if len(mine.events("error")) != 0 {
			t.Error("the token's usage counted toward the person who made it")
		}
	})
	t.Run("ends when the token, its grant or its time does", func(t *testing.T) {
		for _, tc := range []struct {
			name, reason, code string
			expires            time.Duration
			change             func(g *voiceRig, svc *store.ServiceToken, gr *store.Grant) error
		}{
			{"revoked", "token_revoked", CodeTokenInvalid, 0, func(g *voiceRig, svc *store.ServiceToken, _ *store.Grant) error {
				return g.h.store.RevokeServiceToken(ctx, svc.ID)
			}},
			{"grant removed", "access_removed", CodeModelNotGranted, 0, func(g *voiceRig, _ *store.ServiceToken, gr *store.Grant) error {
				return g.h.store.DeleteGrant(ctx, gr.ID)
			}},
			{"expired", "token_revoked", CodeServiceTokenExpired, 2 * time.Second, func(*voiceRig, *store.ServiceToken, *store.Grant) error { return nil }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g := newVoiceRig(t)
				var expires time.Time
				if tc.expires > 0 {
					expires = time.Now().Add(tc.expires)
				}
				svc, plain := g.serviceToken(t, "phone-line", expires)
				gr := g.grantTo(t, g.live.ID, store.ModelKindModel, store.GranteeServiceToken, svc.ID)
				c, _ := g.startLiveAs(t, g.urlA, plain)
				time.Sleep(120 * time.Millisecond)
				if len(c.events("error")) != 0 {
					t.Fatalf("ended early: %v", c.events("error"))
				}
				if err := tc.change(g, svc, gr); err != nil {
					t.Fatal(err)
				}
				if _, last := c.ends(); last["code"] != tc.code {
					t.Errorf("error = %v, want %s", last, tc.code)
				}
				if e := g.row(t); e.FinishReason != tc.reason || e.ServiceTokenID != svc.ID || e.BillingDetail.Voice.SecondsFrom != "provider" {
					t.Errorf("row %s %s", e.FinishReason, e.ServiceTokenID)
				}
			})
		}
	})
	t.Run("has its own limit of calls at once", func(t *testing.T) {
		g := newVoiceRig(t)
		g.set(t, func(v *store.VoiceSetting) { v.PerCaller = 1 })
		svc, plain := g.serviceToken(t, "phone-line", time.Time{})
		g.grantTo(t, g.live.ID, store.ModelKindModel, store.GranteeServiceToken, svc.ID)
		g.startLive(t, g.urlA) // its creator's
		g.startLiveAs(t, g.urlA, plain)
		c, _, err := g.dial(t, g.urlB, "/v1/live/sessions", plain)
		if err != nil {
			t.Fatal(err)
		}
		c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2"}})
		if _, last := c.ends(); last["code"] != CodeVoiceLimit {
			t.Errorf("second call: %v", last)
		}
	})
}

// pool puts the rig's Realtime model and the same model on a second provider
// behind one name, tried in that order.
func (g *voiceRig) pool(t *testing.T) (*store.ManagedModel, *fakeVoice, *store.Model) {
	t.Helper()
	ctx := context.Background()
	second := newFakeVoice(t)
	up, err := g.h.store.CreateUpstream(ctx, "voice-second", "openai_compatible", second.srv.URL+"/v1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.UpsertDiscoveredModel(ctx, up.ID, "gpt-realtime-2.1", []string{"realtime"}); err != nil {
		t.Fatal(err)
	}
	all, err := g.h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
	if err != nil || len(all) != 1 {
		t.Fatal(all, err)
	}
	in, out := int64(1e9), int64(2e9)
	if err := g.h.store.PatchModel(ctx, all[0].ID, store.ModelPatch{EffectiveFrom: time.Now().UTC().Add(-time.Hour), Overrides: map[string]*int64{"rate_in_nanousd": &in, "rate_out_nanousd": &out}}); err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.SetModelStatus(ctx, all[0].ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	mm, err := g.h.store.CreateManagedModel(ctx, "front-desk", "", g.rt.ID, g.h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := g.h.store.NormalizePool(ctx, store.PoolInput{Policy: store.PoolPolicyFailover, Affinity: store.PoolAffinityOff,
		Members: []store.PoolMemberInput{{ModelID: g.rt.ID, Priority: 1}, {ModelID: all[0].ID, Priority: 2}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.SetManagedModelPool(ctx, mm.ID, pool); err != nil {
		t.Fatal(err)
	}
	g.grantTo(t, mm.ID, store.ModelKindManaged, store.GranteeAllUsers, "")
	for _, s := range []*Server{g.a, g.b} {
		s.InvalidateConfigCache()
	}
	return mm, second, all[0]
}

// inFlight is how many calls replica A's load balancer thinks a model serves.
func (g *voiceRig) inFlight(poolID, modelID string) int {
	return g.a.poolRegistry().Members(poolID, []balancer.MemberInput{{ModelID: modelID, Servable: true}}, time.Now())[0].Load.InFlight
}

func TestVoicePoolFailover(t *testing.T) {
	ctx := context.Background()
	for name, down := range map[string]func(*fakeVoice){
		"answers 503":         func(f *fakeVoice) { f.mu.Lock(); f.refuse = http.StatusServiceUnavailable; f.mu.Unlock() },
		"refuses connections": func(f *fakeVoice) { f.srv.Close() },
	} {
		t.Run("the first "+name, func(t *testing.T) {
			g := newVoiceRig(t)
			mm, second, spare := g.pool(t)
			down(g.f)
			// A quota on the model that ends up serving: usage of the running
			// call counts there.
			if err := g.h.store.CreateQuota(ctx, &store.Quota{SubjectType: "user", SubjectID: g.h.user.ID, ModelID: spare.ID, Metric: store.MetricTokensOut, Limit: 150, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}); err != nil {
				t.Fatal(err)
			}
			for _, s := range []*Server{g.a, g.b} {
				s.InvalidateConfigCache()
				s.invalidateQuotaRules()
			}
			c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=front-desk", g.h.token)
			if err != nil {
				t.Fatalf("not taken over: %v", err)
			}
			c.wait("session.created")
			p := second.call(0)
			if g.f.calls() != 0 || p.header.Get("Authorization") != "" {
				t.Error("the first provider's key went to the second")
			}
			p.respond()
			p.done("completed", 26, 38, 0, 0, 30, 60)
			c.wait("response.done")
			voiceWait(t, "the running call to be saved", func() bool {
				running, err := g.h.store.RunningVoiceSessions(ctx)
				return err == nil && len(running) == 1 && running[0].TokensOut == 90
			})
			running, _ := g.h.store.RunningVoiceSessions(ctx)
			if v := running[0]; v.ModelID != spare.ID || v.UpstreamID != spare.UpstreamID || v.ManagedModelID != mm.ID {
				t.Errorf("the session record names model %s at %s, not the one that serves", v.ModelID, v.UpstreamID)
			}
			if a, b := g.inFlight(mm.ID, g.rt.ID), g.inFlight(mm.ID, spare.ID); a != 0 || b != 1 {
				t.Errorf("in flight %d and %d, want 0 and 1", a, b)
			}
			// Another call of the same person on the other replica sees the 90
			// tokens: together they pass 150.
			other, _, err := g.dial(t, g.urlB, "/v1/realtime?model=front-desk", g.h.token)
			if err != nil {
				t.Fatal(err)
			}
			q := second.call(1)
			q.respond()
			q.done("completed", 26, 38, 0, 0, 30, 60)
			if _, last := other.ends(); last["code"] != CodeQuotaExceeded {
				t.Errorf("a quota on the serving model: %v", last)
			}
			c.ends()
			voiceWait(t, "both rows", func() bool {
				events, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 50})
				n := 0
				for _, e := range events {
					if e.HTTPStatus != http.StatusSwitchingProtocols {
						continue
					}
					n++
					// Text prices of the second model: 64 in at 1, 90 out at 2.
					if e.ModelID != spare.ID || e.UpstreamID != spare.UpstreamID || e.ManagedModelID != mm.ID || e.RequestedModelName != "front-desk" || e.CostNano != 64*1000+90*2000 {
						t.Fatalf("row: model %s upstream %s cost %d", e.ModelID, e.UpstreamID, e.CostNano)
					}
				}
				return err == nil && n == 2
			})
			voiceWait(t, "the slot to be given back", func() bool { return g.inFlight(mm.ID, spare.ID) == 0 })
		})
	}
	t.Run("no member can", func(t *testing.T) {
		g := newVoiceRig(t)
		mm, second, spare := g.pool(t)
		g.f.refuse, second.refuse = http.StatusServiceUnavailable, http.StatusBadGateway
		if _, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=front-desk", g.h.token); err == nil || resp == nil || resp.StatusCode < 500 {
			t.Fatalf("%v %v", resp, err)
		}
		if a, b := g.inFlight(mm.ID, g.rt.ID), g.inFlight(mm.ID, spare.ID); a != 0 || b != 0 {
			t.Errorf("a call that never began still counts as load: %d and %d", a, b)
		}
		if running, _ := g.h.store.RunningVoiceSessions(ctx); len(running) != 0 {
			t.Error("still recorded as running")
		}
	})
	t.Run("not once a session has started", func(t *testing.T) {
		g := newVoiceRig(t)
		_, second, _ := g.pool(t)
		c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=front-desk", g.h.token)
		if err != nil {
			t.Fatal(err)
		}
		c.wait("session.created")
		p := g.f.call(0)
		p.respond()
		p.done("completed", 26, 38, 0, 0, 30, 60)
		c.wait("response.done")
		_ = p.ws.CloseNow()
		if _, last := c.ends(); last["code"] != CodeUpstreamInterrupted {
			t.Errorf("ended with %v", last)
		}
		if e := g.row(t); e.ModelID != g.rt.ID || e.UpstreamID != g.up.ID || e.FinishReason != "provider_lost" || e.TokensOut != 90 {
			t.Errorf("row: %s %s %d", e.ModelID, e.FinishReason, e.TokensOut)
		}
		if n := second.calls(); n != 0 {
			t.Errorf("the second provider was called %d times", n)
		}
	})
}

// delegate plays one delegated answer as GPT-Live does: the backend's events
// nested in response.event, the finished response without its output.
func (c *fakeVoiceConn) delegate(t *testing.T, searches int) {
	t.Helper()
	start := c.heard("session.start")
	s, _ := start[0]["session"].(map[string]any)
	d, _ := s["delegation"].(map[string]any)
	r, _ := d["responses"].(map[string]any)
	model, _ := r["model"].(string)
	if model == "" {
		t.Fatal("the provider was given no backend model")
	}
	nested := func(ev map[string]any) {
		c.send(map[string]any{"type": "response.event", "delegation_id": "d1", "event": ev})
	}
	c.send(map[string]any{"type": "session.delegation.created", "delegation": map[string]any{"id": "d1", "target": "responses", "type": "delegation"}})
	nested(map[string]any{"type": "response.created", "response": map[string]any{"id": "r1", "model": model}})
	for range searches {
		nested(map[string]any{"type": "response.output_item.done", "item": map[string]any{"type": "web_search_call", "id": "ws1", "status": "completed"}})
	}
	nested(map[string]any{"type": "response.output_text.delta", "item_id": "m1", "delta": "It is "})
	nested(map[string]any{"type": "response.output_text.delta", "item_id": "m1", "delta": "sunny."})
	nested(map[string]any{"type": "response.output_item.done", "item": map[string]any{"type": "message", "id": "m1", "content": []any{map[string]any{"type": "output_text", "text": "It is sunny."}}}})
	nested(map[string]any{"type": "response.completed", "response": map[string]any{"id": "r1", "model": model + "-2026-10-01", "output": []any{},
		"usage": map[string]any{"input_tokens": 1000, "output_tokens": 200, "input_tokens_details": map[string]any{"cached_tokens": 0}}}})
	c.send(map[string]any{"type": "session.output_transcript.delta", "delta": "It is sunny."})
}

func delegating(model string, tools ...any) map[string]any {
	r := map[string]any{"model": model}
	if len(tools) > 0 {
		r["tools"] = tools
	}
	return map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2", "delegation": map[string]any{"type": "responses", "responses": r}}}
}

// brainRow waits for the backend model's own row.
func (g *voiceRig) brainRow(t *testing.T) (found *store.UsageEvent) {
	t.Helper()
	voiceWait(t, "the backend model's row", func() bool {
		events, _, err := g.h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.ModelID == g.brain.ID {
				found = e
			}
		}
		return found != nil
	})
	return found
}

func TestVoiceDelegationEndToEnd(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T, g *voiceRig, start map[string]any) *voiceClient {
		t.Helper()
		c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
		if err != nil {
			t.Fatal(err)
		}
		c.send(start)
		return c
	}
	search := map[string]any{"type": "web_search"}
	t.Run("granted, under its managed name", func(t *testing.T) {
		g := newVoiceRig(t)
		mm, err := g.h.store.CreateManagedModel(ctx, "thinker", "", g.brain.ID, g.h.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, last := open(t, g, delegating("thinker")).ends(); last["code"] != CodeModelNotGranted {
			t.Fatalf("without a grant: %v", last)
		}
		if g.f.calls() != 0 {
			t.Fatal("the provider was called")
		}
		g.grantTo(t, mm.ID, store.ModelKindManaged, store.GranteeAllUsers, "")
		c := open(t, g, delegating("thinker"))
		c.wait("session.started")
		p := g.f.call(0)
		p.delegate(t, 0) // fails unless the provider was given a model
		if start := p.heard("session.start")[0]["session"].(map[string]any)["delegation"].(map[string]any)["responses"].(map[string]any); start["model"] != "gpt-6-luna" {
			t.Errorf("the provider was asked for %v", start["model"])
		}
		c.wait("session.output_transcript.delta")
		if n := len(c.events("response.event")); n != 5 {
			t.Errorf("%d backend events reached the caller, want 5", n)
		}
		e := g.brainRow(t)
		if e.TokensIn != 1000 || e.TokensOut != 200 || e.CostNano != 1_400_000 || e.ManagedModelID != mm.ID || e.UserID != g.h.user.ID || e.UpstreamID != g.up.ID {
			t.Errorf("backend row: %+v", e)
		}
		c.send(map[string]any{"type": "session.close"})
		c.ends()
		if v := g.row(t); v.ModelID != g.live.ID || !near(v.CostNano, 5_833_333) {
			t.Errorf("the call's own row: %+v", v)
		}
	})
	t.Run("web search is off, then allowed", func(t *testing.T) {
		g := newVoiceRig(t)
		price := int64(10_000_000_000) // $10 per thousand searches
		if err := g.h.store.PatchModel(ctx, g.brain.ID, store.ModelPatch{EffectiveFrom: time.Now().UTC().Add(-time.Minute), Overrides: map[string]*int64{usage.LineSearches: &price}}); err != nil {
			t.Fatal(err)
		}
		_, last := open(t, g, delegating("gpt-6-luna", search)).ends()
		if message, _ := last["message"].(string); last["code"] != CodeVoiceEvent || !strings.Contains(message, "Web search during voice calls is turned off") {
			t.Fatalf("not allowed: %v", last)
		}
		if g.f.calls() != 0 {
			t.Fatal("the provider was called")
		}
		// Nor by an update of a running call.
		c := open(t, g, delegating("gpt-6-luna"))
		c.wait("session.started")
		update := map[string]any{"type": "session.update", "session": map[string]any{"delegation": map[string]any{"type": "responses", "responses": map[string]any{"tools": []any{search}}}}}
		c.send(update)
		if detail := c.wait("error")["error"].(map[string]any); detail["code"] != CodeVoiceEvent {
			t.Errorf("update: %v", detail)
		}
		if n := len(g.f.call(0).heard("session.update")); n != 0 {
			t.Error("the update reached the provider")
		}
		g.set(t, func(v *store.VoiceSetting) { v.WebSearch = true })
		c.send(update)
		voiceWait(t, "the update once allowed", func() bool { return len(g.f.call(0).heard("session.update")) == 1 })
		g.f.call(0).delegate(t, 2)
		if e := g.brainRow(t); e.CostNano != 1_400_000+2*price/1000 || e.BillingDetail == nil {
			t.Errorf("two searches are not in the price: %d", e.CostNano)
		}
	})
	t.Run("a backend that is not granted, asked for during the call", func(t *testing.T) {
		g := newVoiceRig(t)
		c := open(t, g, delegating("gpt-6-luna"))
		c.wait("session.started")
		c.send(map[string]any{"type": "session.update", "session": map[string]any{"delegation": map[string]any{"type": "responses", "responses": map[string]any{"model": "gpt-6-secret"}}}})
		if detail := c.wait("error")["error"].(map[string]any); detail["code"] != CodeModelNotGranted {
			t.Errorf("%v", detail)
		}
		if n := len(g.f.call(0).heard("session.update")); n != 0 {
			t.Error("the update reached the provider")
		}
	})
	t.Run("the backend's grant is removed during the call", func(t *testing.T) {
		g := newVoiceRig(t)
		c := open(t, g, delegating("gpt-6-luna"))
		c.wait("session.started")
		time.Sleep(120 * time.Millisecond)
		grants, err := g.h.store.ListGrants(ctx, g.brain.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.h.store.DeleteGrant(ctx, grants[0].ID); err != nil {
			t.Fatal(err)
		}
		_, last := c.ends()
		if message, _ := last["message"].(string); last["code"] != CodeModelNotGranted || !strings.Contains(message, "gpt-6-luna") {
			t.Errorf("ended with %v", last)
		}
		if e := g.row(t); e.FinishReason != "access_removed" {
			t.Errorf("reason %s", e.FinishReason)
		}
	})
	t.Run("the backend's quota runs out during the call", func(t *testing.T) {
		g := newVoiceRig(t)
		if err := g.h.store.CreateQuota(ctx, &store.Quota{SubjectType: "user", SubjectID: g.h.user.ID, ModelID: g.brain.ID, Metric: store.MetricTokensOut, Limit: 100, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}); err != nil {
			t.Fatal(err)
		}
		g.a.invalidateQuotaRules()
		c := open(t, g, delegating("gpt-6-luna"))
		c.wait("session.started")
		g.f.call(0).delegate(t, 0)
		if _, last := c.ends(); last["code"] != CodeQuotaExceeded {
			t.Errorf("ended with %v", last)
		}
	})
}
