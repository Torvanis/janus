package adapter

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseGeminiPath(t *testing.T) {
	for path, want := range map[string][2]string{
		"/v1beta/models/gemini-2.5-pro:generateContent":                            {"gemini-2.5-pro", GeminiGenerate},
		"/v1alpha/models/gemini-3.1-pro-preview-customtools:streamGenerateContent": {"gemini-3.1-pro-preview-customtools", GeminiStreamGenerate},
		"/v1beta/models/my/openai/gpt-5:countTokens":                               {"my/openai/gpt-5", GeminiCountTokens},
	} {
		m, meth, ok := ParseGeminiPath(path)
		if !ok || m != want[0] || meth != want[1] {
			t.Errorf("%s = %q %q %v", path, m, meth, ok)
		}
	}
	for _, path := range []string{"/v1beta/models", "/v1beta/models/x", "/v1beta/models/x:embedContent", "/v1/models/x:generateContent", "/v1beta/models/:generateContent"} {
		if _, _, ok := ParseGeminiPath(path); ok {
			t.Errorf("%s parsed", path)
		}
	}
}

// A chat stream with a tool call whose arguments arrive in pieces becomes
// Gemini frames: text as it comes, then one closing frame with the whole
// functionCall, the finish reason and usageMetadata.
func TestGeminiFrontStreamToolCall(t *testing.T) {
	g := ForGeminiNative(&OpenAICompatible{name: "openai_compatible"}).(*GeminiFront)
	req := &Request{Path: "/v1beta/models/m:streamGenerateContent", Model: "m", Body: []byte(`{"contents":[{"parts":[{"text":"hi"}]}]}`)}
	tr := g.NewStreamTransformer(req, nil)
	var out strings.Builder
	for _, l := range []string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Let me look."}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","function":{"name":"ls","arguments":"{\"di"}}]}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"r\":\".\"}"}}]}}]}`,
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":6,"total_tokens":15,"completion_tokens_details":{"reasoning_tokens":2}}}`,
		`data: [DONE]`,
	} {
		b, err := tr.TransformStreamLine([]byte(l + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		out.Write(b)
		b, _ = tr.TransformStreamLine([]byte("\n"))
		out.Write(b)
	}
	var frames []map[string]any
	for _, line := range strings.Split(out.String(), "\n") {
		if p, ok := strings.CutPrefix(line, "data: "); ok {
			var f map[string]any
			if err := json.Unmarshal([]byte(p), &f); err != nil {
				t.Fatalf("%s: %v", p, err)
			}
			frames = append(frames, f)
		}
	}
	if len(frames) != 2 {
		t.Fatalf("frames: %s", out.String())
	}
	last, _ := json.Marshal(frames[1])
	for _, want := range []string{`"functionCall":{"args":{"dir":"."},"id":"call_9","name":"ls"}`, `"finishReason":"STOP"`, `"candidatesTokenCount":4`, `"thoughtsTokenCount":2`, `"promptTokenCount":9`} {
		if !strings.Contains(string(last), want) {
			t.Errorf("closing frame lacks %s: %s", want, last)
		}
	}
	if fin, ok := tr.(StreamFinisher); ok && len(fin.FinishStream()) > 0 {
		t.Error("a finished stream was closed twice")
	}
}

func TestGeminiToChatFunctionResponseIDs(t *testing.T) {
	body := `{"contents":[{"role":"user","parts":[{"text":"go"}]},` +
		`{"role":"model","parts":[{"text":"","thought":true},{"functionCall":{"name":"a","args":{}}},{"functionCall":{"name":"a","args":{"x":1}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"a","response":{"output":"one"}}},{"functionResponse":{"name":"a","response":{"error":"two"}}},{"text":"and?"}]}]}`
	out, err := GeminiToChat([]byte(body), "m", true, "vlm")
	if err != nil {
		t.Fatal(err)
	}
	var chat struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    any    `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(out, &chat); err != nil {
		t.Fatal(err)
	}
	m := chat.Messages
	if len(m) != 5 || !chat.Stream {
		t.Fatalf("%s", out)
	}
	if m[2].ToolCallID != m[1].ToolCalls[0].ID || m[3].ToolCallID != m[1].ToolCalls[1].ID || m[2].Content != "one" || m[4].Content != "and?" {
		t.Errorf("%s", out)
	}
}
