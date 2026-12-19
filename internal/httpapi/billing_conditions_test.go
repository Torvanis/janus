package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// End-to-end: what a response says (modality details, service tier) and
// what an administrator set (upstream and model billing conditions) reach
// the bill and the request log's billing detail.

func billedChat(t *testing.T, h *harness, model string) *store.UsageEvent {
	t.Helper()
	before := len(h.waitForUsageEventsAtLeast(0))
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("chat = %d %s", rec.Code, rec.Body.String())
	}
	events := h.waitForUsageEvents(before + 1)
	for _, e := range events {
		if e.HTTPStatus == http.StatusOK && e.ClientApp != store.InternalClientApp {
			// ListRequests is newest first.
			got, err := h.store.UsageEventByID(context.Background(), e.ID)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
	}
	t.Fatal("no successful usage row")
	return nil
}

// waitForUsageEventsAtLeast lists the rows there are now (no waiting).
func (h *harness) waitForUsageEventsAtLeast(n int) []*store.UsageEvent {
	if n == 0 {
		events, _, err := h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true})
		if err != nil {
			h.t.Fatal(err)
		}
		return events
	}
	return h.waitForUsageEvents(n)
}

func patchModel(t *testing.T, h *harness, id string, body map[string]any) {
	t.Helper()
	rec := h.doAsSession(adminSession(t, h), http.MethodPatch, "/api/v1/admin/models/"+id, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch model = %d %s", rec.Code, rec.Body.String())
	}
}

func putUpstreamConditions(t *testing.T, h *harness, conds map[string]string) *http.Response {
	t.Helper()
	up, err := h.store.UpstreamByID(context.Background(), h.model.UpstreamID)
	if err != nil {
		t.Fatal(err)
	}
	rec := h.doAsSession(adminSession(t, h), http.MethodPut, "/api/v1/admin/upstreams/"+up.ID,
		map[string]any{"name": up.Name, "base_url": up.BaseURL, "billing_conditions": conds})
	return rec.Result()
}

// A Private Inference account: the upstream is set to tier=private and the
// catalog prices private as the plain price ×1.4 (a modifier, written out
// as tier=private lines). The default reply (100 in, 20 of them cached,
// 40 out at $10/$1/$30 per M) costs 1.4× what it would on a plain account.
func TestUpstreamBillingConditionPrivateTierModifier(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	plain := billedChat(t, h, "test-model")
	if plain.CostNano != 2_020_000 || plain.BillingDetail != nil {
		t.Fatalf("plain account: cost %d detail %+v", plain.CostNano, plain.BillingDetail)
	}

	reference := usage.ApplyModifiers(map[string]int64{
		"rate_in_nanousd": 10 * usage.NanoPerUSD, "rate_out_nanousd": 30 * usage.NanoPerUSD, "rate_cached_nanousd": 1 * usage.NanoPerUSD,
	}, []usage.Modifier{{When: map[string]string{"tier": "private"}, Multiply: 1.4}})
	if _, err := h.store.RefreshModelReference(ctx, h.model.ID, reference, nil); err != nil {
		t.Fatal(err)
	}
	if res := putUpstreamConditions(t, h, map[string]string{"tier": "Private "}); res.StatusCode != http.StatusOK {
		t.Fatalf("set upstream conditions = %d", res.StatusCode)
	}
	up, _ := h.store.UpstreamByID(ctx, h.model.UpstreamID)
	if up.BillingConditions["tier"] != "private" {
		t.Fatalf("stored conditions = %v", up.BillingConditions)
	}

	ev := billedChat(t, h, "test-model")
	if ev.CostNano != 2_828_000 {
		t.Fatalf("private account cost = %d, want 2828000 (1.4x)", ev.CostNano)
	}
	d := ev.BillingDetail
	if d == nil || d.Conditions["tier"] != "private" || d.ConditionSources["tier"] != store.ConditionFromUpstream {
		t.Fatalf("detail = %+v", d)
	}
	var lines []string
	for _, c := range d.Tokens {
		lines = append(lines, c.Kind+":"+c.Line)
	}
	if got := strings.Join(lines, " "); got != "in:rate_in_nanousd@tier=private out:rate_out_nanousd@tier=private cached:rate_cached_nanousd@tier=private" {
		t.Fatalf("charges = %s", got)
	}

	// Malformed conditions are refused before anything is written.
	if res := putUpstreamConditions(t, h, map[string]string{"tier": "Private Inference"}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad value = %d", res.StatusCode)
	}
	if res := putUpstreamConditions(t, h, map[string]string{"region": "us"}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown name = %d", res.StatusCode)
	}
	// Clearing them bills the plain price again.
	if res := putUpstreamConditions(t, h, map[string]string{}); res.StatusCode != http.StatusOK {
		t.Fatalf("clear = %d", res.StatusCode)
	}
	if ev := billedChat(t, h, "test-model"); ev.CostNano != 2_020_000 || ev.BillingDetail != nil {
		t.Fatalf("after clearing: %d %+v", ev.CostNano, ev.BillingDetail)
	}
}

// A model set to geo=us (US-only inference) bills its geo=us line; the
// model's own condition is recorded as the model's.
func TestModelBillingConditionGeo(t *testing.T) {
	h := newHarness(t)
	patchModel(t, h, h.model.ID, map[string]any{
		"billing_conditions": map[string]string{"geo": "us"},
		"price_lines":        map[string]any{"rate_out_nanousd@geo=us": 33},
	})
	m, err := h.store.ModelByID(context.Background(), h.model.ID)
	if err != nil || m.BillingConditions["geo"] != "us" {
		t.Fatalf("model conditions = %v %v", m.BillingConditions, err)
	}
	ev := billedChat(t, h, "test-model")
	// 80×$10 + 20×$1 + 40×$33 per M.
	if want := int64((80*10 + 20*1 + 40*33) * 1000); ev.CostNano != want {
		t.Fatalf("cost = %d, want %d", ev.CostNano, want)
	}
	if d := ev.BillingDetail; d == nil || d.ConditionSources["geo"] != store.ConditionFromModel {
		t.Fatalf("detail = %+v", d)
	}
	// The model's value beats its upstream's for the same condition.
	if res := putUpstreamConditions(t, h, map[string]string{"geo": "eu", "tier": "spot"}); res.StatusCode != http.StatusOK {
		t.Fatal(res.StatusCode)
	}
	ev = billedChat(t, h, "test-model")
	if d := ev.BillingDetail; d.Conditions["geo"] != "us" || d.Conditions["tier"] != "spot" || d.ConditionSources["tier"] != store.ConditionFromUpstream {
		t.Fatalf("merged = %+v", d)
	}
	rec := h.doAsSession(adminSession(t, h), http.MethodPatch, "/api/v1/admin/models/"+h.model.ID,
		map[string]any{"billing_conditions": map[string]string{"tier": "bad value"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "billing_conditions") {
		t.Fatalf("bad model condition = %d %s", rec.Code, rec.Body.String())
	}
}

// OpenAI says which tier served the call (service_tier flex): the flex
// line prices it, over a tier the upstream is set to.
func TestResponseServiceTierFlexLine(t *testing.T) {
	h := newHarness(t)
	h.upstreamReply = `{"id":"c1","object":"chat.completion","model":"gpt-5-mini","service_tier":"flex",
"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
"usage":{"prompt_tokens":100,"completion_tokens":40,"total_tokens":140,"prompt_tokens_details":{"cached_tokens":20,"audio_tokens":0},"completion_tokens_details":{"reasoning_tokens":30,"audio_tokens":0}}}`
	patchModel(t, h, h.model.ID, map[string]any{"price_lines": map[string]any{
		"rate_in_nanousd@tier=flex": 5, "rate_out_nanousd@tier=flex": 15, "rate_cached_nanousd@tier=flex": 0.5,
	}})
	if res := putUpstreamConditions(t, h, map[string]string{"tier": "private"}); res.StatusCode != http.StatusOK {
		t.Fatal(res.StatusCode)
	}
	ev := billedChat(t, h, "test-model")
	if want := int64(80*5_000 + 20*500 + 40*15_000); ev.CostNano != want {
		t.Fatalf("flex cost = %d, want %d", ev.CostNano, want)
	}
	if d := ev.BillingDetail; d == nil || d.Conditions["tier"] != "flex" || d.ConditionSources["tier"] != store.ConditionFromResponse {
		t.Fatalf("detail = %+v", d)
	}
}

// Audio input reported by modality (a Gemini Live / native audio reply) is
// billed at the model's audio input rate; an image slice the model has no
// image rate for falls back to the plain input rate.
func TestModalitySlicesBilledAtModalityRate(t *testing.T) {
	h := newHarness(t)
	h.upstreamReply = `{"candidates":[{"content":{"parts":[{"text":"Forty-seven."}],"role":"model"},"finishReason":"STOP"}],
"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":50,"totalTokenCount":1050,
"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":600},{"modality":"IMAGE","tokenCount":300}],
"candidatesTokensDetails":[{"modality":"AUDIO","tokenCount":50}]},"modelVersion":"gemini-live-2.5-flash"}`
	ctx := context.Background()
	up, err := h.store.CreateUpstream(ctx, "gemini-fake", "gemini", h.upstream.URL+"/v1beta/openai", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "gemini-live-2.5-flash", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	models, _ := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
	m := models[0]
	patchModel(t, h, m.ID, map[string]any{
		"rate_in_usd_per_mtok": 0.5, "rate_out_usd_per_mtok": 2,
		"price_lines": map[string]any{"rate_in_audio_nanousd": 3, "rate_out_audio_nanousd": 12},
		"status":      "enabled",
	})
	if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.upstreamRoutes = map[string]string{"POST /v1beta/openai/chat/completions": h.upstreamReply}

	ev := billedChat(t, h, "gemini-live-2.5-flash")
	// text 100 + image 300 at $0.50, audio 600 at $3; audio out 50 at $12.
	if want := int64(400*500 + 600*3_000 + 50*12_000); ev.CostNano != want {
		t.Fatalf("cost = %d, want %d", ev.CostNano, want)
	}
	d := ev.BillingDetail
	if d == nil {
		t.Fatal("no billing detail")
	}
	got := map[string]usage.TokenCharge{}
	for _, c := range d.Tokens {
		got[c.Modality+"/"+c.Kind] = c
	}
	if c := got["audio/in"]; c.Tokens != 600 || c.RateNano != 3*usage.NanoPerUSD || c.Line != "rate_in_audio_nanousd" {
		t.Fatalf("audio in = %+v", c)
	}
	if c := got["image/in"]; c.Tokens != 300 || c.RateNano != usage.NanoPerUSD/2 || c.Line != "rate_in_nanousd" {
		t.Fatalf("image in (fallback to the plain rate) = %+v", c)
	}
	if c := got["audio/out"]; c.Tokens != 50 || c.Line != "rate_out_audio_nanousd" {
		t.Fatalf("audio out = %+v", c)
	}
	if c := got["text/in"]; c.Tokens != 100 {
		t.Fatalf("text in = %+v", c)
	}
}

// Searches the response reports are billed by a price_ksearch_nanousd line
// when the model has one, replacing the provider's built-in fee; without
// a line, a provider that has no built-in fee leaves them recorded and
// unpriced.
func TestSearchesBilledByLine(t *testing.T) {
	h := newHarness(t)
	h.upstreamReply = `{"id":"resp_1","object":"response","status":"completed","service_tier":"default",
"output":[{"type":"web_search_call","id":"ws_1","status":"completed"},{"type":"web_search_call","id":"ws_2","status":"completed"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":20},"output_tokens":40,"total_tokens":140}}`
	h.upstreamRoutes = map[string]string{"POST /v1/responses": h.upstreamReply}
	call := func() *store.UsageEvent {
		before := len(h.waitForUsageEventsAtLeast(0))
		rec := h.do(http.MethodPost, "/v1/responses", map[string]any{"model": "test-model", "input": "weather?", "tools": []map[string]string{{"type": "web_search"}}})
		if rec.Code != http.StatusOK {
			t.Fatalf("responses = %d %s", rec.Code, rec.Body.String())
		}
		events := h.waitForUsageEvents(before + 1)
		got, _ := h.store.UsageEventByID(context.Background(), events[0].ID)
		return got
	}
	ev := call()
	if ev.CostNano != 2_020_000 || ev.BillingDetail == nil || ev.BillingDetail.Searches != 2 || ev.BillingDetail.SearchLine != "" {
		t.Fatalf("no line: cost %d detail %+v", ev.CostNano, ev.BillingDetail)
	}
	patchModel(t, h, h.model.ID, map[string]any{"price_lines": map[string]any{"price_ksearch_nanousd": 10}})
	ev = call()
	if ev.CostNano != 2_020_000+20_000_000 || ev.BillingDetail.SearchLine != "price_ksearch_nanousd" || ev.BillingDetail.SearchCostNano != 20_000_000 {
		t.Fatalf("line: cost %d detail %+v", ev.CostNano, ev.BillingDetail)
	}
}
