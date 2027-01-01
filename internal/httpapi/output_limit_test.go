package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/capability"
)

// A streamed chat without a cap may use the output limit the provider reports
// for the model.
func TestStreamedClaudeMayUseTheReportedOutputLimit(t *testing.T) {
	h := newHarness(t)
	var sent atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			MaxTokens int64 `json:"max_tokens"`
		}
		_ = json.Unmarshal(raw, &body)
		sent.Store(body.MaxTokens)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(up.Close)
	seedBilledModel(t, h, "claude-up", "anthropic", up.URL, "", "claude-opus-5-6")
	ask := func() int64 {
		h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "claude-opus-5-6", "stream": true,
			"messages": []map[string]any{{"role": "user", "content": "hi"}}})
		return sent.Load()
	}
	if got := ask(); got != 128000 {
		t.Errorf("no limit reported: max_tokens %d, want 128000", got)
	}
	h.record(t, h.modelNamed(t, "claude-opus-5-6").ID, capability.SourceProvider, map[string]any{adapter.CapMaxOutput: int64(96000)})
	if got := ask(); got != 96000 {
		t.Errorf("limit reported: max_tokens %d, want 96000", got)
	}
}
