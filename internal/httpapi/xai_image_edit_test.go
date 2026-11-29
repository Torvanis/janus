package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// editForm builds an OpenAI-style /v1/images/edits form: text fields, then
// pictures under field.
func editForm(t *testing.T, fields map[string]string, field string, images ...[]byte) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, k := range []string{"model", "prompt", "n", "size", "quality", "response_format", "background", "aspect_ratio"} {
		if v, ok := fields[k]; ok {
			_ = w.WriteField(k, v)
		}
	}
	for i, img := range images {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="`+field+`"; filename="p`+itoa(i)+`.png"`)
		h.Set("Content-Type", "image/png")
		p, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = p.Write(img)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return body.Bytes(), w.FormDataContentType()
}

// xaiEditBody is the JSON body xAI's /v1/images/edits takes.
type xaiEditBody struct {
	Model          string            `json:"model"`
	Prompt         string            `json:"prompt"`
	N              int               `json:"n"`
	ResponseFormat string            `json:"response_format"`
	AspectRatio    string            `json:"aspect_ratio"`
	Image          map[string]string `json:"image"`
	Images         []map[string]any  `json:"images"`
}

// An OpenAI-style form becomes xAI's JSON: one picture in "image", several
// in "images", each {"url": data URL, "type": "image_url"}; size becomes
// aspect_ratio; fields xAI does not take are left out. JSON is not touched.
func TestXAIImageEditJSON(t *testing.T) {
	one := testPNG(t, 4, 4)
	body, ct := editForm(t, map[string]string{"model": "grok-imagine-image", "prompt": " add a hat ", "n": "2", "size": "1024x1536",
		"quality": "high", "background": "transparent", "response_format": "b64_json"}, "image", one)
	out, ok := xaiImageEditJSON(ct, body)
	if !ok {
		t.Fatal("form not translated")
	}
	var raw map[string]any
	if err := json.Unmarshal(out, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"quality", "background", "size", "images"} {
		if _, there := raw[k]; there {
			t.Errorf("%s sent to xAI: %s", k, out)
		}
	}
	var got xaiEditBody
	_ = json.Unmarshal(out, &got)
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(one)
	if got.Model != "grok-imagine-image" || got.Prompt != " add a hat " || got.N != 2 || got.ResponseFormat != "b64_json" ||
		got.AspectRatio != "2:3" || got.Image["url"] != want || got.Image["type"] != "image_url" {
		t.Fatalf("one picture: %s", out)
	}

	pics := [][]byte{testPNG(t, 2, 2), testPNG(t, 3, 3), testPNG(t, 5, 5)}
	body, ct = editForm(t, map[string]string{"model": "grok-imagine-image", "prompt": "combine <IMAGE_0> and <IMAGE_1>", "size": "1000x333"}, "image[]", pics...)
	out, ok = xaiImageEditJSON(ct, body)
	if !ok {
		t.Fatal("form not translated")
	}
	got = xaiEditBody{}
	_ = json.Unmarshal(out, &got)
	if got.Image != nil || len(got.Images) != 3 || got.AspectRatio != "" || strings.Contains(string(out), `"n"`) {
		t.Fatalf("three pictures: %s", out)
	}
	for i, im := range got.Images {
		if im["url"] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pics[i]) || im["type"] != "image_url" {
			t.Fatalf("picture %d out of order or mis-encoded: %v", i, im["type"])
		}
	}

	// The caller already speaks xAI: sent as it came.
	if _, ok := xaiImageEditJSON("application/json", []byte(`{"prompt":"x","image":{"url":"https://e/x.png"}}`)); ok {
		t.Fatal("JSON was rewritten")
	}
}

func TestXAIAspectRatioOfSize(t *testing.T) {
	for size, want := range map[string]string{"1024x1024": "1:1", "1536x1024": "3:2", "1024x1536": "2:3", "1792x1024": "", "auto": "auto", "": "", "512": "", "1920x1080": "16:9"} {
		if got := xaiAspectRatioOfSize(size); got != want {
			t.Errorf("%q = %q, want %q", size, got, want)
		}
	}
}

// fakeXAIImages is api.x.ai's image endpoints: /v1/images/edits accepts
// only JSON (as xAI does) and answers like xAI, with a quoted cost.
type fakeXAIImages struct {
	srv   *httptest.Server
	mu    sync.Mutex
	types []string
	edits []xaiEditBody
	out   []byte
}

func newFakeXAIImages(t *testing.T) *fakeXAIImages {
	t.Helper()
	f := &fakeXAIImages{out: testPNG(t, 48, 32)}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/images/edits" {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		f.types = append(f.types, r.Header.Get("Content-Type"))
		f.mu.Unlock()
		var req xaiEditBody
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || json.Unmarshal(body, &req) != nil {
			http.Error(w, `{"error":"Unsupported content type: multipart/form-data"}`, http.StatusUnsupportedMediaType)
			return
		}
		f.mu.Lock()
		f.edits = append(f.edits, req)
		f.mu.Unlock()
		item := map[string]any{"mime_type": "image/png", "revised_prompt": ""}
		if req.ResponseFormat == "b64_json" {
			item["b64_json"] = base64.StdEncoding.EncodeToString(f.out)
		} else {
			item["url"] = "https://imgen.x.ai/xai-imgen/xai-tmp-imgen-1.png"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{item}, "usage": map[string]any{"cost_in_usd_ticks": 220000000}})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// routeMediaTo sends the server's media upstream calls (image edits) to
// the fake whatever host they name, so an upstream configured as
// https://api.x.ai reaches it.
func routeMediaTo(t *testing.T, h *harness, srv *httptest.Server) {
	t.Helper()
	addr := srv.Listener.Addr().String()
	timeouts := h.server.effectiveUpstreamTimeouts(context.Background())
	if timeouts.Total > timeouts.TTFB || timeouts.Total == 0 {
		timeouts.TTFB = timeouts.Total
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test fake behind a fixed address
	}}
	h.server.upstreamMediaClient.Store(&upstreamClientState{timeouts: timeouts, client: client})
}

// An OpenAI-style edit form sent to an organization model at api.x.ai
// reaches xAI as its JSON body, and the result is returned and billed (at
// xAI's quoted cost) like any other edit.
func TestProxyXAIImageEditSendsJSON(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	addImageModel(t, h, "grok-imagine-image")
	if err := h.store.UpdateUpstream(ctx, h.model.UpstreamID, "https://api.x.ai/v1", true, "", ""); err != nil {
		t.Fatal(err)
	}
	f := newFakeXAIImages(t)
	routeMediaTo(t, h, f.srv)

	pics := [][]byte{testPNG(t, 8, 8), testPNG(t, 9, 9), testPNG(t, 10, 10)}
	body, ct := editForm(t, map[string]string{"model": "grok-imagine-image", "prompt": "the cat from <IMAGE_0> in <IMAGE_1>", "response_format": "b64_json", "size": "1024x1024"}, "image[]", pics...)
	rec := h.doRaw(http.MethodPost, "/v1/images/edits", ct, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Data) != 1 || resp.Data[0].B64 != base64.StdEncoding.EncodeToString(f.out) {
		t.Fatalf("reply: %s", rec.Body.String())
	}
	f.mu.Lock()
	edits, types := f.edits, f.types
	f.mu.Unlock()
	if len(edits) != 1 || types[0] != "application/json" {
		t.Fatalf("xAI saw %v", types)
	}
	e := edits[0]
	if e.Model != "grok-imagine-image" || e.Prompt != "the cat from <IMAGE_0> in <IMAGE_1>" || e.Image != nil || len(e.Images) != 3 ||
		e.AspectRatio != "1:1" || e.ResponseFormat != "b64_json" {
		t.Fatalf("xAI body: %+v", e)
	}
	if e.Images[2]["url"] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pics[2]) || e.Images[2]["type"] != "image_url" {
		t.Fatalf("third picture: %v", e.Images[2]["type"])
	}

	var ev *store.UsageEvent
	for _, x := range h.waitForUsageEvents(1) {
		if x.EndpointPath == "/v1/images/edits" {
			ev = x
		}
	}
	if ev == nil || ev.HTTPStatus != http.StatusOK || ev.Modality != adapter.ModalityImage || ev.CostNano != 22_000_000 {
		t.Fatalf("usage event: %+v", ev)
	}
}

// Grok Imagine image models edit, on an organization upstream at api.x.ai
// and on a personal xAI plan; other xAI models stay unknown.
func TestXAIImageEditCapability(t *testing.T) {
	h := newHarness(t)
	sess := adminSession(t, h)
	fake := newFakeXAI(t)
	fake.models = []string{"grok-test", "grok-imagine-image", "grok-imagine-image-2.0", "grok-2-image"}
	h.enableXAISubscriptions(t, sess, true)
	connID, out := h.connectXAI(t, sess)
	if connID == "" {
		t.Fatalf("connect: %v", out)
	}
	if rec := h.selectModels(t, sess, connID, "grok-test", "grok-imagine-image", "grok-imagine-image-2.0", "grok-2-image"); rec.Code != http.StatusOK {
		t.Fatalf("select: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	for model, want := range map[string]int{"my/xai/grok-imagine-image": 4, "my/xai/grok-imagine-image-2.0": 4, "my/xai/grok-2-image": 0, "my/xai/grok-test": 0} {
		if got := h.server.chatImageEditLimit(ctx, h.user, model); got != want {
			t.Errorf("%s: edit limit %d, want %d", model, got, want)
		}
	}
	p := h.server.planCapabilityProfile(ctx, h.user, "my/xai/grok-imagine-image")
	if can, known := p.Bool(adapter.CapImageEdit); !known || !can || p.Int(adapter.CapImageEditMax) != adapter.XAIImageEditMaxImages {
		t.Fatalf("plan profile: edit %v/%v max %d", can, known, p.Int(adapter.CapImageEditMax))
	}
}

// The live bug: a Chat on a personal Grok model whose image model is the
// plan's grok-imagine-image was never offered edit_image (xAI image models
// had no image.edit), so Grok said it could not edit. Now the tool is
// offered, and the edit reaches xAI as its JSON body through the person's
// plan and lands on the reply.
func TestChatEditsWithXAIImageModel(t *testing.T) {
	h, sess := chatHarness(t)
	fake := newFakeXAI(t)
	fake.models = []string{"grok-test", "grok-imagine-image"}
	h.enableXAISubscriptions(t, sess, true)
	connID, out := h.connectXAI(t, sess)
	if connID == "" {
		t.Fatalf("connect: %v", out)
	}
	if rec := h.selectModels(t, sess, connID, "grok-test", "grok-imagine-image"); rec.Code != http.StatusOK {
		t.Fatalf("select: %d %s", rec.Code, rec.Body.String())
	}
	photo := testPNG(t, 20, 10)
	up := chatUploadOK(t, h, sess, "cat.png", photo)
	conv := chatConversationFor(t, h, sess, "my/xai/grok-test")

	fake.mu.Lock()
	fake.editArgs = `{"instruction":"add a hat to the cat","images":["img_1"]}`
	fake.mu.Unlock()
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "add a hat to the cat", "attachment_ids": []string{up["id"].(string)}})
	_, done := chatEvents(t, h, sess, sent["run_id"].(string), "")
	if done["status"] != store.ChatStatusComplete {
		t.Fatalf("done = %v", done)
	}
	fake.mu.Lock()
	edits := append([]recordedRequest(nil), fake.imageEdits...)
	var offered bool
	for _, b := range fake.inferenceBody {
		offered = offered || strings.Contains(b, `"name":"edit_image"`)
	}
	fake.mu.Unlock()
	if !offered {
		t.Fatal("edit_image was not offered on a chat whose image model is xAI's")
	}
	if len(edits) != 1 || edits[0].Header.Get("Content-Type") != "application/json" {
		t.Fatalf("xAI edit requests: %d", len(edits))
	}
	var e xaiEditBody
	if err := json.Unmarshal(edits[0].Body, &e); err != nil {
		t.Fatalf("xAI body: %v %s", err, edits[0].Body)
	}
	if e.Model != "grok-imagine-image" || e.Prompt != "add a hat to the cat" || e.N != 1 ||
		e.Image["url"] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(photo) || e.Image["type"] != "image_url" {
		t.Fatalf("xAI body: model %q prompt %q n %d image type %q", e.Model, e.Prompt, e.N, e.Image["type"])
	}
	made := replyAttachments(done)
	if len(made) != 1 || made[0]["kind"] != "image" || made[0]["width"].(float64) != 40 {
		t.Fatalf("reply attachments = %v", done["attachments"])
	}
	// Metered as the person's own plan request ($0 to the organization).
	var ev *store.UsageEvent
	for _, x := range h.waitForUsageEvents(2) {
		if x.EndpointPath == "/v1/images/edits" {
			ev = x
		}
	}
	if ev == nil || ev.HTTPStatus != http.StatusOK || ev.SubscriptionID != connID || ev.CostNano != 0 {
		t.Fatalf("edit usage event: %+v", ev)
	}
}
