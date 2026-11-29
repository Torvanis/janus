package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/torvanis/janus/internal/store"
)

// TestCodingToolRequestsAreAttributed is the captured shape of Claude Code
// and Codex pointed at Janus's normal API: neither sends an attribution
// header, and both address a real model directly. The usage row must still
// name the tool and keep the model the client asked for.
func TestCodingToolRequestsAreAttributed(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		headers map[string]string
		want    string
	}{
		{map[string]string{"User-Agent": "claude-cli/2.1.327 (external, sdk-cli)", "X-App": "cli"}, "claude-code"},
		{map[string]string{"User-Agent": "codex_exec/0.170.0 (Debian 12.0.0; x86_64) unknown (codex_exec; 0.170.0)", "Originator": "codex_exec"}, "codex"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			bytes.NewBufferString(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+h.token)
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", tc.want, rec.Code, rec.Body.String())
		}
	}
	events := h.waitForUsageEvents(2)
	seen := map[string]bool{}
	for _, e := range events {
		seen[e.ClientApp] = true
		if e.RequestedModelName != "test-model" || e.ModelName != "test-model" {
			t.Errorf("%s: requested_model_name %q model_name %q, want test-model for both", e.ClientApp, e.RequestedModelName, e.ModelName)
		}
	}
	if !seen["claude-code"] || !seen["codex"] {
		t.Errorf("client_app values %v, want claude-code and codex", seen)
	}
}

// seedAnthropicModel adds a granted model on an Anthropic upstream with NO
// stored key, so anything the caller sent as x-api-key would reach the
// provider untouched unless the gateway removes it.
func seedAnthropicModel(t *testing.T, h *harness, seen *[]http.Header, mu *sync.Mutex) {
	t.Helper()
	ctx := context.Background()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		*seen = append(*seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-xkey-test",` +
			`"content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`))
	}))
	t.Cleanup(up.Close)
	u, err := h.store.CreateUpstream(ctx, "anthropic-xkey", "anthropic", up.URL, "", "")
	if err != nil {
		t.Fatalf("create upstream: %v", err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, u.ID, "claude-xkey-test", []string{"chat"}); err != nil {
		t.Fatalf("seed model: %v", err)
	}
	models, err := h.store.ListModels(ctx, store.ModelFilter{Search: "claude-xkey-test"})
	if err != nil || len(models) != 1 {
		t.Fatalf("find model: %v", err)
	}
	if err := h.store.SetModelStatus(ctx, models[0].ID, store.ModelEnabled); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if _, err := h.store.CreateGrant(ctx, models[0].ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatalf("grant: %v", err)
	}
	h.server.InvalidateConfigCache()
}

func xKeyRequest(method, path, key, body string) *http.Request {
	var r io.Reader
	if body != "" {
		r = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("User-Agent", "claude-cli/2.1.327 (external, sdk-cli)")
	req.Header.Set("X-Api-Key", key)
	return req
}

// TestAnthropicRoutesAcceptXAPIKey: Claude Code configured with
// ANTHROPIC_API_KEY sends the Janus token as x-api-key. The Anthropic routes
// resolve it like a bearer token and never relay it upstream; every other
// /v1 route still requires Authorization: Bearer.
func TestAnthropicRoutesAcceptXAPIKey(t *testing.T) {
	h := newHarness(t)
	var (
		mu   sync.Mutex
		seen []http.Header
	)
	seedAnthropicModel(t, h, &seen, &mu)
	msg := `{"model":"claude-xkey-test","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`

	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, xKeyRequest(http.MethodPost, "/v1/messages", h.token, msg))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/messages with x-api-key = %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(seen) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(seen))
	}
	if got := seen[0].Get("X-Api-Key"); got != "" {
		t.Errorf("the caller's Janus token reached the provider as x-api-key (len %d)", len(got))
	}
	mu.Unlock()

	rec = httptest.NewRecorder()
	h.handler.ServeHTTP(rec, xKeyRequest(http.MethodGet, "/v1/models", h.token, ""))
	if rec.Code != http.StatusOK {
		t.Errorf("/v1/models with x-api-key = %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.handler.ServeHTTP(rec, xKeyRequest(http.MethodPost, "/v1/messages/count_tokens", h.token, msg))
	if rec.Code == http.StatusUnauthorized {
		t.Errorf("/v1/messages/count_tokens with x-api-key = 401: %s", rec.Body.String())
	}

	// Not an Anthropic route: x-api-key is not a Janus credential there.
	rec = httptest.NewRecorder()
	h.handler.ServeHTTP(rec, xKeyRequest(http.MethodPost, "/v1/chat/completions", h.token,
		`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/v1/chat/completions with only x-api-key = %d, want 401", rec.Code)
	}
}

// TestAnthropicBadKeyIsAnthropicShaped: a wrong key on /v1/messages must come
// back as Anthropic's authentication_error envelope so Claude Code fails
// fast instead of treating it as an unknown failure.
func TestAnthropicBadKeyIsAnthropicShaped(t *testing.T) {
	h := newHarness(t)
	for _, req := range []*http.Request{
		xKeyRequest(http.MethodPost, "/v1/messages", "jns_not-a-real-token", `{"model":"x","max_tokens":1,"messages":[]}`),
		func() *http.Request {
			r := xKeyRequest(http.MethodPost, "/v1/messages", "", `{"model":"x","max_tokens":1,"messages":[]}`)
			r.Header.Del("X-Api-Key")
			return r
		}(),
	} {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		var body struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Type != "error" || body.Error.Type != "authentication_error" || body.Error.Message == "" {
			t.Errorf("body = %s, want Anthropic {type:error, error:{type:authentication_error}}", rec.Body.String())
		}
		// Claude Code retries a 401 for minutes unless told not to.
		if got := rec.Header().Get("X-Should-Retry"); got != "false" {
			t.Errorf("x-should-retry = %q, want false", got)
		}
	}
	// OpenAI routes keep the OpenAI envelope (no top-level type).
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{}`))
	req.Header.Set("Authorization", "Bearer jns_not-a-real-token")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	var probe map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &probe)
	if rec.Code != http.StatusUnauthorized || probe["type"] != nil || probe["error"] == nil {
		t.Errorf("chat/completions bad token = %d %s", rec.Code, rec.Body.String())
	}
}

// TestRejectedCredentialsAreCounted: a /v1 call with a wrong, missing or
// x-api-key credential writes no usage_event (there is no principal), but it
// must still show up in janus_policy_rejections_total.
func TestRejectedCredentialsAreCounted(t *testing.T) {
	h := newHarness(t)
	counter := h.server.Metrics.PolicyRejections.WithLabelValues(CodeTokenInvalid)
	before := testutil.ToFloat64(counter)

	bearer := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{}`))
	bearer.Header.Set("Authorization", "Bearer jns_not-a-real-token")
	missing := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{}`))
	for _, req := range []*http.Request{
		bearer, missing,
		xKeyRequest(http.MethodPost, "/v1/messages", "jns_not-a-real-token", `{}`),
	} {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s = %d, want 401", req.Method, req.URL.Path, rec.Code)
		}
	}
	if got := testutil.ToFloat64(counter); got != before+3 {
		t.Errorf("policy.token_invalid rejections = %v, want %v", got, before+3)
	}
	if err := h.server.Drain(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	events, _, err := h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 10, IncludeInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Errorf("unauthenticated calls wrote %d usage events, want 0", len(events))
	}
}

// TestClaudeCodeHelloProbe: Claude Code's HEAD /api/hello (no credential,
// UA Bun) gets 200 with an empty body and leaves no access-log line.
func TestClaudeCodeHelloProbe(t *testing.T) {
	h := newHarness(t)
	var logs bytes.Buffer
	h.server.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	h.server.router = nil
	h.handler = h.server.Handler()
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		req := httptest.NewRequest(method, "/api/hello", nil)
		req.Header.Set("User-Agent", "Bun/1.4.4")
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Errorf("%s /api/hello = %d with %d body bytes, want 200 and empty", method, rec.Code, rec.Body.Len())
		}
	}
	if bytes.Contains(logs.Bytes(), []byte("/api/hello")) {
		t.Errorf("probe was logged: %s", logs.String())
	}
	// Control: an ordinary request is still access-logged.
	h.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !bytes.Contains(logs.Bytes(), []byte("/healthz")) {
		t.Errorf("control request was not logged; the log capture is not wired")
	}
}

// TestGeminiCustomToolsSuffix: Gemini CLI asks for <model>-customtools. An
// undefined suffixed name is served by <model> when that model is granted;
// a defined one is used as is; an unknown base is still "not granted".
func TestGeminiCustomToolsSuffix(t *testing.T) {
	h := newHarness(t)
	call := func(model string) *httptest.ResponseRecorder {
		return h.do(http.MethodPost, "/v1/chat/completions", map[string]any{
			"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
	}
	if rec := call("test-model-customtools"); rec.Code != http.StatusOK {
		t.Fatalf("test-model-customtools = %d: %s", rec.Code, rec.Body.String())
	}
	h.upstreamMu.Lock()
	last := h.upstreamRequests[len(h.upstreamRequests)-1]
	h.upstreamMu.Unlock()
	if !bytes.Contains(last.Body, []byte(`"model":"test-model"`)) {
		t.Errorf("upstream body = %s, want the base model", last.Body)
	}
	events := h.waitForUsageEvents(1)
	if events[0].ModelName != "test-model" || events[0].RequestedModelName != "test-model-customtools" {
		t.Errorf("event model %q requested %q", events[0].ModelName, events[0].RequestedModelName)
	}

	if rec := call("unknown-customtools"); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Errorf("unknown-customtools = %d, want a not-granted refusal", rec.Code)
	} else if !bytes.Contains(rec.Body.Bytes(), []byte(CodeModelNotGranted)) {
		t.Errorf("unknown-customtools body = %s", rec.Body.String())
	}

	// An admin-defined -customtools model wins over the suffix rule.
	ctx := context.Background()
	if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, "test-model-customtools", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	ms, err := h.store.ListModels(ctx, store.ModelFilter{Search: "test-model-customtools"})
	if err != nil || len(ms) != 1 {
		t.Fatalf("find: %v", err)
	}
	if err := h.store.SetModelStatus(ctx, ms[0].ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, ms[0].ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if rec := call("test-model-customtools"); rec.Code != http.StatusOK {
		t.Fatalf("defined -customtools = %d", rec.Code)
	}
	h.upstreamMu.Lock()
	last = h.upstreamRequests[len(h.upstreamRequests)-1]
	h.upstreamMu.Unlock()
	if !bytes.Contains(last.Body, []byte(`"model":"test-model-customtools"`)) {
		t.Errorf("upstream body = %s, want the defined -customtools model", last.Body)
	}
}

// TestGeminiNativePathIsGeminiShaped: Gemini CLI's native calls are served,
// and a refusal (here: models the catalog does not have) is JSON in
// Google's shape, not the web app's HTML.
func TestGeminiNativePathIsGeminiShaped(t *testing.T) {
	h := newHarness(t)
	for _, p := range []string{
		"/v1beta/models/gemini-3.5-flash-lite:generateContent",
		"/v1beta/models/gemini-3.1-pro-preview-customtools:streamGenerateContent?alt=sse",
	} {
		req := httptest.NewRequest(http.MethodPost, p, bytes.NewBufferString(`{"contents":[]}`))
		req.Header.Set("x-goog-api-key", h.token)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		var body struct {
			Error struct {
				Code    int    `json:"code"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: not JSON (%d): %.200s", p, rec.Code, rec.Body.String())
		}
		if (rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound) || body.Error.Code != rec.Code || body.Error.Status == "" || body.Error.Message == "" {
			t.Errorf("%s = %d %s", p, rec.Code, rec.Body.String())
		}
	}
}
