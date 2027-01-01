package adapter

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Vertex takes "google/<model>"; discovery lists Google's models without the
// publisher.
func TestVertexNamesThePublisher(t *testing.T) {
	a := &Vertex{tokens: map[string]*cachedToken{"u": {value: "t", expiresAt: time.Now().Add(time.Hour), madeWith: sha256.Sum256(nil)}}}
	for sent, want := range map[string]string{
		"gemini-3.5-flash":        "google/gemini-3.5-flash",
		"google/gemini-3.5-flash": "google/gemini-3.5-flash",
		"meta/llama-4":            "meta/llama-4",
	} {
		p, err := a.Prepare(Upstream{ID: "u", BaseURL: "https://x/v1/projects/p/locations/global"}, &Request{Method: "POST", Path: "/v1/chat/completions",
			Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(`{"model":"` + sent + `","seed":1234567890123456789,"messages":[]}`)})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(p.Body), `"model":"`+want+`"`) || !strings.Contains(string(p.Body), "1234567890123456789") {
			t.Errorf("%s was sent as %s", sent, p.Body)
		}
	}
}

// What a provider cannot serve is the caller's to fix: the error names the
// field, and the proxy answers 400 instead of "could not be reached".
func TestTranslatorsNameTheFieldAtFault(t *testing.T) {
	audio := `"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]`
	user := `"messages":[{"role":"user","content":"x"}]`
	badArgs := `"messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]}]`
	for _, c := range []struct{ adapter, body, param string }{
		{"claude", `{"n":2,` + user + `}`, "n"},
		{"claude", `{` + audio + `}`, "messages"},
		{"claude", `{` + badArgs + `}`, "messages"},
		{"claude", `{` + user + `,"tools":[{"type":"custom"}]}`, "tools"},
		{"claude", `{` + user + `,"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"maybe"}`, "tool_choice"},
		{"claude", `{` + user + `,"response_format":{"type":"xml"}}`, "response_format"},
		{"responses", `{"n":2,` + user + `}`, "n"},
		{"responses", `{` + audio + `}`, "messages"},
		{"responses", `{` + user + `,"modalities":["audio"]}`, "modalities"},
		{"responses", `{` + user + `,"response_format":{"type":"xml"}}`, "response_format"},
		{"gemini", `{"n":2,` + audio + `}`, "n"},
		{"gemini", `{` + audio + `,"response_format":{"type":"xml"}}`, "response_format"},
		{"gemini", `{` + audio + `,"tool_choice":"required"}`, "tool_choice"},
		{"gemini", `{"messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"file-1"}}]}]}`, "messages"},
	} {
		var err error
		switch c.adapter {
		case "claude":
			_, err = chatToMessages([]byte(c.body))
		case "responses":
			_, err = chatToPublicResponses([]byte(c.body), "gpt-6")
		case "gemini":
			_, err = chatToGeminiNative([]byte(c.body), "gemini-3.5-flash")
		}
		var bad *RequestError
		if !errors.As(err, &bad) {
			t.Errorf("%s %s: %v is not a caller's error", c.adapter, c.body, err)
		} else if bad.Param != c.param || bad.Message == "" {
			t.Errorf("%s %s: field %q, want %q (%s)", c.adapter, c.body, bad.Param, c.param, bad.Message)
		}
	}
	if _, err := (&TEI{}).Prepare(Upstream{Name: "tei"}, &Request{Path: "/v1/chat/completions"}); !errors.As(err, new(*RequestError)) {
		t.Errorf("chat on an embeddings server: %v", err)
	}
}

// A 64-bit id in an earlier tool call reaches the model digit for digit.
func TestToolArgumentsKeepLargeNumbers(t *testing.T) {
	const id = "1234567890123456789"
	call := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"x"},
	{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"get","arguments":"{\"id\":` + id + `}"}}]},
	{"role":"tool","tool_call_id":"c","content":"ok"}]}`
	block := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"x"},
	{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"get","input":{"id":` + id + `}}]},
	{"role":"tool","tool_call_id":"c","content":"ok"}]}`
	for name, f := range map[string]func() ([]byte, error){
		"anthropic":       func() ([]byte, error) { return chatToMessages([]byte(call)) },
		"anthropic block": func() ([]byte, error) { return chatToMessages([]byte(block)) },
		"gemini":          func() ([]byte, error) { return chatToGeminiNative([]byte(call), "gemini-3.5-flash") },
	} {
		out, err := f()
		if err != nil {
			t.Fatal(name, err)
		}
		if !strings.Contains(string(out), id) {
			t.Errorf("%s: the id in the tool call changed: %s", name, out)
		}
	}
	for _, args := range []string{"", " ", "null"} {
		if got, err := callArguments(args); err != nil || string(got) != "{}" {
			t.Errorf("no arguments (%q) became %s, %v", args, got, err)
		}
	}
	if _, err := callArguments("[1]"); err == nil {
		t.Error("an array passed as an arguments object")
	}
}

// An answer that did not end by itself must not look finished.
func TestClaudeTruncatedAnswersFinishWithLength(t *testing.T) {
	for _, stop := range []string{"max_tokens", "model_context_window_exceeded", "schema_enforcement_failed"} {
		if got := openAIFinishReason(stop); got != "length" {
			t.Errorf("%s is reported as %q", stop, got)
		}
	}
}

// A chat request with sound (or a built-in tool) takes Gemini's native API.
// What the caller asked for arrives there under Google's names.
func TestGeminiNativeKeepsWhatTheCallerAsked(t *testing.T) {
	body := `{"model":"gemini-3.5-flash","seed":7,"tool_choice":"required",
	"response_format":{"type":"json_schema","json_schema":{"name":"a","schema":{"type":"object","properties":{"a":{"type":"string"}}}}},
	"tools":[{"type":"function","function":{"name":"save","parameters":{"type":"object"}}}],
	"messages":[{"role":"user","content":[{"type":"text","text":"compare"},
	 {"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}},
	 {"type":"image_url","image_url":{"url":"https://example.com/cat.png?s=1"}},
	 {"type":"image_url","image_url":"https://example.com/dog"},
	 {"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERg=="}}]}]}`
	out, err := chatToGeminiNative([]byte(body), "gemini-3.5-flash")
	if err != nil {
		t.Fatal(err)
	}
	for what, want := range map[string]string{
		"web image":              `{"fileData":{"fileUri":"https://example.com/cat.png?s=1","mimeType":"image/png"}}`,
		"web image without type": `{"fileData":{"fileUri":"https://example.com/dog"}}`,
		"PDF":                    `{"inlineData":{"data":"JVBERg==","mimeType":"application/pdf"}}`,
		"tool_choice":            `"functionCallingConfig":{"mode":"ANY"}`,
		"JSON schema":            `"responseJsonSchema":{"type":"object","properties":{"a":{"type":"string"}}}`,
		"JSON type":              `"responseMimeType":"application/json"`,
		"seed":                   `"seed":7`,
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("%s: no %s in %s", what, want, out)
		}
	}
}

func TestGeminiNativeToolChoice(t *testing.T) {
	const tools = `"tools":[{"type":"web_search"},{"type":"function","function":{"name":"save"}}]`
	for choice, want := range map[string]string{
		`"auto"`: `{"includeServerSideToolInvocations":true}`,
		`{"type":"function","function":{"name":"save"}}`: `{"functionCallingConfig":{"allowedFunctionNames":["save"],"mode":"ANY"},"includeServerSideToolInvocations":true}`,
		`"none"`: ``,
	} {
		out, err := chatToGeminiNative([]byte(`{"messages":[{"role":"user","content":"x"}],`+tools+`,"tool_choice":`+choice+`}`), "gemini-3.5-flash")
		if err != nil {
			t.Fatal(choice, err)
		}
		var got struct {
			Tools      []json.RawMessage `json:"tools"`
			ToolConfig json.RawMessage   `json:"toolConfig"`
		}
		_ = json.Unmarshal(out, &got)
		if string(got.ToolConfig) != want || (len(got.Tools) == 0) != (choice == `"none"`) {
			t.Errorf("tool_choice %s sent toolConfig %s with %d tools", choice, got.ToolConfig, len(got.Tools))
		}
	}
}

// A tool call cut by the token limit is not a call to run, and a refusal is
// not an empty answer.
func TestResponsesFallbackReportsCutCallsAndRefusals(t *testing.T) {
	created := `{"type":"response.created","response":{"id":"resp_1"}}`
	cutCall := []string{created,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c","name":"write"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"text\":\"half"}`,
		`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`}
	refused := []string{created,
		`{"type":"response.refusal.delta","output_index":0,"delta":"I can't help "}`,
		`{"type":"response.refusal.delta","output_index":0,"delta":"with that."}`,
		`{"type":"response.completed","response":{"status":"completed"}}`}
	whole := func(events []string) (finish string, message map[string]any) {
		out, err := ResponsesFallback().TransformResponse(&Request{Path: "/v1/chat/completions", Model: "gpt-6"}, []byte("data: "+strings.Join(events, "\n\ndata: ")+"\n\n"))
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Choices []struct {
				FinishReason string         `json:"finish_reason"`
				Message      map[string]any `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(out, &m); err != nil || len(m.Choices) != 1 {
			t.Fatalf("%v: %s", err, out)
		}
		return m.Choices[0].FinishReason, m.Choices[0].Message
	}
	streamed := func(events []string) string {
		tr := ResponsesFallback().NewStreamTransformer(&Request{Path: "/v1/chat/completions", Model: "gpt-6", Streaming: true}, http.Header{})
		var got strings.Builder
		for _, e := range events {
			b, err := tr.TransformStreamLine([]byte("data: " + e + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			got.Write(b)
		}
		return got.String()
	}
	if finish, _ := whole(cutCall); finish != "length" {
		t.Errorf("a cut tool call finishes with %q", finish)
	}
	if got := streamed(cutCall); !strings.Contains(got, `"finish_reason":"length"`) {
		t.Errorf("a streamed cut tool call: %s", got)
	}
	if _, msg := whole(refused); msg["refusal"] != "I can't help with that." || msg["content"] != nil {
		t.Errorf("a refusal became %v", msg)
	}
	if got := streamed(refused); !strings.Contains(got, `"delta":{"refusal":"with that."}`) {
		t.Errorf("a streamed refusal: %s", got)
	}
}
