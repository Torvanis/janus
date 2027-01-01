package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// A shutdown lets a reply that nobody's connection holds open finish within
// the grace period. One still going when that ends keeps its text and is
// marked interrupted before the process exits.
func TestShutdownWaitsForChatReplies(t *testing.T) {
	for _, finishes := range []bool{true, false} {
		h, sess := chatHarness(t)
		ctx := context.Background()
		h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"Half an ans"},"finish_reason":"stop"}]}`}
		h.streamHold, h.streamSent = make(chan struct{}), make(chan struct{}, 4)
		conv := chatConversationFor(t, h, sess, "test-model")
		sent := chatSend(t, h, sess, conv, map[string]any{"content": "go"})
		<-h.streamSent
		grace, cancel := context.WithTimeout(ctx, 30*time.Second)
		h.server.BeginDrain()
		if finishes {
			time.AfterFunc(300*time.Millisecond, func() { close(h.streamHold) })
		} else {
			grace, cancel = context.WithTimeout(ctx, 300*time.Millisecond)
			t.Cleanup(func() { close(h.streamHold) })
		}
		h.server.FinishChatReplies(grace)
		cancel()
		drain, cancel := context.WithTimeout(ctx, 30*time.Second)
		if left := h.server.WaitChatReplies(drain); left != 0 {
			t.Fatalf("%d replies left", left)
		}
		cancel()
		run, err := h.store.ChatRun(ctx, h.user.ID, sent["run_id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		m, err := h.store.ChatMessage(ctx, sent["assistant_message"].(map[string]any)["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		want, code := store.ChatStatusComplete, ""
		if !finishes {
			want, code = store.ChatStatusInterrupted, store.ChatInterruptedCode
		}
		if run.Status != want || m.Status != want || m.ErrorCode != code || h.server.chatDecrypt(m.ContentEnc) != "Half an ans" {
			t.Errorf("finishes %v: run %s, reply %s %q with text %q", finishes, run.Status, m.Status, m.ErrorCode, h.server.chatDecrypt(m.ContentEnc))
		}
	}
}

// A video made in a chat is kept once, with the chat: the job Janus ran for it
// leaves no second copy under the person's files.
func TestChatVideoIsKeptOnce(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	addMediaModel(t, h, "test-video", []string{"video"})
	f.call = []struct{ name, args string }{{"create_video", `{"prompt":"a boat"}`}}
	_, done := toolChat(t, h, sess, map[string]any{"content": "video"})
	att, _ := done["attachments"].([]any)
	if len(att) != 1 {
		t.Fatalf("done %v", done)
	}
	files, err := h.store.MediaFilesForOwner(context.Background(), store.ObjectOwnerUser, h.user.ID, 10)
	if err != nil || len(files) != 0 {
		t.Errorf("%d more copies are kept under Files (%v)", len(files), err)
	}
	id := att[0].(map[string]any)["id"].(string)
	if rec := h.doAsSession(sess, http.MethodGet, "/api/v1/chat/attachments/"+id+"/content", nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Errorf("the chat's own video: %d, %d bytes", rec.Code, rec.Body.Len())
	}
}
