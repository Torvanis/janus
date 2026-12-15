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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/comfyui/comfyuitest"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// customFakeEngine is an HTTP media engine with its own (not OpenAI) API:
//
//	POST /api/generate {text,w,h,count}        -> {pictures:[{png:b64}]}
//	POST /api/edit     multipart text + init    -> {pictures:[{png:b64}]}
//	POST /api/video/submit {text,frames,fps}    -> {ticket}
//	GET  /api/video/ticket/{id}                 -> {state,pct,files:{mp4}}
//	GET  /files/x.mp4                           -> the video
//	POST /api/video/now {text}                  -> the video itself
//	POST /api/tts {text,speaker}                -> the WAV itself
//	POST /api/stt multipart audio + lang        -> {result:{transcript}, duration}
//	POST /api/embed {texts:[..]|".."}           -> {vectors:[[..]], tokens}
//	POST /api/embed1 {text}                     -> {vector:[..]}
//	POST /api/rank {q, docs}                    -> {ranking:[{doc, s}]} (worst first)
type customFakeEngine struct {
	*httptest.Server
	mu       sync.Mutex
	bodies   []map[string]any
	headers  []http.Header
	parts    map[string][]byte
	finished bool
}

func newCustomFakeEngine(t *testing.T) *customFakeEngine {
	f := &customFakeEngine{parts: map[string][]byte{}}
	pictures := func(n int) map[string]any {
		var out []any
		for i := 0; i < n; i++ {
			out = append(out, map[string]any{"png": base64.StdEncoding.EncodeToString(comfyuitest.PNG(byte(i)))})
		}
		return map[string]any{"pictures": out}
	}
	writeJSON := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		record := func() map[string]any {
			var m map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &m)
			f.bodies = append(f.bodies, m)
			f.headers = append(f.headers, r.Header.Clone())
			return m
		}
		switch {
		case r.URL.Path == "/healthz":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/api/generate":
			m := record()
			if m["text"] == "forbidden" {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"problem": "text is not allowed here"})
				return
			}
			if m["text"] == "crash" {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"problem": "out of memory"})
				return
			}
			n, _ := m["count"].(float64)
			writeJSON(w, http.StatusOK, pictures(max(int(n), 1)))
		case r.Method == http.MethodPost && r.URL.Path == "/api/edit":
			f.headers = append(f.headers, r.Header.Clone())
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(r.Body, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(p)
				f.parts[p.FormName()] = b
			}
			writeJSON(w, http.StatusOK, pictures(1))
		case r.Method == http.MethodPost && r.URL.Path == "/api/video/submit":
			record()
			writeJSON(w, http.StatusOK, map[string]any{"ticket": "tk-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/video/ticket/tk-1":
			if !f.finished {
				writeJSON(w, http.StatusOK, map[string]any{"state": "running", "pct": 40, "secret_path": "/srv/engine/out"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"state": "finished", "pct": 100, "files": map[string]any{"mp4": "/files/x.mp4"}, "meta": map[string]any{"length": 4.5}})
		case r.Method == http.MethodGet && r.URL.Path == "/files/x.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(comfyuitest.MP4)
		case r.URL.Path == "/api/slow":
			f.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			f.mu.Lock()
			writeJSON(w, http.StatusOK, pictures(1))
		case r.URL.Path == "/api/elsewhere":
			http.Redirect(w, r, "http://other.invalid/steal", http.StatusFound)
		case r.Method == http.MethodPost && r.URL.Path == "/api/video/now":
			record()
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(comfyuitest.MP4)
		case r.Method == http.MethodPost && r.URL.Path == "/api/tts":
			m := record()
			if m["text"] == "forbidden" {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"problem": "text is not allowed here"})
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(customEngineTestWAV())
		case r.Method == http.MethodPost && r.URL.Path == "/api/stt":
			f.headers = append(f.headers, r.Header.Clone())
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(r.Body, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(p)
				f.parts[p.FormName()] = b
				if p.FileName() != "" {
					f.parts[p.FormName()+".filename"] = []byte(p.FileName())
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{"transcript": "hello world"}, "duration": 2.5})
		case r.Method == http.MethodPost && r.URL.Path == "/api/embed":
			m := record()
			texts, _ := m["texts"].([]any)
			if s, ok := m["texts"].(string); ok {
				texts = []any{s}
			}
			var vecs []any
			for _, x := range texts {
				vecs = append(vecs, []any{float64(len(x.(string))), 0.25, -1})
			}
			writeJSON(w, http.StatusOK, map[string]any{"vectors": vecs, "tokens": 7 * len(texts)})
		case r.Method == http.MethodPost && r.URL.Path == "/api/embed1":
			m := record()
			text, _ := m["text"].(string)
			writeJSON(w, http.StatusOK, map[string]any{"vector": []any{float64(len(text)), 0.5}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/rank":
			m := record()
			docs, _ := m["docs"].([]any)
			var ranking []any
			for i := len(docs) - 1; i >= 0; i-- {
				score := map[string]float64{"apple": 0.9, "banana": 0.1, "cherry": 0.8}[docs[i].(string)]
				ranking = append(ranking, map[string]any{"doc": i, "s": score})
			}
			writeJSON(w, http.StatusOK, map[string]any{"ranking": ranking})
		case r.Method == http.MethodPost && (r.URL.Path == "/api/complete" || r.URL.Path == "/api/complete_sse"):
			m := record()
			customChatEngineAnswer(w, r.URL.Path, m)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *customFakeEngine) last() (map[string]any, http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.headers) == 0 {
		return nil, nil
	}
	var body map[string]any
	if len(f.bodies) > 0 {
		body = f.bodies[len(f.bodies)-1]
	}
	return body, f.headers[len(f.headers)-1]
}

const customImageTemplate = `{
 "modalities": {"in": ["text", "image"], "out": ["image"]},
 "operations": {
  "image": {
   "request": {"method": "POST", "path": "/api/generate", "headers": {"X-Engine-Mode": "fast"},
     "body": {"text": "{{prompt}}", "w": "{{width}}", "h": "{{height}}", "count": "{{n}}"}},
   "response": {"mode": "sync", "result": {"type": "base64", "path": "$.pictures[0].png"}, "result_many": "$.pictures[*].png", "error": "$.problem"},
   "params": {"guidance": {"unmapped": "refuse"}, "width": {"default": 512}, "height": {"default": 512}}
  },
  "image_edit": {
   "request": {"method": "POST", "path": "/api/edit", "content_type": "multipart", "body": {"text": "{{prompt}}"},
     "files": {"image": {"field": "init", "as": "part"}}},
   "response": {"result": {"type": "base64", "path": "$.pictures[0].png"}}
  }
 }
}`

const customVideoTemplate = `{
 "modalities": {"in": ["text"], "out": ["video"]},
 "operations": {
  "video": {
   "request": {"method": "POST", "path": "/api/video/submit", "body": {"text": "{{prompt}}", "frames": "{{frames}}", "fps": "{{fps}}"}},
   "response": {"mode": "job", "job": {"id": "$.ticket", "poll": {"method": "GET", "path": "/api/video/ticket/{{job_id}}"},
     "status": "$.state", "done": ["finished"], "failed": ["failed"], "progress": "$.pct",
     "result": {"type": "url", "path": "$.files.mp4"}}},
   "limits": {"default_fps": 16, "frames_rule": "4k+1", "max_frames": 200}
  }
 }
}`

const customSyncVideoTemplate = `{
 "modalities": {"in": ["text"], "out": ["video"]},
 "operations": {
  "video": {
   "request": {"method": "POST", "path": "/api/video/now", "body": {"text": "{{prompt}}", "seconds": "{{seconds}}"}},
   "response": {"mode": "sync", "result": {"type": "raw"}}
  }
 }
}`

type customRig struct {
	*harness
	engine *customFakeEngine
	up     *store.Upstream
}

func newCustomRig(t *testing.T) *customRig {
	t.Helper()
	h := newHarness(t)
	f := newCustomFakeEngine(t)
	ctx := context.Background()
	enc, err := h.server.Cipher.Encrypt("engine-secret")
	if err != nil {
		t.Fatal(err)
	}
	up, err := h.store.CreateUpstream(ctx, "engine", "custom_engine", f.URL, enc, "")
	if err != nil {
		t.Fatal(err)
	}
	return &customRig{harness: h, engine: f, up: up}
}

// addModel saves a template and makes its model usable: discovered,
// priced, enabled and granted.
func (rg *customRig) addModel(t *testing.T, name, template, priceLine string, price float64) *store.Model {
	t.Helper()
	ctx := context.Background()
	if err := rg.store.CreateCustomEngineModel(ctx, &store.CustomEngineModel{UpstreamID: rg.up.ID, Name: name, Template: template}); err != nil {
		t.Fatal(err)
	}
	rg.server.Discovery.RunFor(ctx, rg.up)
	model, err := rg.store.ModelByUpstreamAndName(ctx, rg.up.ID, name)
	if err != nil {
		t.Fatalf("the template %s was not discovered as a model: %v", name, err)
	}
	admin, err := rg.server.Sessions.Create(ctx, rg.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if prec := rg.doAsSession(admin, http.MethodPatch, "/api/v1/admin/models/"+model.ID, map[string]any{"price_lines": map[string]any{priceLine: price}}); prec.Code != http.StatusOK {
		t.Fatalf("price: %d %s", prec.Code, prec.Body.String())
	}
	if err := rg.store.SetModelStatus(ctx, model.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := rg.store.CreateGrant(ctx, model.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	rg.server.InvalidateConfigCache()
	return model
}

func (rg *customRig) events(t *testing.T, path string) []*store.UsageEvent {
	return (&comfyRig{harness: rg.harness}).events(t, path)
}

func errorOf(rec *httptest.ResponseRecorder) APIError {
	var e struct {
		Error APIError `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	return e.Error
}

func TestCustomEngineImageGenerations(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "pixel-gen", customImageTemplate, usage.LineImage, 0.02)

	rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "pixel-gen", "prompt": "a lighthouse", "n": 2, "size": "768x512", "steps": 30})
	if rec.Code != http.StatusOK {
		t.Fatalf("generate: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Created int64 `json:"created"`
		Data    []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != 2 || out.Created == 0 {
		t.Fatalf("answer: %v %s", err, rec.Body.String())
	}
	for i, d := range out.Data {
		img, err := base64.StdEncoding.DecodeString(d.B64)
		if err != nil || !bytes.Equal(img, comfyuitest.PNG(byte(i))) {
			t.Fatalf("image %d: %v", i, err)
		}
	}
	if strings.Contains(rec.Body.String(), "pictures") {
		t.Fatalf("the engine's shape leaked: %s", rec.Body.String())
	}
	// The template translated the request; credential and template headers went along.
	body, hdr := rg.engine.last()
	if body["text"] != "a lighthouse" || body["w"] != float64(768) || body["h"] != float64(512) || body["count"] != float64(2) {
		t.Fatalf("engine got %v", body)
	}
	if hdr.Get("Authorization") != "Bearer engine-secret" || hdr.Get("X-Engine-Mode") != "fast" {
		t.Fatalf("engine headers %v", hdr)
	}
	// steps is not placed and not refused: reported.
	if got := rec.Header().Get("Janus-Ignored-Params"); got != "steps" {
		t.Fatalf("Janus-Ignored-Params = %q", got)
	}
	evs := rg.events(t, "/v1/images/generations")
	if len(evs) != 1 || evs[0].MediaCount != 2 || evs[0].BilledQuantity != 2 || evs[0].CostNano != usage.NanoPerUSD/25 {
		t.Fatalf("event: %+v", evs)
	}

	// The engine refuses: 400 with its own message.
	rec = rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "pixel-gen", "prompt": "forbidden"})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Message != "The engine refused the request: text is not allowed here" {
		t.Fatalf("refusal: %d %s", rec.Code, rec.Body.String())
	}
	// The engine fails: 502.
	if rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "pixel-gen", "prompt": "crash"}); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "out of memory") {
		t.Fatalf("engine failure: %d %s", rec.Code, rec.Body.String())
	}
	// A refused unmapped parameter.
	rec = rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "pixel-gen", "prompt": "x", "guidance_scale": 7})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Param != "guidance" {
		t.Fatalf("refused param: %d %s", rec.Code, rec.Body.String())
	}
	// An endpoint the template does not offer.
	rec = rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "pixel-gen", "prompt": "x"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not offer POST /v1/videos") ||
		!strings.Contains(rec.Body.String(), "POST /v1/images/generations") {
		t.Fatalf("unknown endpoint: %d %s", rec.Code, rec.Body.String())
	}
	// response_format=url keeps the images as Janus files.
	rec = rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "pixel-gen", "prompt": "x", "response_format": "url"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/v1/media/file_janus_") || strings.Contains(rec.Body.String(), "b64_json") {
		t.Fatalf("url answer: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineImageEditSendsTheFileAsAPart(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "pixel-gen", customImageTemplate, usage.LineImage, 0.02)
	req := multipartRequest(t, rg.token, "/v1/images/edits", map[string]string{"model": "pixel-gen", "prompt": "make it night"}, "image", comfyuitest.PNG(9))
	rr := httptest.NewRecorder()
	rg.handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "b64_json") {
		t.Fatalf("edit: %d %s", rr.Code, rr.Body.String())
	}
	rg.engine.mu.Lock()
	init, text := rg.engine.parts["init"], string(rg.engine.parts["text"])
	rg.engine.mu.Unlock()
	if !bytes.Equal(init, comfyuitest.PNG(9)) || text != "make it night" {
		t.Fatalf("engine parts: init %d bytes, text %q", len(init), text)
	}
	// An edit without the image is refused before the engine.
	if rec := rg.do(http.MethodPost, "/v1/images/edits", map[string]any{"model": "pixel-gen", "prompt": "x"}); rec.Code != http.StatusBadRequest || errorOf(rec).Param != "image" {
		t.Fatalf("no image: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineVideoRunsAsAJanusJob(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "clip-maker", customVideoTemplate, usage.LineVideoSecond, 0.10)
	ctx := context.Background()

	rec := rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "clip-maker", "prompt": "a fox in snow", "seconds": "3"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, janusVideoIDPrefix) || created["seconds"] != "3" || created["object"] != "video" {
		t.Fatalf("created = %v", created)
	}
	if strings.Contains(rec.Body.String(), "tk-1") || strings.Contains(rec.Body.String(), "ticket") {
		t.Fatalf("the engine's job leaked: %s", rec.Body.String())
	}
	body, _ := rg.engine.last()
	if body["text"] != "a fox in snow" || body["frames"] != float64(49) || body["fps"] != float64(16) {
		t.Fatalf("engine got %v", body)
	}
	if evs := rg.events(t, "/v1/videos"); len(evs) != 1 || evs[0].CostNano != 0 || evs[0].AccountingMode != usage.AccountingOnResult {
		t.Fatalf("create event = %+v", evs)
	}
	// Running: progress shows, the engine's answer does not.
	rg.server.FollowMediaJobs(ctx)
	got := rg.do(http.MethodGet, "/v1/videos/"+id, nil)
	if !strings.Contains(got.Body.String(), `"status":"in_progress"`) || !strings.Contains(got.Body.String(), `"progress":40`) ||
		strings.Contains(got.Body.String(), "secret_path") || strings.Contains(got.Body.String(), "running") {
		t.Fatalf("poll: %s", got.Body.String())
	}
	rg.engine.mu.Lock()
	rg.engine.finished = true
	rg.engine.mu.Unlock()
	if n := rg.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d jobs, want 1", n)
	}
	got = rg.do(http.MethodGet, "/v1/videos/"+id, nil)
	if !strings.Contains(got.Body.String(), `"status":"completed"`) || strings.Contains(got.Body.String(), "/files/x.mp4") {
		t.Fatalf("completed: %s", got.Body.String())
	}
	content := rg.do(http.MethodGet, "/v1/videos/"+id+"/content", nil)
	if content.Code != http.StatusOK || !bytes.Equal(content.Body.Bytes(), comfyuitest.MP4) {
		t.Fatalf("content: %d %d bytes", content.Code, content.Body.Len())
	}
	var billed []*store.UsageEvent
	for _, e := range rg.events(t, "/v1/videos") {
		if e.RequestID == "media_job:"+id {
			billed = append(billed, e)
		}
	}
	if len(billed) != 1 || billed[0].BilledQuantity != 3 || billed[0].CostNano != 3*usage.NanoPerUSD/10 {
		t.Fatalf("billed = %+v", billed)
	}
}

func TestCustomEngineSyncVideoIsAFinishedJob(t *testing.T) {
	rg := newCustomRig(t)
	rg.addModel(t, "clip-now", customSyncVideoTemplate, usage.LineVideoSecond, 0.10)

	rec := rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "clip-now", "prompt": "waves", "seconds": "2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, janusVideoIDPrefix) || created["status"] != "completed" || created["seconds"] != "2" {
		t.Fatalf("created = %v", created)
	}
	if body, _ := rg.engine.last(); body["text"] != "waves" || body["seconds"] != float64(2) {
		t.Fatalf("engine got %v", body)
	}
	content := rg.do(http.MethodGet, "/v1/videos/"+id+"/content", nil)
	if content.Code != http.StatusOK || !bytes.Equal(content.Body.Bytes(), comfyuitest.MP4) {
		t.Fatalf("content: %d %s", content.Code, content.Body.String())
	}
	// Nothing is left for the follower; billed once for 2 s.
	if n := rg.server.FollowMediaJobs(context.Background()); n != 0 {
		t.Fatalf("follower finished %d jobs", n)
	}
	var billed []*store.UsageEvent
	for _, e := range rg.events(t, "/v1/videos") {
		if e.RequestID == "media_job:"+id {
			billed = append(billed, e)
		}
	}
	if len(billed) != 1 || billed[0].BilledQuantity != 2 || billed[0].CostNano != 2*usage.NanoPerUSD/10 {
		t.Fatalf("billed = %+v", billed)
	}
}

func TestCustomEngineTimeoutAndRedirects(t *testing.T) {
	rg := newCustomRig(t)
	section := func(path string, timeout int) string {
		return `{"modalities": {"in": ["text"], "out": ["image"]}, "operations": {"image": {
		 "request": {"method": "POST", "path": "` + path + `", "body": {"text": "{{prompt}}"}},
		 "response": {"result": {"type": "base64", "path": "$.pictures[0].png"}},
		 "limits": {"timeout_seconds": ` + strconv.Itoa(timeout) + `}}}}`
	}
	rg.addModel(t, "slow-one", section("/api/slow", 1), usage.LineImage, 0.01)
	rg.addModel(t, "wanderer", section("/api/elsewhere", 5), usage.LineImage, 0.01)
	if rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "slow-one", "prompt": "x"}); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("slow engine: %d %s", rec.Code, rec.Body.String())
	}
	if rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "wanderer", "prompt": "x"}); rec.Code != http.StatusBadGateway {
		t.Fatalf("redirect to another host: %d %s", rec.Code, rec.Body.String())
	}
}

// TestCustomEngineJobVideoBillsTheEnginesSeconds: a job template's
// usage.seconds path (read from the final poll answer) bills the length
// the engine made, not the length asked.
func TestCustomEngineJobVideoBillsTheEnginesSeconds(t *testing.T) {
	rg := newCustomRig(t)
	tpl := strings.Replace(customVideoTemplate, `"limits":`, `"usage": {"seconds": "$.meta.length"}, "limits":`, 1)
	rg.addModel(t, "clip-metered", tpl, usage.LineVideoSecond, 0.10)
	rg.engine.mu.Lock()
	rg.engine.finished = true
	rg.engine.mu.Unlock()
	rec := rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "clip-metered", "prompt": "a fox", "seconds": "3"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if n := rg.server.FollowMediaJobs(context.Background()); n != 1 {
		t.Fatalf("finished %d jobs, want 1", n)
	}
	var billed []*store.UsageEvent
	for _, e := range rg.events(t, "/v1/videos") {
		if e.RequestID == "media_job:"+id {
			billed = append(billed, e)
		}
	}
	if len(billed) != 1 || billed[0].BilledQuantity != 4.5 || billed[0].CostNano != 45*usage.NanoPerUSD/100 {
		t.Fatalf("billed = %+v", billed)
	}
}
