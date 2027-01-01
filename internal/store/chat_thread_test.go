package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// Two calls begun at the same moment in one chat: one is let in. Another chat
// of the same person is not in the way, and an ended call neither.
func TestOneVoiceCallPerChat(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			user, _, err := s.UpsertUserFromIdentity(ctx, "one-"+NewID(), NewID()+"@example.com", "Voice", false, false)
			if err != nil {
				t.Fatal(err)
			}
			start := func(chat string) (*VoiceSession, error) {
				v := &VoiceSession{UserID: user.ID, UsageEventID: NewID(), ConversationID: chat, Replica: "a"}
				ok, err := s.StartVoiceSession(ctx, v, 100)
				if err == nil && !ok {
					t.Error("refused for the number of calls")
				}
				return v, err
			}
			for range 10 {
				chat := NewID()
				var wg sync.WaitGroup
				var mu sync.Mutex
				var in []*VoiceSession
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						v, err := start(chat)
						mu.Lock()
						defer mu.Unlock()
						switch {
						case err == nil:
							in = append(in, v)
						case !errors.Is(err, ErrChatHasCall):
							t.Error(err)
						}
					}()
				}
				wg.Wait()
				if len(in) != 1 {
					t.Fatalf("%d calls in one chat", len(in))
				}
				if _, err := start(NewID()); err != nil {
					t.Errorf("a call in another chat: %v", err)
				}
				if err := s.CloseVoiceSession(ctx, in[0]); err != nil {
					t.Fatal(err)
				}
				if _, err := start(chat); err != nil {
					t.Errorf("a call after the first was over: %v", err)
				}
			}
			for range 2 { // calls of programs belong to no chat
				if _, err := start(""); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// What is said and what is typed at the same moment ends in one thread.
func TestChatThreadKeepsWhatIsSaidAndTyped(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			user, _, err := s.UpsertUserFromIdentity(ctx, "thread-"+NewID(), NewID()+"@example.com", "Voice", false, false)
			if err != nil {
				t.Fatal(err)
			}
			names := map[string]string{}
			c := &ChatConversation{}
			chat := func() {
				t.Helper()
				c = &ChatConversation{UserID: user.ID}
				if err := s.CreateChatConversation(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			insert := func(name, role, parent string) string {
				t.Helper()
				m := &ChatMessage{ConversationID: c.ID, Role: role, ParentID: parent, Status: ChatStatusComplete}
				if err := s.InsertChatMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
				names[m.ID] = name
				return m.ID
			}
			say := func(name, last string) string {
				t.Helper()
				m := &ChatMessage{ConversationID: c.ID, Role: ChatRoleUser, Status: ChatStatusComplete}
				if err := s.AddChatTurn(ctx, user.ID, last, m); err != nil {
					t.Fatal(err)
				}
				names[m.ID] = name
				return m.ID
			}
			place := func(question, answer string) {
				t.Helper()
				if _, err := s.PlaceChatAnswer(ctx, user.ID, c.ID, question, answer); err != nil {
					t.Fatal(err)
				}
			}
			typed := func(last, message, answer string) {
				t.Helper()
				c.CurrentLeafID = answer
				if _, err := s.UpdateChatAfterTyping(ctx, c, last, message); err != nil {
					t.Fatal(err)
				}
			}
			shows := func(want string) {
				t.Helper()
				got, err := s.ChatConversation(ctx, user.ID, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				msgs, err := s.ListChatMessages(ctx, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				parent := map[string]string{}
				for _, m := range msgs {
					parent[m.ID] = m.ParentID
				}
				var thread []string
				for id := got.CurrentLeafID; id != "" && len(thread) <= len(msgs); id = parent[id] {
					thread = append([]string{names[id]}, thread...)
				}
				if s := strings.Join(thread, " "); s != want {
					t.Errorf("the chat shows %q, want %q", s, want)
				}
			}

			// Typed between two questions.
			chat()
			q1 := say("Q1", "")
			a1 := insert("A1", ChatRoleAssistant, q1)
			place(q1, a1)
			t1 := insert("T1", ChatRoleUser, a1)
			ta := insert("TA", ChatRoleAssistant, t1)
			typed(a1, t1, ta)
			q2 := say("Q2", a1)
			shows("Q1 A1 T1 TA Q2")

			// Typed after a question, saved before its answer was begun.
			t2 := insert("T2", ChatRoleUser, q2)
			tb := insert("TB", ChatRoleAssistant, t2)
			typed(q2, t2, tb)
			a2 := insert("A2", ChatRoleAssistant, q2)
			place(q2, a2)
			shows("Q1 A1 T1 TA Q2 A2 T2 TB")
			// The answer is taken back: what was typed after it stays.
			if err := s.DeleteChatReply(ctx, c.ID, a2); err != nil {
				t.Fatal(err)
			}
			shows("Q1 A1 T1 TA Q2 T2 TB")

			// Said while the typed message was being sent.
			chat()
			q1 = say("Q1", "")
			t1 = insert("T1", ChatRoleUser, q1)
			say("Q2", q1)
			ta = insert("TA", ChatRoleAssistant, t1)
			typed(q1, t1, ta)
			shows("Q1 Q2 T1 TA")

			// Another version of an earlier message is another branch: the
			// call goes on in its own.
			chat()
			q1 = say("Q1", "")
			a1 = insert("A1", ChatRoleAssistant, q1)
			place(q1, a1)
			edited := insert("E", ChatRoleUser, "")
			if err := s.SetChatLeaf(ctx, user.ID, c.ID, edited); err != nil {
				t.Fatal(err)
			}
			say("Q2", a1)
			shows("Q1 A1 Q2")

			// Many of both at once.
			for range 5 {
				chat()
				root := say("Q", "")
				var mu sync.Mutex // guards names
				var wg sync.WaitGroup
				for range 4 {
					wg.Add(2)
					go func() {
						defer wg.Done()
						m := &ChatMessage{ConversationID: c.ID, Role: ChatRoleUser, Status: ChatStatusComplete}
						if err := s.AddChatTurn(ctx, user.ID, root, m); err != nil {
							t.Error(err)
						}
						mu.Lock()
						names[m.ID] = "x"
						mu.Unlock()
					}()
					go func() {
						defer wg.Done()
						m := &ChatMessage{ConversationID: c.ID, ParentID: root, Role: ChatRoleUser, Status: ChatStatusComplete}
						if err := s.InsertChatMessage(ctx, m); err != nil {
							t.Error(err)
							return
						}
						sent := *c
						sent.CurrentLeafID = m.ID
						if _, err := s.UpdateChatAfterTyping(ctx, &sent, root, m.ID); err != nil {
							t.Error(err)
						}
						mu.Lock()
						names[m.ID] = "x"
						mu.Unlock()
					}()
				}
				wg.Wait()
				shows("Q" + strings.Repeat(" x", 8))
			}
		})
	}
}
