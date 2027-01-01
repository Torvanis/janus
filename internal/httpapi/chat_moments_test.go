package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// What changes while a reply is made, or cuts it short.

// A rename, a pin, a new model or instructions saved at the moment a message
// is sent leave the thread where the message took it.
func TestChatChangesKeepAMessageSentMeanwhile(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"rename": {"title": "My name"}, "pin": {"pinned": true}, "model": {"model": "other"}, "instructions": {"instructions": "Be brief."},
	} {
		t.Run(name, func(t *testing.T) {
			h, sess := chatHarness(t)
			conv := chatConversationFor(t, h, sess, "test-model")
			say(t, h, sess, conv, map[string]any{"content": "one"})
			ctx := context.Background()
			before, _ := h.store.ChatConversation(ctx, h.user.ID, conv)
			say(t, h, sess, conv, map[string]any{"content": "two"})
			after, _ := h.store.ChatConversation(ctx, h.user.ID, conv)
			// The send lands between the reading and the writing of the change:
			// the row is as before when it is read, and as after when it is
			// written.
			if _, err := h.store.DB().Exec(`UPDATE chat_conversation SET current_leaf_id = ? WHERE id = ?`, before.CurrentLeafID, conv); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.DB().Exec(`CREATE TRIGGER sent_meanwhile BEFORE UPDATE ON chat_conversation WHEN OLD.current_leaf_id = '` + before.CurrentLeafID + `' AND NEW.updated_at <> OLD.updated_at BEGIN
				UPDATE chat_conversation SET current_leaf_id = '` + after.CurrentLeafID + `' WHERE id = NEW.id; END`); err != nil {
				t.Fatal(err)
			}
			rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/chat/conversations/"+conv, body)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			c, _ := h.store.ChatConversation(ctx, h.user.ID, conv)
			msgs, _ := h.store.ListChatMessages(ctx, conv)
			if n := len(chatBranch(c, msgs)); n != 4 {
				t.Errorf("the thread shows %d of 4 messages", n)
			}
			var view chatConversationView
			decodeInto(t, rec, &view)
			if view.CurrentLeafID != after.CurrentLeafID {
				t.Error("the page is told the older end of the thread")
			}
			for key, want := range body {
				var got any
				switch key {
				case "title":
					got = c.Title
				case "pinned":
					got = c.Pinned
				case "model":
					got = c.ModelName
				case "instructions":
					got = h.server.chatDecrypt(c.InstructionsEnc)
				}
				if got != want {
					t.Errorf("%s is %v, want %v", key, got, want)
				}
			}
		})
	}
}

// A reply that an update cut short stays in the conversation the model sees,
// marked as cut short.
func TestChatModelKnowsTheReplyThatWasCutShort(t *testing.T) {
	h, sess := chatHarness(t)
	h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"Half an answer about otters"}}]}`}
	hold := make(chan struct{})
	h.streamHold, h.streamSent = hold, make(chan struct{}, 4)
	conv := chatConversationFor(t, h, sess, "test-model")
	s := chatSend(t, h, sess, conv, map[string]any{"content": "Tell me about otters"})
	id := s["assistant_message"].(map[string]any)["id"].(string)
	ctx := context.Background()
	saved := func() *store.ChatMessage {
		m, err := h.store.ChatMessage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	waitUntil(t, "the first half", func() bool { return saved().ContentEnc != "" })
	now, cancel := context.WithCancel(ctx)
	cancel()
	h.server.FinishChatReplies(now)
	waitUntil(t, "the reply ended", func() bool { return h.server.chatRunsLeft() == 0 })
	close(hold)
	if m := saved(); m.Status != store.ChatStatusInterrupted {
		t.Fatal(m.Status)
	}
	h.streamHold, h.streamSent, h.streamFrames = nil, nil, answerFrames("Otters swim.")
	last := func() []any {
		t.Helper()
		say(t, h, sess, conv, map[string]any{"content": "Go on"})
		return lastUpstreamJSON(t, h)["messages"].([]any)
	}
	text := func(m any) string { return m.(map[string]any)["content"].(string) }
	msgs := last() // system, question, half an answer, "Go on"
	if len(msgs) != 4 || text(msgs[2]) != "Half an answer about otters\n\n"+chatCutShortNote || strings.Contains(text(msgs[2]), "user stopped") {
		t.Fatalf("the next request: %v", msgs)
	}
	// Files it had made are named as well.
	if _, err := h.server.chatStoreMedia(ctx, h.user.ID, conv, id, "otters.txt", store.ChatAttachmentFile, "text/plain", []byte("Lontra")); err != nil {
		t.Fatal(err)
	}
	if msgs = last(); !strings.Contains(text(msgs[2]), "otters.txt") || !strings.Contains(text(msgs[2]), "Lontra") || !strings.HasSuffix(text(msgs[2]), chatCutShortNote) {
		t.Errorf("with a file: %q", text(msgs[2]))
	}
}

// The switch for a child is turned off while the reply is made. Janus's page
// reader takes the place of the provider's, and the call the model makes is
// run and checked.
func TestChildSwitchTurnedOffDuringAReply(t *testing.T) {
	g := newSearchRig(t)
	g.readsAll()
	read := chatFetchPage
	t.Cleanup(func() { chatFetchPage = read })
	opened := 0
	chatFetchPage = func(_ context.Context, address string) (*websearch.Page, error) {
		opened++
		return &websearch.Page{URL: address, Title: "Otters", Text: "Otters hold hands while they sleep."}, nil
	}
	m := g.familyModel(t, newFamilyDecider(t))
	ranges := []map[string]any{childRange("cs_yes", map[string]any{"provider_search": true}), childRange("cs_no", nil)}
	me := func(id string) map[string]string {
		return map[string]string{"scope_type": "user", "profile_id": id, "scope_id": g.user.ID}
	}
	g.child(m, ranges, me("cs_yes"))

	call := func(name, args string) string {
		return `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"` + name + `"}}` + "\n\n" +
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"` + name + `","arguments":` + citeJSON(args) + `}}` + "\n\n" + citedEnd
	}
	var requests []searchCall
	up := repointUpstream(t, g.harness, func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		requests = append(requests, searchCall{prompt: string(raw)})
		w.Header().Set("Content-Type", "text/event-stream")
		sse := citedText("Otters hold hands.") + citedEnd
		switch len(requests) {
		case 1:
			g.child(m, ranges, me("cs_no"))
			sse = call(store.ChatToolFile, `{"filename":"otters.txt","content":"x"}`)
		case 2:
			sse = call(chatReadPageTool, `{"url":"https://example.com/otters"}`)
		}
		_, _ = w.Write([]byte(sse))
	})
	adapterHost(t, up.URL)
	g.at(g.self, up.URL+"/v1")
	g.forget()

	conv := chatConversationFor(t, g.harness, g.sess, "self")
	s := chatSend(t, g.harness, g.sess, conv, map[string]any{"content": "What does https://example.com/otters say?"})
	_, done := chatEvents(t, g.harness, g.sess, s["run_id"].(string), "")
	offered := func(i int) string {
		hosted, functions := requests[i].asked()
		return strings.Join(append(hosted, functions...), " ")
	}
	if len(requests) != 3 {
		t.Fatalf("%d requests: %v", len(requests), done)
	}
	if first := offered(0); !strings.Contains(first, store.ChatToolWebFetch) || strings.Contains(first, chatReadPageTool) {
		t.Errorf("the first request offered %s", first)
	}
	if second := offered(1); strings.Contains(second, store.ChatToolWebFetch) || !strings.Contains(second, chatReadPageTool) {
		t.Errorf("the second request offered %s", second)
	}
	if opened != 1 || !strings.Contains(requests[2].prompt, "Otters hold hands while") || done["content"] != "Otters hold hands." {
		t.Errorf("opened %d pages; %v", opened, done)
	}
}

// adapterHost lets the provider at address run every tool a provider can.
func adapterHost(t *testing.T, address string) {
	t.Helper()
	runs := adapter.HostedToolHosts[searchHost(t, address).Hostname()]
	runs[store.ChatToolXSearch], runs[store.ChatToolWebFetch], runs[store.ChatToolCode] = true, true, true
}

// The last round of a reply runs no more tools, so it is offered no reader.
func TestChildReaderIsNotOfferedWithoutARound(t *testing.T) {
	const body = `{"messages":[],"tools":[{"type":"web_fetch"}]}`
	g := newSearchRig(t)
	for _, last := range []bool{false, true} {
		turn := &chatSearchTurn{NoFunctions: last}
		out := g.server.placeChatSearch(turn, []byte(body), &store.Upstream{AdapterType: "openai_compatible", BaseURL: "https://api.x.ai/v1"}, &store.Model{ID: "m", Name: "grok-5"}, "", true)
		if got := strings.Contains(string(out), chatReadPageTool); got == last || turn.readerGiven() == last {
			t.Errorf("last round %v: offered %v, noted %v", last, got, turn.readerGiven())
		}
	}
}
