package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/clientid"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// fakeGenLang is a minimal generativelanguage.googleapis.com: the native
// generate, stream and countTokens methods, recording what it was sent.
type fakeGenLang struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []recordedRequest
	urls []string
}

const (
	genLangReply = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi from Gemini","thoughtSignature":"sig-1"}]},"finishReason":"STOP","index":0}],` +
		`"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"thoughtsTokenCount":3,"totalTokenCount":20},"modelVersion":"gemini-2.5-flash","responseId":"r-1"}`
	genLangChunk1 = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi "}]},"index":0}],"modelVersion":"gemini-2.5-flash"}`
	genLangChunk2 = `{"candidates":[{"content":{"role":"model","parts":[{"text":"there"}]},"finishReason":"STOP","index":0}],` +
		`"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":4,"totalTokenCount":34},"modelVersion":"gemini-2.5-flash"}`
)

func newFakeGenLang(t *testing.T) *fakeGenLang {
	g := &fakeGenLang{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.reqs = append(g.reqs, recordedRequest{Path: r.URL.Path, Body: body, Header: r.Header.Clone()})
		g.urls = append(g.urls, r.URL.String())
		g.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+genLangChunk1+"\r\n\r\ndata: "+genLangChunk2+"\r\n\r\n")
		case strings.HasSuffix(r.URL.Path, ":countTokens"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"totalTokens":7}`)
		case strings.HasSuffix(r.URL.Path, ":generateContent"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, genLangReply)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"message":"no","status":"NOT_FOUND"}}`)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *fakeGenLang) last(t *testing.T) (recordedRequest, string) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.reqs) == 0 {
		t.Fatal("the fake Gemini API got no request")
	}
	return g.reqs[len(g.reqs)-1], g.urls[len(g.urls)-1]
}

func (g *fakeGenLang) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.reqs)
}

// geminiRig is the harness plus a Gemini upstream (key "google-key") with
// gemini-2.5-flash enabled and granted to everyone.
func geminiRig(t *testing.T) (*harness, *fakeGenLang) {
	t.Helper()
	h := newHarness(t)
	g := newFakeGenLang(t)
	enc, err := h.server.Cipher.Encrypt("google-key")
	if err != nil {
		t.Fatal(err)
	}
	up, err := h.store.CreateUpstream(context.Background(), "google", "gemini", g.URL, enc, "goog…")
	if err != nil {
		t.Fatal(err)
	}
	h.enableGemini(t, up.ID, "gemini-2.5-flash")
	h.server.InvalidateConfigCache()
	return h, g
}

// gem sends a native Gemini call with the Janus key in x-goog-api-key, the
// way Gemini CLI does.
func (h *harness) gem(method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "GeminiCLI/0.70.0/gemini-2.5-flash (linux; x64; terminal)")
	req.Header.Set("x-goog-api-key", h.token)
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

type googleErr struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Details []struct {
			Reason string `json:"reason"`
		} `json:"details"`
	} `json:"error"`
}

func mustGoogleErr(t *testing.T, rec *httptest.ResponseRecorder, code int, status string) googleErr {
	t.Helper()
	var e googleErr
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("not JSON (%d): %.300s", rec.Code, rec.Body.String())
	}
	if rec.Code != code || e.Error.Code != code || e.Error.Status != status || e.Error.Message == "" {
		t.Fatalf("want %d %s in Google's shape, got %d %s", code, status, rec.Code, rec.Body.String())
	}
	return e
}

const geminiUserTurn = `{"contents":[{"role":"user","parts":[{"text":"say hi"}]},{"role":"model","parts":[{"text":"ok","thoughtSignature":"keep-me"}]},{"role":"user","parts":[{"text":"again"}]}],` +
	`"generationConfig":{"temperature":1,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"HIGH"}}}`

func TestGeminiNativePassthrough(t *testing.T) {
	h, g := geminiRig(t)
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", geminiUserTurn)
	if rec.Code != http.StatusOK {
		t.Fatalf("generateContent = %d %s", rec.Code, rec.Body.String())
	}
	if got := strings.TrimSpace(rec.Body.String()); got != genLangReply {
		t.Errorf("reply was changed:\n got %s\nwant %s", got, genLangReply)
	}
	sent, u := g.last(t)
	if sent.Path != "/v1beta/models/gemini-2.5-flash:generateContent" || strings.Contains(u, "key=") {
		t.Errorf("upstream URL %s", u)
	}
	if !bytes.Equal(sent.Body, []byte(geminiUserTurn)) {
		t.Errorf("body was changed:\n%s", sent.Body)
	}
	if sent.Header.Get("x-goog-api-key") != "google-key" || sent.Header.Get("Authorization") != "" {
		t.Errorf("upstream auth: goog=%q auth=%q", sent.Header.Get("x-goog-api-key"), sent.Header.Get("Authorization"))
	}
	for k, vs := range sent.Header {
		for _, v := range vs {
			if strings.Contains(v, h.token) {
				t.Errorf("the Janus key reached the provider in %s", k)
			}
		}
	}
	ev := h.waitForUsageEvents(1)[0]
	if ev.TokensIn != 12 || ev.TokensOut != 8 || ev.HTTPStatus != 200 {
		t.Errorf("metering: in=%d out=%d status=%d, want 12/8 (thinking billed as output)", ev.TokensIn, ev.TokensOut, ev.HTTPStatus)
	}
	if ev.ClientApp != clientid.GeminiCLI || ev.RequestedModelName != "gemini-2.5-flash" || ev.ModelName != "gemini-2.5-flash" {
		t.Errorf("event: app=%q requested=%q model=%q", ev.ClientApp, ev.RequestedModelName, ev.ModelName)
	}
	if ev.EndpointPath != "/v1beta/models/gemini-2.5-flash:generateContent" || ev.Streaming {
		t.Errorf("event path %q streaming %v", ev.EndpointPath, ev.Streaming)
	}
	if ev.CostNano <= 0 {
		t.Errorf("not costed: %+v", ev.CostNano)
	}
}

func TestGeminiNativeStreams(t *testing.T) {
	h, _ := geminiRig(t)
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", geminiUserTurn)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("sse = %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "data: "+genLangChunk1) || !strings.Contains(rec.Body.String(), "data: "+genLangChunk2) {
		t.Errorf("SSE frames changed: %s", rec.Body.String())
	}
	ev := h.waitForUsageEvents(1)[0]
	if ev.TokensIn != 30 || ev.TokensOut != 4 || !ev.Streaming || ev.ErrorCode != "" {
		t.Errorf("stream metering: in=%d out=%d streaming=%v err=%q", ev.TokensIn, ev.TokensOut, ev.Streaming, ev.ErrorCode)
	}

	// No alt=sse: Google's default stream is one JSON array.
	rec = h.gem(http.MethodPost, "/v1alpha/models/gemini-2.5-flash:streamGenerateContent", geminiUserTurn)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("array stream = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var chunks []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &chunks); err != nil || len(chunks) != 2 {
		t.Fatalf("array stream: %v %s", err, rec.Body.String())
	}
}

func TestGeminiNativeAuthVariants(t *testing.T) {
	h, g := geminiRig(t)
	path := "/v1beta/models/gemini-2.5-flash:generateContent"
	if rec := h.gem(http.MethodPost, path+"?key="+h.token, geminiUserTurn, "x-goog-api-key", ""); rec.Code != http.StatusOK {
		t.Errorf("?key= = %d %s", rec.Code, rec.Body.String())
	}
	if _, u := g.last(t); strings.Contains(u, h.token) || strings.Contains(u, "key=") {
		t.Errorf("the key query reached the provider: %s", u)
	}
	if rec := h.gem(http.MethodPost, path, geminiUserTurn, "x-goog-api-key", "", "Authorization", "Bearer "+h.token); rec.Code != http.StatusOK {
		t.Errorf("bearer = %d %s", rec.Code, rec.Body.String())
	}
	before := g.count()
	rec := h.gem(http.MethodPost, path, geminiUserTurn, "x-goog-api-key", "janus_not-a-real-key")
	mustGoogleErr(t, rec, http.StatusUnauthorized, "UNAUTHENTICATED")
	rec = h.gem(http.MethodPost, path, geminiUserTurn, "x-goog-api-key", "")
	mustGoogleErr(t, rec, http.StatusUnauthorized, "UNAUTHENTICATED")
	rec = h.gem(http.MethodGet, "/v1beta/models", "", "x-goog-api-key", "")
	mustGoogleErr(t, rec, http.StatusUnauthorized, "UNAUTHENTICATED")
	if g.count() != before {
		t.Error("a refused call reached the provider")
	}
}

func TestGeminiNativeRefusalsAreGoogleShaped(t *testing.T) {
	h, g := geminiRig(t)
	ctx := context.Background()
	// Discovered but not granted.
	if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, "secret-model", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"secret-model", "nope-model"} {
		rec := h.gem(http.MethodPost, "/v1beta/models/"+name+":generateContent", geminiUserTurn)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d %s", name, rec.Code, rec.Body.String())
		}
		e := mustGoogleErr(t, rec, rec.Code, googleStatus(rec.Code))
		if len(e.Error.Details) == 0 || e.Error.Details[0].Reason != CodeModelNotGranted {
			t.Errorf("%s: reason missing: %s", name, rec.Body.String())
		}
	}
	mustGoogleErr(t, h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:embedContent", `{}`), http.StatusNotFound, "NOT_FOUND")
	mustGoogleErr(t, h.gem(http.MethodPost, "/v1beta/cachedContents", `{}`), http.StatusNotFound, "NOT_FOUND")
	mustGoogleErr(t, h.gem(http.MethodGet, "/v1beta/models/gemini-2.5-flash:generateContent", ""), http.StatusMethodNotAllowed, "UNIMPLEMENTED")
	mustGoogleErr(t, h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", `not json`), http.StatusBadRequest, "INVALID_ARGUMENT")
	if g.count() != 0 {
		t.Errorf("refused calls reached the provider: %d", g.count())
	}

	// An upstream's own error passes through in Google's shape.
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", geminiUserTurn)
	if rec.Code != 200 {
		t.Fatalf("control call: %d", rec.Code)
	}
}

// Gemini CLI's default main model is <model>-customtools; with no such
// catalog entry the base model serves, and the provider is asked for it.
func TestGeminiNativeCustomToolsSuffix(t *testing.T) {
	h, g := geminiRig(t)
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash-customtools:streamGenerateContent?alt=sse", geminiUserTurn)
	if rec.Code != http.StatusOK {
		t.Fatalf("customtools = %d %s", rec.Code, rec.Body.String())
	}
	if sent, _ := g.last(t); sent.Path != "/v1beta/models/gemini-2.5-flash:streamGenerateContent" {
		t.Errorf("upstream path %s", sent.Path)
	}
	ev := h.waitForUsageEvents(1)[0]
	if ev.RequestedModelName != "gemini-2.5-flash-customtools" || ev.ModelName != "gemini-2.5-flash" {
		t.Errorf("requested %q served %q", ev.RequestedModelName, ev.ModelName)
	}
}

func TestGeminiNativeCountTokens(t *testing.T) {
	h, g := geminiRig(t)
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:countTokens", `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"totalTokens":7}` {
		t.Fatalf("native countTokens = %d %s", rec.Code, rec.Body.String())
	}
	if sent, _ := g.last(t); sent.Path != "/v1beta/models/gemini-2.5-flash:countTokens" {
		t.Errorf("upstream path %s", sent.Path)
	}
	// A model on another provider: estimated here, nothing sent upstream.
	before := len(h.upstreamRequests)
	rec = h.gem(http.MethodPost, "/v1beta/models/test-model:countTokens", `{"contents":[{"role":"user","parts":[{"text":"0123456789abcdef"}]}]}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"totalTokens":5}` {
		t.Fatalf("estimated countTokens = %d %s", rec.Code, rec.Body.String())
	}
	if len(h.upstreamRequests) != before {
		t.Error("countTokens on a non-Gemini model called the provider")
	}
	evs := h.waitForUsageEvents(2)
	for _, ev := range evs {
		if ev.AccountingMode != usage.AccountingNone || ev.CostNano != 0 {
			t.Errorf("countTokens was billed: mode=%q cost=%d", ev.AccountingMode, ev.CostNano)
		}
	}
}

func TestGeminiNativeModelList(t *testing.T) {
	h, _ := geminiRig(t)
	ctx := context.Background()
	if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, "hidden-model", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	rec := h.gem(http.MethodGet, "/v1beta/models", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Models []struct {
			Name    string   `json:"name"`
			Methods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, m := range list.Models {
		names[m.Name] = true
		if len(m.Methods) == 0 {
			t.Errorf("%s lists no methods", m.Name)
		}
	}
	if !names["models/gemini-2.5-flash"] || !names["models/test-model"] || names["models/hidden-model"] {
		t.Errorf("list = %v", names)
	}
	if rec := h.gem(http.MethodGet, "/v1beta/models/gemini-2.5-flash", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"models/gemini-2.5-flash"`) {
		t.Errorf("get = %d %s", rec.Code, rec.Body.String())
	}
	mustGoogleErr(t, h.gem(http.MethodGet, "/v1beta/models/hidden-model", ""), http.StatusForbidden, "PERMISSION_DENIED")
}

// A model on an OpenAI-compatible upstream: the Gemini body is translated
// to a chat completion and the reply back, streamed or not, tools included.
func TestGeminiNativeTranslated(t *testing.T) {
	h := newHarness(t)
	body := `{"systemInstruction":{"parts":[{"text":"be brief"}]},` +
		`"contents":[{"role":"user","parts":[{"text":"list files"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"ls","args":{"dir":"."}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"ls","response":{"output":"a.txt"}}}]}],` +
		`"tools":[{"functionDeclarations":[{"name":"ls","description":"list","parameters":{"type":"OBJECT","properties":{"dir":{"type":"STRING"}}}}]}],` +
		`"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}},"generationConfig":{"maxOutputTokens":100,"temperature":0.5}}`
	rec := h.gem(http.MethodPost, "/v1beta/models/test-model:generateContent", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("translated = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Role  string `json:"role"`
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		Usage struct {
			Prompt int `json:"promptTokenCount"`
			Cands  int `json:"candidatesTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Candidates) != 1 ||
		out.Candidates[0].Content.Parts[0].Text != "Hello" || out.Candidates[0].FinishReason != "STOP" || out.Usage.Prompt != 100 || out.Usage.Cands != 40 {
		t.Fatalf("reply: %v %s", err, rec.Body.String())
	}
	h.upstreamMu.Lock()
	sent := h.upstreamRequests[len(h.upstreamRequests)-1]
	h.upstreamMu.Unlock()
	var chat struct {
		Model    string `json:"model"`
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Parameters map[string]any `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
		MaxTokens int `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(sent.Body, &chat); err != nil {
		t.Fatal(err)
	}
	if sent.Path != "/v1/chat/completions" || chat.Model != "test-model" || len(chat.Messages) != 4 || chat.MaxTokens != 100 {
		t.Fatalf("chat body: %s", sent.Body)
	}
	if chat.Messages[0].Role != "system" || chat.Messages[2].ToolCalls[0].ID == "" || chat.Messages[3].ToolCallID != chat.Messages[2].ToolCalls[0].ID {
		t.Errorf("messages: %s", sent.Body)
	}
	if chat.Tools[0].Function.Parameters["type"] != "object" {
		t.Errorf("schema types not lowered: %s", sent.Body)
	}
	if sent.Header.Get("X-Goog-Api-Key") != "" {
		t.Error("x-goog-api-key reached the provider")
	}

	rec = h.gem(http.MethodPost, "/v1beta/models/test-model:streamGenerateContent?alt=sse", `{"contents":[{"parts":[{"text":"hi"}]}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("translated stream = %d %s", rec.Code, rec.Body.String())
	}
	var text strings.Builder
	sawUsage := false
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var c struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			Usage *struct {
				Prompt int `json:"promptTokenCount"`
			} `json:"usageMetadata"`
		}
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatalf("frame %q: %v", payload, err)
		}
		for _, cand := range c.Candidates {
			for _, p := range cand.Content.Parts {
				text.WriteString(p.Text)
			}
		}
		if c.Usage != nil && c.Usage.Prompt == 11 {
			sawUsage = true
		}
	}
	if text.String() != "Hello" || !sawUsage {
		t.Errorf("stream text %q usage %v: %s", text.String(), sawUsage, rec.Body.String())
	}
	evs := h.waitForUsageEvents(2)
	for _, ev := range evs {
		if ev.ClientApp != clientid.GeminiCLI || ev.TokensIn == 0 {
			t.Errorf("event %s: app=%q in=%d", ev.EndpointPath, ev.ClientApp, ev.TokensIn)
		}
	}

	// Google's built-in tools exist only on Gemini.
	rec = h.gem(http.MethodPost, "/v1beta/models/test-model:generateContent", `{"contents":[{"parts":[{"text":"news"}]}],"tools":[{"googleSearch":{}}]}`)
	mustGoogleErr(t, rec, http.StatusBadRequest, "INVALID_ARGUMENT")
}

func TestGeminiNativeSecurityBlock(t *testing.T) {
	h, g := geminiRig(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "block", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionBoth, HoldBytes: 64},
	}})
	body := `{"contents":[{"role":"user","parts":[{"text":"my key is ` + testAWSKey + `"}]}]}`
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", body)
	if rec.Code < 400 {
		t.Fatalf("a secret went through: %d %s", rec.Code, rec.Body.String())
	}
	mustGoogleErr(t, rec, rec.Code, googleStatus(rec.Code))
	if g.count() != 0 {
		t.Error("the blocked request reached the provider")
	}
	ev := h.waitForUsageEvents(1)[0]
	if ev.SecgwAction != store.SecgwActionBlocked {
		t.Errorf("event action %q", ev.SecgwAction)
	}

	// Egress: the reply carries a secret.
	g.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"use `+testAWSKey+`"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":3}}`)
	})
	rec = h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", geminiUserTurn)
	if rec.Code < 400 || strings.Contains(rec.Body.String(), testAWSKey) {
		t.Fatalf("egress secret relayed: %d %s", rec.Code, rec.Body.String())
	}
	mustGoogleErr(t, rec, rec.Code, googleStatus(rec.Code))

	// Egress on a native stream: the hold-back reads Gemini chunks and
	// cuts the stream before the secret is relayed.
	g.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"here: "}]}}]}`+"\r\n\r\n")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"`+testAWSKey+`"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":3}}`+"\r\n\r\n")
	})
	rec = h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", geminiUserTurn)
	if strings.Contains(rec.Body.String(), testAWSKey) {
		t.Fatalf("stream egress secret relayed: %s", rec.Body.String())
	}
}

func TestGeminiNativeRedactRewritesNativeBody(t *testing.T) {
	h, g := geminiRig(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "redact", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeRedact},
	}})
	body := `{"contents":[{"role":"user","parts":[{"text":"my key is ` + testAWSKey + `"}]}]}`
	rec := h.gem(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("redact = %d %s", rec.Code, rec.Body.String())
	}
	sent, _ := g.last(t)
	if strings.Contains(string(sent.Body), testAWSKey) || !strings.Contains(string(sent.Body), `"contents"`) {
		t.Errorf("provider got %s", sent.Body)
	}
}

// A body in Google's snake_case spelling gets Janus's instructions in the
// caller's own system instruction, not in a second one beside it.
func TestInstructionsJoinASnakeCaseSystemInstruction(t *testing.T) {
	const parts = `{"parts":[{"text":"Answer in French."}]}`
	for name, body := range map[string]string{
		"snake_case":                `{"system_instruction":` + parts + `,"contents":[]}`,
		"camelCase":                 `{"systemInstruction":` + parts + `,"contents":[]}`,
		"snake_case beside a null":  `{"system_instruction":` + parts + `,"systemInstruction":null,"contents":[]}`,
		"nothing beside snake null": `{"system_instruction":null,"systemInstruction":` + parts + `,"contents":[]}`,
	} {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		if !injectGeminiInstructions(m, "Be kind.") {
			t.Fatalf("%s: refused", name)
		}
		if got := string(m["systemInstruction"]); got != `{"parts":[{"text":"Be kind."},{"text":"Answer in French."}]}` || m["system_instruction"] != nil {
			t.Errorf("%s: %s beside %s", name, got, m["system_instruction"])
		}
	}
}
