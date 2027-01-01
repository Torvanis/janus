package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// thenDrops sends frames and closes the connection without ending the reply.
func thenDrops(frames string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frames)
		w.(http.Flusher).Flush()
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	}
}

func thenEnds(frames string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frames)
	}
}

// A stream that breaks off in the middle of a line ends with an error the
// client can read, whichever way the connection went.
func TestStreamCutInsideALineEndsWithAReadableError(t *testing.T) {
	const chat = "data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n"
	const messages = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"one\"}}\n\n"
	for name, c := range map[string]struct {
		path, adapter string
		fn            http.HandlerFunc
	}{
		"chat, dropped":                 {"/v1/chat/completions", "vlm", thenDrops(chat + `data: {"choices":[{"delta":{"con`)},
		"chat, closed":                  {"/v1/chat/completions", "vlm", thenEnds(chat + `data: {"choices":[{"delta":{"con`)},
		"chat, dropped in a field name": {"/v1/chat/completions", "vlm", thenDrops(chat + `dat`)},
		"chat, whole line without end":  {"/v1/chat/completions", "vlm", thenEnds(chat + `data: {"choices":[{"delta":{"content":"two"}}]}`)},
		"messages, dropped":             {"/v1/messages", "vlm", thenDrops(messages + "event: content_block_delta\ndata: {\"type\":\"content_block_del")},
		"messages, dropped in event":    {"/v1/messages", "vlm", thenDrops(messages + "event: content_bl")},
		"translated, dropped":           {"/v1/chat/completions", "anthropic", thenDrops(messages + "event: content_block_delta\ndata: {\"type\":\"content_block_del")},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			addTestModel(t, h, c.adapter, "self", c.fn)
			rec := postAs(h, c.path, `{"model":"self","stream":true,"max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`)
			told := false
			for _, event := range strings.Split(rec.Body.String(), "\n\n") {
				data := ""
				for _, line := range strings.Split(event, "\n") {
					if p, ok := strings.CutPrefix(line, "data: "); ok {
						data += p
					}
				}
				if data == "" || data == "[DONE]" {
					continue
				}
				var v map[string]any
				if err := json.Unmarshal([]byte(data), &v); err != nil {
					t.Errorf("an event the client cannot parse: %q", event)
				}
				told = told || v["error"] != nil
			}
			if !told || !strings.Contains(rec.Body.String(), "This stream is incomplete") {
				t.Errorf("no readable error in:\n%s", rec.Body)
			}
			if !strings.Contains(rec.Body.String(), "one") {
				t.Errorf("the text before the cut is missing:\n%s", rec.Body)
			}
			if ev := h.waitForUsageEvents(1)[0]; ev.ErrorCode != CodeUpstreamInterrupted {
				t.Errorf("logged with %q", ev.ErrorCode)
			}
		})
	}
}

// OpenAI reports a server error in a Responses stream with response.failed:
// the client is told by that event, and the log must not say success.
func TestFailedResponsesStreamIsLoggedAsAFailure(t *testing.T) {
	const begun = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"error\":null,\"usage\":null}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n"
	for end, code := range map[string]string{
		`{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"The model failed to generate a response."},"usage":null}}`:                     CodeUpstreamInterrupted,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","error":null,"usage":{"input_tokens":1,"output_tokens":1}}}`:                                                       "",
		`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"error":null,"usage":{"input_tokens":1,"output_tokens":1}}}`: "",
	} {
		h := newHarness(t)
		sent := begun + "data: " + end + "\n\n"
		addTestModel(t, h, "openai_compatible", "gpt-x", thenEnds(sent))
		rec := postAs(h, "/v1/responses", `{"model":"gpt-x","stream":true,"input":"hi"}`)
		if rec.Body.String() != sent {
			t.Errorf("the client is not sent the provider's events as they came:\n%s", rec.Body)
		}
		if ev := h.waitForUsageEvents(1)[0]; ev.ErrorCode != code {
			t.Errorf("logged with %q, want %q, after %s", ev.ErrorCode, code, end)
		}
	}
}

// Once the end marker has arrived it does not matter how the connection was
// closed. Before it, a lost connection is still a cut answer.
func TestConnectionLostAfterTheEndIsNotAFailure(t *testing.T) {
	const answer = "data: {\"choices\":[{\"delta\":{\"content\":\"one\"},\"finish_reason\":\"stop\"}]}\n\n"
	const done = answer + "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	const message = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, c := range []struct{ path, frames, code string }{
		{"/v1/chat/completions", done, ""},
		{"/v1/messages", message, ""},
		{"/v1/chat/completions", answer, CodeUpstreamInterrupted}, // the usage never came
	} {
		h := newHarness(t)
		addTestModel(t, h, "vlm", "self", thenDrops(c.frames))
		rec := postAs(h, c.path, `{"model":"self","stream":true,"max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`)
		if ev := h.waitForUsageEvents(1)[0]; ev.ErrorCode != c.code {
			t.Errorf("logged with %q, want %q, after %q", ev.ErrorCode, c.code, c.frames)
		}
		if c.code == "" && rec.Body.String() != c.frames {
			t.Errorf("the client got more than the answer:\n%s", rec.Body)
		}
	}
}
