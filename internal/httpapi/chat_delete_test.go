package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// Deleting a chat, on any replica, stops the reply being written in it: no
// more paid calls, and no file or search term is stored for it.
func TestChatDeleteStopsTheRunningReply(t *testing.T) {
	for _, where := range []string{"same replica", "other replica"} {
		t.Run(where, func(t *testing.T) {
			h, sess := chatHarness(t)
			on := h.handler
			if where == "other replica" {
				on = chatReplicaB(t, h)
			}
			f := newFakeToolUpstream(t, h)
			hold, in := make(chan struct{}), make(chan struct{})
			old := chatFetchPage
			t.Cleanup(func() { chatFetchPage = old })
			chatFetchPage = func(_ context.Context, raw string) (*websearch.Page, error) {
				close(in)
				<-hold // a page that ignores the stop: the reply has to notice
				return &websearch.Page{URL: raw, Title: "T", Text: "x"}, nil
			}
			f.call = []struct{ name, args string }{{"read_page", `{"url":"https://example.com/a"}`}, {"create_file", `{"filename":"left.txt","content":"private words"}`}}
			f.reply = "zebra answer"
			conv := chatConversationFor(t, h, sess, "test-model")
			run := chatSend(t, h, sess, conv, map[string]any{"content": "go"})["run_id"].(string)
			<-in
			before := len(f.chats())
			if rec := doOn(on, sess, http.MethodDelete, "/api/v1/chat/conversations/"+conv); rec.Code != http.StatusNoContent {
				t.Fatalf("delete %d", rec.Code)
			}
			time.Sleep(3 * chatStopPollEvery)
			close(hold)
			if _, done := chatEvents(t, h, sess, run, ""); done["status"] != store.ChatStatusStopped {
				t.Errorf("the reply ended %v, want stopped", done["status"])
			}
			if n := len(f.chats()) - before; n > 0 {
				t.Errorf("the deleted chat's reply made %d more model calls", n)
			}
			var terms int
			_ = h.store.DB().QueryRow(`SELECT COUNT(*) FROM chat_search_term WHERE conversation_id = ?`, conv).Scan(&terms)
			if terms > 0 {
				t.Errorf("%d search terms stored for a deleted chat", terms)
			}
		})
	}
}

// A file that was being made when the chat was deleted is not kept.
func TestChatDeleteKeepsNoFileMadeMeanwhile(t *testing.T) {
	h, sess := chatHarness(t)
	conv := chatConversationFor(t, h, sess, "test-model")
	if rec := h.doAsSession(sess, http.MethodDelete, "/api/v1/chat/conversations/"+conv, nil); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	if _, err := h.server.chatStoreMedia(context.Background(), h.user.ID, conv, "m", "late.txt", store.ChatAttachmentFile, "text/plain", []byte("late")); err == nil {
		t.Error("a file was stored for a deleted chat")
	}
	var files, objects int
	_ = h.store.DB().QueryRow(`SELECT COUNT(*) FROM chat_attachment`).Scan(&files)
	_ = h.store.DB().QueryRow(`SELECT COUNT(*) FROM blob_object`).Scan(&objects)
	if files+objects != 0 {
		t.Errorf("%d rows and %d objects left", files, objects)
	}
}

// A temporary chat the person deletes goes with the next sweep, not after
// the 30 days other deleted chats are held.
func TestChatDeletedTemporaryChatIsRemovedAtOnce(t *testing.T) {
	h, sess := chatHarness(t)
	conv := chatCreate(t, h, sess, map[string]any{"model": "test-model", "temporary": true})
	saved := chatCreate(t, h, sess, map[string]any{"model": "test-model"})
	for _, id := range []string{conv, saved} {
		chatTurn(t, h, sess, id, "secret")
		h.doAsSession(sess, http.MethodDelete, "/api/v1/chat/conversations/"+id, nil)
	}
	h.server.chatSweepTemporary(context.Background(), time.Now())
	if msgs, _ := h.store.ListChatMessages(context.Background(), conv); len(msgs) > 0 {
		t.Errorf("%d messages of the deleted temporary chat are still stored", len(msgs))
	}
	if msgs, _ := h.store.ListChatMessages(context.Background(), saved); len(msgs) != 2 {
		t.Errorf("a saved chat keeps its 30 days: %d messages left, want 2", len(msgs))
	}
}

// One daily purge removes every chat past its 30 days, however many.
func TestPurgeCatchesUpWithDeletedChats(t *testing.T) {
	h, _ := chatHarness(t)
	ctx := context.Background()
	for i := range 2*chatSweepBatch + 50 {
		c := &store.ChatConversation{UserID: h.user.ID, Title: fmt.Sprint(i), ModelName: "test-model"}
		if err := h.store.CreateChatConversation(ctx, c); err != nil {
			t.Fatal(err)
		}
		if err := h.store.DeleteChatConversation(ctx, h.user.ID, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.server.PurgeHeldContent(ctx, time.Now().Add(31*24*time.Hour)); n != 2*chatSweepBatch+50 {
		t.Errorf("purged %d, want %d", n, 2*chatSweepBatch+50)
	}
}

// Batches that remove nothing end the purge instead of repeating for ever.
func TestPurgeStopsWhenNothingGoes(t *testing.T) {
	calls := 0
	if n := purgeInBatches(context.Background(), 10, func() (int, int) { calls++; return 10, 0 }); n != 0 || calls != 1 {
		t.Errorf("purged %d in %d batches", n, calls)
	}
}

// A file whose object cannot be deleted from storage stays on record, out of
// its owner's reach, and is deleted by a later sweep. The chat goes anyway.
func TestChatFileThatCouldNotBeDeletedIsRetried(t *testing.T) {
	h, sess := chatHarness(t)
	ctx := context.Background()
	conv := chatCreate(t, h, sess, map[string]any{"model": "test-model"})
	ok, err := h.server.chatStoreMedia(ctx, h.user.ID, conv, "m", "ok.txt", store.ChatAttachmentFile, "text/plain", []byte("ok"))
	if err != nil {
		t.Fatal(err)
	}
	stuck := &store.ChatAttachment{UserID: h.user.ID, ConversationID: conv, MessageID: "m", Kind: store.ChatAttachmentFile, StorageRef: "s3:chat/u/file"} // S3 is not set up: unreachable
	if err := h.store.InsertChatAttachment(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	status := func(id string) (s string) {
		_ = h.store.DB().QueryRow(`SELECT status FROM chat_attachment WHERE id = ?`, id).Scan(&s)
		return s
	}
	h.doAsSession(sess, http.MethodDelete, "/api/v1/chat/conversations/"+conv, nil)
	h.server.PurgeHeldContent(ctx, time.Now().Add(31*24*time.Hour))
	if status(ok.ID) != "" {
		t.Error("a deleted file's row was kept")
	}
	if status(stuck.ID) != store.ChatAttachmentDeleting {
		t.Fatalf("the file is still in storage, but its only record is %q", status(stuck.ID))
	}
	if rec := h.doAsSession(sess, http.MethodGet, "/api/v1/chat/attachments/"+stuck.ID+"/content", nil); rec.Code != http.StatusNotFound {
		t.Errorf("the owner still gets %d for a deleted file", rec.Code)
	}
	var chats int
	_ = h.store.DB().QueryRow(`SELECT COUNT(*) FROM chat_conversation WHERE id = ?`, conv).Scan(&chats)
	if chats != 0 {
		t.Error("the chat was not purged")
	}
	// Storage is back a day later (the object now has a reachable ref).
	if _, err := h.store.DB().Exec(`UPDATE chat_attachment SET storage_ref = 'database:chat/u/file' WHERE id = ?`, stuck.ID); err != nil {
		t.Fatal(err)
	}
	backdate(t, h, "chat_attachment", "created_at", stuck.ID, 25*time.Hour)
	h.server.chatSweepAttachments(ctx)
	if status(stuck.ID) != "" {
		t.Error("the sweep did not delete the file")
	}
}
