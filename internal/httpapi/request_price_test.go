package httpapi

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

const perRequest = int64(10_000_000) // $0.01

// feeHarness is a harness whose model costs $1 per million tokens each way and
// $0.01 per request, beside the lines given.
func feeHarness(t *testing.T, lines map[string]any) *harness {
	t.Helper()
	h := signinTestHarness(t)
	all := map[string]any{usage.LineRequest: 0.01}
	for k, v := range lines {
		all[k] = v
	}
	priceTestModel(t, h, store.RateCard{RateInNano: usage.NanoPerUSD, RateOutNano: usage.NanoPerUSD}, all)
	return h
}

// An answered request is billed the price per request once, beside whatever
// else it costs, and the request log says so.
func TestPricePerRequestIsBilledForEveryAnsweredRequest(t *testing.T) {
	const tokenReply = `{"data":[{"index":0,"embedding":[1,2]}],"usage":{"prompt_tokens":100,"total_tokens":100}}`
	chat := func(stream bool) map[string]any { return chatBody("hello", stream) }
	for _, c := range []struct {
		name, path string
		body       map[string]any
		lines      map[string]any
		reply      string
		frames     []string
		want       int64
		fee        int64
	}{
		{name: "chat", path: "/v1/chat/completions", body: chat(false), want: 120_000 + perRequest, fee: perRequest},
		{name: "streamed chat", path: "/v1/chat/completions", body: chat(true), want: 18_000 + perRequest, fee: perRequest},
		{name: "embeddings", path: "/v1/embeddings", body: map[string]any{"model": "test-model", "input": []string{"a", "b", "c"}}, reply: tokenReply, want: 100_000 + perRequest, fee: perRequest},
		{name: "images", path: "/v1/images/generations", body: map[string]any{"model": "test-model", "prompt": "a cat"}, lines: map[string]any{usage.LineImage: 0.04},
			reply: `{"created":1,"data":[{"b64_json":"aGk="}]}`, want: 40_000_000 + perRequest, fee: perRequest},
		{name: "images priced by the request alone", path: "/v1/images/generations", body: map[string]any{"model": "test-model", "prompt": "a cat"},
			reply: `{"created":1,"data":[{"b64_json":"aGk="}]}`, want: perRequest, fee: perRequest},
		{name: "speech", path: "/v1/audio/speech", body: map[string]any{"model": "test-model", "input": "hello", "voice": "anna"}, lines: map[string]any{usage.LineCharacters: 15},
			reply: "sound", want: 5*15_000 + perRequest, fee: perRequest},
		{name: "a reply without usage", path: "/v1/moderations", body: map[string]any{"model": "test-model", "input": "hello"}, reply: `{"id":"m","results":[{"flagged":false}]}`,
			want: 9_000 + perRequest, fee: perRequest}, // the tokens are estimated
		{name: "the provider quotes the whole bill", path: "/v1/chat/completions", body: chat(false),
			reply: `{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":100,"completion_tokens":40,"cost":0.0042}}`, want: 4_200_000},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := feeHarness(t, c.lines)
			h.upstreamReply, h.streamFrames = c.reply, c.frames
			if rec := h.do(http.MethodPost, c.path, c.body); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			e := h.waitForUsageEvents(1)[0]
			if e.CostNano != c.want {
				t.Errorf("billed $%.6f (%s), want $%.6f", usage.USD(e.CostNano), e.AccountingMode, usage.USD(c.want))
			}
			var fee, requests int64
			if d := e.BillingDetail; d != nil {
				fee, requests = d.RequestCostNano, d.Requests
				if fee > 0 && d.RequestLine != usage.LineRequest {
					t.Errorf("billed by %q", d.RequestLine)
				}
			}
			if fee != c.fee || c.fee > 0 && requests != 1 {
				t.Errorf("the request log shows %d requests for %d, want 1 for %d", requests, fee, c.fee)
			}
			if e.AccountingMode == usage.AccountingMeasuredUnpriced || e.AccountingMode == usage.AccountingUnmetered {
				t.Errorf("a request with a price is recorded as %s", e.AccountingMode)
			}
		})
	}
}

// What the provider did not answer costs nothing; what it began to answer does.
func TestPricePerRequestNeedsAnAnswer(t *testing.T) {
	one := func(t *testing.T, h *harness) *store.UsageEvent {
		t.Helper()
		return h.waitForUsageEvents(1)[0]
	}
	t.Run("refused by Janus", func(t *testing.T) {
		h := feeHarness(t, nil)
		ctx := context.Background()
		q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD, Window: store.WindowDaily, Limit: perRequest, BreachBehavior: store.BreachLetFinish}
		if err := h.store.CreateQuota(ctx, q); err != nil {
			t.Fatal(err)
		}
		h.server.invalidateQuotaRules()
		// The price per request alone uses up this budget.
		for i, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
			if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello", false)); rec.Code != want {
				t.Fatalf("request %d: %d %s", i, rec.Code, rec.Body.String())
			}
			_ = h.server.Drain(ctx)
		}
		for _, e := range h.waitForUsageEvents(2) {
			if e.HTTPStatus == http.StatusTooManyRequests && e.CostNano != 0 {
				t.Errorf("a refused request cost %d", e.CostNano)
			}
		}
		for range 2 { // counted along, and summed again
			if st, err := h.server.Quota.StatusFor(ctx, q); err != nil || st.Current != 120_000+perRequest {
				t.Errorf("the budget says %+v (%v)", st, err)
			}
			if err := h.server.Quota.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Run("an error of the provider", func(t *testing.T) {
		h := feeHarness(t, nil)
		repointUpstream(t, h, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"no"}}`)
		})
		h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello", false))
		if e := one(t, h); e.HTTPStatus != http.StatusBadRequest || e.CostNano != 0 {
			t.Errorf("%d cost %d", e.HTTPStatus, e.CostNano)
		}
	})
	t.Run("a stream that breaks off", func(t *testing.T) {
		h := feeHarness(t, nil)
		h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"Hello there"}}]}`}
		h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello", true))
		if e := one(t, h); e.BillingDetail == nil || e.BillingDetail.RequestCostNano != perRequest || e.CostNano < perRequest {
			t.Errorf("a cut reply cost %d (%s, %s): %+v", e.CostNano, e.ErrorCode, e.AccountingMode, e.BillingDetail)
		}
	})
	for name, begun := range map[string]bool{"stopped before the answer began": false, "stopped while the answer arrived": true} {
		t.Run(name, func(t *testing.T) {
			h := feeHarness(t, nil)
			started := make(chan struct{}, 1)
			repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if begun {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"x","choices":[`)
					w.(http.Flusher).Flush()
				}
				signal(started)
				hold(r)
			})
			h.doCancelled(t, "/v1/chat/completions", chatBody("hello", false), started)
			want := int64(0)
			if begun {
				want = perRequest
			}
			if e := one(t, h); e.HTTPStatus != StatusClientClosedRequest || e.CostNano != want {
				t.Errorf("%d cost %d, want %d", e.HTTPStatus, e.CostNano, want)
			}
		})
	}
	t.Run("failed tries in a pool", func(t *testing.T) {
		h := newHarness(t)
		mm, engines := seedPool(t, h, "round_robin", "off", "a", "b")
		engines[0].down.Store(true)
		for _, m := range mm.Pool.Members {
			patchModel(t, h, m.ModelID, map[string]any{"price_lines": map[string]any{usage.LineRequest: 0.01}})
		}
		h.server.InvalidateConfigCache()
		// The turns begin at any member: of two requests one tries a first.
		for range 2 {
			if rec := h.chatPool(t, "hello", nil); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		}
		retried := 0
		for _, e := range h.waitForUsageEvents(2) {
			if e.PoolAttempts == 2 {
				retried++
			}
			if e.CostNano != perRequest {
				t.Errorf("%d tries cost %d, want one request", e.PoolAttempts, e.CostNano)
			}
		}
		if retried != 1 {
			t.Errorf("%d of two requests were tried again, want one", retried)
		}
	})
}

// A video is one request, however often its job is looked at. The hold before
// it covers the price per request.
func TestPricePerRequestIsBilledOncePerJob(t *testing.T) {
	h, engine := videoHarness(t)
	ctx := context.Background()
	model := h.modelNamed(t, "wan-video")
	patchModel(t, h, model.ID, map[string]any{"price_lines": map[string]any{usage.LineRequest: 0.01}})
	h.server.InvalidateConfigCache()
	q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricVideoCostUSD, Window: store.WindowDaily, Limit: 405_000_000, BreachBehavior: store.BreachLetFinish}
	if err := h.store.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	h.server.invalidateQuotaRules()
	create := func() int {
		return h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat surfing", "seconds": 4}).Code
	}
	// $0.40 of video fits, the $0.01 for the request does not.
	if code := create(); code != http.StatusTooManyRequests {
		t.Fatalf("a video for $0.41 with $0.405 left: %d", code)
	}
	if err := h.store.UpdateQuota(ctx, q.ID, 2*usage.NanoPerUSD, q.Window, q.BreachBehavior, nil); err != nil {
		t.Fatal(err)
	}
	h.server.invalidateQuotaRules()
	if code := create(); code != http.StatusOK {
		t.Fatalf("%d", code)
	}
	if held := heldOn(t, h, q.ID); held != 400_000_000+perRequest {
		t.Errorf("held %d", held)
	}
	engine.set("completed") // 5 s
	for range 3 {
		h.server.FollowMediaJobs(ctx)
	}
	var cost, billed int64
	for _, e := range videoEvents(t, h) {
		cost += e.CostNano
		if e.CostNano > 0 {
			billed++
		}
	}
	if cost != 500_000_000+perRequest || billed != 1 {
		t.Errorf("%d rows cost %d, want one for %d", billed, cost, 500_000_000+perRequest)
	}
}

// Every answered line of a batch is a request, at the batch price like its
// tokens. Lines without usage count too.
func TestPricePerRequestInABatch(t *testing.T) {
	h := feeHarness(t, nil)
	with := `{"model":"test-model","usage":{"prompt_tokens":1000,"completion_tokens":0}}`
	e := finishBatch(t, h, with, with, `{"model":"test-model","results":[{"flagged":false}]}`)
	if want := 2*int64(500_000) + 3*perRequest/2; e.CostNano != want || e.BillingDetail == nil || e.BillingDetail.Requests != 3 || e.BillingDetail.RequestCostNano != 3*perRequest/2 {
		t.Errorf("billed %d, want %d: %+v", e.CostNano, want, e.BillingDetail)
	}
}

// An engine that takes one text at a time is asked once per text, and bills
// each of them.
func TestPricePerRequestCountsTheRequestsJanusMakesOfOne(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "vec-one", customEmbedOneTemplate, usage.LineRequest, 0.01)
	rg.addModel(t, "vec", customEmbedTemplate, usage.LineRequest, 0.01)
	for _, model := range []string{"vec-one", "vec"} {
		if rec := rg.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": model, "input": []string{"a", "bb", "ccc"}}); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", model, rec.Code, rec.Body.String())
		}
	}
	for _, e := range rg.events(t, "/v1/embeddings") {
		want := map[string]int64{"vec-one": 3, "vec": 1}[e.ModelName]
		if e.CostNano != want*perRequest || e.BillingDetail == nil || e.BillingDetail.Requests != want {
			t.Errorf("%s: billed %d: %+v, want %d requests", e.ModelName, e.CostNano, e.BillingDetail, want)
		}
	}
}

// Administrators mark a model as free with a price per request of $0. It is
// free, not unpriced, and the prices of its other units stand.
func TestPricePerRequestOfZeroMarksAModelAsFree(t *testing.T) {
	const picture = `{"created":1,"data":[{"b64_json":"aGk="}]}`
	for name, c := range map[string]struct {
		lines map[string]any
		path  string
		body  map[string]any
		reply string
		cost  int64
	}{
		"chat":                   {nil, "/v1/chat/completions", chatBody("hello", false), "", 0},
		"picture":                {nil, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"}, picture, 0},
		"picture with a price":   {map[string]any{usage.LineImage: 0.04}, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"}, picture, 40_000_000},
		"answer without a usage": {nil, "/v1/moderations", map[string]any{"model": "test-model", "input": "hi"}, `{"id":"m","results":[]}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			lines := map[string]any{usage.LineRequest: 0}
			for k, v := range c.lines {
				lines[k] = v
			}
			priceTestModel(t, h, store.RateCard{}, lines)
			h.upstreamReply = c.reply
			if rec := h.do(http.MethodPost, c.path, c.body); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			e := h.waitForUsageEvents(1)[0]
			status, want := reportedCostStatus(t, h, e.ID), "known_free"
			if c.cost > 0 {
				want = "priced"
			}
			if e.CostNano != c.cost || status != want || e.AccountingMode == usage.AccountingMeasuredUnpriced {
				t.Errorf("$%.2f, %s, %s; want $%.2f, %s", usage.USD(e.CostNano), status, e.AccountingMode, usage.USD(c.cost), want)
			}
			if e.BillingDetail != nil && e.BillingDetail.Requests != 0 {
				t.Errorf("shows a charge: %+v", e.BillingDetail)
			}
		})
	}
	// A song keeps its price beside the zero.
	h := newHarness(t)
	lyriaUpstream(t, h)
	song := h.modelNamed(t, "lyria-3.5")
	patchModel(t, h, song.ID, map[string]any{"price_lines": map[string]any{usage.LineItem: 0.08, usage.LineRequest: 0}})
	h.server.InvalidateConfigCache()
	if rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "lyria-3.5", "messages": []map[string]string{{"role": "user", "content": "a carol"}}}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if e := lyriaEvent(t, h, 1); e.CostNano != 80_000_000 || e.BilledLine != usage.LineItem || e.BilledQuantity != 1 {
		t.Errorf("a song: %d by %q for %v", e.CostNano, e.BilledLine, e.BilledQuantity)
	}
}

// A classifier with a price per request on its card costs that for every run.
// The fee on the decision model is the same price: it is not added to it.
func TestClassifierRunsCostTheirPricePerRequest(t *testing.T) {
	h := signinTestHarness(t)
	ctx := context.Background()
	if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, "judge", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	id := h.modelNamed(t, "judge").ID
	if err := h.store.SetModelRates(ctx, id, store.RateCard{RateInNano: usage.NanoPerUSD, EffectiveFrom: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	patchModel(t, h, id, map[string]any{"price_lines": map[string]any{usage.LineRequest: 0.001}})
	if err := h.store.SetModelClassifierRole(ctx, id, store.ClassifierRoleDecision); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	model := h.modelNamed(t, "judge")
	for _, c := range []struct {
		name   string
		source string
		fee    int64
		call   decisionCall
		want   int64
	}{
		{"by the card", store.CostSourceAuto, 0, decisionCall{TokensIn: 1000, Requests: 1}, 1_000_000 + 1_000_000},
		{"three requests", store.CostSourceAuto, 0, decisionCall{TokensIn: 1000, Requests: 3}, 1_000_000 + 3_000_000},
		{"a fee of its own", store.CostSourceAuto, 5_000_000, decisionCall{TokensIn: 1000, Requests: 1}, 1_000_000 + 5_000_000},
		{"quoted", store.CostSourceAuto, 0, decisionCall{TokensIn: 1000, Requests: 1, CostNano: 7, CostReported: true}, 7},
		{"free", store.CostSourceNone, 0, decisionCall{TokensIn: 1000, Requests: 1}, 0},
	} {
		if err := h.store.SetDecisionSetting(ctx, store.DecisionSetting{ModelID: model.ID, CostSource: c.source, RequestFeeNano: c.fee}); err != nil {
			t.Fatal(err)
		}
		h.server.InvalidateConfigCache()
		if got, _ := h.server.decisionCost(ctx, model, c.call); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// Counting tokens runs no model.
func TestCountingTokensHasNoPricePerRequest(t *testing.T) {
	rates := usage.Rates{Lines: map[string]int64{usage.LineRequest: perRequest}}
	for path, want := range map[string]bool{"/v1/messages/count_tokens": false, "/v1/tokenize/": false, "/v1/messages": true, "/v1/rerank": true} {
		if _, _, ok := requestPrice(&store.UsageEvent{EndpointPath: path}, rates); ok != want {
			t.Errorf("%s: %v", path, ok)
		}
	}
}

// A voice call is one request, and the budget it runs against knows it.
func TestPricePerRequestOfAVoiceCall(t *testing.T) {
	g := newVoiceRig(t)
	ctx := context.Background()
	patchModel(t, g.h, g.rt.ID, map[string]any{"price_lines": map[string]any{usage.LineRequest: 0.01}})
	g.a.InvalidateConfigCache()
	c, p := g.startRealtime(t, g.urlA)
	for range 2 {
		p.respond()
		p.done("completed", 120, 380, 64, 128, 40, 210)
	}
	voiceWait(t, "two answers", func() bool { return len(c.events("response.done")) == 2 })
	_ = c.ws.Close(1000, "")
	var e *store.UsageEvent
	voiceWait(t, "the call's row", func() bool {
		rows, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 {
			e = rows[0]
		}
		return e != nil
	})
	var tokens int64
	for _, charge := range e.BillingDetail.Tokens {
		tokens += charge.Tokens * charge.RateNano / 1_000_000
	}
	if e.BillingDetail.Requests != 1 || e.BillingDetail.RequestCostNano != perRequest || e.CostNano < tokens+perRequest-10 || e.CostNano > tokens+perRequest+10 {
		t.Errorf("the call cost %d for %d of tokens: %+v", e.CostNano, tokens, e.BillingDetail)
	}
}
