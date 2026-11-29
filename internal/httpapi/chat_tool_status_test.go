package httpapi

import (
	"context"
	"errors"
	"testing"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// A Janus-run tool that did not do its job says so in the reply's
// activity ("failed", with a short plain reason) instead of "done"; the
// ones that worked still say done.
func TestChatToolActivityShowsFailures(t *testing.T) {
	h, sess := chatHarness(t)
	prev := chatFetchPage
	chatFetchPage = func(_ context.Context, raw string) (*websearch.Page, error) {
		if raw == "https://example.com/ok" {
			return &websearch.Page{URL: raw, Title: "OK", Text: "fine"}, nil
		}
		return nil, errors.New("the page answered 404")
	}
	t.Cleanup(func() { chatFetchPage = prev })
	f := newFakeToolUpstream(t, h)
	f.call = []struct{ name, args string }{
		{"create_file", `{"filename":"virus.exe","content":"MZ"}`},
		{"read_page", `{"url":"https://example.com/missing"}`},
		{"read_page", `{"url":"https://example.com/ok"}`},
	}
	f.reply = "Here is what I found."
	_, done := toolChat(t, h, sess, map[string]any{"content": "make a file and read two pages"})
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("done = %v", done)
	}
	acts, _ := done["activity"].([]any)
	if len(acts) != 3 {
		t.Fatalf("activity = %v", done["activity"])
	}
	want := []struct{ typ, status, err string }{
		{store.ChatToolFile, "failed", "that kind of file can't be made"},
		{store.ChatToolWebFetch, "failed", "the page answered 404"},
		{store.ChatToolWebFetch, "done", ""},
	}
	for i, w := range want {
		a := acts[i].(map[string]any)
		gotErr, _ := a["error"].(string)
		if a["type"] != w.typ || a["status"] != w.status || gotErr != w.err {
			t.Errorf("activity %d = %v, want %s %s %q", i, a, w.typ, w.status, w.err)
		}
	}
}

func TestChatToolEndStatuses(t *testing.T) {
	live := &chatLiveRun{}
	ctx := context.Background()
	live.extras.addActivity(chatActivity{Type: "x", Status: "searching", Query: "q"})
	chatToolEnd(ctx, live, chatActivity{Type: "x"}, "it broke")
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	live.extras.addActivity(chatActivity{Type: "y", Status: "searching", Query: "q"})
	chatToolEnd(stopped, live, chatActivity{Type: "y"}, "context canceled")
	live.extras.addActivity(chatActivity{Type: "z", Status: "searching"})
	chatToolEnd(stopped, live, chatActivity{Type: "z"}, "")
	got := live.extras.snapshot().Activity
	if len(got) != 3 || got[0].Status != "failed" || got[0].Error != "it broke" || got[0].Query != "q" ||
		got[1].Status != "stopped" || got[1].Error != "" || got[2].Status != "done" {
		t.Fatalf("activity = %+v", got)
	}
	if r := chatPlainReason("The image model failed. Try later.\nmore", "x"); r != "The image model failed" {
		t.Fatalf("plain reason = %q", r)
	}
}
