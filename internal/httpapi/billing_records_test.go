package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

func reportedCostStatus(t *testing.T, h *harness, eventID string) string {
	t.Helper()
	if err := h.server.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := h.store.DB().QueryRowContext(context.Background(), `SELECT cost_status FROM reporting_usage_snapshot WHERE usage_id = ?`, eventID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// A provider that quotes a video's cost on the finished job (xAI) quotes it
// on every read: only the first is billed, also when several come at once.
func TestFinishedVideoReadManyTimesIsBilledOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.route("POST /v1/videos", `{"id":"vid_1","object":"video","status":"queued"}`)
	h.route("GET /v1/videos/vid_1", `{"id":"vid_1","status":"in_progress"}`)
	read := func() {
		if rec := h.do(http.MethodGet, "/v1/videos/vid_1", nil); rec.Code != http.StatusOK {
			t.Errorf("%d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "test-model", "prompt": "a cat", "seconds": 8}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	read() // still running: nothing to bill, and nothing used up
	h.waitForUsageEvents(2)
	h.route("GET /v1/videos/vid_1", `{"id":"vid_1","status":"done","video":{"url":"https://v.example/1.mp4","duration":8},"usage":{"cost_in_usd_ticks":4000000000}}`)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(read)
	}
	wg.Wait()
	read()
	billed := 0
	for _, e := range h.waitForUsageEvents(7) {
		if e.CostNano == 0 {
			continue
		}
		billed++
		if e.CostNano != 400_000_000 || e.AccountingMode != usage.AccountingUpstreamCost {
			t.Errorf("billed %d nano (%s), want the quoted $0.40", e.CostNano, e.AccountingMode)
		}
	}
	if billed != 1 {
		t.Errorf("%d reads of one video were billed, want 1", billed)
	}
	_ = h.server.Drain(ctx)
	if got, err := h.store.SumMetricSince(ctx, "user", h.user.ID, "", store.MetricCostUSD, time.Now().Add(-time.Hour)); err != nil || got != 400_000_000 {
		t.Errorf("spend $%.2f (%v), want $0.40", usage.USD(got), err)
	}
}

// Reports take a request's pricing status from what it was billed by, not
// from the model's token rates alone.
func TestReportsSayWhetherUnitPricedRequestsArePriced(t *testing.T) {
	h := newHarness(t)
	h.upstreamReply = `{"created":1,"data":[{"b64_json":"aGk="}]}`
	priceTestModel(t, h, store.RateCard{}, map[string]any{"price_image_nanousd": 0.04})
	h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	image := h.waitForUsageEvents(1)[0]
	if s := reportedCostStatus(t, h, image.ID); image.CostNano != 40_000_000 || s != "priced" {
		t.Errorf("a $%.2f image is reported as %q, want priced", usage.USD(image.CostNano), s)
	}
	// The model has no price for video: nobody knows what this costs.
	h.route("POST /v1/videos", `{"id":"vid_1","object":"video","status":"queued"}`)
	h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "test-model", "prompt": "a cat", "seconds": 8})
	for _, e := range h.waitForUsageEvents(2) {
		if e.ID == image.ID {
			continue
		}
		if s := reportedCostStatus(t, h, e.ID); e.CostNano != 0 || s != "unpriced" {
			t.Errorf("a video without a price (%s) is reported as %q, want unpriced", e.AccountingMode, s)
		}
	}
}

func TestSettledPricingStatus(t *testing.T) {
	for name, c := range map[string]struct {
		event store.UsageEvent
		local bool
		want  string
	}{
		"free model":                      {store.UsageEvent{CostStatus: "known_free", AccountingMode: usage.AccountingUpstream}, false, "known_free"},
		"song priced by its line":         {store.UsageEvent{CostStatus: "known_free", AccountingMode: usage.AccountingMeasured, BilledLine: "price_item_nanousd", CostNano: 5}, false, "priced"},
		"usage nobody could read":         {store.UsageEvent{CostStatus: "priced", AccountingMode: usage.AccountingUnmetered}, false, "unpriced"},
		"search fee on an unpriced model": {store.UsageEvent{CostStatus: "unpriced", AccountingMode: usage.AccountingUpstream, CostNano: 5}, false, "unpriced"},
		"own subscription":                {store.UsageEvent{CostStatus: "known_free", AccountingMode: usage.AccountingUnmetered, SubscriptionID: "s"}, false, "known_free"},
		"cost tracking off":               {store.UsageEvent{CostStatus: "disabled", AccountingMode: usage.AccountingUnmetered}, true, "disabled"},
	} {
		settleReportingCost(&c.event, c.local)
		if c.event.CostStatus != c.want {
			t.Errorf("%s: %q, want %q", name, c.event.CostStatus, c.want)
		}
	}
}

// A reply that arrives in one burst has no measurable writing time: its
// speed is taken over the whole call.
func TestBurstReplySpeedUsesWholeCall(t *testing.T) {
	speed := func(total, ttfb time.Duration, tokens int64) float64 {
		e := &store.UsageEvent{Streaming: true, TokensIn: 1480, TokensOut: tokens}
		applyThroughput(e, adapter.Usage{}, total, ttfb)
		return e.TokensOutPerSecond
	}
	if got := speed(302*time.Millisecond, 301*time.Millisecond, 24); got > 80 {
		t.Errorf("24 tokens in a 302 ms call: %.0f tok/s, want about 79", got)
	}
	// Fast but real streams keep their own window.
	if got := speed(100*time.Millisecond, 85*time.Millisecond, 30); got < 1999 || got > 2001 {
		t.Errorf("30 tokens in the last 15 of 100 ms: %.0f tok/s, want 2000", got)
	}
	if got := speed(30500*time.Millisecond, 30*time.Second, 50); got < 99 || got > 101 {
		t.Errorf("50 tokens in 0.5 s after a 30 s prompt: %.0f tok/s, want 100", got)
	}
}

// The speed under a Chat answer is that of the call that wrote it, not of
// the call before it that asked for a tool.
func TestChatSpeedIsTheAnswersOwnAfterAToolCall(t *testing.T) {
	h, sess := chatHarness(t)
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
			Tools []any `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		tool := false
		for _, m := range in.Messages {
			tool = tool || m.Role == "tool"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		say := func(data string) {
			_, _ = fmt.Fprint(w, "data: "+data+"\n\n")
			w.(http.Flusher).Flush()
		}
		if !tool && len(in.Tools) > 0 {
			say(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"create_file","arguments":"{\"filename\":\"a.txt\",\"content\":\"hi\"}"}}]}}]}`)
			say(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1480,"completion_tokens":24}}`)
			say("[DONE]")
			return
		}
		for range 5 {
			say(`{"choices":[{"delta":{"content":"some words "}}]}`)
			time.Sleep(50 * time.Millisecond)
		}
		say(`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":2312,"completion_tokens":100}}`)
		say("[DONE]")
	})
	_, done := toolChat(t, h, sess, map[string]any{"content": "save a file"})
	var answer *store.UsageEvent
	for _, e := range chatUsageRows(t, h, 2) {
		if e.TokensOut == 100 {
			answer = e
		}
	}
	if answer == nil {
		t.Fatal("no usage event for the answer")
	}
	if got, _ := done["tokens_out_per_second"].(float64); got != answer.TokensOutPerSecond {
		t.Errorf("the footer says %.1f tok/s, the answer was written at %.1f", got, answer.TokensOutPerSecond)
	}
	if in, out := done["tokens_in"], done["tokens_out"]; in != float64(1480+2312) || out != float64(124) {
		t.Errorf("footer tokens %v in, %v out: want the sum of both calls", in, out)
	}
}

// Usage insights prices its chat classifier like any call: cached prompt
// tokens at their own rate, and the provider's quote when it sends one.
func TestChatClassifierCostUsesCachedRateAndQuote(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	priceTestModel(t, h, store.RateCard{RateInNano: 2 * usage.NanoPerUSD, RateOutNano: 10 * usage.NanoPerUSD, RateCachedNano: usage.NanoPerUSD / 5}, nil)
	plan, why, err := h.server.buildClassificationPlan(ctx, store.ClassificationSettings{Enabled: true, Protocol: store.ClassificationProtocolChat,
		UpstreamID: h.model.UpstreamID, Model: "test-model", TimeoutMs: 1000, SampleRate: 100})
	if err != nil || plan == nil {
		t.Fatalf("%q %v", why, err)
	}
	// 1,000 at $2, 9,000 at $0.20 and 10 at $10 per million.
	if got := plan.PriceNano(classify.Usage{TokensIn: 10_000, TokensOut: 10, TokensCached: 9_000}, 1); got != 3_900_000 {
		t.Errorf("9,000 of 10,000 prompt tokens cached: %d nano, want 3900000", got)
	}
	up, err := h.store.UpstreamByID(ctx, h.model.UpstreamID)
	if err != nil {
		t.Fatal(err)
	}
	provider, err := adapter.Get(up.AdapterType)
	if err != nil {
		t.Fatal(err)
	}
	send := h.server.classifierChatSender(provider, adapter.Upstream{ID: up.ID, Name: up.Name, BaseURL: up.BaseURL, AdapterType: up.AdapterType}, "test-model")
	for quote, want := range map[string]int64{"0.0001": 100_000, "0": 0} {
		h.upstreamReply = `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10000,"completion_tokens":10,"cost":` + quote + `}}`
		_, u, err := send(ctx, []byte(`{"model":"test-model","messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.PriceNano(u, 1); got != want {
			t.Errorf("the provider quoted $%s; recorded %d nano, want %d", quote, got, want)
		}
	}
}

// Janus's own calls, the evaluation's estimate and the mid-stream quota check
// use the same prices as the bill, long-prompt prices included.
func TestLongPromptPricesApplyToEveryCostFigure(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	priceTestModel(t, h, store.RateCard{RateInNano: 2 * usage.NanoPerUSD, RateOutNano: 10 * usage.NanoPerUSD},
		map[string]any{"rate_in_nanousd@prompt_over=200000": 4, "rate_out_nanousd@prompt_over=200000": 15})
	h.upstreamReply = `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":300000,"completion_tokens":1000}}`
	m, err := h.store.ModelByID(ctx, h.model.ID)
	if err != nil {
		t.Fatal(err)
	}
	const want = 1_215_000_000 // 300,000 at $4 and 1,000 at $15 per million
	if _, got, err := h.server.internalChatTo(ctx, store.ResolvedModel{Model: m}, []byte(`{"messages":[{"role":"user","content":"hi"}]}`), "eval"); err != nil || got != want {
		t.Errorf("evaluation call: %d nano (%v), want %d", got, err, want)
	}
	h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	for _, e := range h.waitForUsageEvents(2) {
		if e.CostNano != want {
			t.Errorf("%s: %d nano, want %d", e.EndpointPath, e.CostNano, want)
		}
	}
	if got := h.server.evalEstimate(ctx, m, nil, make([]byte, 900_000), "", "", 1000); got < want {
		t.Errorf("evaluation estimate %d nano is below the price %d", got, want)
	}
	q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD, Limit: 4 * usage.NanoPerUSD, Window: store.WindowDaily, BreachBehavior: store.BreachHardKill}
	if err := h.store.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	running := reportedUsage{Reported: true, TokensIn: 700_000}
	if h.server.streamExceededLimit(ctx, &store.UsageEvent{ModelID: m.ID, Modality: adapter.ModalityChat}, running, 0, quotaSubjectOf(h), h.server.modelRates(ctx, m)) == nil {
		t.Error("$2.43 used and $2.80 in this stream passes the $4 quota; the stream was not cut")
	}
}

type reportedUsage adapter.Usage

func (u reportedUsage) Usage() adapter.Usage { return adapter.Usage(u) }

func quotaSubjectOf(h *harness) quota.Subject { return quota.UserSubject(h.user.ID, nil) }
