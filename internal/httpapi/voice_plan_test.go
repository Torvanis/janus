package httpapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

const planVoiceModel = "my/xai/grok-voice-latest"

// planRig is a voice rig whose person has connected an xAI plan with live
// voice. The plan's calls reach the same fake provider with another sign-in.
type planRig struct {
	*voiceRig
	plan *fakeXAI
	sess *auth.Session
	conn string
}

func newPlanRig(t *testing.T) *planRig {
	t.Helper()
	g := &planRig{voiceRig: newVoiceRig(t), plan: newFakeXAI(t)}
	g.plan.voice, g.plan.pendingLeft = g.f.serve, 0
	g.sess = adminSession(t, g.h)
	g.h.enableXAISubscriptions(t, g.sess, true)
	if g.conn, _ = g.h.connectXAI(t, g.sess); g.conn == "" {
		t.Fatal("not connected")
	}
	if rec := g.h.selectModels(t, g.sess, g.conn, "grok-voice-latest", "grok-test"); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	return g
}

// refused dials and returns why the call was refused.
func (g *planRig) refused(t *testing.T, model, token string) (int, string) {
	t.Helper()
	c, resp, err := g.dial(t, g.urlA, "/v1/realtime?model="+model, token)
	if err == nil {
		_ = c.ws.CloseNow()
		t.Fatalf("%s was accepted", model)
	}
	if resp == nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestPlanVoiceCall(t *testing.T) {
	g := newPlanRig(t)
	c, _, err := g.dial(t, g.urlB, "/v1/realtime?model="+planVoiceModel, g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	c.wait("session.created")
	p := g.f.call(0)
	if p.query != "model=grok-voice-latest" || p.header.Get("Authorization") != "Bearer access-1" {
		t.Errorf("called with %q and %q", p.query, p.header.Get("Authorization"))
	}
	// A text message costs an organization extra. Here it does not.
	c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Hello"}}}})
	voiceWait(t, "the message", func() bool { return len(p.heard("conversation.item.create")) == 1 })
	p.grokBegins("r1")
	p.grokSays("r1", 100, "Hello.")
	p.grokDone("r1", "completed", 1)
	c.wait("response.done")
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e := g.row(t)
	if v := e.BillingDetail.Voice; e.SubscriptionID != g.conn || e.CostNano != 0 || e.ModelName != planVoiceModel || v.BilledSeconds <= 0 || v.MessagesCostNano != 0 {
		t.Errorf("row = %+v, voice %+v", e, v)
	}
	status, provider := g.costStatus(t, e.ID), ""
	if err := g.h.store.DB().QueryRow(`SELECT provider FROM reporting_usage_snapshot WHERE usage_id = ?`, e.ID).Scan(&provider); err != nil || status != "known_free" || provider != "xai" {
		t.Errorf("cost status %s, provider %s (%v)", status, provider, err)
	}
}

// A plan that fails is an error, never a call on the organization's key.
func TestPlanVoiceNeverFallsBack(t *testing.T) {
	g := newPlanRig(t)
	for status, want := range map[int]struct {
		status int
		text   string
	}{
		http.StatusForbidden:           {http.StatusForbidden, "did not allow a voice call"},
		http.StatusTooManyRequests:     {http.StatusTooManyRequests, "limiting requests"},
		http.StatusInternalServerError: {http.StatusServiceUnavailable, "SuperGrok"},
	} {
		g.plan.mu.Lock()
		g.plan.voiceStatus, g.plan.voiceAuth = status, nil
		g.plan.mu.Unlock()
		code, body := g.refused(t, planVoiceModel, g.h.token)
		if code != want.status || !strings.Contains(body, want.text) || strings.Contains(body, "access-") {
			t.Errorf("xAI says %d: %d %s", status, code, body)
		}
		g.plan.mu.Lock()
		tries := len(g.plan.voiceAuth)
		g.plan.mu.Unlock()
		if tries != 1 || g.f.calls() != 0 {
			t.Errorf("xAI says %d: %d tries on the plan, %d calls elsewhere", status, tries, g.f.calls())
		}
	}
}

func TestPlanVoiceRules(t *testing.T) {
	ctx := context.Background()
	g := newPlanRig(t)
	_, other := g.h.otherUser(t, "someone", "someone@example.com")
	_, service := g.serviceToken(t, "robot", time.Now().Add(time.Hour))
	for name, tc := range map[string]struct{ model, token, want string }{
		"another person":     {planVoiceModel, other, "not connected"},
		"a service token":    {planVoiceModel, service, "service token"},
		"no voice model":     {"my/xai/grok-test", g.h.token, "is not a voice model"},
		"a ChatGPT plan":     {"my/openai/gpt-live-1.2", g.h.token, "is not a voice model of your plan"},
		"a model not chosen": {"my/xai/grok-voice-3.0", g.h.token, "not turned on"},
	} {
		if code, body := g.refused(t, tc.model, tc.token); code/100 != 4 || !strings.Contains(body, tc.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	// A sign-in that xAI ended early is renewed once, through Janus's own
	// rotation.
	g.plan.mu.Lock()
	g.plan.liveAccess, g.plan.voiceAuth = "gone", nil
	g.plan.mu.Unlock()
	c, _, err := g.dial(t, g.urlA, "/v1/realtime?model="+planVoiceModel, g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	c.wait("session.created")
	g.plan.mu.Lock()
	if tried := strings.Join(g.plan.voiceAuth, " "); tried != "access-1 access-2" {
		t.Errorf("tried %s", tried)
	}
	g.plan.mu.Unlock()
	if conn, err := g.h.store.SubscriptionByID(ctx, g.conn); err != nil || conn.Status != store.SubscriptionActive {
		t.Errorf("connection %+v %v", conn, err)
	}
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	g.row(t)
	// The organization's checks read a plan's call, too.
	g.policy(t, nil)
	if c, _, err = g.dial(t, g.urlA, "/v1/realtime?model="+planVoiceModel, g.h.token); err != nil {
		t.Fatal(err)
	}
	c.wait("session.created")
	g.f.call(1).grokHears("q1", "Tell me about Project Falcon.")
	if code, last := c.ends(); code != websocket.StatusPolicyViolation || last["code"] != CodeSecurityBlocked {
		t.Errorf("%d %v", code, last)
	}
}

// What ends the right to a plan ends its calls, on the other replica too.
func TestPlanVoiceEndsWithThePlan(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, g *planRig){
		"provider turned off": func(t *testing.T, g *planRig) { g.h.enableXAISubscriptions(t, g.sess, false) },
		"disconnected": func(t *testing.T, g *planRig) {
			if rec := g.h.doAsSession(g.sess, http.MethodDelete, "/api/v1/me/subscriptions/"+g.conn, nil); rec.Code/100 != 2 {
				t.Fatal(rec.Code, rec.Body.String())
			}
		},
		"model turned off": func(t *testing.T, g *planRig) { g.h.selectModels(t, g.sess, g.conn, "grok-test") },
	} {
		t.Run(name, func(t *testing.T) {
			g := newPlanRig(t)
			c, _, err := g.dial(t, g.urlB, "/v1/realtime?model="+planVoiceModel, g.h.token)
			if err != nil {
				t.Fatal(err)
			}
			c.wait("session.created")
			time.Sleep(120 * time.Millisecond)
			if len(c.events("error")) != 0 {
				t.Fatal("ended early")
			}
			change(t, g)
			if code, _ := c.ends(); code != websocket.StatusPolicyViolation {
				t.Errorf("close code %d", code)
			}
			if e := g.row(t); e.FinishReason != voiceAccessRemoved || e.CostNano != 0 {
				t.Errorf("row %+v", e)
			}
		})
	}
}

// In Chat the plan's voice is offered when personal plans are, and a call
// never moves to a voice that the organization pays for.
func TestChatVoiceOnAPlan(t *testing.T) {
	g := newPlanRig(t)
	ctx := context.Background()
	offered := func() *chatVoiceModel {
		var out struct {
			Voice chatVoiceView `json:"voice"`
		}
		decodeInto(t, g.h.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/catalog", nil), &out)
		return out.Voice.has(planVoiceModel)
	}
	if m := offered(); m == nil || !m.Plan {
		t.Fatalf("offered: %+v", m)
	}
	g.useVoice(t, g.sess, planVoiceModel, "eve")
	conv := g.chat(t, g.sess, "test-model")
	p, prov := g.startPage(t, g.urlB, g.sess, conv)
	prov.grokHears("q1", "What is the capital of France?")
	prov.grokBegins("r1")
	prov.callsJanus("r1", "call_1", "What is the capital of France?")
	prov.grokDone("r1", "completed", 2)
	voiceWait(t, "the answer", func() bool { return prov.outputs()["call_1"] != "" })
	if end := p.hangUp(); end["cost_usd"].(float64) != 0 {
		t.Errorf("ended = %v", end)
	}
	if e := g.row(t); e.SubscriptionID != g.conn || e.CostNano != 0 || e.ModelName != planVoiceModel || e.ClientApp != chatVoiceClientApp {
		t.Errorf("row = %+v", e)
	}
	// Hearing a voice first is on the plan, too.
	g.f.recites = &recitation{}
	if got := g.sample(t, g.sess, planVoiceModel, "eve"); got.status != http.StatusOK || !got.done || len(got.pcm) == 0 {
		t.Errorf("sample: %d %v", got.status, got.err)
	}
	voiceWait(t, "the sample's row", func() bool {
		rows, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 10})
		for _, e := range rows {
			if e.ClientApp == voiceSampleClientApp {
				return err == nil && e.SubscriptionID == g.conn && e.CostNano == 0
			}
		}
		return false
	})
	calls := g.f.calls()
	cfg, err := g.h.store.ChatAdminSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PersonalPlans = false
	if err := g.h.store.SetChatAdminSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	g.a.invalidateChatAdmin()
	if offered() != nil {
		t.Error("still offered")
	}
	if code, body := g.ticket(t, g.sess, conv, testOrigin); code/100 != 4 || g.f.calls() != calls {
		t.Errorf("a call was prepared all the same: %d %v", code, body)
	}
}
