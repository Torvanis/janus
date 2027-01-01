package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

const runFee = int64(2_000_000) // what one classifier run costs here

// classifierCostRig is a shadow router, an injection guard and background
// Usage insights on priced decision models: one chat causes a run before the
// reply and two kinds of runs that finish after it.
func classifierCostRig(t *testing.T) *routingRig {
	t.Helper()
	rig := newRoutingRig(t, store.RouterStatusShadow)
	h, ctx := rig.h, context.Background()
	h.secgwPolicy(t, store.SecgwPolicy{Name: "guard", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckPromptInjection, Enabled: true, Mode: store.SecgwModeObserve, Fail: store.SecgwFailOpen, Direction: store.SecgwDirectionIngress,
			ClassifierModelID: rig.classifier.ID, Options: []byte(`{"timeout_ms":3000}`)},
	}})
	f := newFakeDecisionServer(t)
	f.delay = 150 * time.Millisecond
	h.enableClassification(t, f, "async", nil)
	insights, err := h.store.ListUpstreams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{rig.classifier.ID}
	for _, up := range insights {
		if up.BaseURL != f.URL {
			continue
		}
		if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "fake-decider", []string{"chat"}); err != nil {
			t.Fatal(err)
		}
		ms, err := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetModelClassifierRole(ctx, ms[0].ID, store.ClassifierRoleDecision); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ms[0].ID)
	}
	for _, id := range ids {
		if err := h.store.SetDecisionSetting(ctx, store.DecisionSetting{ModelID: id, CostSource: store.CostSourceAuto, RequestFeeNano: runFee}); err != nil {
			t.Fatal(err)
		}
	}
	h.server.InvalidateConfigCache()
	return rig
}

// runsOf waits until the runs of a request stop coming.
func runsOf(t *testing.T, h *harness, requestID string) []*store.UsageEvent {
	t.Helper()
	apps := map[string]bool{}
	var out []*store.UsageEvent
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		out = out[:0]
		for _, e := range internalEvents(t, h, 1) {
			if e.RequestID == requestID {
				out, apps[e.ClientApp] = append(out, e), true
			}
		}
		if apps[store.InternalClientApp] && apps[store.InternalRoutingClientApp] && apps[store.InternalInsightsClientApp] {
			return out
		}
	}
	t.Fatalf("runs of %s: only %v", requestID, apps)
	return nil
}

func setClassifierCost(t *testing.T, h *harness, mode string) {
	t.Helper()
	sess := adminSession(t, h)
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/system/classifier-cost", map[string]string{"mode": mode}); rec.Code != http.StatusOK {
		t.Fatalf("save the setting: %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Mode string `json:"mode"`
	}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/system/classifier-cost", nil), &got)
	if got.Mode != mode {
		t.Fatalf("the setting reads %q after saving %q", got.Mode, mode)
	}
}

// The classifier runs of a chat belong to nobody by default. With "Add to the
// request" their cost is on the chat's person, team, token and model and in
// every spending limit, the runs that end after the reply included. In both
// modes they are no requests, and what was recorded before a change stays.
func TestClassifierCostOnTheRequest(t *testing.T) {
	rig := classifierCostRig(t)
	h, ctx := rig.h, context.Background()
	team, err := h.store.CreateTeam(ctx, "Payers", h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, h.token, err = h.store.CreateTeamToken(ctx, h.user.ID, "payers", team.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, rig.router.ID, store.ModelKindManaged, store.GranteeTeam, team.ID); err != nil {
		t.Fatal(err)
	}
	limits := map[string]*store.Quota{}
	for name, q := range map[string]*store.Quota{
		"person, month": {SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD, Window: store.WindowMonthly},
		"person, 24 h":  {SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD, Window: store.WindowRolling24},
		"team, month":   {SubjectType: "team", SubjectID: team.ID, Metric: store.MetricCostUSD, Window: store.WindowMonthly},
		"requests":      {SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricRequests, Window: store.WindowMonthly},
		"tokens":        {SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricTokensIn, Window: store.WindowMonthly},
	} {
		q.Limit, q.BreachBehavior = 1<<50, store.BreachLetFinish
		if err := h.store.CreateQuota(ctx, q); err != nil {
			t.Fatal(err)
		}
		limits[name] = q
	}
	h.server.InvalidateConfigCache()
	h.server.invalidateQuotaRules()

	seen := map[string]bool{}
	chat := func() (*store.UsageEvent, []*store.UsageEvent, int64) {
		t.Helper()
		if rec := rig.chat(t, "Review this contract clause", nil); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		var ev *store.UsageEvent
		for deadline := time.Now().Add(5 * time.Second); ev == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			for _, e := range h.waitForUsageEventsNoWait() {
				if !seen[e.RequestID] {
					ev = e
				}
			}
		}
		if ev == nil {
			t.Fatal("the chat is not in the request log")
		}
		seen[ev.RequestID] = true
		runsOf(t, h, ev.RequestID)
		if err := h.server.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		runs := runsOf(t, h, ev.RequestID)
		var cost int64
		for _, r := range runs {
			cost += r.CostNano
		}
		if cost < 3*runFee {
			t.Fatalf("%d runs cost %d", len(runs), cost)
		}
		var doc struct {
			Cost store.RequestClassifierCost `json:"classifier_cost"`
		}
		decodeInto(t, h.doAsSession(adminSession(t, h), http.MethodGet, "/api/v1/admin/requests/"+ev.ID+"/security", nil), &doc)
		if doc.Cost.CostNano != cost || doc.Cost.Runs != len(runs) {
			t.Errorf("the request shows %+v for %d runs that cost %d", doc.Cost, len(runs), cost)
		}
		return ev, runs, cost
	}
	counter := func(name string, want int64) {
		t.Helper()
		for _, when := range []string{"counted along", "summed again"} {
			st, err := h.server.Quota.StatusFor(ctx, limits[name])
			if err != nil {
				t.Fatal(err)
			}
			if st.Current != want {
				t.Errorf("%s (%s): %d, want %d", name, when, st.Current, want)
			}
			if err := h.server.Quota.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}

	ev1, runs1, cost1 := chat()
	for _, r := range runs1 {
		if r.UserID != "" || r.TokenID != "" || r.TeamIDs != "" || r.RunModelID != "" {
			t.Errorf("separate: the %s run is on %q, team %q, model %s", r.ClientApp, r.UserID, r.TeamIDs, r.ModelName)
		}
	}
	for _, name := range []string{"person, month", "person, 24 h", "team, month"} {
		counter(name, ev1.CostNano)
	}
	counter("requests", 1)

	setClassifierCost(t, h, store.ClassifierCostRequest)
	ev2, runs2, cost2 := chat()
	if len(runs2) != len(runs1) || cost1 != cost2 {
		t.Errorf("the same chat had %d runs for %d, then %d runs for %d", len(runs1), cost1, len(runs2), cost2)
	}
	for _, r := range runs2 {
		if r.UserID != h.user.ID || r.TokenID != ev2.TokenID || r.TeamIDs != ev2.TeamIDs || r.ModelID != ev2.ModelID || r.RequestedModelName != ev2.RequestedModelName {
			t.Errorf("request: the %s run is on %q, token %q, team %q, model %q", r.ClientApp, r.UserID, r.TokenID, r.TeamIDs, r.ModelName)
		}
		if r.RunModelID == "" || r.RunModelID == r.ModelID {
			t.Errorf("request: the %s run does not say which classifier ran (%q)", r.ClientApp, r.RunModelID)
		}
	}
	if ev2.TeamIDs != team.ID {
		t.Fatalf("the chat is charged to %q", ev2.TeamIDs)
	}
	for _, name := range []string{"person, month", "person, 24 h", "team, month"} {
		counter(name, ev1.CostNano+ev2.CostNano+cost2)
	}
	counter("requests", 2)
	counter("tokens", ev1.TokensIn+ev2.TokensIn)

	// The runs of the first chat stay nobody's, and the organization paid
	// the same for both.
	for _, r := range runsOf(t, h, ev1.RequestID) {
		if r.UserID != "" {
			t.Errorf("the change moved a run recorded before it to %q", r.UserID)
		}
	}
	org, err := h.store.AggregateUsage(ctx, store.UsageScope{})
	if err != nil {
		t.Fatal(err)
	}
	if org.Requests != 2 || org.CostNano != ev1.CostNano+ev2.CostNano+cost1+cost2 || org.ClassifierCostNano != cost1+cost2 {
		t.Errorf("organization: %+v", org)
	}

	setClassifierCost(t, h, store.ClassifierCostSeparate)
	_, runs3, _ := chat()
	for _, r := range runs3 {
		if r.UserID != "" {
			t.Errorf("after switching back a %s run is on %q", r.ClientApp, r.UserID)
		}
	}
}

// A person who is over the spending limit because of runs is refused.
func TestClassifierCostUsesUpABudget(t *testing.T) {
	for _, mode := range []string{store.ClassifierCostSeparate, store.ClassifierCostRequest} {
		rig := classifierCostRig(t)
		h, ctx := rig.h, context.Background()
		setClassifierCost(t, h, mode)
		if err := h.store.CreateQuota(ctx, &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD, Window: store.WindowMonthly, Limit: runFee, BreachBehavior: store.BreachLetFinish}); err != nil {
			t.Fatal(err)
		}
		h.server.invalidateQuotaRules()
		if rec := rig.chat(t, "Review this contract clause", nil); rec.Code != http.StatusOK {
			t.Fatalf("%s: first chat: %d %s", mode, rec.Code, rec.Body.String())
		}
		runsOf(t, h, h.requestEvent(t).RequestID)
		if err := h.server.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		want := http.StatusOK
		if mode == store.ClassifierCostRequest {
			want = http.StatusTooManyRequests
		}
		if rec := rig.chat(t, "Review this contract clause", nil); rec.Code != want {
			t.Errorf("%s: second chat: %d, want %d: %s", mode, rec.Code, want, rec.Body.String())
		}
	}
}

// Checks made outside a request to /v1 are on their person too: a page a
// chat's tool read, and a call the inspecting proxy holds.
func TestClassifierCostOfChatToolsAndTheInspectingProxy(t *testing.T) {
	h, sess := chatHarness(t)
	guard := promptGuard(t, h)
	opts := json.RawMessage(`{"threshold":0.9,"timeout_ms":2000}`)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "injection", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckPromptInjection, Enabled: true, Mode: store.SecgwModeBlock, Fail: store.SecgwFailClosed, ClassifierModelID: guard.ID, Options: opts},
	}})
	stubPage(t, "Version 4.2 adds offline mode.")
	f := newFakeToolUpstream(t, h)
	f.call = []struct{ name, args string }{{"read_page", `{"url":"https://example.com/notes"}`}}
	f.reply = "It adds offline mode."
	ctx := context.Background()
	runs := func() (out []*store.UsageEvent) {
		t.Helper()
		if err := h.server.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		all, _, err := h.store.ListRequests(ctx, store.RequestFilter{Limit: 200, IncludeInternal: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range all {
			if e.ClientApp == store.InternalClientApp {
				out = append(out, e)
			}
		}
		return out
	}

	setClassifierCost(t, h, store.ClassifierCostRequest)
	_, done := toolChat(t, h, sess, map[string]any{"content": "What's new? https://example.com/notes"})
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("%v", done)
	}
	chat := runs()
	if len(chat) < 2 {
		t.Fatalf("%d runs, want the message and the page checked", len(chat))
	}
	for _, r := range chat {
		if r.UserID != h.user.ID || r.TokenID == "" || r.ModelID != h.model.ID || r.RunModelID != guard.ID || r.RequestID == "" {
			t.Errorf("chat: a run is on %q, token %q, model %q, request %q", r.UserID, r.TokenID, r.ModelName, r.RequestID)
		}
	}

	h.inspectCheck(t, claudeCodeTurn("fine", "go on"))
	outside := 0
	for _, r := range runs() {
		if r.RequestID != "ipe-1" {
			continue
		}
		outside++
		if r.UserID != h.user.ID || r.TokenID != "tok" || r.RunModelID != guard.ID {
			t.Errorf("inspecting proxy: a run is on %q, token %q", r.UserID, r.TokenID)
		}
	}
	if outside == 0 {
		t.Error("the call the inspecting proxy held was not checked")
	}

	setClassifierCost(t, h, store.ClassifierCostSeparate)
	before := len(runs())
	toolChat(t, h, sess, map[string]any{"content": "Again: https://example.com/notes"})
	for _, r := range runs()[:len(runs())-before] {
		if r.UserID != "" {
			t.Errorf("separate: a run is on %q", r.UserID)
		}
	}
}

func TestClassifierCostSettingRefusesOtherValues(t *testing.T) {
	h := newHarness(t)
	sess := adminSession(t, h)
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/system/classifier-cost", map[string]string{"mode": "both"}); rec.Code != http.StatusBadRequest {
		t.Errorf("mode both: %d %s", rec.Code, rec.Body.String())
	}
}
