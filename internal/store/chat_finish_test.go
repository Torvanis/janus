package store

import (
	"context"
	"testing"
	"time"
)

// A reply's final writes are retried after a timeout whose write may have
// committed anyway, possibly long after the fact. They must be idempotent,
// take over a reply the reaper wrongly called interrupted, and never revive a
// deleted reply or overwrite a different final state.
func TestFinishChatWritesAreSafeToRetry(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, _, err := s.UpsertUserFromIdentity(ctx, "sub-finish", "finish@example.com", "Finish", true, false)
	if err != nil {
		t.Fatal(err)
	}
	c := &ChatConversation{UserID: u.ID, ModelName: "m", Title: "t"}
	if err := s.CreateChatConversation(ctx, c); err != nil {
		t.Fatal(err)
	}
	reply := func() (*ChatMessage, *ChatRun) {
		t.Helper()
		m := &ChatMessage{ConversationID: c.ID, Role: ChatRoleAssistant, Status: ChatStatusStreaming}
		if err := s.InsertChatMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		r := &ChatRun{MessageID: m.ID, ConversationID: c.ID, UserID: u.ID, Status: ChatStatusStreaming}
		if err := s.InsertChatRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		return m, r
	}
	state := func(m *ChatMessage, r *ChatRun) (msg, run string, tokens int64) {
		t.Helper()
		gm, err := s.ChatMessage(ctx, m.ID)
		if err != nil {
			t.Fatal(err)
		}
		gr, err := s.ChatRun(ctx, u.ID, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return gm.Status, gr.Status, gm.TokensOut
	}

	// Stopped, then the same write again (a retry after a commit that
	// reported a timeout), then the second write with the usage.
	m, r := reply()
	m.Status, m.ContentEnc = ChatStatusStopped, "partial"
	for range 2 {
		if err := s.FinishChatMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishChatRun(ctx, r.ID, ChatStatusStopped); err != nil {
			t.Fatal(err)
		}
	}
	m.TokensOut = 7
	if err := s.FinishChatMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	if msg, run, tok := state(m, r); msg != ChatStatusStopped || run != ChatStatusStopped || tok != 7 {
		t.Fatalf("after repeated stopped writes: message %s, run %s, tokens %d", msg, run, tok)
	}
	// A late retry with a different final state does not overwrite it.
	late := *m
	late.Status, late.TokensOut = ChatStatusError, 0
	if err := s.FinishChatMessage(ctx, &late); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChatRun(ctx, r.ID, ChatStatusError); err != nil {
		t.Fatal(err)
	}
	if msg, run, tok := state(m, r); msg != ChatStatusStopped || run != ChatStatusStopped || tok != 7 {
		t.Fatalf("a late different final write overwrote the reply: message %s, run %s, tokens %d", msg, run, tok)
	}

	// The reaper took a reply whose owner was stuck on the database for
	// dead; the owner's final write still lands.
	m2, r2 := reply()
	if err := s.exec(ctx, `UPDATE chat_run SET heartbeat_at = ? WHERE id = ?`, FormatTime(time.Now().Add(-time.Minute)), r2.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReapChatRuns(ctx, time.Now().Add(-30*time.Second)); err != nil || n != 1 {
		t.Fatalf("reap = %d %v", n, err)
	}
	m2.Status = ChatStatusStopped
	if err := s.FinishChatMessage(ctx, m2); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChatRun(ctx, r2.ID, ChatStatusStopped); err != nil {
		t.Fatal(err)
	}
	if msg, run, _ := state(m2, r2); msg != ChatStatusStopped || run != ChatStatusStopped {
		t.Fatalf("final write after the reaper: message %s, run %s", msg, run)
	}
	if got, _ := s.ChatMessage(ctx, m2.ID); got.ErrorCode != "" {
		t.Fatalf("stopped reply kept the reaper's error %q", got.ErrorCode)
	}

	// A deleted reply stays deleted.
	m3, r3 := reply()
	if err := s.exec(ctx, `DELETE FROM chat_run WHERE id = ?`, r3.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `DELETE FROM chat_message WHERE id = ?`, m3.ID); err != nil {
		t.Fatal(err)
	}
	m3.Status = ChatStatusStopped
	if err := s.FinishChatMessage(ctx, m3); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChatRun(ctx, r3.ID, ChatStatusStopped); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChatMessage(ctx, m3.ID); err != ErrNotFound {
		t.Fatalf("deleted reply after a late final write: %v", err)
	}
	if _, err := s.ChatRun(ctx, u.ID, r3.ID); err != ErrNotFound {
		t.Fatalf("deleted run after a late final write: %v", err)
	}
}
