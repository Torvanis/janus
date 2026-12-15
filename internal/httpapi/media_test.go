package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// pngBytes is a 1x1 PNG.
var pngBytes = func() []byte {
	b, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	return b
}()

// mp4Bytes starts like an MP4 (ftyp box) so it sniffs as video/mp4.
var mp4Bytes = append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}, bytes.Repeat([]byte{7}, 2000)...)

func getWith(h *harness, token, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// pathOf strips the public base from a Janus link.
func pathOf(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil || u.Host != "janus.test" {
		t.Fatalf("link %q is not a Janus link", link)
	}
	return u.RequestURI()
}

func TestImageResponseFormatURLIsKeptAndServedByJanus(t *testing.T) {
	h := newHarness(t)
	_, other := h.otherUser(t, "sub-b", "b@example.com")
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		// Like vLLM-Omni: the engine refuses response_format=url, so Janus
		// must ask it for the bytes and make the link itself.
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"response_format":"url"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Only 'b64_json' or 'file' response format is supported"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(pngBytes) + `"}]}`))
	})

	// b64_json (and no response_format) keeps the inline answer; nothing stored.
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"b64_json"`) {
		t.Fatalf("inline: %d %s", rec.Code, rec.Body.String())
	}
	if files, _ := h.store.MediaFilesForOwner(context.Background(), store.ObjectOwnerUser, h.user.ID, 10); len(files) != 0 {
		t.Fatalf("inline answer stored %d files", len(files))
	}

	rec = h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat", "response_format": "url"})
	if rec.Code != http.StatusOK {
		t.Fatalf("url: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != 1 {
		t.Fatalf("decode: %v %s", err, rec.Body.String())
	}
	if _, has := out.Data[0]["b64_json"]; has {
		t.Fatal("a kept image still carries its bytes inline")
	}
	link := out.Data[0]["url"]
	if !strings.HasPrefix(link, "http://janus.test/v1/media/file_janus_") || !strings.Contains(link, "sig=") {
		t.Fatalf("url = %q, want a signed Janus link", link)
	}
	target := pathOf(t, link)

	// The signed link works without a credential.
	if got := getWith(h, "", target); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), pngBytes) || got.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("signed link: %d %q", got.Code, got.Header().Get("Content-Type"))
	}
	plain := strings.SplitN(target, "?", 2)[0]
	// The owner's key works without a signature; another person's does not.
	if got := getWith(h, h.token, plain); got.Code != http.StatusOK {
		t.Fatalf("owner by key: %d %s", got.Code, got.Body.String())
	}
	if got := getWith(h, other, plain); got.Code != http.StatusNotFound {
		t.Fatalf("another person by key: %d, want 404", got.Code)
	}
	if got := getWith(h, "", plain); got.Code != http.StatusUnauthorized {
		t.Fatalf("no credential, no signature: %d, want 401", got.Code)
	}
	// A tampered signature is refused.
	if got := getWith(h, "", strings.Replace(target, "sig=", "sig=x", 1)); got.Code != http.StatusForbidden {
		t.Fatalf("tampered link: %d, want 403", got.Code)
	}

	// The person sees it under their files and can delete it.
	me := h.do(http.MethodGet, "/api/v1/me/media", nil)
	if me.Code != http.StatusOK || !strings.Contains(me.Body.String(), `"cap_bytes":2147483648`) || !strings.Contains(me.Body.String(), `"retention_days":90`) {
		t.Fatalf("my media: %d %s", me.Code, me.Body.String())
	}
	id := strings.TrimPrefix(plain, "/v1/media/")
	if del := h.do(http.MethodDelete, "/api/v1/me/media/"+id, nil); del.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", del.Code, del.Body.String())
	}
	if got := getWith(h, "", target); got.Code != http.StatusNotFound {
		t.Fatalf("deleted file by link: %d, want 404", got.Code)
	}
}

func TestMediaSignedLinkExpires(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	exp := now.Add(time.Minute)
	sig := mediajob.SignLink(key, "file_a", exp)
	unix := func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
	if !mediajob.VerifyLink(key, "file_a", unix(exp), sig, now) {
		t.Fatal("a fresh link is refused")
	}
	if mediajob.VerifyLink(key, "file_a", unix(exp), sig, exp.Add(time.Second)) {
		t.Fatal("an expired link is accepted")
	}
	if mediajob.VerifyLink(key, "file_b", unix(exp), sig, now) {
		t.Fatal("a link works for another file")
	}
	if mediajob.VerifyLink(key, "file_a", unix(exp.Add(time.Hour)), sig, now) {
		t.Fatal("a link's expiry can be extended")
	}

	// Through the server: an expired link is 403 even for a real file.
	h := newHarness(t)
	ctx := context.Background()
	setting := store.DefaultMediaStorageSetting()
	f, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerUser, h.user.ID, store.MediaKindImage, "image/png", pngBytes, "req", "m")
	if err != nil {
		t.Fatal(err)
	}
	link, _ := h.server.mediaSignedURL(f.ID, -time.Minute)
	if got := getWith(h, "", pathOf(t, link)); got.Code != http.StatusForbidden {
		t.Fatalf("expired link: %d, want 403", got.Code)
	}
	link, _ = h.server.mediaSignedURL(f.ID, time.Minute)
	if got := getWith(h, "", pathOf(t, link)); got.Code != http.StatusOK {
		t.Fatalf("fresh link: %d", got.Code)
	}
}

func TestMediaCapEvictsOldestFirst(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setting := store.DefaultMediaStorageSetting()
	setting.OwnerCapBytes = 1 << 20
	chunk := bytes.Repeat([]byte{1}, 400<<10)
	var ids []string
	for i := 0; i < 3; i++ {
		f, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerUser, h.user.ID, store.MediaKindVideo, "video/mp4", chunk, "j", "m")
		if err != nil {
			t.Fatalf("store %d: %v", i, err)
		}
		ids = append(ids, f.ID)
		time.Sleep(5 * time.Millisecond) // distinct created_at
	}
	u, _ := h.store.MediaUsageForOwner(ctx, store.ObjectOwnerUser, h.user.ID)
	if u.Files != 2 || u.Bytes > setting.OwnerCapBytes {
		t.Fatalf("usage = %d files / %d bytes, want 2 files under the cap", u.Files, u.Bytes)
	}
	if _, err := h.store.MediaFileByID(ctx, ids[0]); err == nil {
		t.Fatal("the oldest file survived eviction")
	}
	for _, id := range ids[1:] {
		if _, err := h.store.MediaFileByID(ctx, id); err != nil {
			t.Fatalf("newer file %s evicted: %v", id, err)
		}
	}
	// Another owner is untouched by this owner's cap.
	if _, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerServiceToken, "svc1", store.MediaKindImage, "image/png", pngBytes, "r", "m"); err != nil {
		t.Fatal(err)
	}
	if u2, _ := h.store.MediaUsageForOwner(ctx, store.ObjectOwnerUser, h.user.ID); u2.Files != 2 {
		t.Fatalf("other owner's store evicted this owner's files: %d", u2.Files)
	}
	// A file larger than the whole cap is not stored.
	if _, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerUser, h.user.ID, store.MediaKindVideo, "video/mp4", bytes.Repeat([]byte{1}, (1<<20)+1), "j", "m"); err != errMediaNoRoom {
		t.Fatalf("oversized file: err = %v, want errMediaNoRoom", err)
	}
	// Storage turned off stores nothing.
	setting.StoreFiles = false
	if _, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerUser, h.user.ID, store.MediaKindImage, "image/png", pngBytes, "r", "m"); err != errMediaStorageOff {
		t.Fatalf("storage off: err = %v", err)
	}
}

func TestMediaRetentionPurge(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	setting := store.DefaultMediaStorageSetting()
	old, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerUser, h.user.ID, store.MediaKindImage, "image/png", pngBytes, "r", "m")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := h.server.storeMediaFile(ctx, setting, store.ObjectOwnerUser, h.user.ID, store.MediaKindImage, "image/png", pngBytes, "r", "m")
	if err != nil {
		t.Fatal(err)
	}
	// Age the first file past the 90 days: re-insert its row with an old date.
	if err := h.store.DeleteMediaFile(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	old.CreatedAt = time.Now().Add(-91 * 24 * time.Hour)
	if err := h.store.InsertMediaFile(ctx, old); err != nil {
		t.Fatal(err)
	}
	if n := h.server.SweepMedia(ctx); n != 1 {
		t.Fatalf("swept %d files, want 1", n)
	}
	if _, err := h.store.MediaFileByID(ctx, old.ID); err == nil {
		t.Fatal("a file past retention survived")
	}
	if _, err := h.server.readMediaFile(ctx, old); err == nil {
		t.Fatal("the bytes of a file past retention survived")
	}
	if _, err := h.store.MediaFileByID(ctx, fresh.ID); err != nil {
		t.Fatal("a fresh file was swept")
	}
	// An admin's shorter retention applies to files already kept.
	if err := h.store.PutMediaStorageSetting(ctx, store.MediaStorageSetting{StoreFiles: true, RetentionDays: 1, OwnerCapBytes: 1 << 30, LinkTTLMinutes: 60, VideoJobs: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DeleteMediaFile(ctx, fresh.ID); err != nil {
		t.Fatal(err)
	}
	fresh.CreatedAt = time.Now().Add(-2 * 24 * time.Hour)
	_ = h.store.InsertMediaFile(ctx, fresh)
	if n := h.server.SweepMedia(ctx); n != 1 {
		t.Fatalf("swept %d with 1-day retention, want 1", n)
	}
}

// videoEngine is a fake self-hosted engine speaking the OpenAI videos API.
type videoEngine struct {
	mu      sync.Mutex
	gone    bool
	status  string
	deletes int
	polls   int
	creates int
	// fixedLength: the engine says no length anywhere (a ComfyUI template
	// without a length setting); content then overrides the file served.
	fixedLength bool
	content     []byte
	// form: the fields of the last create. Like vLLM-Omni, the engine
	// reads a multipart form only and refuses a create without a prompt.
	form map[string]string
}

func (e *videoEngine) set(status string) { e.mu.Lock(); e.status = status; e.mu.Unlock() }

func (e *videoEngine) handler(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gone && r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/videos":
		e.creates++
		e.form = map[string]string{}
		if err := r.ParseMultipartForm(1 << 20); err == nil {
			for k, v := range r.MultipartForm.Value {
				e.form[k] = v[0]
			}
		}
		if e.form["prompt"] == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"1 validation error: body.prompt Field required","type":"Bad Request","param":"body.prompt","code":400}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"vid_up_1","object":"video","status":"queued","seconds":"4","size":"1280x720","url":"http://10.0.0.5/out.mp4"}`))
	case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/vid_up_1":
		e.polls++
		w.Header().Set("Content-Type", "application/json")
		body := `{"id":"vid_up_1","object":"video","status":"` + e.status + `","progress":50,"seconds":"5"}`
		if e.fixedLength {
			body = `{"id":"vid_up_1","object":"video","status":"` + e.status + `","progress":50}`
		}
		if e.status == "failed" {
			body = `{"id":"vid_up_1","status":"failed","error":{"code":"oom","message":"out of memory"}}`
		}
		_, _ = w.Write([]byte(body))
	case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/vid_up_1/content":
		w.Header().Set("Content-Type", "video/mp4")
		if e.content != nil {
			_, _ = w.Write(e.content)
			return
		}
		_, _ = w.Write(mp4Bytes)
	case r.Method == http.MethodDelete && r.URL.Path == "/v1/videos/vid_up_1":
		e.deletes++
		_, _ = w.Write([]byte(`{"id":"vid_up_1","deleted":true}`))
	default:
		http.NotFound(w, r)
	}
}

// videoHarness adds a priced self-hosted video model.
func videoHarness(t *testing.T) (*harness, *videoEngine) {
	t.Helper()
	h := newHarness(t)
	e := &videoEngine{status: "queued"}
	repointUpstream(t, h, e.handler)
	ctx := context.Background()
	if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, "wan-video", []string{"video"}); err != nil {
		t.Fatal(err)
	}
	model, err := h.store.ModelByUpstreamAndName(ctx, h.model.UpstreamID, "wan-video")
	if err != nil {
		t.Fatal(err)
	}
	// Priced in the price builder like any model: $0.10 per second of video.
	admin, err := h.server.Sessions.Create(ctx, h.user.ID) // the harness user is an admin
	if err != nil {
		t.Fatal(err)
	}
	if rec := h.doAsSession(admin, http.MethodPatch, "/api/v1/admin/models/"+model.ID, map[string]any{"price_lines": map[string]any{
		usage.LineVideoSecond: 0.10,
	}}); rec.Code != http.StatusOK {
		t.Fatalf("price lines: %d %s", rec.Code, rec.Body.String())
	}
	h.server.InvalidateConfigCache()
	if err := h.store.SetModelStatus(ctx, model.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, model.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	return h, e
}

func videoEvents(t *testing.T, h *harness) []*store.UsageEvent {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	_ = h.server.Drain(context.Background())
	events, _, err := h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []*store.UsageEvent
	for _, e := range events {
		if strings.HasPrefix(e.EndpointPath, "/v1/videos") {
			out = append(out, e)
		}
	}
	return out
}

func TestSelfHostedVideoJobLifecycle(t *testing.T) {
	h, engine := videoHarness(t)
	_, other := h.otherUser(t, "sub-b", "b@example.com")
	ctx := context.Background()

	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat surfing", "seconds": 4,
		"num_frames": 17, "guidance_scale": 3.5, "extra": map[string]any{"a": 1}, "skip": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	// The JSON create reached the engine as a form, every field kept.
	if f := engine.form; f["prompt"] != "a cat surfing" || f["model"] != "wan-video" || f["seconds"] != "4" ||
		f["num_frames"] != "17" || f["guidance_scale"] != "3.5" || f["extra"] != `{"a": 1}` && f["extra"] != `{"a":1}` {
		t.Fatalf("engine form = %v", f)
	} else if _, sent := f["skip"]; sent {
		t.Fatalf("a null field was sent: %v", f)
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, janusVideoIDPrefix) || created["status"] != "queued" || created["model"] != "wan-video" {
		t.Fatalf("created = %v", created)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.5") || strings.Contains(rec.Body.String(), "vid_up_1") {
		t.Fatalf("the engine's id or internal address leaked: %s", rec.Body.String())
	}
	// The create is not billed: the job is billed when it finishes.
	evs := videoEvents(t, h)
	if len(evs) != 1 || evs[0].CostNano != 0 || evs[0].AccountingMode != usage.AccountingOnResult {
		t.Fatalf("create event = %+v", evs)
	}

	// Polls are answered from Janus's record; another person cannot see it.
	pollsBefore := engine.polls
	if got := h.do(http.MethodGet, "/v1/videos/"+id, nil); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"status":"queued"`) {
		t.Fatalf("poll: %d %s", got.Code, got.Body.String())
	}
	if engine.polls != pollsBefore {
		t.Fatal("a caller's poll reached the engine")
	}
	for _, path := range []string{"/v1/videos/" + id, "/v1/videos/" + id + "/content"} {
		if got := h.doWithToken(other, http.MethodGet, path, nil); got.Code != http.StatusNotFound {
			t.Fatalf("other person %s: %d, want 404", path, got.Code)
		}
	}
	if got := h.doWithToken(other, http.MethodDelete, "/v1/videos/"+id, nil); got.Code != http.StatusNotFound {
		t.Fatalf("other person delete: %d", got.Code)
	}
	// The engine's own id is not reachable through the relay either.
	if got := h.do(http.MethodGet, "/v1/videos/vid_up_1", nil); got.Code != http.StatusNotFound {
		t.Fatalf("engine id: %d, want 404", got.Code)
	}
	// The list shows the caller's Janus jobs only.
	if got := h.do(http.MethodGet, "/v1/videos", nil); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), id) {
		t.Fatalf("list: %d %s", got.Code, got.Body.String())
	}
	if got := h.doWithToken(other, http.MethodGet, "/v1/videos", nil); strings.Contains(got.Body.String(), id) {
		t.Fatal("another person's list shows the job")
	}

	// Running: progress recorded, content not ready, nothing billed.
	engine.set("in_progress")
	if n := h.server.FollowMediaJobs(ctx); n != 0 {
		t.Fatalf("finished %d while running", n)
	}
	if got := h.do(http.MethodGet, "/v1/videos/"+id, nil); !strings.Contains(got.Body.String(), `"status":"in_progress"`) {
		t.Fatalf("poll running: %s", got.Body.String())
	}
	if got := h.do(http.MethodGet, "/v1/videos/"+id+"/content", nil); got.Code != http.StatusConflict {
		t.Fatalf("content while running: %d, want 409", got.Code)
	}

	// Janus restarts mid-job: a new server over the same database resumes
	// the job, even one the dead process had claimed.
	if _, err := h.store.ClaimMediaJobs(ctx, 10, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	restarted := &Server{Config: h.server.Config, Store: h.store, Sessions: h.server.Sessions, Cipher: h.server.Cipher,
		Quota: h.server.Quota, Metrics: h.server.Metrics, Alerts: h.server.Alerts, Logger: h.server.Logger, StartedAt: time.Now()}
	engine.set("completed")
	if n := restarted.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("restarted server finished %d jobs, want 1", n)
	}
	_ = restarted.Drain(ctx)
	if n := h.server.FollowMediaJobs(ctx); n != 0 {
		t.Fatalf("a finished job was finished again (%d)", n)
	}

	// Billed once, on completion, for the engine's own length (5 s × $0.10).
	evs = videoEvents(t, h)
	var billed []*store.UsageEvent
	for _, e := range evs {
		if e.RequestID == "media_job:"+id {
			billed = append(billed, e)
		}
	}
	if len(billed) != 1 {
		t.Fatalf("completion events = %d, want 1", len(billed))
	}
	if b := billed[0]; b.CostNano != usage.NanoPerUSD/2 || b.UserID != h.user.ID || b.BilledQuantity != 5 {
		t.Fatalf("completion event = cost %d qty %v user %s, want $0.50 for 5 s", b.CostNano, b.BilledQuantity, b.UserID)
	}

	// The result is kept, served to the owner, and the engine's copy removed.
	got := h.do(http.MethodGet, "/v1/videos/"+id+"/content", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), mp4Bytes) || got.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("content: %d %q", got.Code, got.Header().Get("Content-Type"))
	}
	if engine.deletes != 1 {
		t.Fatalf("engine deletes = %d, want 1 (cleanup after keeping)", engine.deletes)
	}
	var done map[string]any
	_ = json.Unmarshal(h.do(http.MethodGet, "/v1/videos/"+id, nil).Body.Bytes(), &done)
	link, _ := done["download_url"].(string)
	if done["status"] != "completed" || link == "" {
		t.Fatalf("completed object = %v", done)
	}
	if got := getWith(h, "", pathOf(t, link)); got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), mp4Bytes) {
		t.Fatalf("download_url: %d", got.Code)
	}
	if files, _ := h.store.MediaFilesForOwner(ctx, store.ObjectOwnerUser, h.user.ID, 10); len(files) != 1 || files[0].Kind != store.MediaKindVideo {
		t.Fatalf("kept files = %v", files)
	}

	// Delete removes the job and its file.
	if del := h.do(http.MethodDelete, "/v1/videos/"+id, nil); del.Code != http.StatusOK || !strings.Contains(del.Body.String(), `"deleted":true`) {
		t.Fatalf("delete: %d %s", del.Code, del.Body.String())
	}
	if got := h.do(http.MethodGet, "/v1/videos/"+id, nil); got.Code != http.StatusNotFound {
		t.Fatalf("deleted job: %d", got.Code)
	}
	if files, _ := h.store.MediaFilesForOwner(ctx, store.ObjectOwnerUser, h.user.ID, 10); len(files) != 0 {
		t.Fatalf("deleted job kept %d files", len(files))
	}
}

func TestFailedVideoJobIsNotBilled(t *testing.T) {
	h, engine := videoHarness(t)
	ctx := context.Background()
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "x"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id := created["id"].(string)
	engine.set("failed")
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d, want 1", n)
	}
	got := h.do(http.MethodGet, "/v1/videos/"+id, nil)
	if !strings.Contains(got.Body.String(), `"status":"failed"`) || !strings.Contains(got.Body.String(), "out of memory") {
		t.Fatalf("failed job: %s", got.Body.String())
	}
	for _, e := range videoEvents(t, h) {
		if e.CostNano != 0 || e.RequestID == "media_job:"+id {
			t.Fatalf("a failed job was billed: %+v", e)
		}
	}
	if j, _ := h.store.MediaJobByID(ctx, id); j.Billed {
		t.Fatal("failed job marked billed")
	}
}

func TestVideoJobEngineLosesJob(t *testing.T) {
	h, engine := videoHarness(t)
	ctx := context.Background()
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "x"})
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id := created["id"].(string)
	// The engine restarted and forgot the job.
	engine.mu.Lock()
	engine.gone = true
	engine.mu.Unlock()
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d, want 1", n)
	}
	if j, _ := h.store.MediaJobByID(ctx, id); j.Status != store.MediaJobFailed || j.ErrorCode != "engine_lost_job" || j.Billed {
		t.Fatalf("job = %s %s billed=%v", j.Status, j.ErrorCode, j.Billed)
	}
}

func TestVideoJobsOffRelaysAsBefore(t *testing.T) {
	h, _ := videoHarness(t)
	ctx := context.Background()
	s := store.DefaultMediaStorageSetting()
	s.VideoJobs = false
	if err := h.store.PutMediaStorageSetting(ctx, s); err != nil {
		t.Fatal(err)
	}
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "x", "seconds": 4})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"vid_up_1"`) {
		t.Fatalf("relay: %d %s", rec.Code, rec.Body.String())
	}
	evs := videoEvents(t, h)
	if len(evs) != 1 || evs[0].CostNano != usage.NanoPerUSD*4/10 {
		t.Fatalf("relayed create billed %v, want $0.40 at create", evs)
	}
}

func TestAdminMediaSettings(t *testing.T) {
	h := newHarness(t) // the harness user is an admin
	rec := h.do(http.MethodGet, "/api/v1/admin/media", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"retention_days":90`) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPut, "/api/v1/admin/media", map[string]any{"store_files": true, "retention_days": 0, "owner_cap_bytes": 1 << 30, "link_ttl_minutes": 60, "video_jobs": true})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid retention: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPut, "/api/v1/admin/media", map[string]any{"store_files": true, "retention_days": 30, "owner_cap_bytes": 1 << 30, "link_ttl_minutes": 15, "video_jobs": false})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"retention_days":30`) || !strings.Contains(rec.Body.String(), `"video_jobs":false`) {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
}

// Policy rules still apply to calls Janus answers itself: a rule on the
// model blocks polls and downloads of a job made with it.
func TestVideoJobPollsFollowBlockingRules(t *testing.T) {
	h, _ := videoHarness(t)
	ctx := context.Background()
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "x"})
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, janusVideoIDPrefix) {
		t.Fatalf("create: %s", rec.Body.String())
	}
	if err := h.store.CreateBlockingRule(ctx, &store.BlockingRule{Name: "no-wan", Combinator: "and", Enabled: true, Reason: "Video is paused.",
		Clauses: []store.RuleClause{{Type: store.ClauseModelName, Pattern: "wan-video"}}}); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	for _, path := range []string{"/v1/videos/" + id, "/v1/videos/" + id + "/content"} {
		if got := h.do(http.MethodGet, path, nil); got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), "Video is paused.") {
			t.Fatalf("%s under a model rule: %d %s", path, got.Code, got.Body.String())
		}
	}
}
