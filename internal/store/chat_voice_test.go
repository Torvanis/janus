package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// On SQLite, and on PostgreSQL when JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestChatVoiceStore(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			user, _, err := s.UpsertUserFromIdentity(ctx, "cv-"+NewID(), NewID()+"@example.com", "Voice", false, false)
			if err != nil {
				t.Fatal(err)
			}
			put := func(life time.Duration) string {
				t.Helper()
				id := NewID()
				if err := s.PutChatVoiceTicket(ctx, &ChatVoiceTicket{IDHash: id, UserID: user.ID, SessionID: "s1", Payload: `{"a":1}`, ExpiresAt: time.Now().UTC().Add(life)}); err != nil {
					t.Fatal(err)
				}
				return id
			}
			// Many at once: one gets it.
			for range 10 {
				id := put(time.Minute)
				var got atomic.Int32
				var wg sync.WaitGroup
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						payload, err := s.UseChatVoiceTicket(ctx, id, user.ID, "s1")
						switch {
						case err == nil && payload == `{"a":1}`:
							got.Add(1)
						case !errors.Is(err, ErrNotFound):
							t.Errorf("payload %q, err %v", payload, err)
						}
					}()
				}
				wg.Wait()
				if got.Load() != 1 {
					t.Fatalf("one ticket was used %d times", got.Load())
				}
			}
			id := put(time.Minute)
			for _, who := range [][2]string{{"someone", "s1"}, {user.ID, "s2"}} {
				if _, err := s.UseChatVoiceTicket(ctx, id, who[0], who[1]); !errors.Is(err, ErrNotFound) {
					t.Errorf("%v used the ticket: %v", who, err)
				}
			}
			late := put(-time.Second)
			if _, err := s.UseChatVoiceTicket(ctx, late, user.ID, "s1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("an expired ticket: %v", err)
			}
			put(time.Minute)
			var n int
			if err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_voice_ticket WHERE id_hash = ?`, late).Scan(&n); err != nil || n != 0 {
				t.Errorf("expired tickets stay: %d %v", n, err)
			}

			// A spoken message, written beside its reply.
			c := &ChatConversation{UserID: user.ID, ModelName: "m"}
			if err := s.CreateChatConversation(ctx, c); err != nil {
				t.Fatal(err)
			}
			m := &ChatMessage{ConversationID: c.ID, Role: ChatRoleAssistant, ContentEnc: "a", Status: ChatStatusStreaming}
			if err := s.InsertChatMessage(ctx, m); err != nil {
				t.Fatal(err)
			}
			if err := s.SetChatMessageSpoken(ctx, m.ID, "heard"); err != nil {
				t.Fatal(err)
			}
			m.ContentEnc = "b" // the reply goes on, not knowing about it
			if err := s.UpdateChatMessage(ctx, m); err != nil {
				t.Fatal(err)
			}
			if got, err := s.ChatMessage(ctx, m.ID); err != nil || got.SpokenEnc != "heard" || got.ContentEnc != "b" {
				t.Errorf("message = %+v, %v", got, err)
			}
			if err := s.SetChatLeaf(ctx, user.ID, c.ID, m.ID); err != nil {
				t.Error(err)
			}
			if got, err := s.ChatConversation(ctx, user.ID, c.ID); err != nil || got.CurrentLeafID != m.ID || got.ModelName != "m" {
				t.Errorf("chat = %+v, %v", got, err)
			}
			if err := s.SetChatLeaf(ctx, "someone", c.ID, ""); !errors.Is(err, ErrNotFound) {
				t.Errorf("someone else moved the chat: %v", err)
			}
			if err := s.IndexChatMessage(ctx, user.ID, c.ID, m.ID, []string{"h"}); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteChatReply(ctx, "another", m.ID); err != nil {
				t.Error(err)
			}
			if _, err := s.ChatMessage(ctx, m.ID); err != nil {
				t.Errorf("a reply was removed by way of another chat: %v", err)
			}
			if err := s.DeleteChatReply(ctx, c.ID, m.ID); err != nil {
				t.Error(err)
			}
			if err := s.FinishChatMessage(ctx, m); err != nil { // its run ends later
				t.Error(err)
			}
			if _, err := s.ChatMessage(ctx, m.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("the removed reply is still there: %v", err)
			}
			if err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_search_term WHERE message_id = ?`, m.ID).Scan(&n); err != nil || n != 0 {
				t.Errorf("a removed reply can be found: %d %v", n, err)
			}

			// The person's voice.
			st, err := s.ChatUserSettings(ctx, user.ID)
			if err != nil {
				t.Fatal(err)
			}
			st.UserID, st.VoiceModel, st.VoiceName = user.ID, "gpt-live", "halo"
			if err := s.SaveChatUserSettings(ctx, st); err != nil {
				t.Fatal(err)
			}
			if st, err = s.ChatUserSettings(ctx, user.ID); err != nil || st.VoiceModel != "gpt-live" || st.VoiceName != "halo" {
				t.Errorf("settings = %+v, %v", st, err)
			}
		})
	}
}

func TestChatAdminVoiceSettings(t *testing.T) {
	c := DefaultChatAdminSettings()
	c.VoiceModels, c.VoiceModel = []string{"a", " a ", "b"}, "b"
	if err := c.Validate(); err != nil || len(c.VoiceModels) != 2 {
		t.Errorf("%v %v", c.VoiceModels, err)
	}
	c.VoiceModel = "c"
	var v *ValidationError
	if err := c.Validate(); !errors.As(err, &v) || v.Field != "voice_model" {
		t.Errorf("a default that is not allowed: %v", err)
	}
}
