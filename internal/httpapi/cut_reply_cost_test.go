package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Replies that end early: stopped by the caller, cut by a quota, or dropped by
// the provider. What was delivered is billed, estimated and marked as an
// estimate where the provider never sent a count; what was not delivered is
// not billed.

// pictureChat is a streamed question about an inline photo of n bytes.
func pictureChat(n int) map[string]any {
	return map[string]any{"model": "test-model", "stream": true, "messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "What is in this picture?"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + strings.Repeat("A", n)}},
	}}}}
}

const photoBytes = 4_000_000 // a 3 MB photo in base64

func checkPhotoEstimate(t *testing.T, ev *store.UsageEvent) {
	t.Helper()
	if ev.TokensIn < 1000 || ev.TokensIn > 1200 || ev.AccountingMode != usage.AccountingBytes {
		t.Errorf("one photo and six words recorded as %d input tokens (%s), want about 1,000, estimated", ev.TokensIn, ev.AccountingMode)
	}
}

// The provider drops the stream before its usage frame.
func TestCutPictureChatIsNotBilledForItsBase64(t *testing.T) {
	h := newHarness(t)
	h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"A red bicycle"}}]}`}
	h.do(http.MethodPost, "/v1/chat/completions", pictureChat(photoBytes))
	checkPhotoEstimate(t, h.waitForUsageEvents(1)[0])
}

// The caller presses Stop.
func TestStoppedPictureChatIsNotBilledForItsBase64(t *testing.T) {
	h := newHarness(t)
	h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"A red bicycle"}}]}`}
	h.streamHold, h.streamSent = make(chan struct{}), make(chan struct{}, 1)
	b, _ := json.Marshal(pictureChat(photoBytes))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(b))).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	go func() { <-h.streamSent; time.Sleep(100 * time.Millisecond); cancel() }()
	h.handler.ServeHTTP(httptest.NewRecorder(), req)
	checkPhotoEstimate(t, h.waitForUsageEvents(1)[0])
}

// A hard-kill quota with plenty left does not cut a healthy picture chat.
func TestHardKillQuotaLetsAPictureChatFinish(t *testing.T) {
	h := newHarness(t)
	if err := h.store.CreateQuota(context.Background(), &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricCostUSD,
		Limit: 5 * usage.NanoPerUSD, Window: store.WindowDaily, BreachBehavior: store.BreachHardKill}); err != nil {
		t.Fatal(err)
	}
	h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"A red"}}]}`, `data: {"choices":[{"delta":{"content":" bicycle"}}]}`,
		`data: {"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":1100,"completion_tokens":7}}`, `data: [DONE]`}
	h.do(http.MethodPost, "/v1/chat/completions", pictureChat(photoBytes))
	if ev := h.waitForUsageEvents(1)[0]; ev.ErrorCode != "" || ev.TokensIn != 1100 || ev.AccountingMode != usage.AccountingUpstream {
		t.Errorf("a healthy stream ended with %q, %d input tokens (%s)", ev.ErrorCode, ev.TokensIn, ev.AccountingMode)
	}
}

const (
	claudeStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-x\",\"content\":[],\"usage\":{\"input_tokens\":25,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
	claudeEnd = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":%d}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

func claudeText(s string) string {
	return fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", s)
}

// claudeModel adds a granted, priced model "claude-x" served by fn.
func claudeModel(t *testing.T, h *harness, fn http.HandlerFunc) {
	t.Helper()
	ctx := context.Background()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	up, err := h.store.CreateUpstream(ctx, "claude-upstream", "anthropic", srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "claude-x", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	m, err := h.store.ModelByUpstreamAndName(ctx, up.ID, "claude-x")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelRates(ctx, m.ID, store.RateCard{RateInNano: 5 * usage.NanoPerUSD, RateOutNano: 25 * usage.NanoPerUSD, EffectiveFrom: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
}

func claudeChat() map[string]any {
	return map[string]any{"model": "claude-x", "stream": true, "max_tokens": 9000, "messages": []map[string]string{{"role": "user", "content": "hi"}}}
}

// A Claude stream says "1 output token" in its first event and the real count
// in its last. Cut in between, the text delivered is estimated and marked so,
// the client is told, and the log shows a failure.
func TestCutClaudeStreamBillsTheTextItDelivered(t *testing.T) {
	for name, tail := range map[string]string{
		"connection closed": "",
		"error event":       "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			claudeModel(t, h, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, claudeStart+strings.Repeat(claudeText("lorem ip"), 1000)+tail)
			})
			rec := h.do(http.MethodPost, "/v1/chat/completions", claudeChat())
			ev := h.waitForUsageEvents(1)[0]
			if ev.TokensIn != 25 || ev.TokensOut != 2001 || ev.AccountingMode != usage.AccountingBytes {
				t.Errorf("8,000 characters recorded as %d in, %d out (%s); want 25 in, 2001 out, estimated", ev.TokensIn, ev.TokensOut, ev.AccountingMode)
			}
			if want := usage.ComputeCost(25, 2001, 0, usage.Rates{InNano: 5 * usage.NanoPerUSD, OutNano: 25 * usage.NanoPerUSD}); ev.CostNano != want {
				t.Errorf("cost %d, want %d", ev.CostNano, want)
			}
			if ev.ErrorCode != CodeUpstreamInterrupted {
				t.Errorf("logged with error code %q, want %q", ev.ErrorCode, CodeUpstreamInterrupted)
			}
			if n := strings.Count(rec.Body.String(), `data: {"error":`); n != 1 {
				t.Errorf("the client got %d error frames, want 1", n)
			}
		})
	}
}

// A finished Claude stream is billed by its final count, never an estimate,
// even when that count is lower than the text suggests.
func TestFinishedClaudeStreamKeepsTheReportedCount(t *testing.T) {
	h := newHarness(t)
	claudeModel(t, h, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, claudeStart+claudeText("internationalization")+fmt.Sprintf(claudeEnd, 1))
	})
	h.do(http.MethodPost, "/v1/chat/completions", claudeChat())
	if ev := h.waitForUsageEvents(1)[0]; ev.TokensOut != 1 || ev.AccountingMode != usage.AccountingUpstream || ev.ErrorCode != "" {
		t.Errorf("recorded %d out (%s) %q, want the reported 1", ev.TokensOut, ev.AccountingMode, ev.ErrorCode)
	}
}

// A hard-kill quota cuts a Claude stream like any other.
func TestHardKillQuotaCutsAClaudeStream(t *testing.T) {
	h := newHarness(t)
	claudeModel(t, h, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, claudeStart)
		for range 100 {
			if _, err := io.WriteString(w, claudeText(strings.Repeat("lorem ip", 40))); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(15 * time.Millisecond)
		}
		_, _ = fmt.Fprintf(w, claudeEnd, 8000)
	})
	if err := h.store.CreateQuota(context.Background(), &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricTokensOut,
		Limit: 400, Window: store.WindowDaily, BreachBehavior: store.BreachHardKill}); err != nil {
		t.Fatal(err)
	}
	h.do(http.MethodPost, "/v1/chat/completions", claudeChat())
	if ev := h.waitForUsageEvents(1)[0]; ev.ErrorCode != CodeQuotaExceeded || ev.TokensOut > 6000 {
		t.Errorf("a 400-token hard-kill quota let the stream run to %d tokens (code %q)", ev.TokensOut, ev.ErrorCode)
	}
}

// A provider that sends a running count with every chunk: when it is cut, the
// last count stands (it covers all the text) and the stream is still a failure.
func TestCutStreamWithRunningCountsKeepsTheLastCount(t *testing.T) {
	h := newHarness(t)
	h.streamFrames = []string{
		`data: {"choices":[{"delta":{"content":"The answer is long"}}],"usage":{"prompt_tokens":9,"completion_tokens":3}}`,
		`data: {"choices":[{"delta":{"content":" and it goes on"}}],"usage":{"prompt_tokens":9,"completion_tokens":6}}`,
	}
	rec := h.do(http.MethodPost, "/v1/chat/completions", quotedChatBody(true))
	ev := h.waitForUsageEvents(1)[0]
	if ev.TokensOut != 6 || ev.AccountingMode != usage.AccountingUpstream {
		t.Errorf("recorded %d out (%s), want the reported 6", ev.TokensOut, ev.AccountingMode)
	}
	if ev.ErrorCode != CodeUpstreamInterrupted || !strings.Contains(rec.Body.String(), "incomplete") {
		t.Errorf("a cut stream was logged as %q; client told: %v", ev.ErrorCode, strings.Contains(rec.Body.String(), "incomplete"))
	}
}

// Streams that end on a usage frame or a Responses end event are complete.
func TestStreamsEndingOnUsageAreComplete(t *testing.T) {
	for name, frames := range map[string][]string{
		"closing usage frame":     {`data: {"choices":[{"delta":{"content":"Hello"}}]}`, `data: {"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":1}}`},
		"response.completed":      {`data: {"type":"response.output_text.delta","delta":"Hi"}`, `data: {"type":"response.completed","response":{"usage":{"input_tokens":9,"output_tokens":1}}}`},
		"empty response":          {`data: {"type":"response.completed","response":{"usage":{"input_tokens":9,"output_tokens":1}}}`},
		"Messages event":          {`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":9,"output_tokens":1}}`, `data: {"type":"message_stop"}`},
		"sound, usage at the end": {`data: {"type":"speech.audio.delta","audio":"AAAA"}`, `data: {"type":"speech.audio.done","usage":{"input_tokens":9,"output_tokens":1}}`},
	} {
		h := newHarness(t)
		h.streamFrames = frames
		h.do(http.MethodPost, "/v1/chat/completions", quotedChatBody(true))
		if ev := h.waitForUsageEvents(1)[0]; ev.ErrorCode != "" || ev.TokensIn != 9 || ev.TokensOut != 1 {
			t.Errorf("%s: code %q, %d in / %d out, want a clean 9 / 1", name, ev.ErrorCode, ev.TokensIn, ev.TokensOut)
		}
	}
}

// The provider's connection breaks while a buffered reply is read: the caller
// gets an error it can read, and the log agrees and bills nothing.
func TestBrokenBufferedReplyIsAnUnbilledError(t *testing.T) {
	h := newHarness(t)
	repointUpstream(t, h, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "5000")
		_, _ = io.WriteString(w, `{"id":"x","choices":[{"message":{"content":"par`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model",
		"messages": []map[string]string{{"role": "user", "content": strings.Repeat("word ", 400)}}})
	ev := h.waitForUsageEvents(1)[0]
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusBadGateway || body.Error.Code != CodeUpstreamDown || body.Error.Message == "" {
		t.Errorf("the caller got %d %q", rec.Code, rec.Body.String())
	}
	if ev.HTTPStatus != http.StatusBadGateway || ev.ErrorCode != CodeUpstreamDown {
		t.Errorf("logged as %d %q, want the 502 the caller got", ev.HTTPStatus, ev.ErrorCode)
	}
	if ev.AccountingMode != usage.AccountingNone || ev.TokensIn != 0 || ev.CostNano != 0 {
		t.Errorf("billed %d tokens, %d nano (%s) for a reply nobody got", ev.TokensIn, ev.CostNano, ev.AccountingMode)
	}
}

// An engine that only streams, called without streaming: a cut stream must
// not be folded into a complete answer.
func TestCutStreamIsNotFoldedIntoAFinishedAnswer(t *testing.T) {
	tpl, err := customengine.Parse([]byte(customChatAlwaysTemplate))
	if err != nil {
		t.Fatal(err)
	}
	c := &customEngineChat{sec: tpl.Section(customengine.OpChat), mode: customChatFold, model: "m", id: "x"}
	if out, err := c.TransformResponse(nil, []byte("{\"piece\":\"The answer\"}\n{\"piece\":\" is\"}\n")); err == nil {
		t.Errorf("a cut stream became a finished answer: %s", out)
	}
}

func TestStreamMeterEstimatesOnlyUncountedText(t *testing.T) {
	a, err := adapter.Get("openai_compatible")
	if err != nil {
		t.Fatal(err)
	}
	m := &streamMeter{collector: a.NewStreamCollector()}
	feed := func(line string) {
		m.collector.Feed([]byte(line + "\n"))
		m.feed([]byte(line + "\n"))
	}
	feed(`data: {"choices":[{"delta":{"content":"12345678"}}],"usage":{"prompt_tokens":9,"completion_tokens":5}}`)
	if u := m.Usage(); u.TokensOut != 5 || u.OutputEstimated {
		t.Errorf("a count that covers the text was changed: %+v", u)
	}
	feed(`data: {"choices":[{"delta":{"content":"123456789012"}}]}`)
	if u := m.Usage(); u.TokensOut != 8 || !u.OutputEstimated {
		t.Errorf("12 more characters: %d tokens (estimated %v), want 5 reported + 3", u.TokensOut, u.OutputEstimated)
	}
	feed(`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":7}}`)
	if u := m.Usage(); u.TokensOut != 7 || u.OutputEstimated {
		t.Errorf("the final count must win: %+v", u)
	}
}
