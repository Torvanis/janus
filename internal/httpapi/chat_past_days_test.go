package httpapi

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// A day the chat model names is a day where the person is.
func TestChatPastDatesAreThePersonsDays(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct{ zone, day, from, to string }{
		{"UTC", "2026-12-29", "2026-12-29T00:00:00Z", "2026-12-30T00:00:00Z"},
		{"America/Denver", "2026-12-29", "2026-12-29T07:00:00Z", "2026-12-30T07:00:00Z"},
		{"Asia/Kolkata", "2026-12-31", "2026-12-30T18:30:00Z", "2026-12-31T18:30:00Z"},
		// 23 and 25 hours: the clocks change in the night.
		{"America/Denver", "2026-03-08", "2026-03-08T07:00:00Z", "2026-03-09T06:00:00Z"},
		{"America/Denver", "2026-11-01", "2026-11-01T06:00:00Z", "2026-11-02T07:00:00Z"},
		// They change at midnight: the day begins at one, or midnight comes twice.
		{"America/Havana", "2023-03-12", "2023-03-12T05:00:00Z", "2023-03-13T04:00:00Z"},
		{"America/Havana", "2023-11-05", "2023-11-05T04:00:00Z", "2023-11-06T05:00:00Z"},
	} {
		zone, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		from, to := chatPastDate(c.day, zone, false), chatPastDate(" "+c.day, zone, true)
		if !from.Equal(at(c.from)) || !to.Equal(at(c.to)) {
			t.Errorf("%s in %s: %s to %s, want %s to %s", c.day, c.zone, from.Format(time.RFC3339), to.Format(time.RFC3339), c.from, c.to)
		}
	}
	zone, _ := time.LoadLocation("America/Denver")
	if got := chatPastDate("2026-12-29T20:00:00-07:00", zone, true); !got.Equal(at("2026-12-30T03:00:00Z")) {
		t.Errorf("a time: %s", got)
	}
	if !chatPastDate("Tuesday", zone, false).IsZero() || !chatPastDate("", zone, true).IsZero() {
		t.Error("no date")
	}
}

func TestChatPastChatsOfAnEvening(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeHistoryUpstream(t, h)
	old := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, old, map[string]any{"content": "Notes about the sourdough bread"})
	// December 29 at 20:00 in Denver.
	evening := store.FormatTime(time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC))
	if _, err := h.store.DB().Exec(`UPDATE chat_conversation SET created_at = '` + evening + `', updated_at = '` + evening + `' WHERE id = '` + old + `'`); err != nil {
		t.Fatal(err)
	}
	ask := func(day string, more ...[2]string) []string {
		t.Helper()
		f.set(steps(append([][2]string{{"search_chats", fmt.Sprintf(`{"since":%q,"until":%q}`, day, day)},
			{"search_chats", fmt.Sprintf(`{"query":"sourdough","since":%q,"until":%q}`, day, day)}}, more...)...))
		now := chatConversationFor(t, h, sess, "test-model")
		s := h.from(t, sess, "America/Denver", "/api/v1/chat/conversations/"+now+"/messages", map[string]any{"content": "What did we talk about on Tuesday?"})
		_, _ = chatEvents(t, h, sess, s["run_id"].(string), "")
		return f.toolResults(t)
	}
	res := ask("2026-12-29", [2]string{"read_chat", `{"chat":"chat_1"}`})
	if len(res) != 3 {
		t.Fatalf("%d results: %q", len(res), res)
	}
	for i, r := range res {
		if !strings.Contains(r, "sourdough") || !strings.Contains(r, "last active 2026-12-29") {
			t.Errorf("result %d for December 29: %q", i, r)
		}
	}
	for _, r := range ask("2026-12-30") {
		if strings.Contains(r, "last active") {
			t.Errorf("the chat is found on December 30 too: %q", r)
		}
	}
}

// Google's long source addresses are left out of an earlier chat too, in its
// text, in search results and in the files it made.
func TestChatPastChatsLeaveOutGooglesAddresses(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeHistoryUpstream(t, h)
	old := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, old, map[string]any{"content": "Notes please"})
	ctx := context.Background()
	msgs, _ := h.store.ListChatMessages(ctx, old)
	m := msgs[len(msgs)-1]
	address := "https://vertexaisearch.cloud.google.com/grounding-api-redirect/" + strings.Repeat("A", 200)
	text := strings.Repeat("Sourdough needs time. [[1]]("+address+")\n", 100) + "See [[2]](https://a.example/x)."
	m.ContentEnc, _ = h.server.chatEncrypt(text)
	if err := h.store.UpdateChatMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	h.server.chatIndex(ctx, h.user.ID, old, m.ID, text)
	if _, err := h.server.chatStoreMedia(ctx, h.user.ID, old, m.ID, "research-bread.md", store.ChatAttachmentFile, "text/markdown", []byte(text+"\n\n1. [Bread]("+address+")")); err != nil {
		t.Fatal(err)
	}
	f.set(steps([2]string{"search_chats", `{"query":"sourdough"}`}, [2]string{"read_chat", `{"chat":"chat_1"}`}, [2]string{"read_chat_file", `{"file":"file_1"}`}))
	now := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, now, map[string]any{"content": "What did we say about bread?"})
	res := f.toolResults(t)
	if len(res) != 3 {
		t.Fatalf("%d results: %q", len(res), res)
	}
	for i, r := range res {
		if strings.Contains(r, "vertexaisearch") || !strings.Contains(r, "Sourdough needs time.") {
			t.Errorf("result %d: %.300q", i, r)
		}
		if i > 0 && !strings.Contains(r, "[[2]](https://a.example/x)") {
			t.Errorf("result %d lost another source: %.300q", i, r)
		}
	}
}
