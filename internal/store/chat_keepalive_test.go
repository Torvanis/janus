package store

import (
	"context"
	"testing"
	"time"
)

// A media tool keeps its run alive while it waits on a job: the heartbeat
// moves, the flush loop's sequence does not, and the reaper leaves the run
// alone. Runs on Postgres too (JANUS_ROLLUP_TEST_DATABASE_URL), where seq is
// a 32-bit integer: the old keep-alive wrote a millisecond clock into it,
// the UPDATE failed, and every video or image that took over 30 s was
// reaped as "The server handling this reply stopped before it finished."
func TestKeepChatRunAlive(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, _, err := s.UpsertUserFromIdentity(ctx, "sub-keepalive", "keepalive@example.com", "Keep", true, false)
	if err != nil {
		t.Fatal(err)
	}
	c := &ChatConversation{UserID: u.ID, ModelName: "m", Title: "t"}
	if err := s.CreateChatConversation(ctx, c); err != nil {
		t.Fatal(err)
	}
	m := &ChatMessage{ConversationID: c.ID, Role: ChatRoleAssistant, Status: ChatStatusStreaming}
	if err := s.InsertChatMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	run := &ChatRun{MessageID: m.ID, ConversationID: c.ID, UserID: u.ID, Status: ChatStatusStreaming}
	if err := s.InsertChatRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HeartbeatChatRun(ctx, run.ID, 24); err != nil {
		t.Fatal(err)
	}
	// The run went quiet 40 s ago (a video job is rendering).
	if err := s.exec(ctx, `UPDATE chat_run SET heartbeat_at = ? WHERE id = ?`, FormatTime(time.Now().Add(-40*time.Second)), run.ID); err != nil {
		t.Fatal(err)
	}
	stop, err := s.KeepChatRunAlive(ctx, run.ID)
	if err != nil || stop {
		t.Fatalf("keep alive = %v %v", stop, err)
	}
	if n, err := s.ReapChatRuns(ctx, time.Now().Add(-30*time.Second)); err != nil || n != 0 {
		t.Fatalf("reaped a run that was kept alive: %d %v", n, err)
	}
	got, err := s.ChatRun(ctx, u.ID, run.ID)
	if err != nil || got.Seq != 24 || got.Status != ChatStatusStreaming {
		t.Fatalf("run after keep alive = %+v %v", got, err)
	}
	if err := s.RequestChatRunCancel(ctx, u.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	if stop, err := s.KeepChatRunAlive(ctx, run.ID); err != nil || !stop {
		t.Fatalf("stop request not reported: %v %v", stop, err)
	}
}
