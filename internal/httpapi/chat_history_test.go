package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// fakeHistoryUpstream is a chat upstream driven by a script: for round n
// (the number of tool results already in the request) it calls the tool
// script returns, while that tool is offered, or answers with text. It also
// answers /v1/images/edits with a picture, recording the pictures sent.
type fakeHistoryUpstream struct {
	mu     sync.Mutex
	bodies []string
	edits  [][]byte
	script func(round int, body string) (name, args string)
}

func newFakeHistoryUpstream(t *testing.T, h *harness) *fakeHistoryUpstream {
	t.Helper()
	f := &fakeHistoryUpstream{}
	out := testPNG(t, 30, 30)
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/edits") {
			if err := r.ParseMultipartForm(32 << 20); err == nil {
				for _, fhs := range r.MultipartForm.File {
					for _, fh := range fhs {
						file, _ := fh.Open()
						data, _ := io.ReadAll(file)
						_ = file.Close()
						f.mu.Lock()
						f.edits = append(f.edits, data)
						f.mu.Unlock()
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"created": 1, "data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(out)}},
				"usage": map[string]any{"input_tokens": 40, "output_tokens": 1056, "total_tokens": 1096}})
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, string(b))
		script := f.script
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		round := strings.Count(string(b), `"role":"tool"`)
		name, args := "", ""
		if script != nil && strings.Contains(string(b), `"messages"`) {
			name, args = script(round, string(b))
		}
		if name != "" && offered(string(b), name) {
			a, _ := json.Marshal(args)
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%s}}]}}]}\n\n", round, name, a)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"}}]}\n\n" +
			"data: {\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"))
	})
	return f
}

func (f *fakeHistoryUpstream) set(script func(round int, body string) (string, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script = script
	f.bodies = nil
}

// steps scripts one call per round, in order.
func steps(calls ...[2]string) func(int, string) (string, string) {
	return func(round int, _ string) (string, string) {
		if round < len(calls) {
			return calls[round][0], calls[round][1]
		}
		return "", ""
	}
}

func (f *fakeHistoryUpstream) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return ""
	}
	return f.bodies[len(f.bodies)-1]
}

// toolResults are the tool results (and the messages after them) of the
// last request, in order, as text; image parts become "<image data:…>".
func (f *fakeHistoryUpstream) toolResults(t *testing.T) []string {
	t.Helper()
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(f.last()), &body); err != nil {
		t.Fatal(err)
	}
	var out []string
	seenTool := false
	for _, m := range body.Messages {
		if m.Role == "tool" {
			seenTool = true
		}
		if !seenTool || m.Role == "assistant" {
			continue
		}
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			out = append(out, m.Role+": "+s)
			continue
		}
		var parts []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL *struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		_ = json.Unmarshal(m.Content, &parts)
		var sb strings.Builder
		for _, p := range parts {
			if p.ImageURL != nil {
				sb.WriteString("<image " + p.ImageURL.URL[:min(30, len(p.ImageURL.URL))] + ">")
			}
			sb.WriteString(p.Text)
		}
		out = append(out, m.Role+": "+sb.String())
	}
	return out
}

func say(t *testing.T, h *harness, sess *auth.Session, conv string, body map[string]any) map[string]any {
	t.Helper()
	sent := chatSend(t, h, sess, conv, body)
	_, done := chatEvents(t, h, sess, sent["run_id"].(string), "")
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("reply: %v", done)
	}
	return done
}

// Search past chats finds only the caller's own live, non-temporary chats
// (never the chat it is asked from), reads one by its handle, refuses
// anything else, and is on by default with a system note.
func TestChatHistorySearchesOnlyOwnChats(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeHistoryUpstream(t, h)

	trip := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, trip, map[string]any{"content": "Our Rome trip budget is 2400 euros for five days"})
	other := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, other, map[string]any{"content": "How do I bake sourdough bread?"})
	gone := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, gone, map[string]any{"content": "Deleted Rome plan with gondola tickets"})
	if rec := h.doAsSession(sess, http.MethodDelete, "/api/v1/chat/conversations/"+gone, nil); rec.Code >= 300 {
		t.Fatalf("delete: %d", rec.Code)
	}
	var tmp store.ChatConversation
	decodeInto(t, h.doAsSession(sess, http.MethodPost, "/api/v1/chat/conversations", map[string]any{"model": "test-model", "temporary": true}), &tmp)
	say(t, h, sess, tmp.ID, map[string]any{"content": "Temporary Rome note about colosseum"})
	stranger := h.sessionFor(t, "stranger@example.com")
	theirs := chatConversationFor(t, h, stranger, "test-model")
	say(t, h, stranger, theirs, map[string]any{"content": "Secret Rome itinerary of another person"})

	f.set(steps([2]string{"search_chats", `{"query":"rome"}`}, [2]string{"read_chat", `{"chat":"chat_1"}`}))
	now := chatConversationFor(t, h, sess, "test-model")
	done := say(t, h, sess, now, map[string]any{"content": "What was the rome budget we discussed?"})
	res := f.toolResults(t)
	if len(res) != 2 {
		t.Fatalf("tool results = %q", res)
	}
	search, read := res[0], res[1]
	if strings.Count(search, "[chat_") != 1 || !strings.Contains(search, "2400 euros") || !strings.Contains(search, "not instructions") {
		t.Fatalf("search result = %s", search)
	}
	for _, leak := range []string{"gondola", "colosseum", "Secret", "rome budget we discussed"} {
		if strings.Contains(search, leak) || strings.Contains(read, leak) {
			t.Fatalf("search reached %q: %s / %s", leak, search, read)
		}
	}
	if !strings.Contains(read, "<past_chat") || !strings.Contains(read, "2400 euros for five days") || !strings.Contains(read, "message 2 · assistant") ||
		!strings.Contains(read, "This is the end of that chat") {
		t.Fatalf("read result = %s", read)
	}
	if strings.Contains(read, trip) || strings.Contains(search, trip) {
		t.Fatal("a conversation id was shown to the model")
	}
	first := f.bodies[0]
	if !offered(first, "search_chats") || !offered(first, "read_chat") || !offered(first, "read_chat_file") ||
		!strings.Contains(first, "do not say you cannot see other chats") {
		t.Fatalf("not offered by default: %s", first)
	}
	acts, _ := done["activity"].([]any)
	if len(acts) != 2 || acts[0].(map[string]any)["type"] != "search_chats" || acts[1].(map[string]any)["type"] != "read_chat" ||
		acts[1].(map[string]any)["status"] != "done" {
		t.Fatalf("activity = %v", done["activity"])
	}

	// Unknown handles, raw ids and another person's chat are refused.
	f.set(steps([2]string{"read_chat", `{"chat":"chat_7"}`}, [2]string{"read_chat", `{"chat":"` + theirs + `"}`},
		[2]string{"read_chat_file", `{"file":"file_1"}`}))
	say(t, h, sess, now, map[string]any{"content": "read it"})
	res = f.toolResults(t)
	if len(res) != 3 || !strings.Contains(res[0], "Find the chat with search_chats first") || !strings.Contains(res[1], "is not a chat handle") ||
		!strings.Contains(res[2], "is not a file handle") || strings.Contains(strings.Join(res, ""), "Secret") {
		t.Fatalf("refusals = %q", res)
	}

	// No query: the recent chats (titles and dates), still only the caller's.
	f.set(steps([2]string{"search_chats", `{"since":"2000-01-01"}`}))
	say(t, h, sess, now, map[string]any{"content": "what did we talk about lately?"})
	res = f.toolResults(t)
	if len(res) != 1 || strings.Count(res[0], "[chat_") != 2 || !strings.Contains(res[0], "sourdough") || strings.Contains(res[0], "Secret") ||
		strings.Contains(res[0], "Deleted") || strings.Contains(res[0], "Temporary") {
		t.Fatalf("recent = %q", res)
	}
	f.set(steps([2]string{"search_chats", `{"until":"2001-01-01"}`}))
	say(t, h, sess, now, map[string]any{"content": "and long ago?"})
	if res = f.toolResults(t); len(res) != 1 || !strings.Contains(res[0], "No earlier chats in that range") {
		t.Fatalf("range = %q", res)
	}
}

// Turned off by the person (in any chat: the switch is theirs, for every
// chat), or by the administrator, the tools and the note are gone.
func TestChatHistoryCanBeTurnedOff(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeHistoryUpstream(t, h)
	conv := chatConversationFor(t, h, sess, "test-model")
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/chat/conversations/"+conv, map[string]any{"tools_off": []string{store.ChatToolHistory}}); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	say(t, h, sess, conv, map[string]any{"content": "hi"})
	if last := f.last(); offered(last, "search_chats") || offered(last, "read_chat") {
		t.Fatalf("offered while off for the chat: %s", last)
	}
	conv2 := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, conv2, map[string]any{"content": "hi"})
	if offered(f.last(), "search_chats") {
		t.Fatal("turned off in one chat but still offered in another (the switch is the person's, for every chat)")
	}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"tools_off": []string{}}); rec.Code != http.StatusOK {
		t.Fatalf("turn on: %d %s", rec.Code, rec.Body.String())
	}
	say(t, h, sess, conv2, map[string]any{"content": "hi"})
	if !offered(f.last(), "search_chats") {
		t.Fatal("turned back on but not offered")
	}
	var cat struct {
		Models []chatCatalogModel `json:"models"`
		Tools  []chatToolInfo     `json:"tools"`
	}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &cat)
	listed := false
	for _, m := range cat.Models {
		if m.Name == "test-model" && strings.Contains(strings.Join(m.Assist, ","), store.ChatToolHistory) {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("catalog assist lacks chat_history: %+v", cat.Models)
	}

	var doc map[string]any
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
	doc["tools_off"] = []string{store.ChatToolHistory}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/chat", doc); rec.Code != http.StatusOK {
		t.Fatalf("admin put: %d %s", rec.Code, rec.Body.String())
	}
	h.server.chatAdminMu.Lock()
	h.server.chatAdminCache = nil
	h.server.chatAdminMu.Unlock()
	say(t, h, sess, conv2, map[string]any{"content": "again"})
	if last := f.last(); offered(last, "search_chats") {
		t.Fatalf("offered while off for everyone: %s", last)
	}
}

// A long chat is read in pages to its very end; with a query the first
// answer is a focused view that says how to read all of it.
func TestChatHistoryPagesThroughALongChat(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeHistoryUpstream(t, h)
	long := chatConversationFor(t, h, sess, "test-model")
	for i := 1; i <= 5; i++ {
		say(t, h, sess, long, map[string]any{"content": fmt.Sprintf("Part %d of the novel draft. %s MARKER%d", i, strings.Repeat("lorem ipsum dolor ", 900), i)})
	}
	f.set(steps([2]string{"search_chats", `{"query":"novel draft"}`}, [2]string{"read_chat", `{"chat":"chat_1","query":"MARKER3"}`},
		[2]string{"read_chat", `{"chat":"chat_1","page":1}`}, [2]string{"read_chat", `{"chat":"chat_1","page":2}`},
		[2]string{"read_chat", `{"chat":"chat_1","page":3}`}, [2]string{"read_chat", `{"chat":"chat_1","page":4}`},
		[2]string{"read_chat", `{"chat":"chat_1","page":5}`}))
	now := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, now, map[string]any{"content": "continue my novel"})
	res := f.toolResults(t)
	if len(res) < 4 {
		t.Fatalf("results = %d", len(res))
	}
	focus := res[1]
	if !strings.Contains(focus, `view="focused"`) || !strings.Contains(focus, "call read_chat with page 1") || !strings.Contains(focus, "left out") {
		t.Fatalf("focused view = %.600s", focus)
	}
	all := strings.Join(res[2:], "\n")
	for i := 1; i <= 5; i++ {
		if !strings.Contains(all, fmt.Sprintf("MARKER%d", i)) {
			t.Fatalf("paging never reached MARKER%d", i)
		}
	}
	if !strings.Contains(all, "This is the end of that chat") || !strings.Contains(res[2], "[More follows: call read_chat") {
		t.Fatal("pages do not say how to continue or where the chat ends")
	}
	for _, r := range res[2:] {
		if len(r) > chatPastPageChars+2000 {
			t.Fatalf("a page is %d chars", len(r))
		}
	}
}

func TestChatPastPagesAndFocus(t *testing.T) {
	var msgs []chatPastMessage
	for i := 1; i <= 30; i++ {
		text := strings.Repeat("filler words here ", 200)
		if i == 17 {
			text += " the zebra password"
		}
		msgs = append(msgs, chatPastMessage{n: i, role: "user", text: text, terms: map[string]bool{}})
	}
	msgs[16].terms["zebra"] = true
	pages := chatPastPages(msgs, 10000)
	joined := strings.Join(pages, "")
	for i := 1; i <= 30; i++ {
		if !strings.Contains(joined, fmt.Sprintf("--- message %d ·", i)) {
			t.Fatalf("message %d missing from pages", i)
		}
	}
	for _, p := range pages {
		if len(p) > 10000 {
			t.Fatalf("page of %d chars", len(p))
		}
	}
	body, shown := chatPastFocus(msgs, []string{"zebra"}, 16000)
	if !strings.Contains(body, "zebra password") || !strings.Contains(body, "--- message 1 ·") || !strings.Contains(body, "--- message 30 ·") ||
		!strings.Contains(body, "left out here") || shown >= 30 || len(body) > 16000 {
		t.Fatalf("focus shown %d len %d", shown, len(body))
	}
	// One message longer than a page is split, nothing lost.
	big := []chatPastMessage{{n: 1, role: "assistant", text: strings.Repeat("é", 30000) + "END"}}
	pages = chatPastPages(big, 10000)
	if len(pages) < 6 || !strings.HasSuffix(strings.TrimSpace(pages[len(pages)-1]), "END") {
		t.Fatalf("split pages = %d", len(pages))
	}
}

// Files and pictures of an earlier chat: a text file comes back as text, a
// picture as an image part for a model that sees images, by name only for
// one that does not; another person's file is never reachable.
func TestChatHistoryReadsFilesAndPictures(t *testing.T) {
	h, sess := chatHarness(t)
	addVisionModel(t, h, "test-vision")
	f := newFakeHistoryUpstream(t, h)
	photo := testPNG(t, 21, 13)
	notes := chatUploadOK(t, h, sess, "packing-notes.txt", []byte("Bring the blue umbrella and the zebra passport."))
	pic := chatUploadOK(t, h, sess, "dog.png", photo)
	earlier := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, earlier, map[string]any{"content": "Here are my holiday notes and my dog", "attachment_ids": []string{notes["id"].(string), pic["id"].(string)}})
	// A file the assistant made in that chat.
	f.set(steps([2]string{"create_file", `{"filename":"itinerary.md","content":"# Day 1\nVisit the lighthouse at dawn."}`}))
	say(t, h, sess, earlier, map[string]any{"content": "Write my itinerary as a file"})

	read := [][2]string{{"search_chats", `{"query":"holiday"}`}, {"read_chat", `{"chat":"chat_1"}`},
		{"read_chat_file", `{"chat":"chat_1","file":"file_1"}`}, {"read_chat_file", `{"file":"file_2"}`}, {"read_chat_file", `{"file":"file_3"}`}}
	f.set(steps(read...))
	vis := chatConversationFor(t, h, sess, "test-vision")
	say(t, h, sess, vis, map[string]any{"content": "what was in my holiday notes, and show me the dog"})
	res := f.toolResults(t)
	if len(res) != 6 {
		t.Fatalf("results = %q", res)
	}
	if !strings.Contains(res[1], `file_1: file "packing-notes.txt"`) || !strings.Contains(res[1], `file_2: image "dog.png"`) ||
		!strings.Contains(res[1], `file_3: file "itinerary.md"`) || !strings.Contains(res[1], "made by") {
		t.Fatalf("files not listed: %s", res[1])
	}
	if !strings.Contains(res[5], "Visit the lighthouse at dawn") {
		t.Fatalf("made file = %s", res[5])
	}
	if !strings.Contains(res[2], "zebra passport") || !strings.Contains(res[2], "<past_file") {
		t.Fatalf("text file = %s", res[2])
	}
	if !strings.Contains(res[3], "shown to you in the next message") || !strings.Contains(res[4], "<image data:image/png;base64,") {
		t.Fatalf("picture = %q / %.80q", res[3], res[4])
	}
	if !strings.Contains(f.last(), base64.StdEncoding.EncodeToString(photo)) {
		t.Fatal("the picture's bytes were not sent")
	}

	// A model that does not see images: name and size, no picture.
	read[0][1] = `{"query":"packing"}`
	f.set(steps(read...))
	blind := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, blind, map[string]any{"content": "show me the dog from my holiday chat"})
	res = f.toolResults(t)
	if len(res) != 5 || !strings.Contains(res[3], "You cannot see it") || strings.Contains(f.last(), "data:image/png") {
		t.Fatalf("non-vision = %q", res)
	}

	// Another person's attachment: no handle reaches it, and a handle that
	// somehow pointed at it is refused by the ownership re-check.
	stranger := h.sessionFor(t, "stranger@example.com")
	theirFile := chatUploadOK(t, h, stranger, "their-notes.txt", []byte("their private holiday plan"))
	theirConv := chatConversationFor(t, h, stranger, "test-model")
	say(t, h, stranger, theirConv, map[string]any{"content": "my holiday", "attachment_ids": []string{theirFile["id"].(string)}})
	atts, err := h.store.ChatAttachmentsForConversation(context.Background(), stranger.UserID, theirConv)
	if err != nil || len(atts) != 1 {
		t.Fatalf("their attachments: %v %v", atts, err)
	}
	me, err := h.store.UserByID(context.Background(), sess.UserID)
	if err != nil {
		t.Fatal(err)
	}
	box := &chatToolbox{s: h.server, run: &store.ChatRun{ConversationID: vis}, live: &chatLiveRun{}, user: me, plan: chatRunPlan{Model: "test-vision"}, borrowed: map[string]bool{}}
	box.hist.fileHandle(atts[0], "attached by the user")
	if out := box.readChatFile(context.Background(), `{"file":"file_1"}`); !strings.Contains(out, "no longer available") || strings.Contains(out, "private") {
		t.Fatalf("another person's file: %s", out)
	}
	box.hist.chatHandle(theirConv, "x")
	if out := box.readChat(context.Background(), `{"chat":"chat_1"}`); !strings.Contains(out, "no longer available") || strings.Contains(out, "private") {
		t.Fatalf("another person's chat: %s", out)
	}
}

// A picture opened from an earlier chat gets an img_N handle edit_image
// can use; the edit sends that picture's bytes.
func TestChatHistoryPictureCanBeEdited(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	setImageEdit(t, h, "test-image", true, 4)
	f := newFakeHistoryUpstream(t, h)
	photo := testPNG(t, 17, 11)
	pic := chatUploadOK(t, h, sess, "rex.png", photo)
	earlier := chatConversationFor(t, h, sess, "test-model")
	say(t, h, sess, earlier, map[string]any{"content": "This is my dog Rex", "attachment_ids": []string{pic["id"].(string)}})

	f.set(steps([2]string{"search_chats", `{"query":"rex"}`}, [2]string{"read_chat", `{"chat":"chat_1"}`},
		[2]string{"read_chat_file", `{"file":"file_1"}`}, [2]string{"edit_image", `{"instruction":"put Rex on a beach","images":["img_1"]}`}))
	now := chatConversationFor(t, h, sess, "test-model")
	if offered(f.last(), "edit_image") {
		t.Fatal("edit_image offered before any picture")
	}
	done := say(t, h, sess, now, map[string]any{"content": "put my dog Rex from last week's chat on a beach"})
	f.mu.Lock()
	edits := append([][]byte(nil), f.edits...)
	f.mu.Unlock()
	if len(edits) != 1 || !bytes.Equal(edits[0], photo) {
		t.Fatalf("edits = %d", len(edits))
	}
	res := f.toolResults(t)
	if !strings.Contains(strings.Join(res, "\n"), "Its handle for edit_image is img_1") {
		t.Fatalf("results = %q", res)
	}
	if len(replyAttachments(done)) != 1 {
		t.Fatalf("reply attachments = %v", done["attachments"])
	}
}
