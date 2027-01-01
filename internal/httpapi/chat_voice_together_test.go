package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// shown is the thread a person sees when they open the chat.
func (g *voiceRig) shown(t *testing.T, conv string) string {
	t.Helper()
	c, err := g.h.store.ChatConversation(context.Background(), g.h.user.ID, conv)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := g.h.store.ListChatMessages(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range chatBranch(c, msgs) {
		if m.Role == store.ChatRoleUser {
			out = append(out, g.h.server.chatDecrypt(m.ContentEnc))
		}
	}
	return strings.Join(out, " | ")
}

// types sends a message from another window and waits for its answer.
func (g *voiceRig) types(t *testing.T, sess *auth.Session, conv, text string) {
	t.Helper()
	rec := g.h.doAsSession(sess, http.MethodPost, "/api/v1/chat/conversations/"+conv+"/messages", map[string]any{"content": text, "model": "test-model"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("typing during a call: %d %s", rec.Code, rec.Body.String())
	}
	voiceWait(t, "the answer to what was typed", func() bool {
		_, msgs := g.thread(t, sess, conv)
		for _, m := range msgs {
			if m["status"] == store.ChatStatusStreaming {
				return false
			}
		}
		return true
	})
}

// One voice call per chat, on whatever replica the second one arrives. The
// person is told why in plain words, and the first call and its chat, which is
// still empty, are left alone.
func TestChatVoiceOneCallPerChat(t *testing.T) {
	const why = "A voice call is already open in this chat, in another window or on another device. End that call first, or start a new chat."
	for name, second := range map[string]func(*voiceRig) string{"same replica": func(g *voiceRig) string { return g.urlA }, "other replica": func(g *voiceRig) string { return g.urlB }} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRig(t)
			sess := adminSession(t, g.h)
			conv := g.chat(t, sess, "test-model")
			// A second window that got its ticket before the first call began.
			code, early := g.ticket(t, sess, conv, testOrigin)
			if code != http.StatusCreated {
				t.Fatalf("ticket: %d %v", code, early)
			}
			p, prov := g.startPage(t, g.urlA, sess, conv)

			code, body := g.ticket(t, sess, conv, testOrigin)
			told, _ := body["error"].(map[string]any)
			if code != http.StatusConflict || told["code"] != CodeVoiceLimit || told["message"] != why {
				t.Errorf("a second window asks for a call: %d %v", code, body)
			}
			late, _, err := g.dialPage(t, second(g), sess, early["ticket"].(string), testOrigin)
			if err != nil {
				t.Fatal(err)
			}
			if end := late.wait("ending"); end["message"] != why || end["code"] != CodeVoiceLimit {
				t.Errorf("a second window opens a call: %v", end)
			}
			late.ends()
			if g.f.calls() != 1 {
				t.Errorf("the provider got %d calls", g.f.calls())
			}

			// Another chat is another matter.
			other, _ := g.startPage(t, second(g), sess, g.chat(t, sess, "test-model"))
			other.hangUp()

			prov.ask("dlg_1", "Is anybody there?", 1000, 2000, 2400)
			voiceWait(t, "the first call to go on", func() bool { return len(prov.heard("session.commentary.append")) == 1 })
			p.hangUp()
			if got := g.shown(t, conv); got != "Is anybody there?" {
				t.Errorf("the chat shows %q", got)
			}
			again, _ := g.startPage(t, second(g), sess, conv) // the first is over
			again.hangUp()
		})
	}
}

// What is typed in another window during a call is part of the chat: the next
// spoken question comes after it, the chat model knows it, and the call's own
// page gets it.
func TestChatVoiceFollowsWhatIsTyped(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	p, prov := g.startPage(t, g.urlB, sess, g.chat(t, sess, "test-model"))
	answers := func(n int) {
		t.Helper()
		voiceWait(t, "an answer", func() bool { return len(prov.heard("session.commentary.append")) >= n })
	}
	prov.ask("dlg_1", "First spoken question?", 1000, 2000, 2400)
	answers(1)
	g.types(t, sess, p.conv, "Typed meanwhile")
	prov.ask("dlg_2", "Second spoken question?", 9000, 9900, 10200)
	answers(2)

	g.h.upstreamMu.Lock()
	asked := string(g.h.upstreamRequests[len(g.h.upstreamRequests)-1].Body)
	g.h.upstreamMu.Unlock()
	if first, typed, second := strings.Index(asked, "First spoken"), strings.Index(asked, "Typed meanwhile"), strings.Index(asked, "Second spoken"); first < 0 || typed < first || second < typed {
		t.Errorf("the chat model was asked: %s", asked)
	}
	// The page can draw the thread: every message comes after its parent.
	seen := map[string]bool{"": true}
	typed := false
	for _, ev := range p.events("message") {
		m := ev["message"].(map[string]any)
		parent, _ := m["parent_id"].(string)
		if !seen[parent] {
			t.Errorf("the page got %v before the message it follows", m["content"])
		}
		seen[m["id"].(string)] = true
		typed = typed || (m["content"] == "Typed meanwhile" && ev["typed"] == true)
	}
	if !typed {
		t.Error("the call's page did not get what was typed")
	}
	p.hangUp()
	if got := g.shown(t, p.conv); got != "First spoken question? | Typed meanwhile | Second spoken question?" {
		t.Errorf("after the call the chat shows %q", got)
	}
}

// A call that begins a chat and in which nothing is said removes the empty
// chat, but not one in which something was typed.
func TestChatVoiceSilentCallKeepsWhatWasTyped(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	p, _ := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	g.types(t, sess, p.conv, "I would rather type")
	if end := p.hangUp(); end["chat_removed"] == true {
		t.Error("the page was told that the chat is gone")
	}
	voiceWait(t, "the call to be over", func() bool {
		running, err := g.h.store.RunningVoiceSessions(context.Background())
		return err == nil && len(running) == 0
	})
	if got := g.shown(t, p.conv); got != "I would rather type" {
		t.Errorf("the chat shows %q", got)
	}
}
