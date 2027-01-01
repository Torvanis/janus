package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// priceTestModel gives the harness model a rate card and price lines.
func priceTestModel(t *testing.T, h *harness, card store.RateCard, lines map[string]any) {
	t.Helper()
	card.EffectiveFrom = time.Now().UTC().Add(-time.Hour)
	if err := h.store.SetModelRates(context.Background(), h.model.ID, card); err != nil {
		t.Fatal(err)
	}
	if lines != nil {
		rec := h.doAsSession(adminSession(t, h), http.MethodPatch, "/api/v1/admin/models/"+h.model.ID, map[string]any{"price_lines": lines})
		if rec.Code != http.StatusOK {
			t.Fatalf("price lines: %d %s", rec.Code, rec.Body.String())
		}
	}
	h.server.InvalidateConfigCache()
}

// finishBatch runs a batch whose results answer with these bodies and
// returns its usage event.
func finishBatch(t *testing.T, h *harness, bodies ...string) *store.UsageEvent {
	t.Helper()
	ctx := context.Background()
	h.uploadFile(t, h.token, "file-batchin001")
	line := batchLineJSON("1", "/v1/chat/completions", `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
	h.route("GET /v1/files/file-batchin001/content", line+"\n")
	h.route("POST /v1/batches", `{"id":"batch_good0001","object":"batch","status":"validating"}`)
	if rec := h.createBatch(h.token, "file-batchin001"); rec.Code != http.StatusOK {
		t.Fatalf("create batch: %d %s", rec.Code, rec.Body.String())
	}
	before := len(h.waitForUsageEvents(2))
	h.route("GET /v1/batches/batch_good0001", `{"id":"batch_good0001","status":"completed","output_file_id":"file-batchout01"}`)
	var out strings.Builder
	for _, body := range bodies {
		out.WriteString(`{"custom_id":"1","response":{"status_code":200,"body":` + body + `}}` + "\n")
	}
	h.route("GET /v1/files/file-batchout01/content", out.String())
	jobs, err := h.store.ClaimObjectJobs(ctx, 10, 0)
	if err != nil || len(jobs) != 1 || !h.server.settleJob(ctx, jobs[0]) {
		t.Fatalf("settle: %d jobs, %v", len(jobs), err)
	}
	if err := h.server.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	for _, e := range h.waitForUsageEvents(before + 1) {
		if strings.HasPrefix(e.RequestID, "batch:") {
			return e
		}
	}
	t.Fatal("no batch event")
	return nil
}

func repeated(body string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = body
	}
	return out
}

// A long-prompt threshold is about one request. 1,000 requests of 1,000
// tokens add up to more than 272,000, but none of them passes it.
func TestBatchLongPromptPriceAppliesPerRequest(t *testing.T) {
	h := newHarness(t)
	priceTestModel(t, h, store.RateCard{RateInNano: 2 * usage.NanoPerUSD, RateOutNano: 10 * usage.NanoPerUSD},
		map[string]any{"rate_in_nanousd@prompt_over=272000": 4, "rate_out_nanousd@prompt_over=272000": 15})
	small := repeated(`{"model":"test-model","usage":{"prompt_tokens":1000,"completion_tokens":200}}`, 1000)
	long := `{"model":"test-model","usage":{"prompt_tokens":300000,"completion_tokens":1000}}`

	ev := finishBatch(t, h, append(small, long)...)
	// Half price: 1M in at $1 + 200k out at $5, then 300k in at $2 + 1k out at $7.50.
	want := usage.NanoFromUSD(1 + 1 + 0.6 + 0.0075)
	if ev.CostNano != want || ev.TokensIn != 1_300_000 || ev.TokensOut != 201_000 {
		t.Errorf("batch billed $%.4f for %d in / %d out, want $%.4f for 1300000 / 201000",
			usage.USD(ev.CostNano), ev.TokensIn, ev.TokensOut, usage.USD(want))
	}
}

// The audio part of each result bills at the audio rate, and the request log
// shows the parts added up.
func TestBatchBillsAudioTokensAtTheAudioRate(t *testing.T) {
	h := newHarness(t)
	priceTestModel(t, h, store.RateCard{RateInNano: 2 * usage.NanoPerUSD, RateOutNano: 10 * usage.NanoPerUSD},
		map[string]any{"rate_in_audio_nanousd": 32})
	ev := finishBatch(t, h, repeated(`{"model":"test-model","usage":{"prompt_tokens":10000,"completion_tokens":0,"prompt_tokens_details":{"audio_tokens":9000}}}`, 10)...)
	if want := usage.NanoFromUSD(0.01 + 1.44); ev.CostNano != want {
		t.Errorf("batch with audio billed $%.4f, want $%.4f", usage.USD(ev.CostNano), usage.USD(want))
	}
	if ev.BillingDetail == nil || len(ev.BillingDetail.Tokens) != 2 || ev.BillingDetail.Tokens[0].Tokens != 90_000 || ev.BillingDetail.Tokens[1].Tokens != 10_000 {
		t.Errorf("billing detail: %+v, want 90,000 audio and 10,000 text tokens", ev.BillingDetail)
	}
}

// A result that ran on another service tier is priced at that tier; the
// others are not. Hosted searches are added at their full price: providers
// discount a batch's tokens, not its searches.
func TestBatchPricesEachResultsTierAndSearches(t *testing.T) {
	rates := usage.Rates{InNano: 2 * usage.NanoPerUSD, Lines: map[string]int64{
		"rate_in_nanousd@tier=priority": 4 * usage.NanoPerUSD, "price_ksearch_nanousd": 10 * usage.NanoPerUSD}}
	b := &batchSum{event: &store.UsageEvent{}, rates: rates.Scaled(batchPriceFactor), searchRates: rates}
	b.add(adapter.Usage{TokensIn: 1_000_000, BillingConditions: map[string]string{"tier": "priority"}})
	b.add(adapter.Usage{TokensIn: 1_000_000, ToolCalls: map[string]int64{adapter.ToolWebSearch: 2}})
	if want := usage.NanoFromUSD(2 + 1 + 0.02); b.cardNano != want {
		t.Errorf("batch priced $%.4f, want $%.4f", usage.USD(b.cardNano), usage.USD(want))
	}
	if b.detail.Searches != 2 || len(b.detail.Conditions) != 0 {
		t.Errorf("detail: %+v, want 2 searches and no condition claimed for the whole batch", b.detail)
	}
}
