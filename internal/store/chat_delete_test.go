package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// These run on SQLite and, with JANUS_ROLLUP_TEST_DATABASE_URL, on Postgres.

func newChatFixture(t *testing.T, s *Store, temporary bool) (*User, *ChatConversation) {
	t.Helper()
	ctx := context.Background()
	id := NewID()
	u, _, err := s.UpsertUserFromIdentity(ctx, "sub-"+id, id+"@example.com", "U", true, false)
	if err != nil {
		t.Fatal(err)
	}
	c := &ChatConversation{UserID: u.ID, ModelName: "m", Title: "hello there", Temporary: temporary}
	if err := s.CreateChatConversation(ctx, c); err != nil {
		t.Fatal(err)
	}
	return u, c
}

// A send writes only what it changes: a rename, a pin and instructions saved
// while it ran stay, and a deleted chat is reported.
func TestUpdateChatAfterSendKeepsOtherChanges(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, c := newChatFixture(t, s, false)
	send, _ := s.ChatConversation(ctx, u.ID, c.ID)
	title, pinned, enc := "My name", true, "enc"
	if err := s.PatchChatConversation(ctx, u.ID, c.ID, ChatConversationPatch{Title: &title, Pinned: &pinned, InstructionsEnc: &enc}); err != nil {
		t.Fatal(err)
	}
	send.ModelName, send.CurrentLeafID = "m2", "leaf"
	if err := s.UpdateChatAfterSend(ctx, send); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ChatConversation(ctx, u.ID, c.ID)
	if got.Title != "My name" || !got.Pinned || got.InstructionsEnc != "enc" || got.ModelName != "m2" || got.CurrentLeafID != "leaf" {
		t.Errorf("after the send: %+v", got)
	}
	// A chat with no title yet gets the send's.
	_, _ = s.db.ExecContext(ctx, s.rebind(`UPDATE chat_conversation SET title = '' WHERE id = ?`), c.ID)
	if err := s.UpdateChatAfterSend(ctx, send); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChatConversation(ctx, u.ID, c.ID); got.Title != "hello there" {
		t.Errorf("title = %q", got.Title)
	}
	if err := s.DeleteChatConversation(ctx, u.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateChatAfterSend(ctx, send); !errors.Is(err, ErrNotFound) {
		t.Errorf("send on a deleted chat: %v", err)
	}
}

// Deleting a chat asks its running replies to stop, and nothing is indexed
// for it afterwards.
func TestDeleteChatStopsRunsAndIndexing(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, c := newChatFixture(t, s, false)
	live := &ChatRun{MessageID: "m1", ConversationID: c.ID, UserID: u.ID, Status: ChatStatusStreaming}
	ended := &ChatRun{MessageID: "m2", ConversationID: c.ID, UserID: u.ID, Status: ChatStatusComplete}
	elsewhere := &ChatRun{MessageID: "m3", ConversationID: "other", UserID: u.ID, Status: ChatStatusStreaming}
	for _, r := range []*ChatRun{live, ended, elsewhere} {
		if err := s.InsertChatRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.IndexChatMessage(ctx, u.ID, c.ID, "m1", []string{"h1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteChatConversation(ctx, u.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if stop, err := s.ChatRunsToStop(ctx, []string{live.ID, ended.ID, elsewhere.ID}); err != nil || len(stop) != 1 || stop[0] != live.ID {
		t.Errorf("runs to stop = %v %v, want only the live one", stop, err)
	}
	for _, conv := range []string{c.ID, "purged"} {
		if err := s.IndexChatMessage(ctx, u.ID, conv, "m1", []string{"h1"}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM chat_search_term WHERE user_id = ?`), u.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d search terms for a deleted chat (%v)", n, err)
	}
}

func TestStaleTemporaryChatsIncludeDeletedOnes(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	_, fresh := newChatFixture(t, s, true)
	u, deleted := newChatFixture(t, s, true)
	u2, saved := newChatFixture(t, s, false)
	for user, id := range map[string]string{u.ID: deleted.ID, u2.ID: saved.ID} {
		if err := s.DeleteChatConversation(ctx, user, id); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.StaleTemporaryChats(ctx, time.Now().Add(-time.Hour), 10)
	if err != nil || len(got) != 1 || got[0].ID != deleted.ID {
		t.Fatalf("stale = %+v %v, want only %s (not %s or %s)", got, err, deleted.ID, fresh.ID, saved.ID)
	}
}

// A file storage could not delete outlives the chat and the account content,
// unseen, and is due again a day later.
func TestDetachedChatFilesSurviveThePurge(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, c := newChatFixture(t, s, false)
	add := func() *ChatAttachment {
		a := &ChatAttachment{UserID: u.ID, ConversationID: c.ID, MessageID: "m", Kind: ChatAttachmentFile, StorageRef: "s3:k",
			CreatedAt: time.Now().UTC().Add(-90 * 24 * time.Hour)}
		if err := s.InsertChatAttachment(ctx, a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	kept, gone := add(), add()
	if err := s.DetachChatAttachments(ctx, []string{kept.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeChatConversation(ctx, u.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUserDeleted(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeUserContent(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChatAttachment(ctx, u.ID, kept.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the owner can still open it: %v", err)
	}
	if list, _ := s.ChatAttachmentsByIDs(ctx, u.ID, []string{kept.ID, gone.ID}); len(list) != 0 {
		t.Errorf("the owner can still send it: %d", len(list))
	}
	if due, _ := s.StaleUnboundChatAttachments(ctx, time.Now().UTC().Add(-24*time.Hour), 10); len(due) != 0 {
		t.Errorf("tried again at once: %d", len(due))
	}
	due, err := s.StaleUnboundChatAttachments(ctx, time.Now().UTC().Add(time.Minute), 10)
	if err != nil || len(due) != 1 || due[0].ID != kept.ID || due[0].StorageRef != "s3:k" {
		t.Fatalf("due later = %+v %v", due, err)
	}
}

func TestChatAdminLimitsCountCharacters(t *testing.T) {
	c := DefaultChatAdminSettings()
	letters := func(n int) string {
		r := make([]rune, n)
		for i := range r {
			r[i] = 'ж'
		}
		return string(r)
	}
	c.OrgInstructions, c.StarterPrompts, c.Access.Message = letters(ChatOrgInstructionsMax), []string{letters(ChatStarterPromptMax)}, letters(300)
	if err := c.Validate(); err != nil {
		t.Errorf("texts at their limits: %v", err)
	}
	c.OrgInstructions += "ж"
	if err := c.Validate(); err == nil {
		t.Error("one letter over the limit is accepted")
	}
}

// A change to a chat writes only what it names, so what a send wrote since the
// chat was read stays. A deleted chat is reported.
func TestPatchChatConversationKeepsOtherChanges(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, c := newChatFixture(t, s, false)
	send, _ := s.ChatConversation(ctx, u.ID, c.ID)
	send.ModelName, send.CurrentLeafID = "m2", "leaf"
	if err := s.UpdateChatAfterSend(ctx, send); err != nil {
		t.Fatal(err)
	}
	text, yes, no := "x", true, false
	for _, step := range []struct {
		patch ChatConversationPatch
		want  ChatConversation
	}{
		{ChatConversationPatch{}, ChatConversation{Title: "hello there", ModelName: "m2", CurrentLeafID: "leaf"}},
		{ChatConversationPatch{Pinned: &yes}, ChatConversation{Title: "hello there", ModelName: "m2", CurrentLeafID: "leaf", Pinned: true}},
		{ChatConversationPatch{Title: &text}, ChatConversation{Title: "x", ModelName: "m2", CurrentLeafID: "leaf", Pinned: true}},
		{ChatConversationPatch{InstructionsEnc: &text, Pinned: &no}, ChatConversation{Title: "x", ModelName: "m2", CurrentLeafID: "leaf", InstructionsEnc: "x"}},
		{ChatConversationPatch{ModelName: &text, CurrentLeafID: &text}, ChatConversation{Title: "x", ModelName: "x", CurrentLeafID: "x", InstructionsEnc: "x"}},
	} {
		if err := s.PatchChatConversation(ctx, u.ID, c.ID, step.patch); err != nil {
			t.Fatal(err)
		}
		got, err := s.ChatConversation(ctx, u.ID, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Title != step.want.Title || got.ModelName != step.want.ModelName || got.CurrentLeafID != step.want.CurrentLeafID || got.Pinned != step.want.Pinned || got.InstructionsEnc != step.want.InstructionsEnc {
			t.Errorf("after %+v: %+v", step.patch, got)
		}
	}
	if err := s.PatchChatConversation(ctx, "someone else", c.ID, ChatConversationPatch{Pinned: &yes}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another person's chat: %v", err)
	}
	if err := s.DeleteChatConversation(ctx, u.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PatchChatConversation(ctx, u.ID, c.ID, ChatConversationPatch{Pinned: &yes}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted chat: %v", err)
	}
}
