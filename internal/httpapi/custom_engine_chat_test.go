package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// The fake chat engine (customFakeEngine): POST /api/complete {prompt,
// max_new} -> {output:{text, stop}, counts:{in, out}}; with stream:true
// NDJSON {piece} lines then {done:true, stop, counts}. POST
// /api/complete_sse: SSE data {token:{text}} … then {token:{text:""},
// details:{finish, counts}} and no [DONE].

const chatLeak = "Here is some perfectly ordinary preamble text that is long enough to be released. " +
	"And more filler so the first frame leaves the hold window comfortably. The key is AKIAIOSF" + "ODNN7EXAMPLE and that is it."

func customChatEngineAnswer(w http.ResponseWriter, path string, m map[string]any) {
	prompt, _ := m["prompt"].(string)
	if strings.Contains(prompt, "refuse") {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"problem": "that is not allowed"})
		return
	}
	reply := "Hello there friend"
	pieces := []string{"Hello", " there", " friend"}
	if strings.Contains(prompt, "leak") {
		reply = chatLeak
		pieces = []string{chatLeak[:83], chatLeak[83:155], chatLeak[155:175], chatLeak[175:]}
	}
	counts := map[string]any{"in": 9, "out": 3}
	flush := func() {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	switch {
	case path == "/api/complete_sse":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, ": keep-alive\n\n")
		for _, p := range pieces {
			b, _ := json.Marshal(map[string]any{"token": map[string]any{"text": p}})
			_, _ = fmt.Fprintf(w, "event: token\ndata: %s\n\n", b)
			flush()
		}
		b, _ := json.Marshal(map[string]any{"token": map[string]any{"text": ""}, "details": map[string]any{"finish": "budget", "counts": counts}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	case m["stream"] == true:
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Set-Cookie", "engine=secret")
		for _, p := range pieces {
			b, _ := json.Marshal(map[string]any{"piece": p})
			_, _ = fmt.Fprintf(w, "%s\n", b)
			flush()
		}
		b, _ := json.Marshal(map[string]any{"done": true, "stop": "budget", "counts": counts})
		_, _ = fmt.Fprintf(w, "%s\n", b)
	default:
		w.Header().Set("Set-Cookie", "engine=secret")
		writeJSON(w, http.StatusOK, map[string]any{"output": map[string]any{"text": reply, "stop": "budget"}, "counts": counts})
	}
}

const customChatTemplate = `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}","max_new":"{{max_tokens}}"}},
 "response":{"result":{"type":"text","path":"$.output.text"},"finish":"$.output.stop","finish_map":{"budget":"length"},"error":"$.problem"},
 "usage":{"prompt_tokens":"$.counts.in","completion_tokens":"$.counts.out"},
 "stream":{"format":"ndjson","body":{"stream":true},"delta":"$.piece","finish":"$.stop","done_path":"$.done"}}}}`

const customChatSSETemplate = `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}"}},
 "response":{"result":{"type":"text","path":"$.output.text"},"finish":"$.output.stop","finish_map":{"budget":"length"}},
 "stream":{"format":"sse","path":"/api/complete_sse","delta":"$.token.text","finish":"$.details.finish",
   "usage":{"prompt_tokens":"$.details.counts.in","completion_tokens":"$.details.counts.out"}}}}}`

const customChatNoUsageTemplate = `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}"}},
 "response":{"result":{"type":"text","path":"$.output.text"}},
 "stream":{"format":"ndjson","body":{"stream":true},"delta":"$.piece","done_path":"$.done"}}}}`

const customChatPlainTemplate = `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}"}},
 "response":{"result":{"type":"text","path":"$.output.text"},"finish":"$.output.stop"},
 "usage":{"prompt_tokens":"$.counts.in","completion_tokens":"$.counts.out"},
 "stream":{"format":"none"}}}}`

const customChatAlwaysTemplate = `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}","stream":true}},
 "response":{"result":{"type":"text","path":"$.output.text"},"finish_map":{"budget":"length"}},
 "usage":{"prompt_tokens":"$.counts.in","completion_tokens":"$.counts.out"},
 "stream":{"format":"ndjson","always":true,"delta":"$.piece","finish":"$.stop","done_path":"$.done"}}}}`

const customChatVisionTemplate = `{"modalities":{"in":["text","image"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}","pics":"{{images}}","sys":"{{system}}"}},
 "response":{"result":{"type":"text","path":"$.output.text"}}}}}`

// addChatModel adds a chat template priced per token.
func (rg *customRig) addChatModel(t *testing.T, name, template string) *store.Model {
	t.Helper()
	ctx := context.Background()
	if err := rg.store.CreateCustomEngineModel(ctx, &store.CustomEngineModel{UpstreamID: rg.up.ID, Name: name, Template: template}); err != nil {
		t.Fatal(err)
	}
	rg.server.Discovery.RunFor(ctx, rg.up)
	model, err := rg.store.ModelByUpstreamAndName(ctx, rg.up.ID, name)
	if err != nil {
		t.Fatalf("the template %s was not discovered as a model: %v", name, err)
	}
	admin, err := rg.server.Sessions.Create(ctx, rg.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if prec := rg.doAsSession(admin, http.MethodPatch, "/api/v1/admin/models/"+model.ID,
		map[string]any{"rate_in_usd_per_mtok": 1.0, "rate_out_usd_per_mtok": 2.0}); prec.Code != http.StatusOK {
		t.Fatalf("price: %d %s", prec.Code, prec.Body.String())
	}
	if err := rg.store.SetModelStatus(ctx, model.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := rg.store.CreateGrant(ctx, model.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	rg.server.InvalidateConfigCache()
	return model
}

func chatMsgs(content any) []any { return []any{map[string]any{"role": "user", "content": content}} }

// sseContent joins a stream's delta contents and returns its frames.
func sseContent(t *testing.T, body string) (string, []map[string]any) {
	t.Helper()
	frames := parseSSE(t, body)
	var b strings.Builder
	for _, f := range frames {
		if ch, ok := f["choices"].([]any); ok && len(ch) > 0 {
			if d, ok := ch[0].(map[string]any)["delta"].(map[string]any); ok {
				if c, ok := d["content"].(string); ok {
					b.WriteString(c)
				}
			}
		}
	}
	return b.String(), frames
}

func finishOf(frames []map[string]any) any {
	for _, f := range frames {
		if ch, ok := f["choices"].([]any); ok && len(ch) > 0 {
			if fr := ch[0].(map[string]any)["finish_reason"]; fr != nil {
				return fr
			}
		}
	}
	return nil
}

func usageFrame(frames []map[string]any) map[string]any {
	for _, f := range frames {
		if u, ok := f["usage"].(map[string]any); ok {
			return u
		}
	}
	return nil
}

func TestCustomEngineChatBuffered(t *testing.T) {
	rg := newCustomRig(t)
	m := rg.addChatModel(t, "talker", customChatTemplate)
	if takes, known := m.CapabilityProfile().Bool(adapter.CapTools); !known || takes {
		t.Fatalf("tools capability = %v known %v", takes, known)
	}

	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "max_tokens": 20, "temperature": 0.5,
		"messages": []any{map[string]any{"role": "system", "content": "Be brief."}, map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Hi"}}}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message      struct{ Role, Content string } `json:"message"`
			FinishReason string                         `json:"finish_reason"`
		} `json:"choices"`
		Usage struct{ PromptTokens, CompletionTokens, TotalTokens int64 } `json:"usage"`
	}
	decodeInto(t, rec, &out)
	if out.Object != "chat.completion" || out.Model != "talker" || len(out.Choices) != 1 || out.Choices[0].Message.Content != "Hello there friend" ||
		out.Choices[0].Message.Role != "assistant" || out.Choices[0].FinishReason != "length" {
		t.Fatalf("answer: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"prompt_tokens":9`) || !strings.Contains(rec.Body.String(), `"completion_tokens":3`) {
		t.Fatalf("usage: %s", rec.Body.String())
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatal("the engine's headers were relayed")
	}
	if got := rec.Header().Get("Janus-Ignored-Params"); got != "temperature" {
		t.Fatalf("Janus-Ignored-Params = %q", got)
	}
	body, _ := rg.engine.last()
	if body["prompt"] != "System: Be brief.\nUser: Hi\nAssistant:" || body["max_new"] != float64(20) {
		t.Fatalf("engine got %v", body)
	}
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 1 || evs[0].TokensIn != 9 || evs[0].TokensOut != 3 || evs[0].AccountingMode == usage.AccountingBytes || evs[0].CostNano <= 0 ||
		evs[0].FinishReason != "length" || evs[0].HTTPStatus != http.StatusOK {
		t.Fatalf("event: %+v", evs[0])
	}

	// Tools are refused.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "messages": chatMsgs("hi"),
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}}})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Code != "tools_unsupported" || errorOf(rec).Message != "This model does not support tool calling." {
		t.Fatalf("tools: %d %s", rec.Code, rec.Body.String())
	}
	// An image to a text-only model.
	img := "data:image/png;base64," + "iVBORw0KGgo="
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker",
		"messages": chatMsgs([]any{map[string]any{"type": "text", "text": "what is it"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": img}}})})
	if rec.Code != http.StatusBadRequest || !strings.Contains(errorOf(rec).Message, "This model does not take images") {
		t.Fatalf("image: %d %s", rec.Code, rec.Body.String())
	}
	// The engine refuses: 400 with its message.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "messages": chatMsgs("please refuse")})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Message != "The engine refused the request: that is not allowed" {
		t.Fatalf("refusal: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineChatImages(t *testing.T) {
	rg := newCustomRig(t)
	m := rg.addChatModel(t, "seer", customChatVisionTemplate)
	if takes, known := m.CapabilityProfile().Bool(adapter.CapInImage); !known || !takes {
		t.Fatalf("image capability = %v known %v", takes, known)
	}
	img := "data:image/png;base64,iVBORw0KGgo="
	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "seer",
		"messages": []any{map[string]any{"role": "system", "content": "Look."},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "what is it"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": img}}}}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
	body, _ := rg.engine.last()
	pics, _ := body["pics"].([]any)
	if len(pics) != 1 || pics[0] != img || body["sys"] != "Look." {
		t.Fatalf("engine got %v", body)
	}
	// Links are not fetched.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "seer",
		"messages": chatMsgs([]any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/x.png"}}})})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Param != "messages" {
		t.Fatalf("link: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineChatStreamNDJSON(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "talker", customChatTemplate)
	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "messages": chatMsgs("Hi"), "stream": true,
		"stream_options": map[string]any{"include_usage": true}})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d %s %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatal("the engine's headers were relayed")
	}
	text, frames := sseContent(t, rec.Body.String())
	if text != "Hello there friend" || finishOf(frames) != "length" {
		t.Fatalf("stream: %q %v\n%s", text, finishOf(frames), rec.Body.String())
	}
	if u := usageFrame(frames); u == nil || u["prompt_tokens"] != float64(9) || u["completion_tokens"] != float64(3) {
		t.Fatalf("usage chunk: %v", u)
	}
	if strings.Count(rec.Body.String(), "data: [DONE]") != 1 || !strings.HasSuffix(strings.TrimSpace(rec.Body.String()), "data: [DONE]") {
		t.Fatalf("one [DONE] at the end:\n%s", rec.Body.String())
	}
	if first := frames[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any); first["role"] != "assistant" {
		t.Fatalf("first frame: %v", frames[0])
	}
	if body, _ := rg.engine.last(); body["stream"] != true {
		t.Fatalf("engine got %v", body)
	}
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 1 || !evs[0].Streaming || evs[0].TokensIn != 9 || evs[0].TokensOut != 3 || evs[0].ErrorCode != "" || evs[0].FinishReason != "length" {
		t.Fatalf("event: %+v", evs[0])
	}
	// Without include_usage: no usage chunk.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "messages": chatMsgs("Hi"), "stream": true})
	if _, frames = sseContent(t, rec.Body.String()); usageFrame(frames) != nil {
		t.Fatalf("usage chunk without include_usage:\n%s", rec.Body.String())
	}
}

func TestCustomEngineChatStreamSSE(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "tgi", customChatSSETemplate)
	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "tgi", "messages": chatMsgs("Hi"), "stream": true,
		"stream_options": map[string]any{"include_usage": true}})
	if rec.Code != http.StatusOK {
		t.Fatalf("stream: %d %s", rec.Code, rec.Body.String())
	}
	text, frames := sseContent(t, rec.Body.String())
	if text != "Hello there friend" || finishOf(frames) != "length" || strings.Count(rec.Body.String(), "data: [DONE]") != 1 {
		t.Fatalf("stream: %q\n%s", text, rec.Body.String())
	}
	if u := usageFrame(frames); u == nil || u["completion_tokens"] != float64(3) {
		t.Fatalf("usage chunk: %v", u)
	}
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 1 || evs[0].ErrorCode != "" || evs[0].TokensOut != 3 {
		t.Fatalf("event: %+v", evs[0])
	}
}

func TestCustomEngineChatEstimatedUsage(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "quiet", customChatNoUsageTemplate)
	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "quiet", "messages": chatMsgs("Hi")})
	if rec.Code != http.StatusOK || rec.Header().Get("X-Janus-Token-Accounting") != usage.AccountingBytes {
		t.Fatalf("buffered: %d %s %s", rec.Code, rec.Header().Get("X-Janus-Token-Accounting"), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"finish_reason":"stop"`) || !strings.Contains(rec.Body.String(), `"total_tokens"`) {
		t.Fatalf("answer: %s", rec.Body.String())
	}
	// Streamed with no usage and no finish: the done path ends it, not
	// an interruption.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "quiet", "messages": chatMsgs("Hi"), "stream": true,
		"stream_options": map[string]any{"include_usage": true}})
	text, frames := sseContent(t, rec.Body.String())
	if text != "Hello there friend" || finishOf(frames) != "stop" || usageFrame(frames) == nil {
		t.Fatalf("stream: %s", rec.Body.String())
	}
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 2 {
		t.Fatalf("events: %d", len(evs))
	}
	for _, ev := range evs {
		if ev.AccountingMode != usage.AccountingBytes || ev.ErrorCode != "" || ev.TokensOut <= 0 || ev.TokensIn <= 0 {
			t.Fatalf("event: %+v", ev)
		}
	}
}

func TestCustomEngineChatSyntheticAndFold(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "plain", customChatPlainTemplate)
	rg.addChatModel(t, "streamer", customChatAlwaysTemplate)

	// Synthetic: the caller streams, the engine does not.
	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "plain", "messages": chatMsgs("Hi"), "stream": true,
		"stream_options": map[string]any{"include_usage": true}})
	text, frames := sseContent(t, rec.Body.String())
	if rec.Code != http.StatusOK || text != "Hello there friend" || finishOf(frames) != "stop" || strings.Count(rec.Body.String(), "data: [DONE]") != 1 {
		t.Fatalf("synthetic: %d %s", rec.Code, rec.Body.String())
	}
	if u := usageFrame(frames); u == nil || u["prompt_tokens"] != float64(9) {
		t.Fatalf("usage chunk: %v", u)
	}
	if body, _ := rg.engine.last(); body["stream"] != nil {
		t.Fatalf("engine got %v", body)
	}

	// Fold: the caller wants one body, the engine only streams.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "streamer", "messages": chatMsgs("Hi")})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"Hello there friend"`) ||
		!strings.Contains(rec.Body.String(), `"finish_reason":"length"`) || !strings.Contains(rec.Body.String(), `"completion_tokens":3`) {
		t.Fatalf("fold: %d %s", rec.Code, rec.Body.String())
	}
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 2 {
		t.Fatalf("events: %d", len(evs))
	}
	for _, ev := range evs {
		if ev.ErrorCode != "" || ev.TokensIn != 9 || ev.TokensOut != 3 {
			t.Fatalf("event: %+v", ev)
		}
	}
}

func TestCustomEngineChatStreamSafety(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "talker", customChatTemplate)
	rg.secgwPolicy(t, store.SecgwPolicy{Name: "egress-stream", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionEgress, HoldBytes: 64},
	}})
	rec := rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "messages": chatMsgs("please leak"), "stream": true})
	out := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(out, "AKIAIOSF") {
		t.Fatalf("secret leaked: %d\n%s", rec.Code, out)
	}
	text, frames := sseContent(t, out)
	if !strings.HasPrefix(text, "Here is some perfectly ordinary") {
		t.Fatalf("clean prefix not released: %q", text)
	}
	last := frames[len(frames)-1]
	if e, ok := last["error"].(map[string]any); !ok || e["code"] != CodeSecurityBlocked {
		t.Fatalf("no security error frame: %v\n%s", last, out)
	}
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 1 || evs[0].SecgwAction != store.SecgwActionStreamCut {
		t.Fatalf("event: %+v", evs)
	}
	// Buffered: the reply is withheld.
	rec = rg.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "talker", "messages": chatMsgs("please leak")})
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "AKIAIOSF") {
		t.Fatalf("buffered leak: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineChatAdminTest(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "talker", customChatTemplate)
	admin := adminSession(t, rg.harness)
	rec := rg.doAsSession(admin, http.MethodPost, "/api/v1/admin/upstreams/"+rg.up.ID+"/custom-engine/test",
		map[string]any{"operation": "chat", "template": json.RawMessage(customChatTemplate)})
	if rec.Code != http.StatusOK {
		t.Fatalf("test: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Errors     []string `json:"errors"`
		Status     int      `json:"status"`
		Normalized struct {
			Kind   string           `json:"kind"`
			Text   string           `json:"text"`
			Finish string           `json:"finish"`
			Usage  map[string]int64 `json:"usage"`
			Stream struct {
				Text        string   `json:"text"`
				Finish      string   `json:"finish"`
				Events      int      `json:"events"`
				FirstEvents []string `json:"first_events"`
				Done        bool     `json:"done"`
			} `json:"stream"`
		} `json:"normalized"`
	}
	decodeInto(t, rec, &out)
	n := out.Normalized
	if len(out.Errors) != 0 || out.Status != 200 || n.Kind != "chat" || n.Text != "Hello there friend" || n.Finish != "length" || n.Usage["prompt_tokens"] != 9 {
		t.Fatalf("test: %s", rec.Body.String())
	}
	if n.Stream.Text != "Hello there friend" || n.Stream.Events != 4 || len(n.Stream.FirstEvents) != 4 || !n.Stream.Done || n.Stream.Finish != "length" {
		t.Fatalf("stream: %s", rec.Body.String())
	}
	if body, _ := rg.engine.last(); !strings.Contains(body["prompt"].(string), "Say hello in five words.") {
		t.Fatalf("engine got %v", body)
	}
	// Never billed.
	if evs := rg.events(t, "/v1/chat/completions"); len(evs) != 0 {
		t.Fatalf("a test was recorded: %+v", evs)
	}
}

func TestCustomEngineChatInJanusChat(t *testing.T) {
	rg := newCustomRig(t)
	rg.addChatModel(t, "talker", customChatTemplate)
	sess := adminSession(t, rg.harness)
	rec := rg.doAsSession(sess, http.MethodPost, "/api/v1/chat/conversations", map[string]any{"model": "talker"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var conv store.ChatConversation
	decodeInto(t, rec, &conv)
	sent := chatSend(t, rg.harness, sess, conv.ID, map[string]any{"content": "Say hello"})
	_, done := chatEvents(t, rg.harness, sess, sent["run_id"].(string), "")
	if done["content"] != "Hello there friend" || done["status"] != store.ChatStatusComplete {
		t.Fatalf("done = %v", done)
	}
	// One proxied call, no tools refused first.
	evs := rg.events(t, "/v1/chat/completions")
	if len(evs) != 1 || evs[0].HTTPStatus != http.StatusOK || evs[0].ErrorCode != "" {
		for _, ev := range evs {
			t.Logf("event: %d %s", ev.HTTPStatus, ev.ErrorCode)
		}
		t.Fatalf("events: %d", len(evs))
	}
	// The picker's catalog offers it no Janus tools either, so the chip
	// does not promise web search or pictures this model cannot call.
	rec = rg.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog: %d %s", rec.Code, rec.Body.String())
	}
	var cat struct {
		Models []chatCatalogModel `json:"models"`
	}
	decodeInto(t, rec, &cat)
	found := false
	for _, m := range cat.Models {
		if m.Name == "talker" {
			found = true
			if len(m.Tools) != 0 || len(m.Assist) != 0 {
				t.Fatalf("catalog offers tools to a model without tool calling: tools=%v assist=%v", m.Tools, m.Assist)
			}
		}
	}
	if !found {
		t.Fatalf("talker not in the catalog: %s", rec.Body.String())
	}
}
