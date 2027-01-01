package adapter

import (
	"strings"
	"testing"
)

// A Gemini stream that closes before its finishReason was cut short; closing
// it with finish_reason "stop" told the client it was complete.
func TestCutGeminiStreamIsNotClosedAsFinished(t *testing.T) {
	run := func(lines ...string) string {
		st := &geminiNativeStream{model: "gemini-3.5-flash"}
		var got []byte
		for _, l := range lines {
			b, err := st.TransformStreamLine([]byte("data: " + l + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, b...)
		}
		return string(append(got, st.FinishStream()...))
	}
	const text = `{"candidates":[{"content":{"parts":[{"text":"The answer is"}]}}],"usageMetadata":{"promptTokenCount":9}}`
	if s := run(text); strings.Contains(s, "finish_reason\":\"stop") || strings.Contains(s, "[DONE]") {
		t.Errorf("a cut answer is closed as finished:\n%s", s)
	}
	if s := run(text, `{"candidates":[{"content":{"parts":[{"text":" 42."}]},"finishReason":"STOP"}]}`); !strings.Contains(s, "finish_reason\":\"stop") || !strings.Contains(s, "[DONE]") {
		t.Errorf("a complete answer is not closed:\n%s", s)
	}
}
