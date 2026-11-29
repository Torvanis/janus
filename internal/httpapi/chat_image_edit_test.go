package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/capability"
	"github.com/torvanis/janus/internal/store"
)

// setImageEdit records, as an administrator would on the model's
// Capabilities, whether model edits pictures and how many one edit takes
// (max 0 = not said).
func setImageEdit(t *testing.T, h *harness, name string, can bool, max int) {
	t.Helper()
	ctx := context.Background()
	m, err := h.store.ModelByUpstreamAndName(ctx, h.model.UpstreamID, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateModelCapabilities(ctx, m.ID, func(st *capability.State) (bool, error) {
		if st.Admin == nil {
			st.Admin = capability.Facts{}
		}
		st.Admin[adapter.CapImageEdit] = capability.Fact{Value: can}
		if max > 0 {
			st.Admin[adapter.CapImageEditMax] = capability.Fact{Value: int64(max)}
		}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// editRequest is one /v1/images/edits request the fake received.
type editRequest struct {
	model, prompt string
	fields        []string // the file field names, in order
	images        [][]byte
}

// fakeEditUpstream serves /v1/images/edits (multipart, one or many
// pictures in "image" or "image[]", as vLLM-Omni and OpenAI do),
// /v1/images/generations, and chat completions. A chat request offered
// edit_image answers with editArgs as a call to it (when set).
type fakeEditUpstream struct {
	srv      *httptest.Server
	mu       sync.Mutex
	edits    []editRequest
	gens     int
	chats    []string
	editArgs string
	out      []byte
}

func newFakeEditUpstream(t *testing.T, h *harness) *fakeEditUpstream {
	t.Helper()
	f := &fakeEditUpstream{out: testPNG(t, 64, 40)}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		image := func() {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"created": 1, "data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(f.out)}},
				"usage": map[string]any{"input_tokens": 40, "output_tokens": 1056, "total_tokens": 1096}})
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
		case "/v1/images/generations":
			f.mu.Lock()
			f.gens++
			f.mu.Unlock()
			image()
		case "/v1/images/edits":
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				http.Error(w, "not multipart", http.StatusBadRequest)
				return
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			var req editRequest
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				data, _ := io.ReadAll(p)
				switch {
				case p.FileName() != "":
					req.fields = append(req.fields, p.FormName())
					req.images = append(req.images, data)
				case p.FormName() == "model":
					req.model = string(data)
				case p.FormName() == "prompt":
					req.prompt = string(data)
				}
			}
			f.mu.Lock()
			f.edits = append(f.edits, req)
			f.mu.Unlock()
			image()
		default:
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.chats = append(f.chats, string(body))
			args := f.editArgs
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if args != "" && strings.Contains(string(body), `"edit_image"`) && !strings.Contains(string(body), `"role":"tool"`) {
				call, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": "call_e1", "type": "function", "function": map[string]any{"name": "edit_image", "arguments": args}}}}}}})
				_, _ = w.Write([]byte("data: " + string(call) + "\n\n" +
					"data: {\"choices\":[{\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"}}]}\n\n" +
				"data: {\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"))
		}
	}))
	t.Cleanup(f.srv.Close)
	if err := h.store.UpdateUpstream(context.Background(), h.model.UpstreamID, f.srv.URL+"/v1", true, "", ""); err != nil {
		t.Fatal(err)
	}
	h.server.Config.CABundle = f.srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return f
}

func (f *fakeEditUpstream) lastChat() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.chats) == 0 {
		return ""
	}
	return f.chats[len(f.chats)-1]
}

func (f *fakeEditUpstream) editCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.edits)
}

func (f *fakeEditUpstream) chatsSince(n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.chats[n:], "\n")
}

func (f *fakeEditUpstream) chatCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.chats)
}

func replyAttachments(done map[string]any) []map[string]any {
	var out []map[string]any
	list, _ := done["attachments"].([]any)
	for _, a := range list {
		out = append(out, a.(map[string]any))
	}
	return out
}

// The chat model edits a picture the person attached (plain words, no
// buttons), then combines it with the picture it made: each edit is the
// pictures from the chat's own storage sent to /v1/images/edits through
// the proxy, metered as an image request, and the result is stored on the
// reply like a generated picture.
func TestChatEditsAndCombinesPictures(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	setImageEdit(t, h, "test-image", true, 4)
	f := newFakeEditUpstream(t, h)
	ctx := context.Background()

	photo := testPNG(t, 20, 10)
	up := chatUploadOK(t, h, sess, "fox.png", photo)
	conv := chatConversationFor(t, h, sess, "test-model")

	// 1. Plain words with a picture attached: the model sees the picture's
	// handle and calls edit_image with it.
	f.editArgs = `{"instruction":"make the fox wear a blue scarf","images":["img_1"]}`
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "make the fox wear a blue scarf", "attachment_ids": []string{up["id"].(string)}})
	_, done := chatEvents(t, h, sess, sent["run_id"].(string), "")
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("done = %v", done)
	}
	if f.editCount() != 1 {
		t.Fatalf("edit requests = %d", f.editCount())
	}
	e := f.edits[0]
	if e.model != "test-image" || e.prompt != "make the fox wear a blue scarf" || len(e.images) != 1 || e.fields[0] != "image" || !bytes.Equal(e.images[0], photo) {
		t.Fatalf("edit request = model %q prompt %q fields %v images %d", e.model, e.prompt, e.fields, len(e.images))
	}
	first := f.chats[0]
	if !strings.Contains(first, `"name":"edit_image"`) || !strings.Contains(first, `[img_1: \"fox.png\", attached by the user]`) {
		t.Fatalf("the model was not offered edit_image with the picture's handle: %s", first)
	}
	made := replyAttachments(done)
	if len(made) != 1 || made[0]["kind"] != "image" || made[0]["width"].(float64) != 64 {
		t.Fatalf("reply attachments = %v", done["attachments"])
	}
	acts, _ := done["activity"].([]any)
	if len(acts) != 1 || acts[0].(map[string]any)["type"] != "edit_image" || acts[0].(map[string]any)["status"] != "done" {
		t.Fatalf("activity = %v", done["activity"])
	}
	if !strings.Contains(f.lastChat(), "Edited with test-image") {
		t.Fatalf("tool result = %s", f.lastChat())
	}
	// Metered as its own image request (an edit), billed, under the chat.
	var modality, app string
	var cost, attachments int64
	if err := h.store.DB().QueryRowContext(ctx, `SELECT modality, client_app, cost_nanousd, attachment_count FROM usage_event WHERE endpoint_path = '/v1/images/edits'`).
		Scan(&modality, &app, &cost, &attachments); err != nil {
		t.Fatal(err)
	}
	if modality != "image" || app != chatMediaClientApp || cost <= 0 || attachments < 1 {
		t.Fatalf("edit usage = %s %s cost %d attachments %d", modality, app, cost, attachments)
	}

	// 2. Combine, in plain words: the picture it made (img_2) with the
	// upload (img_1); both are sent, in the model's order, as image[].
	f.editArgs = `{"instruction":"the fox from the first picture on the cliff from the second","images":["img_2","img_1"]}`
	n := f.chatCount()
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "put the fox from the second picture on the cliff from the first"})
	_, done = chatEvents(t, h, sess, sent["run_id"].(string), "")
	if done["status"] != store.ChatStatusComplete || f.editCount() != 2 {
		t.Fatalf("combine: %v (edits %d)", done["status"], f.editCount())
	}
	e = f.edits[1]
	if len(e.images) != 2 || e.fields[0] != "image[]" || e.fields[1] != "image[]" || !bytes.Equal(e.images[1], photo) {
		t.Fatalf("combine request: fields %v images %d", e.fields, len(e.images))
	}
	asked := f.chatsSince(n)
	if !strings.Contains(asked, `image \"image-1.png\" (img_2)`) || !strings.Contains(asked, "img_2: \\\"image-1.png\\\", made by") {
		t.Fatalf("the model did not see the made picture's handle: %s", asked)
	}
	if len(replyAttachments(done)) != 1 {
		t.Fatalf("combine reply attachments = %v", done["attachments"])
	}
}

// Handles name only the pictures on this branch of this person's chat:
// another user's picture, another chat's picture and a document never get
// one, and a handle the model invents is refused in the tool result with
// the real ones listed; nothing is sent to the image model.
func TestChatEditOnlyReachesThisChatsPictures(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	setImageEdit(t, h, "test-image", true, 4)
	f := newFakeEditUpstream(t, h)

	other := h.sessionFor(t, "other@example.com")
	theirs := chatUploadOK(t, h, other, "theirs.png", testPNG(t, 8, 8))
	theirConv := chatConversationFor(t, h, other, "test-model")
	sent := chatSend(t, h, other, theirConv, map[string]any{"content": "mine", "attachment_ids": []string{theirs["id"].(string)}})
	chatEvents(t, h, other, sent["run_id"].(string), "")

	elsewhere := chatConversationFor(t, h, sess, "test-model")
	mine := chatUploadOK(t, h, sess, "dog.png", testPNG(t, 9, 9))
	sent = chatSend(t, h, sess, elsewhere, map[string]any{"content": "dog", "attachment_ids": []string{mine["id"].(string)}})
	chatEvents(t, h, sess, sent["run_id"].(string), "")

	conv := chatConversationFor(t, h, sess, "test-model")
	up := chatUploadOK(t, h, sess, "cat.png", testPNG(t, 12, 12))
	doc := chatUploadOK(t, h, sess, "notes.txt", []byte("hello"))
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "here is my cat", "attachment_ids": []string{up["id"].(string), doc["id"].(string)}})
	chatEvents(t, h, sess, sent["run_id"].(string), "")

	before := f.editCount()
	f.editArgs = `{"instruction":"make it blue","images":["img_2"]}`
	n := f.chatCount()
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "make the dog blue"})
	_, done := chatEvents(t, h, sess, sent["run_id"].(string), "")
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("done = %v", done)
	}
	if f.editCount() != before {
		t.Fatalf("an edit was sent: %d -> %d", before, f.editCount())
	}
	asked := f.chatsSince(n)
	// The model is told exactly what to do: which pictures it can use, and
	// how to load one from an earlier chat (Search past chats is on).
	for _, want := range []string{`\"img_2\" is not a picture loaded in this conversation`,
		`Pictures you can use now: [img_1: \"cat.png\", attached by the user].`,
		"open the picture with read_chat_file, which gives it an img_N handle. Then call edit_image again with that new handle.",
		"Do not tell the user the picture was edited."} {
		if !strings.Contains(asked, want) {
			t.Fatalf("tool result lacks %q: %s", want, asked)
		}
	}
	// The activity says the edit did not happen (it used to say done).
	acts, _ := done["activity"].([]any)
	if len(acts) != 1 {
		t.Fatalf("activity = %v", done["activity"])
	}
	if a := acts[0].(map[string]any); a["type"] != "edit_image" || a["status"] != "failed" || a["error"] != "the picture was not loaded yet" {
		t.Fatalf("activity = %v, want edit_image failed", a)
	}
	if strings.Contains(asked, "dog.png") || strings.Contains(asked, "theirs.png") || strings.Contains(asked, `notes.txt\", attached`) {
		t.Fatal("a picture from elsewhere (or a document) was given a handle")
	}
}

// A model that edits one picture at a time refuses a combine with its
// limit in the tool result; a model nobody said can edit (or that cannot)
// is never offered edit_image, and the history carries no handles.
func TestChatEditLimitsAndModelsThatCannotEdit(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	f := newFakeEditUpstream(t, h)

	a := chatUploadOK(t, h, sess, "a.png", testPNG(t, 10, 10))
	b := chatUploadOK(t, h, sess, "b.png", testPNG(t, 11, 11))
	conv := chatConversationFor(t, h, sess, "test-model")
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "two pictures", "attachment_ids": []string{a["id"].(string), b["id"].(string)}})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if strings.Contains(f.lastChat(), "edit_image") || strings.Contains(f.lastChat(), "[img_1") {
		t.Fatal("edit_image offered (or handles shown) with no model that can edit")
	}
	// Explicitly cannot edit: still not offered.
	setImageEdit(t, h, "test-image", false, 0)
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "edit a"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if strings.Contains(f.lastChat(), "edit_image") {
		t.Fatal("edit_image offered for a model that cannot edit")
	}

	// Edits, limit not said: one picture at a time.
	setImageEdit(t, h, "test-image", true, 0)
	f.editArgs = `{"instruction":"combine","images":["img_1","img_2"]}`
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "combine these"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if f.editCount() != 0 || !strings.Contains(f.lastChat(), "takes at most 1 picture(s) per edit") {
		t.Fatalf("tool over the limit: edits %d, %s", f.editCount(), f.lastChat())
	}
	// One picture is fine.
	f.editArgs = `{"instruction":"make it red","images":["img_2"]}`
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "make b red"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if f.editCount() != 1 || len(f.edits[0].images) != 1 {
		t.Fatalf("single edit: %d", f.editCount())
	}
}

// In a chat with no pictures yet, an image model that can edit makes the
// model say it can edit once a picture is attached (instead of "I cannot
// edit images"); edit_image itself waits for a picture. Without an edit
// model, or once there is a picture, the note is not sent.
func TestChatSaysItCanEditOnceThereIsAPicture(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	f := newFakeEditUpstream(t, h)

	conv := chatConversationFor(t, h, sess, "test-model")
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "can you edit my photo?"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if strings.Contains(f.lastChat(), "edit_image tool becomes available") {
		t.Fatal("edit note sent with no model that can edit")
	}

	setImageEdit(t, h, "test-image", true, 2)
	conv = chatConversationFor(t, h, sess, "test-model")
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "can you edit my photo?"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	first := f.lastChat()
	if !strings.Contains(first, "once the user attaches a picture") || !strings.Contains(first, "do not say you cannot edit pictures") {
		t.Fatalf("no edit note in a fresh chat: %s", first)
	}
	if strings.Contains(first, `"name":"edit_image","parameters"`) {
		t.Fatal("edit_image offered with no picture")
	}

	up := chatUploadOK(t, h, sess, "cat.png", testPNG(t, 12, 12))
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "here it is", "attachment_ids": []string{up["id"].(string)}})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if last := f.lastChat(); strings.Contains(last, "edit_image tool becomes available") || !strings.Contains(last, `"name":"edit_image"`) {
		t.Fatalf("with a picture: %s", last)
	}
}

// A multipart body's model field is rewritten like a JSON one (renamed
// and managed models), keeping every other part byte for byte.
func TestRewriteBodyModelFieldMultipart(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("model", "Public Name")
	_ = w.WriteField("prompt", "add a hat")
	fw, _ := w.CreateFormFile("image[]", "a.png")
	_, _ = fw.Write([]byte("\x89PNG\r\n\x1a\nmodel"))
	_ = w.Close()
	out, ok := rewriteBodyModelField(body.Bytes(), w.FormDataContentType(), "native/model")
	if !ok {
		t.Fatal("not rewritten")
	}
	_, params, _ := mime.ParseMediaType(w.FormDataContentType())
	mr := multipart.NewReader(bytes.NewReader(out), params["boundary"])
	got := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		data, _ := io.ReadAll(p)
		got[p.FormName()] = string(data)
	}
	if got["model"] != "native/model" || got["prompt"] != "add a hat" || got["image[]"] != "\x89PNG\r\n\x1a\nmodel" {
		t.Fatalf("parts = %q", got)
	}
	if _, ok := rewriteBodyModelField([]byte(`{"model":"a","x":1}`), "application/json", "b"); !ok {
		t.Fatal("JSON body not rewritten")
	}
	var noModel bytes.Buffer
	w2 := multipart.NewWriter(&noModel)
	_ = w2.WriteField("prompt", "x")
	_ = w2.Close()
	if _, ok := rewriteBodyModelField(noModel.Bytes(), w2.FormDataContentType(), "b"); ok {
		t.Fatal("a form with no model field was rewritten")
	}
}

// edit_image says how to edit a picture from an earlier chat (open it with
// read_chat_file first, then edit with its new handle) when Search past
// chats is on; with it off, a handle that is not loaded asks for the
// picture to be attached instead.
func TestChatEditTellsHowToUseEarlierPictures(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	setImageEdit(t, h, "test-image", true, 4)
	f := newFakeEditUpstream(t, h)
	up := chatUploadOK(t, h, sess, "cat.png", testPNG(t, 12, 12))
	conv := chatConversationFor(t, h, sess, "test-model")
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "my cat", "attachment_ids": []string{up["id"].(string)}})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	n := f.chatCount()
	f.editArgs = `{"instruction":"put the cat on the beach from last week","images":["img_7"]}`
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "put my cat on the beach picture from last week's chat"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	asked := f.chatsSince(n)
	if !strings.Contains(asked, "To edit a picture from one of the user's earlier chats, first open it with read_chat_file") {
		t.Fatalf("edit_image description lacks the order: %s", asked)
	}
	if !strings.Contains(asked, `\"img_7\" is not a picture loaded in this conversation`) || !strings.Contains(asked, "read_chat_file") {
		t.Fatalf("tool result = %s", asked)
	}

	// Search past chats off for this chat: no read_chat_file advice.
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/chat/conversations/"+conv, map[string]any{"tools_off": []string{store.ChatToolHistory}}); rec.Code != http.StatusOK {
		t.Fatalf("tools off: %d %s", rec.Code, rec.Body.String())
	}
	n = f.chatCount()
	sent = chatSend(t, h, sess, conv, map[string]any{"content": "again please"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	asked = f.chatsSince(n)
	if strings.Contains(asked, "read_chat_file") || strings.Contains(asked, "first open it with") {
		t.Fatalf("read_chat_file mentioned with Search past chats off: %s", asked)
	}
	if !strings.Contains(asked, "Pictures from other chats cannot be used here; ask the user to attach the picture.") {
		t.Fatalf("tool result = %s", asked)
	}
}
