package adapter

import (
	"encoding/json"
	"strings"
	"testing"
)

type chatReply struct {
	Choices []struct {
		Message struct {
			Content          string            `json:"content"`
			ReasoningContent string            `json:"reasoning_content"`
			Refusal          string            `json:"refusal"`
			ToolCalls        []json.RawMessage `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// streamedChat folds a chat stream into the reply its client puts together.
func streamedChat(t *testing.T, sse string) chatReply {
	t.Helper()
	var out chatReply
	out.Choices = make([]struct {
		Message struct {
			Content          string            `json:"content"`
			ReasoningContent string            `json:"reasoning_content"`
			Refusal          string            `json:"refusal"`
			ToolCalls        []json.RawMessage `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	}, 1)
	c := &out.Choices[0]
	for _, line := range strings.Split(sse, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string            `json:"content"`
					ReasoningContent string            `json:"reasoning_content"`
					Refusal          string            `json:"refusal"`
					ToolCalls        []json.RawMessage `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			t.Fatalf("%v: %s", err, payload)
		}
		for _, ch := range chunk.Choices {
			c.Message.Content += ch.Delta.Content
			c.Message.ReasoningContent += ch.Delta.ReasoningContent
			c.Message.Refusal += ch.Delta.Refusal
			c.Message.ToolCalls = append(c.Message.ToolCalls, ch.Delta.ToolCalls...)
			c.FinishReason += ch.FinishReason
		}
	}
	return out
}

func wholeChat(t *testing.T, body []byte) chatReply {
	t.Helper()
	var out chatReply
	if err := json.Unmarshal(body, &out); err != nil || len(out.Choices) != 1 {
		t.Fatalf("%v: %s", err, body)
	}
	return out
}

// How a native Gemini reply ended reaches the caller, streamed or not: a cut
// answer is cut also when it holds a tool call, and one Google gave up on is
// neither finished nor unexplained.
func TestGeminiReplySaysHowItEnded(t *testing.T) {
	const call = `{"parts":[{"functionCall":{"name":"f","args":{"a":1}}}]}`
	const text = `{"parts":[{"text":"Hel"}]}`
	for _, c := range []struct{ content, reason, message, finish, says string }{
		{call, "STOP", "", "tool_calls", ""},
		{text, "STOP", "", "stop", ""},
		{call, "MAX_TOKENS", "", "length", ""},
		{text, "MAX_TOKENS", "", "length", ""},
		{call, "SAFETY", "", "content_filter", "SAFETY"},
		{`{}`, "MALFORMED_FUNCTION_CALL", "Malformed function call: print(", "length", "(MALFORMED_FUNCTION_CALL): Malformed function call: print("},
		{text, "OTHER", "", "length", "OTHER"},
	} {
		chunk := `{"candidates":[{"content":` + c.content + `,"finishReason":"` + c.reason + `","finishMessage":"` + c.message + `"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4}}`
		body, err := geminiNativeCompletion([]byte(chunk), "gemini-3.8-flash")
		if err != nil {
			t.Fatal(err)
		}
		s := &geminiNativeStream{model: "gemini-3.8-flash"}
		sse, err := s.TransformStreamLine([]byte("data: " + chunk + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		for how, r := range map[string]chatReply{"whole": wholeChat(t, body), "streamed": streamedChat(t, string(sse)+string(s.FinishStream()))} {
			got := r.Choices[0]
			if got.FinishReason != c.finish {
				t.Errorf("%s, %s: finish_reason %q, want %q", c.reason, how, got.FinishReason, c.finish)
			}
			if !strings.Contains(got.Message.Refusal, c.says) || (c.says == "") != (got.Message.Refusal == "") {
				t.Errorf("%s, %s: the caller is told %q", c.reason, how, got.Message.Refusal)
			}
		}
	}
}

// Claude stopped between runs of its own tools: the answer is not finished.
func TestPausedClaudeTurnIsNotFinished(t *testing.T) {
	if got := openAIFinishReason("pause_turn"); got != "length" {
		t.Errorf("pause_turn is reported as %q", got)
	}
}
