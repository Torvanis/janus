package httpapi

import (
	"context"
	"slices"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/routing"
	"github.com/torvanis/janus/internal/store"
)

// chatRouter is a routingRig used from Chat, with stickiness off, so that only
// the reply itself can hold a route.
func chatRouter(t *testing.T, mode string) (*routingRig, *auth.Session, string) {
	t.Helper()
	rig := newRoutingRig(t, mode)
	rig.reconfigure(t, func(c *store.RouterConfig) { c.Sticky = false })
	sess := adminSession(t, rig.h)
	return rig, sess, chatConversationFor(t, rig.h, sess, "auto/test")
}

func (rig *routingRig) reconfigure(t *testing.T, change func(*store.RouterConfig)) {
	t.Helper()
	cfg := rig.router.Config
	change(&cfg)
	if _, err := rig.h.store.UpdateRouter(context.Background(), rig.router.ID, store.RouterInput{Name: rig.router.Name, Status: rig.router.Status, Config: cfg}); err != nil {
		t.Fatal(err)
	}
	rig.h.server.InvalidateConfigCache()
}

func (rig *routingRig) reply(t *testing.T, sess *auth.Session, conv, text string) map[string]any {
	t.Helper()
	sent := chatSend(t, rig.h, sess, conv, map[string]any{"content": text})
	_, done := chatEvents(t, rig.h, sess, sent["run_id"].(string), "")
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("reply: %v %v", done["status"], done["error_message"])
	}
	return done
}

// judged is how often the classifier was asked where a request belongs. It
// gets the questions about it one by one.
func (rig *routingRig) judged() (n int) {
	for _, ids := range rig.decider.seen() {
		if slices.Contains(ids, "routing_category") {
			n++
		}
	}
	return n
}

// reasons counts the recorded decisions by reason and route.
func (rig *routingRig) reasons(t *testing.T, want int) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, d := range rig.decisions(t, want) {
		out[d.Reason+" "+d.RouteID]++
	}
	return out
}

// What a tool found reads as another kind of request. The reply stays with the
// model that began it, and the classifier is asked once; the next message is
// decided afresh.
func TestChatReplyKeepsItsRoute(t *testing.T) {
	rig, sess, conv := chatRouter(t, store.RouterStatusLive)
	rig.frontier.calls = []string{"contract.txt", "contract-2.txt"}
	done := rig.reply(t, sess, conv, "What is the capital of France?")
	if done["content"] != "answer from frontier" || rig.onprem.count() != 0 {
		t.Fatalf("%q; the other route got %d requests", done["content"], rig.onprem.count())
	}
	if n := rig.judged(); n != 1 {
		t.Errorf("the classifier was asked %d times for one reply", n)
	}
	if got := rig.reasons(t, 3); got["no_match default"] != 1 || got["same_reply default"] != 2 {
		t.Errorf("decisions = %v", got)
	}
	if done := rig.reply(t, sess, conv, "Review this contract"); done["content"] != "answer from onprem" {
		t.Errorf("the next message: %q", done["content"])
	}
}

// A route keeps its thinking for the whole reply, too.
func TestChatReplyKeepsItsRouteAndThinking(t *testing.T) {
	rig, sess, conv := chatRouter(t, store.RouterStatusLive)
	rig.opus.calls = []string{"contract.txt"}
	if done := rig.reply(t, sess, conv, "Write a lock-free queue in Python"); done["content"] != "answer from opus" {
		t.Fatalf("%q", done["content"])
	}
	if rig.opus.count() != 2 || rig.opus.last()["reasoning_effort"] != "high" {
		t.Errorf("%d requests, the last with effort %v", rig.opus.count(), rig.opus.last()["reasoning_effort"])
	}
}

// When the route can no longer serve, the reply is decided again, once.
func TestChatReplyDecidesAgainOnceItsRouteIsGone(t *testing.T) {
	rig, sess, conv := chatRouter(t, store.RouterStatusLive)
	rig.onprem.calls = []string{"contract.txt"}
	rig.onprem.answered = func() { rig.disable(t, "legal") }
	if done := rig.reply(t, sess, conv, "Review this contract"); done["content"] != "answer from frontier" {
		t.Fatalf("%q", done["content"])
	}
	if n := rig.judged(); n != 2 {
		t.Errorf("the classifier was asked %d times, want 2", n)
	}
}

func (rig *routingRig) disable(t *testing.T, routeID string) {
	for _, r := range rig.router.Config.Routes {
		if r.ID == routeID {
			if err := rig.h.store.SetModelStatus(context.Background(), r.ModelID, store.ModelDisabled); err != nil {
				t.Error(err)
			}
		}
	}
	rig.h.server.InvalidateConfigCache()
}

// The rules for a step whose route is gone, without a clock.
func TestRouteOfReply(t *testing.T) {
	rig := newRoutingRig(t, store.RouterStatusLive)
	s := rig.h.server
	kept := &replyRoute{routerID: rig.router.ID, decision: routing.Decision{RouteID: "legal"}, answer: routing.Answer{Category: "legal", Difficulty: 2}}
	ctx := context.WithValue(context.Background(), ctxReplyRoute, kept)
	step := func(mode string) *pendingRoute {
		cfg := rig.router.Config
		return &pendingRoute{router: &store.ManagedModel{ID: rig.router.ID}, mode: mode, cfg: cfg, cands: s.routeCandidates(ctx, cfg)}
	}
	rc := func() routing.Context { return routing.Context{} }
	if pr := step(store.RouterModeLive); !s.routeOfReply(ctx, pr, rc) || pr.decision.RouteID != "legal" || pr.decision.Reason != store.RouteReasonSameReply {
		t.Fatalf("the reply's route: %+v", pr.decision)
	}
	// Nothing answers for the model: another decision, without that route.
	for range store.NotRespondingAfter {
		if _, err := rig.h.store.CountFailedCheck(ctx, store.UpstreamCheck(rig.upstreamOf(t, "legal")), "replica", "connection refused"); err != nil {
			t.Fatal(err)
		}
	}
	pr := step(store.RouterModeLive)
	if s.routeOfReply(ctx, pr, rc) || !kept.again || pr.cands[0].Servable {
		t.Fatalf("a route nothing answers for was kept: %+v, servable %v", pr.decision, pr.cands[0].Servable)
	}
	// It happened once already: the default serves, without asking.
	if pr := step(store.RouterModeLive); !s.routeOfReply(ctx, pr, rc) || !pr.decision.IsDefault() {
		t.Fatalf("a second time: %+v", pr.decision)
	}
	// Another router's requests are its own.
	kept.routerID = "other"
	if s.routeOfReply(ctx, step(store.RouterModeLive), rc) {
		t.Error("the route of another router was used")
	}
	if s.routeOfReply(context.Background(), step(store.RouterModeLive), rc) {
		t.Error("a request outside a reply was given a route")
	}
}

func (rig *routingRig) upstreamOf(t *testing.T, routeID string) string {
	t.Helper()
	for _, r := range rig.router.Config.Routes {
		if r.ID == routeID {
			m, err := rig.h.store.ModelByID(context.Background(), r.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			return m.UpstreamID
		}
	}
	t.Fatal("no such route")
	return ""
}

// A router that is only trying out its rules counts a reply once.
func TestShadowRouterCountsAReplyOnce(t *testing.T) {
	rig, sess, conv := chatRouter(t, store.RouterStatusShadow)
	rig.frontier.calls = []string{"contract.txt"}
	rig.reply(t, sess, conv, "What is the capital of France?")
	rig.h.server.pending.Wait(context.Background())
	if got := rig.reasons(t, 1); len(got) != 1 || got["no_match default"] != 1 {
		t.Errorf("decisions = %v", got)
	}
}
