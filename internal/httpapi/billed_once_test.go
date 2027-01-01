package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// transcribe sends a minute of sound to test-model and returns its row.
func transcribe(t *testing.T, card store.RateCard, lines map[string]any, format, reply string) *store.UsageEvent {
	t.Helper()
	h := newHarness(t)
	card.EffectiveFrom = time.Now().UTC().Add(-time.Hour)
	if err := h.store.SetModelRates(context.Background(), h.model.ID, card); err != nil {
		t.Fatal(err)
	}
	patchModel(t, h, h.model.ID, map[string]any{"price_lines": lines})
	h.server.InvalidateConfigCache()
	h.upstreamRoutes = map[string]string{"POST /v1/audio/transcriptions": reply}
	contentType, body := mediaForm(t, map[string]string{"model": "test-model", "response_format": format}, "file", "a.wav", testWAV(60))
	if rec := h.doRaw(http.MethodPost, "/v1/audio/transcriptions", contentType, body); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	return h.waitForUsageEvents(1)[0]
}

// gpt-4o-transcribe has a price for its tokens and one per minute, for the
// same audio. One of them is the bill.
func TestSpeechToTextIsBilledByTokensOrByTheMinute(t *testing.T) {
	card := store.RateCard{RateInNano: 2_500_000_000, RateOutNano: 10_000_000_000}
	minute := map[string]any{"price_audio_minute_nanousd": 0.006}
	const tokens = `{"text":"hello there","usage":{"type":"tokens","input_tokens":600,"input_token_details":{"text_tokens":0,"audio_tokens":600},"output_tokens":180,"total_tokens":780}}`
	for _, c := range []struct {
		name          string
		card          store.RateCard
		lines         map[string]any
		format, reply string
		cost          int64
		line          string
	}{
		{"the tokens the provider reports", card, minute, "json", tokens, 600*2500 + 180*10000, ""},
		{"no tokens reported: by the minute", card, minute, "text", "hello there, this is a transcript", 6_000_000, "price_audio_minute_nanousd"},
		{"seconds reported", card, minute, "json", `{"text":"hi","usage":{"type":"duration","seconds":60}}`, 6_000_000, "price_audio_minute_nanousd"},
		{"tokens on a model without token prices", store.RateCard{}, minute, "json", tokens, 6_000_000, "price_audio_minute_nanousd"},
		{"tokens on a model without a price per minute", card, map[string]any{}, "json", tokens, 600*2500 + 180*10000, ""},
		{"the provider quotes the cost", card, minute, "json", `{"text":"hi","usage":{"input_tokens":600,"output_tokens":180,"total_tokens":780,"cost":0.0042}}`, 4_200_000, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev := transcribe(t, c.card, c.lines, c.format, c.reply)
			if ev.CostNano != c.cost || ev.BilledLine != c.line {
				t.Errorf("billed $%.6f by %q, want $%.6f by %q", usage.USD(ev.CostNano), ev.BilledLine, usage.USD(c.cost), c.line)
			}
			if ev.BilledUnit != "audio_minute" || ev.BilledQuantity != 1 || ev.MediaSeconds != 60 {
				t.Errorf("measured %v %s, %v s", ev.BilledQuantity, ev.BilledUnit, ev.MediaSeconds)
			}
			if est := ev.EstimatedCostNano; est != nil && *est != 600*2500+180*10000 {
				t.Errorf("Janus's own price beside the quote is %d, want that of the tokens alone", *est)
			}
		})
	}
}

// The editor offers prices per minute, per second and per hour of audio.
func TestSpeechToTextBillsEveryTimePrice(t *testing.T) {
	for line, c := range map[string]struct {
		price    float64
		unit     string
		quantity float64
	}{
		"price_audio_minute_nanousd": {0.006, "audio_minute", 1},
		"price_audio_second_nanousd": {0.0001, "audio_second", 60},
		"price_hour_nanousd":         {0.36, "hour", 1. / 60},
	} {
		ev := transcribe(t, store.RateCard{}, map[string]any{line: c.price}, "json", `{"text":"hello there"}`)
		if ev.CostNano != 6_000_000 || ev.BilledLine != line || ev.BilledUnit != c.unit || ev.BilledQuantity != c.quantity {
			t.Errorf("%s: $%.6f for %v %s by %q, want $0.006 for %v %s", line, usage.USD(ev.CostNano), ev.BilledQuantity, ev.BilledUnit, ev.BilledLine, c.quantity, c.unit)
		}
		if ev.MediaSeconds != 60 {
			t.Errorf("%s: %v s count toward the media quotas, want 60", line, ev.MediaSeconds)
		}
	}
}

// A request that Janus answered itself with a policy's text looks like a
// normal reply, but nothing was sent on: it uses up no request quota.
func TestAnsweredRefusalsUseNoRequestQuota(t *testing.T) {
	h := signinTestHarness(t)
	ctx := context.Background()
	list := &store.SecgwTermList{Name: "Fruit", Terms: []string{"blueberry"}, MatchMode: store.SecgwTermExact, Severity: "high"}
	if err := h.store.CreateSecgwTermList(ctx, list, h.server.Cipher); err != nil {
		t.Fatal(err)
	}
	h.secgwPolicy(t, store.SecgwPolicy{Name: "answers", Enabled: true, SyntheticRefusal: true, RefusalText: "Declined by policy.",
		Checks: []store.SecgwCheck{{Kind: store.SecgwCheckTerms, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionBoth, Options: json.RawMessage(`{"term_list_ids":["` + list.ID + `"]}`)}}})
	team, err := h.store.CreateTeam(ctx, "Alpha", h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	quotas := []*store.Quota{{SubjectType: "user", SubjectID: h.user.ID, Window: store.WindowDaily}, {SubjectType: "user", SubjectID: h.user.ID, Window: store.WindowRolling24}, {SubjectType: "team", SubjectID: team.ID, Window: store.WindowDaily}}
	for _, q := range quotas {
		q.Metric, q.Limit, q.BreachBehavior = store.MetricRequests, 2, store.BreachLetFinish
		if err := h.store.CreateQuota(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	h.server.invalidateQuotaRules()
	for i := range 4 {
		if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("tell me about blueberry", i%2 == 1)); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
	_ = h.server.Drain(ctx)
	for _, when := range []string{"live", "rebuilt from the log"} {
		for _, q := range quotas {
			if st, err := h.server.Quota.StatusFor(ctx, q); err != nil || st.Current != 0 {
				t.Errorf("%s, %s %s: %+v (%v), want 0 requests used", when, q.SubjectType, q.Window, st, err)
			}
		}
		if err := h.server.Quota.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello", false)); rec.Code != http.StatusOK {
		t.Errorf("the first request that is allowed got %d %s", rec.Code, rec.Body.String())
	}
}

// The video check records its classifier's cost like the other checks do: the
// provider's quote when there is one, else the model's prices, those for long
// prompts included.
func TestVideoCheckCostsWhatItsProviderCharges(t *testing.T) {
	h, _ := videoHarness(t)
	ctx := context.Background()
	judge := h.videoJudgeModel(t, adminSession(t, h), newVideoJudge(t), nil)
	up, err := h.store.UpstreamByID(ctx, judge.UpstreamID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelRates(ctx, judge.ID, store.RateCard{RateInNano: usage.NanoPerUSD, RateOutNano: usage.NanoPerUSD, EffectiveFrom: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	patchModel(t, h, judge.ID, map[string]any{"price_lines": map[string]any{"rate_in_nanousd@prompt_over=200000": 2}})
	h.server.InvalidateConfigCache()
	if judge, err = h.store.ModelByID(ctx, judge.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		request, mode, status string
		used                  dec.Usage
		cost                  int64
	}{
		{"quoted", usage.AccountingUpstreamCost, "priced", dec.Usage{TokensIn: 10_000, TokensOut: 10, CostNano: 45_000_000, CostReported: true}, 45_000_000},
		{"tokens", usage.AccountingUpstream, "priced", dec.Usage{TokensIn: 10_000, TokensOut: 10}, 10_010_000},
		{"long", usage.AccountingUpstream, "priced", dec.Usage{TokensIn: 300_000, TokensOut: 10}, 600_010_000},
	} {
		h.server.meterVideoClassifier(ctx, judge, up, c.request, time.Second, 100, c.used, nil)
		_ = h.server.Drain(ctx)
		rows, _, err := h.store.ListRequests(ctx, store.RequestFilter{Limit: 50, IncludeInternal: true})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range rows {
			if e.RequestID != c.request {
				continue
			}
			found = true
			if e.CostNano != c.cost || e.AccountingMode != c.mode {
				t.Errorf("%s: recorded $%.6f as %s, want $%.6f as %s", c.request, usage.USD(e.CostNano), e.AccountingMode, usage.USD(c.cost), c.mode)
			}
			if quoted := e.EstimatedCostNano; (quoted != nil) != c.used.CostReported || quoted != nil && *quoted != 10_010_000 {
				t.Errorf("%s: Janus's own price beside the quote is %v", c.request, quoted)
			}
		}
		if !found {
			t.Errorf("%s: no row", c.request)
		}
	}
}

// A replica can die after it wrote a call's row and before it closed the call.
// The replica that finds the call then adds nothing to the counters it keeps.
func TestLostCallThatWasRecordedIsNotCountedAgain(t *testing.T) {
	h := signinTestHarness(t)
	ctx := context.Background()
	q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD, Window: store.WindowRolling24, Limit: 10 * usage.NanoPerUSD, BreachBehavior: store.BreachLetFinish}
	if err := h.store.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	h.server.invalidateQuotaRules()
	ev := &store.UsageEvent{ID: store.NewID(), RequestID: "lost-call", UserID: h.user.ID, ModelName: "voice", HTTPStatus: 101, CostNano: 6 * usage.NanoPerUSD, CreatedAt: time.Now().UTC()}
	if err := h.store.InsertUsageEvent(ctx, ev); err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(voiceSnapshot{Event: ev})
	if err != nil {
		t.Fatal(err)
	}
	call := &store.VoiceSession{ID: store.NewID(), RequestID: ev.RequestID, UsageEventID: ev.ID, UserID: h.user.ID, Replica: "gone", StartedAt: ev.CreatedAt, SeenAt: ev.CreatedAt, Snapshot: string(snapshot)}
	if ok, err := h.store.StartVoiceSession(ctx, call, 10); err != nil || !ok {
		t.Fatal(ok, err)
	}
	running, err := h.store.RunningVoiceSessions(ctx)
	if err != nil || len(running) != 1 {
		t.Fatal(running, err)
	}
	spent := func(when string) {
		t.Helper()
		if st, err := h.server.Quota.StatusFor(ctx, q); err != nil || st.Current != ev.CostNano {
			t.Errorf("%s: $6.00 spent, the counter says %+v (%v)", when, st, err)
		}
	}
	spent("before")
	if err := h.server.recoverVoiceSession(ctx, running[0]); err != nil {
		t.Fatal(err)
	}
	spent("after the call was found")
}
