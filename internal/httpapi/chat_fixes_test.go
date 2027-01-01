package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// flakyVideo answers the first status checks of a video job with status, and
// counts the checks and the cancels.
func flakyVideo(t *testing.T, h *harness, status, times int) (f *fakeToolUpstream, polls, cancels *atomic.Int32) {
	t.Helper()
	v := store.DefaultMediaStorageSetting()
	v.VideoJobs = false
	if err := h.store.PutMediaStorageSetting(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	f = newFakeToolUpstream(t, h)
	polls, cancels = &atomic.Int32{}, &atomic.Int32{}
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			cancels.Add(1)
			_, _ = w.Write([]byte(`{"id":"vid_1","deleted":true}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/videos/vid_1" && int(polls.Add(1)) <= times {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"message":"try again"}}`))
			return
		}
		inner.ServeHTTP(w, r)
	})
	addMediaModel(t, h, "test-video", []string{"video"})
	f.call = []struct{ name, args string }{{"create_video", `{"prompt":"a boat"}`}}
	return f, polls, cancels
}

// A status check that fails for a moment does not lose the video.
func TestChatVideoSurvivesAFailedStatusCheck(t *testing.T) {
	h, sess := chatHarness(t)
	_, polls, cancels := flakyVideo(t, h, http.StatusInternalServerError, 1)
	_, done := toolChat(t, h, sess, map[string]any{"content": "video"})
	if a, _ := done["attachments"].([]any); len(a) != 1 || cancels.Load() != 0 {
		t.Errorf("polls=%d cancels=%d attachments=%v activity=%v", polls.Load(), cancels.Load(), done["attachments"], done["activity"])
	}
}

// A job Janus gives up on is canceled, so nobody pays for a video that is
// never delivered.
func TestChatVideoGivenUpIsCanceled(t *testing.T) {
	h, sess := chatHarness(t)
	_, polls, cancels := flakyVideo(t, h, http.StatusForbidden, 100)
	_, done := toolChat(t, h, sess, map[string]any{"content": "video"})
	if a, _ := done["attachments"].([]any); len(a) != 0 || polls.Load() != 1 || cancels.Load() != 1 {
		t.Errorf("polls=%d cancels=%d attachments=%v, want 1, 1 and none", polls.Load(), cancels.Load(), done["attachments"])
	}
}

// A reply reading slow pages is alive: the reaper leaves it alone and a page
// following it on another replica sees its real end.
func TestChatReplyReadingSlowPagesIsNotReaped(t *testing.T) {
	h, sess := chatHarness(t)
	b := chatReplicaB(t, h)
	old := chatFetchPage
	t.Cleanup(func() { chatFetchPage = old })
	in, hold := make(chan struct{}), make(chan struct{})
	chatFetchPage = func(_ context.Context, raw string) (*websearch.Page, error) {
		close(in)
		<-hold
		return &websearch.Page{URL: raw, Title: "T", Text: "x"}, nil
	}
	f := newFakeToolUpstream(t, h)
	f.call = []struct{ name, args string }{{"read_page", `{"url":"https://example.com/a"}`}}
	conv := chatConversationFor(t, h, sess, "test-model")
	run := chatSend(t, h, sess, conv, map[string]any{"content": "read"})["run_id"].(string)
	<-in
	start, err := h.store.ChatRun(context.Background(), h.user.ID, run)
	if err != nil {
		t.Fatal(err)
	}
	// Wait for a heartbeat instead of a fixed time: a loaded machine is slow.
	beat := start
	for end := time.Now().Add(20 * time.Second); !beat.HeartbeatAt.After(start.HeartbeatAt.Add(2*chatFlushEvery)) && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
		beat, _ = h.store.ChatRun(context.Background(), h.user.ID, run)
	}
	if !beat.HeartbeatAt.After(start.HeartbeatAt.Add(2 * chatFlushEvery)) {
		t.Error("no heartbeat while a page is read")
	}
	if n, _ := h.store.ReapChatRuns(context.Background(), start.HeartbeatAt.Add(chatFlushEvery)); n != 0 {
		t.Error("the reaper took a live reply for a dead one")
	}
	close(hold)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/runs/"+run+"/events", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: sess.ID})
	rec := httptest.NewRecorder()
	b.ServeHTTP(rec, req)
	if body := rec.Body.String(); strings.Contains(body, `"status":"interrupted"`) || !strings.Contains(body, `"status":"complete"`) {
		t.Errorf("the other replica said: %s", body)
	}
}

// Compare: one recording is transcribed once, whatever the number of models.
func TestChatCompareTranscribesARecordingOnce(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeMediaUpstream(t, h)
	f.slow = 500 * time.Millisecond // every reply asks before the first text is there
	addMediaModel(t, h, "stt-1", []string{"stt"})
	addMediaModel(t, h, "chat-b", []string{"chat"})
	addMediaModel(t, h, "chat-c", []string{"chat"})
	up := chatUploadOK(t, h, sess, "memo.mp3", testMP3)
	conv := chatConversationFor(t, h, sess, "test-model")
	out := chatSend(t, h, sess, conv, map[string]any{"content": "what is said?", "model": "test-model",
		"compare_models": []string{"chat-b", "chat-c"}, "attachment_ids": []any{up["id"]}})
	runs := []string{out["run_id"].(string)}
	for _, c := range out["compare"].([]any) {
		runs = append(runs, c.(map[string]any)["run_id"].(string))
	}
	for _, run := range runs {
		if _, done := chatEvents(t, h, sess, run, ""); done["status"] != store.ChatStatusComplete {
			t.Errorf("reply %v: %v", done["status"], done["error_message"])
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	heard := 0
	for _, b := range f.bodies {
		if strings.Contains(b, `"stream":true`) && strings.Contains(b, "old mill at noon") {
			heard++
		}
	}
	if f.transcribes != 1 || heard != 3 {
		t.Errorf("transcribed (and billed) %d times, %d models got the text; want 1 and 3", f.transcribes, heard)
	}
}

// duringSend runs sql on the conversation in the middle of the next send,
// after it read the conversation and before it writes it back.
func duringSend(t *testing.T, h *harness, set string) {
	t.Helper()
	if _, err := h.store.DB().Exec(`CREATE TRIGGER during_send AFTER INSERT ON chat_run BEGIN
		UPDATE chat_conversation SET ` + set + ` WHERE id = NEW.conversation_id; END`); err != nil {
		t.Fatal(err)
	}
}

// A rename and a pin made in another tab while a message is sent are kept.
func TestChatSendKeepsARenameMadeMeanwhile(t *testing.T) {
	h, sess := chatHarness(t)
	conv := chatConversationFor(t, h, sess, "test-model")
	duringSend(t, h, `title = 'My name', pinned = 1`)
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "hello there"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	c, err := h.store.ChatConversation(context.Background(), h.user.ID, conv)
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "My name" || !c.Pinned {
		t.Errorf("undone: %q pinned=%v", c.Title, c.Pinned)
	}
	if v := sent["conversation"].(map[string]any); v["title"] != "My name" || v["pinned"] != true {
		t.Errorf("the page is told %v pinned=%v", v["title"], v["pinned"])
	}
	if c.CurrentLeafID != sent["assistant_message"].(map[string]any)["id"] {
		t.Error("the send did not move the chat to its reply")
	}
}

// A chat deleted while a message is sent answers 404, and the reply that had
// just started is stopped.
func TestChatSendToAChatDeletedMeanwhile(t *testing.T) {
	h, sess := chatHarness(t)
	conv := chatConversationFor(t, h, sess, "test-model")
	h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"Half an ans"}}]}`}
	h.streamHold = make(chan struct{})
	t.Cleanup(func() { close(h.streamHold) })
	duringSend(t, h, `deleted_at = '2026-01-01T00:00:00Z'`)
	if rec := h.doAsSession(sess, http.MethodPost, "/api/v1/chat/conversations/"+conv+"/messages", map[string]any{"content": "hi"}); rec.Code != http.StatusNotFound {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	status := ""
	for end := time.Now().Add(20 * time.Second); status != store.ChatStatusStopped && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		_ = h.store.DB().QueryRow(`SELECT status FROM chat_run WHERE conversation_id = ?`, conv).Scan(&status)
	}
	if status != store.ChatStatusStopped {
		t.Errorf("the reply is still %s", status)
	}
}

// Exports and shared links keep replies that are only a picture (by its
// file name) or only a question card.
func TestChatExportKeepsRepliesWithoutText(t *testing.T) {
	h, sess := chatHarness(t)
	ctx := context.Background()
	conv := chatConversationFor(t, h, sess, "test-model")
	last := func(change func(m *store.ChatMessage)) {
		t.Helper()
		msgs, _ := h.store.ListChatMessages(ctx, conv)
		m := msgs[len(msgs)-1]
		m.ContentEnc = ""
		change(m)
		if err := h.store.UpdateChatMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	chatTurn(t, h, sess, conv, "draw a cat")
	last(func(m *store.ChatMessage) {
		if err := h.server.chatStoreGeneratedImage(ctx, h.user.ID, conv, m.ID, 1, testPNG(t, 4, 4)); err != nil {
			t.Fatal(err)
		}
	})
	chatTurn(t, h, sess, conv, "make it blue")
	last(func(m *store.ChatMessage) {
		m.ExtrasEnc = h.server.chatEncodeExtras(&chatExtras{Question: &chatQuestion{Questions: []chatQuestionItem{
			{Question: "Which blue?", Options: []chatQuestionOpt{{Label: "Navy"}, {Label: "Sky"}}}}}})
	})
	chatTurn(t, h, sess, conv, "forget it")
	last(func(*store.ChatMessage) {}) // an empty reply: still left out

	rec := h.doAsSession(sess, http.MethodGet, "/api/v1/chat/conversations/"+conv+"/export?format=json", nil)
	var out chatExport
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 5 {
		t.Fatalf("export has %d messages, want 5: %s", len(out.Messages), rec.Body)
	}
	if a := out.Messages[1].Attachments; len(a) != 1 || a[0] != "image-1.png" {
		t.Errorf("the picture reply lists %v", a)
	}
	if c := out.Messages[3].Content; c != "Which blue?\n\n- Navy\n- Sky" {
		t.Errorf("the question reads %q", c)
	}
	md := h.doAsSession(sess, http.MethodGet, "/api/v1/chat/conversations/"+conv+"/export", nil).Body.String()
	if !strings.Contains(md, "📎 image-1.png") || !strings.Contains(md, "- Navy") {
		t.Errorf("markdown: %s", md)
	}
}

// A chat whose first message was edited still gets its short name; one a
// person renamed does not.
func TestChatWithAnEditedFirstMessageIsNamed(t *testing.T) {
	h, sess := chatHarness(t)
	h.server.Config.ChatAutoTitle = true
	ctx := context.Background()
	conv := chatConversationFor(t, h, sess, "test-model")
	chatTurn(t, h, sess, conv, "first wording")
	edited := chatSend(t, h, sess, conv, map[string]any{"content": "better wording", "parent_id": ""})
	chatEvents(t, h, sess, edited["run_id"].(string), "")
	plan := func() bool {
		c, _ := h.store.ChatConversation(ctx, h.user.ID, conv)
		msgs, _ := h.store.ListChatMessages(ctx, conv)
		_, ok := h.server.chatPlanNaming(ctx, c, msgs)
		return ok
	}
	if !plan() {
		t.Error("naming skips the chat as if a person had named it")
	}
	h.doAsSession(sess, http.MethodPatch, "/api/v1/chat/conversations/"+conv, map[string]any{"title": "My name"})
	if plan() {
		t.Error("a name a person gave would be replaced")
	}
}

// Limits given in characters count characters, not bytes.
func TestChatLengthLimitsCountCharacters(t *testing.T) {
	h, sess := chatHarness(t)
	conv := chatConversationFor(t, h, sess, "test-model")
	for _, tc := range []struct {
		method, path string
		body         func(text string) map[string]any
		limit        int
		ok           int
	}{
		{http.MethodPost, "/api/v1/chat/memory", func(s string) map[string]any { return map[string]any{"content": s} }, 500, http.StatusOK},
		{http.MethodPut, "/api/v1/chat/settings", func(s string) map[string]any { return map[string]any{"instructions": s} }, 8000, http.StatusOK},
		{http.MethodPatch, "/api/v1/chat/conversations/" + conv, func(s string) map[string]any { return map[string]any{"instructions": s} }, 8000, http.StatusOK},
		{http.MethodPost, "/api/v1/chat/prompts", func(s string) map[string]any { return map[string]any{"name": "p", "body": s} }, 20000, http.StatusCreated},
	} {
		if rec := h.doAsSession(sess, tc.method, tc.path, tc.body(strings.Repeat("ж", tc.limit))); rec.Code != tc.ok {
			t.Errorf("%s: %d letters: %d %s", tc.path, tc.limit, rec.Code, rec.Body)
		}
		if rec := h.doAsSession(sess, tc.method, tc.path, tc.body(strings.Repeat("ж", tc.limit+1))); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d letters: %d, want 400", tc.path, tc.limit+1, rec.Code)
		}
	}
}

// A long memory the model saves is cut between letters.
func TestChatRememberCutsBetweenLetters(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	f.call = []struct{ name, args string }{{"remember", `{"fact":"a` + strings.Repeat("ж", 600) + `"}`}}
	toolChat(t, h, sess, map[string]any{"content": "remember this"})
	mems, err := h.store.ChatMemories(context.Background(), h.user.ID)
	if err != nil || len(mems) != 1 {
		t.Fatalf("memories = %d %v", len(mems), err)
	}
	if got := h.server.chatDecrypt(mems[0].ContentEnc); got != "a"+strings.Repeat("ж", 499) {
		t.Errorf("saved %d bytes: %q", len(got), got)
	}
}
