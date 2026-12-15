package customengine

import (
	"strings"
	"testing"
)

const chatTemplate = `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{
 "request":{"method":"POST","path":"/api/complete","body":{"prompt":"{{prompt_text}}","max_new":"{{max_tokens}}"}},
 "response":{"result":{"type":"text","path":"$.output.text"},"finish":"$.output.stop","finish_map":{"budget":"length"},"error":"$.problem"},
 "usage":{"prompt_tokens":"$.counts.in","completion_tokens":"$.counts.out"},
 "stream":{"format":"ndjson","body":{"stream":true},"delta":"$.piece","finish":"$.stop","done_path":"$.done",
   "usage":{"prompt_tokens":"$.counts.in","completion_tokens":"$.counts.out"}}}}}`

func TestChatValidateAndRender(t *testing.T) {
	tpl, err := Parse([]byte(chatTemplate))
	if err != nil {
		t.Fatal(err)
	}
	if w, err := Validate(tpl); err != nil {
		t.Fatalf("valid template refused: %v (warnings %v)", err, w)
	}
	sec := tpl.Section(OpChat)
	r, err := Render(sec, map[string]any{PhPromptText: "User: hi\nAssistant:", PhMaxTokens: 5})
	if err != nil || string(r.Body) != `{"max_new":5,"prompt":"User: hi\nAssistant:"}` {
		t.Fatalf("render: %s %v", r.Body, err)
	}
	st := sec.StreamSection()
	r, err = Render(st, map[string]any{PhPromptText: "x"})
	if err != nil || string(r.Body) != `{"prompt":"x","stream":true}` {
		t.Fatalf("stream render: %s %v", r.Body, err)
	}
	if _, ok := sec.Request.Body.(map[string]any)["stream"]; ok {
		t.Fatal("StreamSection changed the section")
	}

	bad := []struct{ name, tpl, want string }{
		{"no conversation", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"a":"{{system}}"}},"response":{"result":{"type":"text","path":"$.t"}}}}}`, "place {{messages}} or {{prompt_text}}"},
		{"images without modality", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}","i":"{{images}}"}},"response":{"result":{"type":"text","path":"$.t"}}}}}`, "do not take image"},
		{"stream format", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}"}},"response":{"result":{"type":"text","path":"$.t"}},"stream":{"format":"websocket"}}}}`, "unknown stream format"},
		{"bad delta", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}"}},"response":{"result":{"type":"text","path":"$.t"}},"stream":{"format":"sse","delta":"nope"}}}}`, "delta"},
		{"no delta", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}"}},"response":{"result":{"type":"text","path":"$.t"}},"stream":{"format":"sse"}}}}`, "delta"},
		{"finish map", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}"}},"response":{"result":{"type":"text","path":"$.t"},"finish_map":{"x":"done"}}}}}`, "finish_map"},
		{"chat format", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}"}},"response":{"result":{"type":"text","path":"$.t"}},"chat_format":"llama"}}}`, "chat_format"},
		{"result type", `{"modalities":{"in":["text"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}"}},"response":{"result":{"type":"base64","path":"$.t"}}}}}`, "result type"},
		{"stream on image", `{"modalities":{"in":["text"],"out":["image"]},"operations":{"image":{"request":{"path":"/x","body":{"p":"{{prompt}}"}},"response":{"result":{"type":"raw"}},"stream":{"format":"sse"}}}}`, "only for chat"},
	}
	for _, c := range bad {
		tp, err := Parse([]byte(c.tpl))
		if err != nil {
			t.Fatalf("%s: parse: %v", c.name, err)
		}
		if _, err := Validate(tp); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// Images placed with image input: fine.
	ok := `{"modalities":{"in":["text","image"],"out":["text"]},"operations":{"chat":{"request":{"path":"/x","body":{"m":"{{messages}}","i":"{{images}}"}},"response":{"result":{"type":"text","path":"$.t"}}}}}`
	tp, _ := Parse([]byte(ok))
	if _, err := Validate(tp); err != nil {
		t.Fatal(err)
	}
}

func TestRenderTranscript(t *testing.T) {
	msgs := []ChatMessage{{"system", "Be brief."}, {"user", "Hi"}, {"assistant", "Hello"}, {"user", "Bye"}}
	if got := RenderTranscript(msgs, ""); got != "System: Be brief.\nUser: Hi\nAssistant: Hello\nUser: Bye\nAssistant:" {
		t.Fatalf("plain: %q", got)
	}
	want := "<|im_start|>system\nBe brief.<|im_end|>\n<|im_start|>user\nHi<|im_end|>\n<|im_start|>assistant\nHello<|im_end|>\n<|im_start|>user\nBye<|im_end|>\n<|im_start|>assistant\n"
	if got := RenderTranscript(msgs, ChatFormatChatML); got != want {
		t.Fatalf("chatml: %q", got)
	}
}

func TestMapFinish(t *testing.T) {
	m := map[string]string{"budget": "length", "blocked": "content_filter"}
	for raw, want := range map[string]string{"": "stop", "budget": "length", "blocked": "content_filter", "eos_token": "stop",
		"stop_sequence": "stop", "length": "length", "max_tokens": "length", "weird": "stop"} {
		if got := MapFinish(raw, m); got != want {
			t.Errorf("%q -> %q, want %q", raw, got, want)
		}
	}
}

func TestParseChatReply(t *testing.T) {
	tpl, _ := Parse([]byte(chatTemplate))
	sec := tpl.Section(OpChat)
	r, err := ParseChatReplyBody([]byte(`{"output":{"text":"hi there","stop":"budget"},"counts":{"in":7,"out":2}}`), sec)
	if err != nil || r.Text != "hi there" || r.Finish != "budget" || r.PromptTokens == nil || *r.PromptTokens != 7 || *r.CompletionTokens != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = ParseChatReplyBody([]byte(`{"output":{"text":""}}`), sec)
	if err != nil || r.Text != "" || r.PromptTokens != nil {
		t.Fatalf("empty text: %+v %v", r, err)
	}
	if _, err = ParseChatReplyBody([]byte(`{"problem":"overloaded"}`), sec); err == nil || err.Error() != "overloaded" {
		t.Fatalf("error path: %v", err)
	}
	if _, err = ParseChatReplyBody([]byte(`not json`), sec); err == nil {
		t.Fatal("non-JSON accepted with a path")
	}
	whole := &Section{op: OpChat, Response: Response{Result: Result{Type: ResultText}}}
	if r, err = ParseChatReplyBody([]byte("plain words"), whole); err != nil || r.Text != "plain words" {
		t.Fatalf("whole: %+v %v", r, err)
	}
}

func TestParseChatEvent(t *testing.T) {
	nd := &Stream{Format: StreamNDJSON, Delta: "$.piece", Finish: "$.stop", DonePath: "$.done"}
	usage := map[string]string{"prompt_tokens": "$.counts.in", "completion_tokens": "$.counts.out"}
	ev, ok, err := ParseChatEvent([]byte(`{"piece":"Hel"}`+"\n"), nd, usage)
	if err != nil || !ok || ev.Delta != "Hel" || ev.Done {
		t.Fatalf("%+v %v %v", ev, ok, err)
	}
	ev, ok, err = ParseChatEvent([]byte(`{"done":true,"stop":"eos","counts":{"in":3,"out":4}}`), nd, usage)
	if err != nil || !ok || !ev.Done || ev.Finish != "eos" || *ev.PromptTokens != 3 || *ev.CompletionTokens != 4 {
		t.Fatalf("%+v %v %v", ev, ok, err)
	}
	if _, ok, _ = ParseChatEvent([]byte("  \n"), nd, nil); ok {
		t.Fatal("blank line is an event")
	}
	if _, _, err = ParseChatEvent([]byte("garbage"), nd, nil); err == nil {
		t.Fatal("garbage accepted")
	}

	sse := &Stream{Format: StreamSSE, Delta: "$.choices[0].delta.content", Done: "[DONE]", Error: "$.error.message"}
	for _, l := range []string{"event: message", ": keep-alive", "id: 3", "retry: 10", "data:", ""} {
		if _, ok, err := ParseChatEvent([]byte(l), sse, nil); ok || err != nil {
			t.Fatalf("%q: ok=%v err=%v", l, ok, err)
		}
	}
	ev, ok, _ = ParseChatEvent([]byte(`data: {"choices":[{"delta":{"content":"x"}}]}`+"\r\n"), sse, nil)
	if !ok || ev.Delta != "x" {
		t.Fatalf("%+v", ev)
	}
	ev, ok, _ = ParseChatEvent([]byte("data: [DONE]\n"), sse, nil)
	if !ok || !ev.Done {
		t.Fatalf("%+v", ev)
	}
	ev, ok, _ = ParseChatEvent([]byte(`data: {"error":{"message":"boom"}}`), sse, nil)
	if !ok || ev.Error != "boom" {
		t.Fatalf("%+v", ev)
	}
}

func TestChatPresetsValidate(t *testing.T) {
	for _, p := range Presets() {
		sec := p.Template.Section(OpChat)
		if sec == nil {
			continue
		}
		if _, err := Validate(p.Template); err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
		vals := map[string]any{PhModel: "m", PhMessages: []any{map[string]any{"role": "user", "content": "hi"}},
			PhPromptText: "User: hi\nAssistant:", PhMaxTokens: 16}
		for _, s := range []*Section{sec, sec.StreamSection()} {
			r, err := Render(s, vals)
			if err != nil {
				t.Fatalf("%s: %v", p.ID, err)
			}
			if !strings.Contains(string(r.Body), "hi") {
				t.Errorf("%s: body %s", p.ID, r.Body)
			}
		}
	}
	// The stream overrides of the presets.
	byID := map[string]*Template{}
	for _, p := range Presets() {
		byID[p.ID] = p.Template
	}
	if s := byID["tgi_generate"].Section(OpChat).StreamSection(); s.Request.Path != "/generate_stream" {
		t.Fatalf("tgi stream path %s", s.Request.Path)
	}
	r, _ := Render(byID["ollama_generate"].Section(OpChat).StreamSection(), map[string]any{PhModel: "m", PhPromptText: "x"})
	if !strings.Contains(string(r.Body), `"stream":true`) {
		t.Fatalf("ollama stream body %s", r.Body)
	}
}
