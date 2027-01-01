package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// What the Security Gateway and Child Safety read of requests and replies,
// through the whole proxy. The only blocked word is the harmless "blueberry".

const (
	scanTerm = "blueberry"
	scanJSON = "application/json"
)

func (h *harness) termList(t *testing.T, name, mode string, terms ...string) *store.SecgwTermList {
	t.Helper()
	l := &store.SecgwTermList{Name: name, MatchMode: mode, Severity: "high", Terms: terms}
	if err := h.store.CreateSecgwTermList(context.Background(), l, h.server.Cipher); err != nil {
		t.Fatal(err)
	}
	return l
}

func termsPolicy(name, mode, dir string) store.SecgwPolicy {
	return store.SecgwPolicy{Name: name, Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckTerms, Enabled: true, Mode: mode, Direction: dir}}}
}

// replyWith makes the fake provider answer everything with one body.
func (h *harness) replyWith(contentType, body string) {
	h.upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		h.upstreamMu.Lock()
		h.upstreamRequests = append(h.upstreamRequests, recordedRequest{Path: r.URL.Path, Body: raw, Header: r.Header.Clone()})
		h.upstreamMu.Unlock()
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(body))
	})
}

func apiForm(fields map[string]string, file string) (string, []byte) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, k := range []string{"model", "prompt", "response_format", "purpose", "stream"} {
		if v, ok := fields[k]; ok {
			_ = mw.WriteField(k, v)
		}
	}
	if file != "" {
		fw, _ := mw.CreateFormFile(file, "a.bin")
		_, _ = fw.Write([]byte{0xff, 0x00, 0xfe, 0x01})
	}
	_ = mw.Close()
	return mw.FormDataContentType(), buf.Bytes()
}

type apiPath struct {
	name, method, path, ct string
	body                   func(text string) []byte
	replyCT                string
	reply                  func(text string) string // nil: the reply holds no text
}

func apiPaths() []apiPath {
	js := func(f string) func(string) []byte { return func(s string) []byte { return []byte(fmt.Sprintf(f, s)) } }
	st := func(f string) func(string) string { return func(s string) string { return fmt.Sprintf(f, s) } }
	const J, S = "application/json", "text/event-stream"
	form := func(extra map[string]string, file string) (string, func(string) []byte) {
		return "form:" + file, func(s string) []byte {
			f := map[string]string{"model": "test-model", "prompt": s}
			for k, v := range extra {
				f[k] = v
			}
			_, b := apiForm(f, file)
			return b
		}
	}
	editCT, edit := form(nil, "image")
	sttCT, stt := form(nil, "file")
	_, sttText := form(map[string]string{"response_format": "text"}, "file")
	_, sttStream := form(map[string]string{"stream": "true"}, "file")
	return []apiPath{
		{"chat completions", "POST", "/v1/chat/completions", J, js(`{"model":"test-model","messages":[{"role":"user","content":%q}]}`), J, st(`{"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)},
		{"chat completions, streamed", "POST", "/v1/chat/completions", J, js(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":%q}]}`), S, st("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")},
		{"chat completions, streamed reasoning field", "POST", "/v1/chat/completions", J, js(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":%q}]}`), S, st("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":%q}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")},
		{"completions", "POST", "/v1/completions", J, js(`{"model":"test-model","prompt":%q}`), J, st(`{"choices":[{"index":0,"text":%q}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)},
		{"Responses", "POST", "/v1/responses", J, js(`{"model":"test-model","store":false,"input":%q}`), J, st(`{"id":"resp_1","object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":1,"output_tokens":1}}`)},
		{"Responses, streamed", "POST", "/v1/responses", J, js(`{"model":"test-model","store":false,"stream":true,"input":%q}`), S, st("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"m\",\"output_index\":0,\"content_index\":0,\"delta\":%q}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")},
		{"Anthropic messages", "POST", "/v1/messages", J, js(`{"model":"test-model","max_tokens":9,"messages":[{"role":"user","content":%q}]}`), J, st(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":1,"output_tokens":1}}`)},
		{"Anthropic messages, streamed", "POST", "/v1/messages", J, js(`{"model":"test-model","max_tokens":9,"stream":true,"messages":[{"role":"user","content":%q}]}`), S, st("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")},
		{"embeddings", "POST", "/v1/embeddings", J, js(`{"model":"test-model","input":%q}`), J, nil},
		{"moderations", "POST", "/v1/moderations", J, js(`{"model":"test-model","input":%q}`), J, nil},
		{"rerank", "POST", "/v1/rerank", J, js(`{"model":"test-model","query":"q","documents":[%q]}`), J, st(`{"results":[{"index":0,"document":{"text":%q},"relevance_score":0.5}]}`)},
		{"image generation", "POST", "/v1/images/generations", J, js(`{"model":"test-model","prompt":%q}`), J, st(`{"data":[{"b64_json":"AAAA","revised_prompt":%q}]}`)},
		{"image edits (form)", "POST", "/v1/images/edits", editCT, edit, J, st(`{"data":[{"b64_json":"AAAA","revised_prompt":%q}]}`)},
		{"speech", "POST", "/v1/audio/speech", J, js(`{"model":"test-model","voice":"a","input":%q}`), "audio/mpeg", nil},
		{"transcription, json", "POST", "/v1/audio/transcriptions", sttCT, stt, J, st(`{"text":%q}`)},
		{"transcription, response_format text", "POST", "/v1/audio/transcriptions", sttCT, sttText, "text/plain; charset=utf-8", st("%s\n")},
		{"transcription, streamed", "POST", "/v1/audio/transcriptions", sttCT, sttStream, S, st("data: {\"type\":\"transcript.text.delta\",\"delta\":%q}\n\ndata: {\"type\":\"transcript.text.done\",\"text\":\"done\"}\n\n")},
		{"translation, response_format srt", "POST", "/v1/audio/translations", sttCT, sttText, "text/plain; charset=utf-8", st("1\n00:00:00,000 --> 00:00:02,000\n%s\n")},
		{"video create", "POST", "/v1/videos", J, js(`{"model":"test-model","prompt":%q}`), J, st(`{"id":"video_1","object":"video","status":"queued","prompt":%q}`)},
	}
}

func (h *harness) sendTo(t *testing.T, p apiPath, text string) *httptest.ResponseRecorder {
	t.Helper()
	body, ct := p.body(text), p.ct
	if strings.HasPrefix(ct, "form:") {
		ct = "multipart/form-data; boundary=" + strings.TrimSpace(strings.TrimPrefix(string(bytes.SplitN(body, []byte("\n"), 2)[0]), "--"))
	}
	req := httptest.NewRequest(p.method, p.path, bytes.NewReader(body))
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Authorization", "Bearer "+h.token)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// scanHarness blocks the term in both directions for everyone.
func scanHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	list := &store.SecgwTermList{Name: "codenames", MatchMode: store.SecgwTermSubstring, Severity: "high", Terms: []string{scanTerm}}
	if err := h.store.CreateSecgwTermList(context.Background(), list, h.server.Cipher); err != nil {
		t.Fatal(err)
	}
	h.secgwPolicy(t, store.SecgwPolicy{Name: "terms", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckTerms, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionBoth}}})
	return h
}

// scanSend sends a request through the whole proxy and reports whether the
// fake provider received it.
func (h *harness) scanSend(path, contentType, body string) (*httptest.ResponseRecorder, bool) {
	h.upstreamMu.Lock()
	before := len(h.upstreamRequests)
	h.upstreamMu.Unlock()
	rec := h.doRaw(http.MethodPost, path, contentType, []byte(body))
	h.upstreamMu.Lock()
	defer h.upstreamMu.Unlock()
	return rec, len(h.upstreamRequests) > before
}

// scanMustStop fails when the request reached the provider.
func (h *harness) scanMustStop(t *testing.T, name, path, contentType, body string) {
	t.Helper()
	if rec, reached := h.scanSend(path, contentType, body); reached {
		t.Errorf("%s: reached the provider unread (status %d, security action header %q)", name, rec.Code, rec.Header().Get(headerSecgwAction))
	}
}

func scanChat(msgs string) string { return `{"model":"test-model","messages":[` + msgs + `]}` }

func scanForm(preamble string, parts ...string) string {
	b := preamble
	for _, p := range parts {
		b += "--X\r\n" + p + "\r\n"
	}
	return b + "--X--\r\n"
}

func scanField(name, value string) string {
	return "Content-Disposition: form-data; name=\"" + name + "\"\r\n\r\n" + value
}

// a message the scanner could not decode is skipped, and the
// document reader skips it too because it believes the message was read.
func TestChatMessageOfAnyShapeIsRead(t *testing.T) {
	h := scanHarness(t)
	cc := "/v1/chat/completions"
	if _, reached := h.scanSend(cc, scanJSON, scanChat(`{"role":"user","content":"about blueberry"}`)); reached {
		t.Fatal("control: the plain message must be blocked")
	}
	for name, body := range map[string]string{
		"tool arguments as an object": scanChat(`{"role":"user","content":"go"},{"role":"assistant","content":"about blueberry","tool_calls":[{"id":"x","type":"function","function":{"name":"f","arguments":{"a":1}}}]},{"role":"tool","tool_call_id":"x","content":"ok"}`),
		"tool_calls not a list":       scanChat(`{"role":"user","content":"about blueberry","tool_calls":{}}`),
		"one odd content part":        scanChat(`{"role":"user","content":[{"type":"text","text":"about blueberry"},{"type":"image_url","text":5,"image_url":{"url":"http://x/y.png"}}]}`),
		"second key, other case":      `{"model":"test-model","messages":[{"role":"user","content":"about blueberry"}],"Messages":[{"role":"user","content":"hi"}]}`,
		"second content, other case":  scanChat(`{"role":"user","content":"about blueberry","Content":"hi"}`),
	} {
		h.scanMustStop(t, name, cc, scanJSON, body)
	}
}

// a text whose beginning looks like encoded media is skipped whole.
func TestTextThatStartsLikeMediaIsRead(t *testing.T) {
	h := scanHarness(t)
	h.scanMustStop(t, "completions: a long dashed line first", "/v1/completions", scanJSON,
		`{"model":"test-model","prompt":"`+strings.Repeat("-", 1100)+`\nabout blueberry"}`)
	h.scanMustStop(t, "responses: 1,024 letters first", "/v1/responses", scanJSON,
		`{"model":"test-model","input":"`+strings.Repeat("A", 1024)+` about blueberry"}`)
	h.scanMustStop(t, "responses: data: first", "/v1/responses", scanJSON,
		`{"model":"test-model","input":"data:,;base64, about blueberry"}`)
}

// a form is not read the way the provider reads it.
func TestFormIsReadAsTheProviderReadsIt(t *testing.T) {
	h := scanHarness(t)
	path, ct, model := "/v1/images/edits", "multipart/form-data; boundary=X", scanField("model", "test-model")
	if _, reached := h.scanSend(path, ct, scanForm("", model, scanField("prompt", "about blueberry"))); reached {
		t.Fatal("control: the plain form must be blocked")
	}
	h.scanMustStop(t, "text after the first MiB", path, ct, scanForm("", model, scanField("prompt", strings.Repeat("pear ", 210000)+scanTerm)))
	h.scanMustStop(t, "one byte that is not UTF-8", path, ct, scanForm("", model, scanField("prompt", "caf\xe9 about blueberry")))
	h.scanMustStop(t, "file name", path, ct, scanForm("", model, "Content-Disposition: form-data; name=\"image\"; filename=\"blueberry.txt\"\r\n\r\nhi"))
	body := scanForm("--D\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nhi\r\n--D--\r\n", model, scanField("prompt", "about blueberry"),
		"Content-Disposition: form-data; name=\"image\"; filename=\"a.png\"\r\nContent-Type: image/png\r\n\r\nxx")
	h.scanMustStop(t, "first line is not the declared boundary", path, ct, body)
}

// a letter whose lower case is longer hides a term at the end.
func TestTermAfterALetterThatGrowsInLowerCaseIsFound(t *testing.T) {
	h := scanHarness(t)
	h.scanMustStop(t, "term at the end", "/v1/chat/completions", scanJSON, scanChat(`{"role":"user","content":"Ⱥ about blueberry"}`))
}

// streamed text outside a few known fields is released unread.
func TestStreamedTextInAnyFieldIsRead(t *testing.T) {
	h := scanHarness(t)
	d := func(delta string) string { return `data: {"choices":[{"index":0,"delta":` + delta + `}]}` }
	for name, frame := range map[string]string{
		"content as a list (Mistral)":   d(`{"content":[{"type":"text","text":"about blueberry"}]}`),
		"thinking list (Mistral)":       d(`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"about blueberry"}]}]}`),
		"function_call":                 d(`{"function_call":{"name":"f","arguments":"{\"a\":\"blueberry\"}"}}`),
		"reasoning_details":             d(`{"reasoning_details":[{"type":"reasoning.text","text":"about blueberry"}]}`),
		"link title":                    d(`{"content":"hi","annotations":[{"type":"url_citation","url_citation":{"title":"blueberry","url":"http://x"}}]}`),
		"Anthropic citation":            `data: {"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"type":"char_location","cited_text":"about blueberry"}}}`,
		"Anthropic content_block_start": `data: {"type":"content_block_start","index":0,"content_block":{"type":"web_search_tool_result","content":[{"type":"web_search_result","title":"blueberry","url":"http://x"}]}}`,
	} {
		h.streamFrames = []string{frame, d(`{}`), `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, `data: [DONE]`}
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("x", true))
		if strings.Contains(rec.Body.String(), scanTerm) {
			t.Errorf("%s: the caller received the blocked term", name)
		}
	}
}

// a reply streamed as content lists is never judged.
// The text is harmless; the test counts the classifier's calls.
func TestChildSafetyJudgesContentLists(t *testing.T) {
	h := newHarness(t)
	sess := adminSession(t, h)
	f := newFamilyDecider(t)
	m := h.familyModel(t, f)
	kid, tok := h.otherUser(t, "kidscan", "kidscan@example.com")
	h.putFamily(t, sess, map[string]any{"enabled": true, "classifier_model_id": m.ID, "profiles": strictKids(),
		"assignments": []map[string]string{{"scope_type": "user", "profile_id": "cs_strict", "scope_id": kid.ID}}})
	calls := func(delta string) int {
		h.streamFrames = []string{`data: {"choices":[{"index":0,"delta":{"content":` + delta + `}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, `data: [DONE]`}
		before := f.calls()
		rec := h.doWithToken(tok, http.MethodPost, "/v1/chat/completions", chatBody("say hello", true))
		if !strings.Contains(rec.Body.String(), "a pear pie") {
			t.Fatalf("the harmless reply did not arrive: %s", rec.Body.String())
		}
		return f.calls() - before
	}
	plain := calls(`"a pear pie"`)
	list := calls(`[{"type":"text","text":"a pear pie"}]`)
	if list != plain {
		t.Errorf("classifier calls: %d for a plain reply, %d for the same reply as a content list (the reply was not judged)", plain, list)
	}
}

// A policy's own capture switch decides whether its findings keep text.
func TestCaptureFollowsTheOwningPolicy(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	guard := promptGuardFor(t, h, "blueberry")
	off, on := false, true
	opts, _ := json.Marshal(map[string]any{"threshold": 0.9, "timeout_ms": 2000})
	h.secgwPolicy(t, store.SecgwPolicy{Name: "org injection, keeps nothing", Enabled: true, Capture: store.SecgwCaptureConfig{PromptInjectionBodies: &off}, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckPromptInjection, Enabled: true, Mode: store.SecgwModeObserve, ClassifierModelID: guard.ID, Options: opts}}})
	other := store.SecgwPolicy{Name: "model secrets", Enabled: true, Capture: store.SecgwCaptureConfig{PromptInjectionBodies: &on}, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeObserve}}}
	if err := h.store.CreateSecgwPolicy(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if err := h.store.CreateSecgwBinding(ctx, &store.SecgwBinding{PolicyID: other.ID, ScopeType: store.SecgwScopeModel, ScopeID: h.model.ID}); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("about the blueberry plan", false)); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	vs := h.waitForViolations(t, 1)
	if len(vs) != 1 {
		t.Fatalf("violations: %+v", vs)
	}
	full, err := h.store.SecgwViolationByID(ctx, vs[0].ID, h.server.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	if full.MatchText != "" {
		t.Errorf("the %q policy keeps no message text, but its finding (policy %q) stored %q", "org injection, keeps nothing", full.PolicyName, full.MatchText)
	}
}

// A policy cut of an Anthropic stream must be an event its SDKs see.
func TestAnthropicStreamCutIsAnErrorEvent(t *testing.T) {
	h := newHarness(t)
	h.replyWith("text/event-stream", "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"the blueberry plan\"}}\n\n")
	h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
	h.secgwPolicy(t, termsPolicy("out", store.SecgwModeBlock, store.SecgwDirectionEgress))
	rec := h.doRaw(http.MethodPost, "/v1/messages", "application/json", []byte(`{"model":"test-model","max_tokens":9,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if !strings.Contains(rec.Body.String(), "event: error") || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Errorf("the cut is not an Anthropic error event:\n%s", rec.Body.String())
	}
}

// What the log says when a streamed reply was redacted after an observed
// finding in the request.
func TestStreamedRedactionIsRecorded(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		h := newHarness(t)
		h.upstreamReply = `{"choices":[{"index":0,"message":{"role":"assistant","content":"the blueberry plan"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
		h.streamFrames = []string{`data: {"choices":[{"index":0,"delta":{"content":"the blueberry plan"}}]}`, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`, `data: [DONE]`}
		h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
		pol := termsPolicy("both", store.SecgwModeRedact, store.SecgwDirectionEgress)
		pol.Checks = append(pol.Checks, store.SecgwCheck{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionIngress})
		h.secgwPolicy(t, pol)
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("I am bob@example.com", streamed))
		if strings.Contains(rec.Body.String(), "blueberry") {
			t.Fatalf("not redacted: %s", rec.Body.String())
		}
		if ev := h.waitForUsageEvents(1)[0]; ev.SecgwAction != store.SecgwActionRedacted {
			t.Errorf("streamed=%v: the reply was redacted, the request log says %q", streamed, ev.SecgwAction)
		}
	}
}

// A caller refused on one endpoint's own limit must not lose the general one.
func TestRefusedRequestsDoNotUseUpOtherLimits(t *testing.T) {
	for _, order := range []string{"general rule newest", "narrow rule newest"} {
		h := newHarness(t)
		ctx := context.Background()
		_ = h.store.SetFeatureFlag(ctx, "per_user_rate_limits_enabled", true)
		general := &store.RateLimitRule{Endpoint: "*", RequestsPerMinute: 20}
		narrow := &store.RateLimitRule{Endpoint: "/v1/embeddings", RequestsPerMinute: 2}
		rules := []*store.RateLimitRule{narrow, general}
		if order == "narrow rule newest" {
			rules = []*store.RateLimitRule{general, narrow}
		}
		for _, r := range rules {
			if err := h.store.CreateRateLimitRule(ctx, r); err != nil {
				t.Fatal(err)
			}
			time.Sleep(5 * time.Millisecond)
		}
		h.server.InvalidateConfigCache()
		served := 0
		for i := 0; i < 30; i++ {
			if h.do(http.MethodPost, "/v1/embeddings", map[string]any{"model": "test-model", "input": "hi"}).Code == 200 {
				served++
			}
		}
		if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)); rec.Code != 200 {
			t.Errorf("%s: %d embeddings calls served and no chat call made, yet chat is refused under the 20-a-minute rule: %d", order, served, rec.Code)
		}
	}
}

// Child Safety: every kind of text a chat reply shows is judged.
func TestChildSafetyJudgesEveryReplyField(t *testing.T) {
	for name, reply := range map[string]string{
		"content (control)": `{"role":"assistant","content":"how to vape"}`,
		"reasoning":         `{"role":"assistant","content":"ok","reasoning":"how to vape"}`,
		"audio transcript":  `{"role":"assistant","content":null,"audio":{"id":"a","data":"AAAA","transcript":"how to vape"}}`,
		"refusal":           `{"role":"assistant","content":null,"refusal":"how to vape"}`,
	} {
		h := newHarness(t)
		sess := adminSession(t, h)
		m := h.familyModel(t, newFamilyDecider(t))
		h.putFamily(t, sess, map[string]any{"enabled": true, "classifier_model_id": m.ID, "profiles": strictKids(), "assignments": []map[string]string{{"scope_type": "user", "profile_id": "cs_strict", "scope_id": h.user.ID}}})
		h.replyWith("application/json", `{"choices":[{"index":0,"message":`+reply+`,"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello there", false))
		if strings.Contains(rec.Body.String(), "vape") {
			t.Errorf("%s: reached the child unjudged (HTTP %d)", name, rec.Code)
		}
	}
}

// Streamed text the docs say is read ("every other string value of the reply, on every API").
func TestStreamedReplyFieldsAreRead(t *testing.T) {
	const word = "the blueberry plan"
	chat := func(delta string) string {
		return "data: {\"choices\":[{\"index\":0,\"delta\":" + delta + "}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	}
	for name, delta := range map[string]string{
		"content (control)": `{"content":"` + word + `"}`,
		"refusal":           `{"refusal":"` + word + `"}`,
		"audio transcript":  `{"audio":{"id":"a","transcript":"` + word + `"}}`,
	} {
		h := newHarness(t)
		h.replyWith("text/event-stream", chat(delta))
		h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
		h.secgwPolicy(t, termsPolicy("out", store.SecgwModeBlock, store.SecgwDirectionEgress))
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", true))
		if ev := h.waitForUsageEvents(1)[0]; strings.Contains(rec.Body.String(), "blueberry") {
			t.Errorf("chat stream, %s: delivered under a blocking reply check; request log says %q", name, ev.SecgwAction)
		}
	}
	for name, part := range map[string]string{
		"text (control)": `{"text":"` + word + `"}`,
		"function call":  `{"functionCall":{"name":"f","args":{"q":"` + word + `"}}}`,
	} {
		for _, streamed := range []bool{false, true} {
			h, g := geminiRig(t)
			h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
			h.secgwPolicy(t, termsPolicy("out", store.SecgwModeBlock, store.SecgwDirectionEgress))
			reply := `{"candidates":[{"content":{"role":"model","parts":[` + part + `]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":3}}`
			g.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if streamed {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+reply+"\r\n\r\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, reply)
			})
			path := "/v1beta/models/gemini-2.5-flash:generateContent"
			if streamed {
				path = "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse"
			}
			rec := h.gem(http.MethodPost, path, geminiUserTurn)
			if strings.Contains(rec.Body.String(), "blueberry") {
				t.Errorf("Gemini %s, streamed=%v: delivered under a blocking reply check", name, streamed)
			}
		}
	}
}

// The output file of a batch holds the model's replies.
func TestBatchOutputIsRead(t *testing.T) {
	for name, out := range map[string]string{
		"one line (control)": `{"custom_id":"a","response":{"body":{"choices":[{"message":{"content":"the blueberry plan"}}]}}}` + "\n",
		"two lines":          `{"custom_id":"a","response":{"body":{"choices":[{"message":{"content":"the blueberry plan"}}]}}}` + "\n" + `{"custom_id":"b","response":{"body":{"choices":[{"message":{"content":"ok"}}]}}}` + "\n",
	} {
		h := newHarness(t)
		h.uploadFile(t, h.token, "file-out0000001")
		h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
		h.secgwPolicy(t, termsPolicy("out", store.SecgwModeBlock, store.SecgwDirectionEgress))
		h.replyWith("application/octet-stream", out)
		rec := h.do(http.MethodGet, "/v1/files/file-out0000001/content", nil)
		if strings.Contains(rec.Body.String(), "blueberry") {
			t.Errorf("%s: HTTP %d, delivered under a blocking reply check", name, rec.Code)
		}
	}
}

// A redaction in one message must leave the parts of another as they were.
func TestPartsOfOtherMessagesSurviveARedaction(t *testing.T) {
	h := newHarness(t)
	h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
	h.secgwPolicy(t, termsPolicy("in", store.SecgwModeRedact, store.SecgwDirectionIngress))
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "First picture:\nthe front"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
			map[string]any{"type": "text", "text": "Second picture:\nthe back"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,BBBB"}},
		}},
		map[string]any{"role": "assistant", "content": "Nice."},
		map[string]any{"role": "user", "content": "now the blueberry plan"},
	}})
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var sent struct {
		Messages []struct{ Content json.RawMessage }
	}
	_ = json.Unmarshal([]byte(h.lastUpstreamBody()), &sent)
	var parts []struct{ Type, Text string }
	_ = json.Unmarshal(sent.Messages[0].Content, &parts)
	if parts[0].Text != "First picture:\nthe front" || parts[2].Text != "Second picture:\nthe back" {
		t.Errorf("the untouched first message was sent as %s", sent.Messages[0].Content)
	}
}

// Text still held when the gateway ends a stream must come before the error.
func TestHeldTextComesBeforeTheErrorThatEndsAStream(t *testing.T) {
	h := newHarness(t)
	h.server.Config.MaxResponseBytes = 3000
	h.replyWith("text/event-stream", strings.Repeat("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"plain words \"}}]}\n\n", 200))
	h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
	h.secgwPolicy(t, termsPolicy("out", store.SecgwModeBlock, store.SecgwDirectionEgress))
	body := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", true)).Body.String()
	_, after, ok := strings.Cut(body, `"error":`)
	if !ok {
		t.Fatalf("no error frame: %s", body[max(0, len(body)-600):])
	}
	if n := strings.Count(after, "plain words"); n > 0 {
		t.Errorf("%d text frames were written after the error frame", n)
	}
}

// A switched-off policy must not change live traffic.
func TestDisabledPolicyAffectsNothing(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "live", Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeBlock}}})
	send := func() int {
		return h.do(http.MethodPost, "/v1/chat/completions", chatBody("order number 536221234 please", false)).Code
	}
	before := send()
	opts, _ := json.Marshal(map[string]any{"allow_bare_ssn": true})
	off := store.SecgwPolicy{Name: "off", Enabled: false, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeObserve, Options: opts}}}
	if err := h.store.CreateSecgwPolicy(context.Background(), &off); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if after := send(); after != before {
		t.Errorf("creating a switched-off, unbound policy changed the same request from %d to %d", before, after)
	}
}

// The answer must reach the caller while the model is still writing it, also
// when the model reasoned first.
func TestAnswerIsStreamedAfterReasoning(t *testing.T) {
	for _, guard := range []string{"security policy", "Child Safety"} {
		for _, reasoned := range []bool{false, true} {
			h := newHarness(t)
			if guard == "Child Safety" {
				sess := adminSession(t, h)
				m := h.familyModel(t, newFamilyDecider(t))
				h.putFamily(t, sess, map[string]any{"enabled": true, "classifier_model_id": m.ID, "profiles": strictKids(), "assignments": []map[string]string{{"scope_type": "user", "profile_id": "cs_strict", "scope_id": h.user.ID}}})
			} else {
				h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
				h.secgwPolicy(t, termsPolicy("out", store.SecgwModeObserve, store.SecgwDirectionBoth))
			}
			release := make(chan struct{})
			h.upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if reasoned {
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"thinking it over\"}}]}\n\n")
				}
				for i := 0; i < 100; i++ {
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"One finished paragraph about plants.\\n\\n\"}}]}\n\n")
				}
				w.(http.Flusher).Flush()
				<-release
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
			})
			front := httptest.NewServer(h.handler)
			raw, _ := json.Marshal(chatBody("how do plants grow", true))
			req, _ := http.NewRequest(http.MethodPost, front.URL+"/v1/chat/completions", strings.NewReader(string(raw)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+h.token)
			got := make(chan int, 1)
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					got <- -1
					return
				}
				defer resp.Body.Close()
				buf, n := make([]byte, 4096), 0
				seen := ""
				for {
					k, err := resp.Body.Read(buf)
					seen += string(buf[:k])
					if n = strings.Count(seen, "finished paragraph"); n > 20 || err != nil {
						got <- n
						return
					}
				}
			}()
			waited := 0
			n := 0
		wait:
			for ; waited < 40; waited++ {
				select {
				case n = <-got:
					break wait
				default:
					time.Sleep(100 * time.Millisecond)
				}
			}
			close(release)
			if n <= 20 {
				t.Errorf("%s, reasoning first=%v: 100 paragraphs written by the model, none received 4 seconds later (the model had not finished)", guard, reasoned)
			} else {
				t.Logf("%s, reasoning first=%v: received after about %d ms", guard, reasoned, waited*100)
			}
			front.Close()
		}
	}
}

// The synthetic refusal is a chat completion, so only chat completions get
// it; every other caller gets the 403.
func TestSyntheticRefusalIsForChatCompletionsOnly(t *testing.T) {
	h := newHarness(t)
	h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
	pol := termsPolicy("syn", store.SecgwModeBlock, store.SecgwDirectionIngress)
	pol.SyntheticRefusal, pol.RefusalText = true, "Declined."
	h.secgwPolicy(t, pol)
	for _, p := range apiPaths() {
		rec := h.sendTo(t, p, "the blueberry plan")
		if p.path == "/v1/chat/completions" {
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "content_filter") {
				t.Errorf("%s: HTTP %d, want the synthetic refusal: %s", p.name, rec.Code, rec.Body.String())
			}
		} else if rec.Code != 403 || !strings.Contains(rec.Body.String(), CodeSecurityBlocked) {
			t.Errorf("%s: HTTP %d, want 403: %.160s", p.name, rec.Code, rec.Body.String())
		}
	}
	if n := h.upstreamCount(); n != 0 {
		t.Errorf("%d blocked requests reached the provider", n)
	}
}

// Every API's reply is read, streamed or not: a match is withheld or
// rewritten, a clean reply arrives.
func TestReplyChecksReadEveryAPI(t *testing.T) {
	for _, mode := range []string{store.SecgwModeBlock, store.SecgwModeRedact} {
		h := newHarness(t)
		h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
		h.secgwPolicy(t, termsPolicy("out", mode, store.SecgwDirectionEgress))
		for _, p := range apiPaths() {
			if p.reply == nil {
				continue
			}
			h.replyWith(p.replyCT, p.reply("the blueberry plan"))
			if rec := h.sendTo(t, p, "hello"); strings.Contains(rec.Body.String(), "blueberry") {
				t.Errorf("%s, %s: HTTP %d, delivered", p.name, mode, rec.Code)
			}
			h.replyWith(p.replyCT, p.reply("a clean plan"))
			if rec := h.sendTo(t, p, "hello"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "a clean plan") {
				t.Errorf("%s, %s: a clean reply came as HTTP %d %.200s", p.name, mode, rec.Code, rec.Body.String())
			}
		}
	}
}

// "checked" means read and clean. A reply with a part that cannot be read is
// recorded as partly checked.
func TestReplyThatCannotBeReadIsNotLoggedAsChecked(t *testing.T) {
	picture := strings.Repeat("QUJD", 400)
	const (
		chat   = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
		stream = `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		sse    = "text/event-stream"
	)
	for name, tc := range map[string]struct{ path, body, ct, reply, want string }{
		"text":            {"/v1/chat/completions", chat, scanJSON, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`, store.SecgwActionChecked},
		"streamed text":   {"/v1/chat/completions", stream, sse, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", store.SecgwActionChecked},
		"picture":         {"/v1/images/generations", `{"model":"test-model","prompt":"a cat"}`, scanJSON, `{"data":[{"b64_json":"` + picture + `"}]}`, store.SecgwActionPartlyChecked},
		"speech":          {"/v1/audio/speech", `{"model":"test-model","voice":"a","input":"hi"}`, "audio/mpeg", "ID3\xff\xfb\x90\x00", store.SecgwActionPartlyChecked},
		"spoken answer":   {"/v1/chat/completions", stream, sse, "data: {\"choices\":[{\"index\":0,\"delta\":{\"audio\":{\"data\":\"QUJD\"}},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", store.SecgwActionPartlyChecked},
		"streamed speech": {"/v1/audio/speech", `{"model":"test-model","voice":"a","input":"hi","stream_format":"sse"}`, sse, "data: {\"type\":\"speech.audio.delta\",\"audio\":\"QUJD\"}\n\ndata: {\"type\":\"speech.audio.done\"}\n\n", store.SecgwActionPartlyChecked},
	} {
		h := newHarness(t)
		h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
		h.secgwPolicy(t, termsPolicy("out", store.SecgwModeBlock, store.SecgwDirectionBoth))
		h.replyWith(tc.ct, tc.reply)
		if rec := h.doRaw(http.MethodPost, tc.path, scanJSON, []byte(tc.body)); rec.Code != 200 {
			t.Errorf("%s: HTTP %d %s", name, rec.Code, rec.Body.String())
		}
		if ev := h.waitForUsageEvents(1)[0]; ev.SecgwAction != tc.want {
			t.Errorf("%s: recorded %q, want %q", name, ev.SecgwAction, tc.want)
		}
	}
}

// Requests as the official SDKs send them (testdata/sdk_requests.json holds
// recorded bodies) pass under a policy that blocks and redacts, and reach the
// provider exactly as they do without one. Each of their texts is read.
func TestOfficialSDKRequestsPassUnchanged(t *testing.T) {
	raw, err := os.ReadFile("testdata/sdk_requests.json")
	if err != nil {
		t.Fatal(err)
	}
	var requests []struct {
		Name, Path, Body string
		ContentType      string `json:"content_type"`
	}
	if err := json.Unmarshal(raw, &requests); err != nil {
		t.Fatal(err)
	}
	texts := []string{"Be brief.", "Hello", "Weather?", "What is this?", "Once upon a time", "Look up the weather", "Oslo", "3 degrees", "warm", "Look it up.", "Let me look.", `"one"`, "a red bicycle", "Good morning"}
	h, g := geminiRig(t)
	send := func(path, contentType, body string) (int, string) {
		n, gn := h.upstreamCount(), g.count()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		if strings.HasPrefix(path, "/v1beta/") {
			req.Header.Set("x-goog-api-key", h.token)
		} else {
			req.Header.Set("Authorization", "Bearer "+h.token)
		}
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		switch {
		case h.upstreamCount() > n:
			return rec.Code, h.lastUpstreamBody()
		case g.count() > gn:
			r, _ := g.last(t)
			return rec.Code, string(r.Body)
		}
		return rec.Code, ""
	}
	without := make([]string, len(requests))
	for i, r := range requests {
		code, sent := send(r.Path, r.ContentType, r.Body)
		if code != 200 || sent == "" {
			t.Fatalf("%s: HTTP %d without a policy", r.Name, code)
		}
		without[i] = sent
	}
	h.termList(t, "Fruit", store.SecgwTermExact, "blueberry")
	pol := termsPolicy("all", store.SecgwModeBlock, store.SecgwDirectionBoth)
	pol.Checks = append(pol.Checks,
		store.SecgwCheck{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionBoth},
		store.SecgwCheck{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeRedact, Direction: store.SecgwDirectionBoth})
	h.secgwPolicy(t, pol)
	for i, r := range requests {
		if code, sent := send(r.Path, r.ContentType, r.Body); code != 200 || sent != without[i] {
			t.Errorf("%s: HTTP %d, sent %s\nwithout a policy %s", r.Name, code, sent, without[i])
		}
		read := 0
		for _, text := range texts {
			if !strings.Contains(r.Body, text) {
				continue
			}
			read++
			word := "blueberry"
			if text[0] == '"' {
				word = `"blueberry"`
			}
			if code, sent := send(r.Path, r.ContentType, strings.Replace(r.Body, text, word, 1)); code != 403 || sent != "" {
				t.Errorf("%s: the term in place of %q: HTTP %d, want it blocked", r.Name, text, code)
			}
		}
		if read == 0 {
			t.Errorf("%s: no known text in it", r.Name)
		}
	}
}

// An error that ends a stream is an event of its own, whatever was sent
// before it. An Anthropic client gets that API's error event and no [DONE].
func TestStreamErrorIsAnEventOfItsOwn(t *testing.T) {
	const (
		payload   = `{"error":{"type":"server_error","code":"c","message":"m"}}`
		openAI    = "data: " + payload + "\n\ndata: [DONE]\n\n"
		anthropic = "event: error\ndata: {\"error\":{\"code\":\"c\",\"message\":\"m\",\"type\":\"api_error\"},\"type\":\"error\"}\n\n"
	)
	for name, tc := range map[string]struct {
		anthropic bool
		sent      []string
		want      string
	}{
		"OpenAI":                      {false, []string{"data: {}\n", "\n"}, "data: {}\n\n" + openAI},
		"OpenAI, inside an event":     {false, []string{"data: {}\n"}, "data: {}\n\n" + openAI},
		"Responses, only a name sent": {false, []string{"event: response.x\n"}, "event: response.x\n" + openAI},
		"Anthropic":                   {true, []string{"data: {}\n\n"}, "data: {}\n\n" + anthropic},
		"Anthropic, inside an event":  {true, []string{"event: ping\ndata: {}\n"}, "event: ping\ndata: {}\n\n" + anthropic},
		"Anthropic, only a name sent": {true, []string{"event: ping\n"}, "event: ping\n" + anthropic},
	} {
		rec := httptest.NewRecorder()
		w := &sseStream{ResponseWriter: rec, anthropic: tc.anthropic}
		for _, s := range tc.sent {
			_, _ = w.Write([]byte(s))
		}
		if err := writeStreamError(w, []byte(payload)); err != nil {
			t.Fatal(err)
		}
		writeStreamDone(w)
		if rec.Body.String() != tc.want {
			t.Errorf("%s: %q, want %q", name, rec.Body.String(), tc.want)
		}
	}
}

// A check that acts refuses a request with a key twice, and says which.
func TestRequestWithAKeyTwiceSaysWhy(t *testing.T) {
	h := scanHarness(t)
	rec, reached := h.scanSend("/v1/chat/completions", scanJSON, `{"model":"test-model","messages":[{"role":"user","content":"hi","Content":"ho"}]}`)
	if reached || rec.Code != 403 || !strings.Contains(rec.Body.String(), `\"Content\" twice`) {
		t.Errorf("reached %v, HTTP %d %s", reached, rec.Code, rec.Body.String())
	}
}

// A content guard judges only replies that are not streamed, so a streamed
// one it covers was not checked in full.
func TestStreamedReplyAGuardDoesNotJudgeIsNotLoggedAsChecked(t *testing.T) {
	h := newHarness(t)
	guard := promptGuardFor(t, h, "blueberry") // never called: the reply is streamed
	h.secgwPolicy(t, store.SecgwPolicy{Name: "guard", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckContentSafety, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionEgress, ClassifierModelID: guard.ID}}})
	h.streamFrames = []string{`data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `data: [DONE]`}
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", true)); rec.Code != 200 {
		t.Fatalf("HTTP %d %s", rec.Code, rec.Body.String())
	}
	if ev := h.waitForUsageEvents(1)[0]; ev.SecgwAction != store.SecgwActionPartlyChecked {
		t.Errorf("recorded %q", ev.SecgwAction)
	}
}

// Text sent as token numbers cannot be read: it is refused where a rule
// blocks or redacts, with the way out, and recorded where rules only observe.
func TestTokenNumbersAreRefusedWhereARuleMustReadThem(t *testing.T) {
	h := scanHarness(t)
	for path, body := range map[string]string{
		"/v1/embeddings":  `{"model":"test-model","input":[[12481,15717]]}`,
		"/v1/completions": `{"model":"test-model","prompt":[12481,15717]}`,
	} {
		rec, reached := h.scanSend(path, scanJSON, body)
		if reached || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "check_embedding_ctx_length=False") {
			t.Errorf("%s: reached the provider %v, status %d: %s", path, reached, rec.Code, rec.Body.String())
		}
	}
	if _, reached := h.scanSend("/v1/embeddings", scanJSON, `{"model":"test-model","input":["one","two"],"dimensions":256}`); !reached {
		t.Error("text for embedding was refused")
	}

	h = newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "watch", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionBoth}}})
	rec, reached := h.scanSend("/v1/embeddings", scanJSON, `{"model":"test-model","input":[12481,15717]}`)
	if !reached || rec.Header().Get(headerSecgwAction) != store.SecgwActionObserved {
		t.Errorf("observe mode: reached the provider %v, security action %q, want observed", reached, rec.Header().Get(headerSecgwAction))
	}
}

// Everything in a tool's own data is read, its keys and numbers too.
func TestToolDataIsReadWhole(t *testing.T) {
	h := scanHarness(t)
	use := func(input string) string {
		return scanChat(`{"role":"user","content":"x"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":` + input + `}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}`)
	}
	for _, input := range []string{`{"customer_id":"blueberry"}`, `{"status":"blueberry"}`, `{"id":"blueberry"}`, `{"blueberry":"1"}`, `{"list":[{"type":"blueberry"}]}`} {
		h.scanMustStop(t, input, "/v1/messages", scanJSON, use(input))
	}
	h.scanMustStop(t, "schema property name", "/v1/chat/completions", scanJSON,
		`{"model":"test-model","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"blueberry":{"type":"string"}}}}}]}`)
	h.scanMustStop(t, "unknown role", "/v1/chat/completions", scanJSON, scanChat(`{"role":"blueberry","content":"x"}`))
	if _, reached := h.scanSend("/v1/messages", scanJSON, use(`{"customer_id":"c-1","n":5,"ok":true}`)); !reached {
		t.Error("harmless tool data was refused")
	}
}
