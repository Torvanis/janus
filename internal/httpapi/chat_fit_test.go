package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// strictWindow puts an engine that refuses requests over limit tokens (bytes
// of the body / perToken) in front of f, and records what it accepted.
type strictWindow struct {
	mu                sync.Mutex
	accepted, refused int
	bodies            []string
}

func newStrictWindow(f *fakeToolUpstream, limit, perToken int) *strictWindow {
	w := &strictWindow{}
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(b)))
		if !strings.Contains(string(b), `"messages"`) {
			inner.ServeHTTP(rw, r)
			return
		}
		w.mu.Lock()
		over := len(b)/perToken > limit
		if over {
			w.refused++
		} else {
			w.accepted++
			w.bodies = append(w.bodies, string(b))
		}
		w.mu.Unlock()
		if over {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(rw, `{"error":{"message":"This model's maximum context length is %d tokens.","code":"context_length_exceeded"}}`, limit)
			return
		}
		inner.ServeHTTP(rw, r)
	})
	return w
}

// longPages makes every page read_page opens 30,000 characters long, each
// starting with its own marker.
func longPages(t *testing.T) {
	t.Helper()
	old := chatFetchPage
	t.Cleanup(func() { chatFetchPage = old })
	chatFetchPage = func(_ context.Context, raw string) (*websearch.Page, error) {
		return &websearch.Page{URL: raw, Title: "T", Text: "MARK-" + raw[len(raw)-1:] + " " + strings.Repeat("word ", 6000)}, nil
	}
}

func readPages(n int) (calls []struct{ name, args string }) {
	for i := range n {
		calls = append(calls, struct{ name, args string }{"read_page", fmt.Sprintf(`{"url":"https://example.com/%d"}`, i)})
	}
	return calls
}

// checkToolPairs fails when a request holds a tool call without its result
// or a result without its call.
func checkToolPairs(t *testing.T, body string) {
	t.Helper()
	var in struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		t.Fatal(err)
	}
	open := map[string]bool{}
	for i, m := range in.Messages {
		for _, c := range m.ToolCalls {
			open[c.ID] = true
		}
		if m.Role == "tool" {
			if !open[m.ToolCallID] {
				t.Fatalf("message %d is the result of a call that is not in the request", i)
			}
			delete(open, m.ToolCallID)
		}
	}
	if len(open) > 0 {
		t.Fatalf("calls without a result: %v", open)
	}
}

// A reply that reads more pages than the model's window holds is answered
// from what fits: the instructions, the question and something of every page
// are in each request, and none is refused.
func TestChatReplyReadingManyPagesFitsTheContextWindow(t *testing.T) {
	h, sess := chatHarness(t)
	if err := h.store.SetModelContextWindow(context.Background(), h.model.ID, 32768); err != nil {
		t.Fatal(err)
	}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"instructions": "ALWAYS-ANSWER-IN-VERSE"}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	longPages(t)
	f := newFakeToolUpstream(t, h)
	f.call = readPages(6)
	f.reply = "Compared."
	engine := newStrictWindow(f, 32768, 4)
	_, done := toolChat(t, h, sess, map[string]any{"content": "compare these six pages"})
	if done["status"] != store.ChatStatusComplete || !strings.Contains(done["content"].(string), "Compared.") {
		t.Fatalf("status %v (%v), content %q", done["status"], done["error_message"], done["content"])
	}
	if engine.refused != 0 || engine.accepted != 7 {
		t.Errorf("%d requests refused as too long, %d accepted; want 0 and 7", engine.refused, engine.accepted)
	}
	for _, b := range engine.bodies {
		checkToolPairs(t, b)
	}
	last := engine.bodies[len(engine.bodies)-1]
	for _, want := range []string{"ALWAYS-ANSWER-IN-VERSE", "compare these six pages", "MARK-0", "MARK-3", "MARK-5", "Shortened to fit"} {
		if !strings.Contains(last, want) {
			t.Errorf("the last request lacks %q", want)
		}
	}
}

// The window is not known (a personal plan) or holds less text than Janus
// estimates: the provider's refusal is answered with a shorter request.
func TestChatReplyRefusedAsTooLongIsAnsweredFromLess(t *testing.T) {
	h, sess := chatHarness(t)
	longPages(t)
	f := newFakeToolUpstream(t, h)
	f.call = readPages(3)
	f.reply = "Answered."
	engine := newStrictWindow(f, 16000, 3) // unknown to Janus, 3 characters a token
	_, done := toolChat(t, h, sess, map[string]any{"content": "compare these pages"})
	if done["status"] != store.ChatStatusComplete || !strings.Contains(done["content"].(string), "Answered.") {
		t.Fatalf("status %v (%v), content %q", done["status"], done["error_message"], done["content"])
	}
	if engine.refused == 0 {
		t.Fatal("nothing was refused: the test proves nothing")
	}
	last := engine.bodies[len(engine.bodies)-1]
	checkToolPairs(t, last)
	if !strings.Contains(last, "compare these pages") {
		t.Error("the question was dropped")
	}
}

func TestChatRoundsFit(t *testing.T) {
	msg := func(role, text string, tokens int) chatWireMessage {
		return chatWireMessage{Role: role, Content: text + strings.Repeat("x", max(4*(tokens-chatContextPerMessage)-len(text), 0))}
	}
	call := func(id string) chatWireMessage {
		return chatWireMessage{Role: "assistant", Content: "", ToolCalls: []any{map[string]any{"id": id}}}
	}
	result := func(id string, tokens int, end string) chatWireMessage {
		m := msg("tool", "R"+id, tokens)
		m.ToolCallID = id
		m.Content = m.Content.(string) + end
		return m
	}
	build := func() chatRounds {
		return chatRounds{base: 4, tools: 500, msgs: []chatWireMessage{
			msg("system", "SYSTEM", 100), msg("user", "old question", 2000), msg("assistant", "old answer", 2000), msg("user", "QUESTION", 100),
			call("1"), result("1", 300, ""), call("2"), result("2", 6000, chatSearchLimitNote), call("3"), result("3", 6000, ""),
		}}
	}
	text := func(m chatWireMessage) string { return m.Content.(string) }

	t.Run("fits as it is", func(t *testing.T) {
		c := build()
		before := c.tokens()
		if d := c.fit(before, nil); d != 0 || c.tokens() != before {
			t.Fatalf("changed a request that fits: dropped %d, %d tokens", d, c.tokens())
		}
	})
	t.Run("long results give way first, evenly", func(t *testing.T) {
		c := build()
		orig := c.msgs
		if d := c.fit(12000, nil); d != 0 || c.tokens() > 12000 || c.tokens() < 11000 {
			t.Fatalf("dropped %d turns, %d tokens", d, c.tokens())
		}
		if text(c.msgs[5]) != text(orig[5]) {
			t.Error("a short result was cut")
		}
		if a, b := len(text(c.msgs[7])), len(text(c.msgs[9])); a-b > 400 || b-a > 400 {
			t.Errorf("uneven: %d and %d", a, b)
		}
		if !strings.HasSuffix(text(c.msgs[7]), chatResultCutNote+chatSearchLimitNote) {
			t.Error("the note that ended the searches was cut off")
		}
		if len(text(orig[7])) < 20000 {
			t.Error("the caller's messages were changed")
		}
	})
	t.Run("then the oldest turns, never the system message or the question", func(t *testing.T) {
		c := build()
		if d := c.fit(6500, func() int64 { t.Error("tools withdrawn"); return 0 }); d != 2 || c.tokens() > 6500 {
			t.Fatalf("dropped %d turns, %d tokens", d, c.tokens())
		}
		if !strings.HasPrefix(text(c.msgs[0]), "SYSTEM") || !strings.HasPrefix(text(c.msgs[1]), "QUESTION") || c.base != 2 || len(c.msgs) != 8 {
			t.Fatalf("base %d, %d messages", c.base, len(c.msgs))
		}
	})
	t.Run("then the tools", func(t *testing.T) {
		c := build()
		withdrawn := 0
		c.fit(1500, func() int64 { withdrawn++; return 0 })
		if withdrawn != 1 || c.tools != 0 || c.tokens() > 1500 {
			t.Fatalf("withdrawn %d times, %d tokens", withdrawn, c.tokens())
		}
		if !strings.HasSuffix(text(c.msgs[len(c.msgs)-1]), chatToolsLimitNote) {
			t.Error("the model was not told to answer now")
		}
		if text(c.msgs[len(c.msgs)-1])[:2] != "R3" || c.msgs[len(c.msgs)-1].ToolCallID != "3" {
			t.Error("the last result is gone")
		}
	})
	t.Run("pictures last", func(t *testing.T) {
		c := build()
		c.msgs = append(c.msgs, chatWireMessage{Role: "user", Content: []chatPart{{Type: "text", Text: "img_1"}, {Type: "image_url", ImageURL: &chatPartImage{URL: "data:"}}}})
		c.fit(900, func() int64 { return 0 })
		if p := c.msgs[len(c.msgs)-1].Content.([]chatPart); p[1].ImageURL != nil || !strings.Contains(p[1].Text, "picture left out") {
			t.Errorf("picture kept: %+v", p)
		}
	})
	t.Run("a letter is never split", func(t *testing.T) {
		for size := 200; size < 212; size++ {
			if got := chatCutResult(strings.Repeat("ж漢", 300), size); !json.Valid([]byte(`"`+strings.ReplaceAll(got, "\n", " ")+`"`)) || strings.ToValidUTF8(got, "?") != got {
				t.Fatalf("size %d: %q", size, got)
			}
		}
	})
}

// What the model says before each tool step is sent back once, with the step
// it belongs to, not again with every later one.
func TestChatToolStepsAreSentBackOnce(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	f.narrate = "NARRATION"
	f.call = []struct{ name, args string }{
		{"remember", `{"fact":"one"}`}, {"remember", `{"fact":"two"}`}, {"remember", `{"fact":"three"}`}, {"remember", `{"fact":"four"}`}}
	_, done := toolChat(t, h, sess, map[string]any{"content": "go"})
	if n := strings.Count(f.lastChat(), "NARRATION"); n != 4 {
		t.Errorf("the model said it 4 times (once per step); its history says it %d times", n)
	}
	if n := strings.Count(done["content"].(string), "NARRATION"); n != 4 {
		t.Errorf("the reply shows it %d times, want 4", n)
	}
}
