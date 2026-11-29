package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/comfyui"
	"github.com/torvanis/janus/internal/comfyui/comfyuitest"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// comfyRig is a harness with a ComfyUI upstream on the fake engine.
type comfyRig struct {
	*harness
	fake  *comfyuitest.Server
	up    *store.Upstream
	admin *auth.Session
}

func newComfyRig(t *testing.T) *comfyRig {
	t.Helper()
	h := newHarness(t)
	f := comfyuitest.New()
	t.Cleanup(f.Close)
	ctx := context.Background()
	enc, err := h.server.Cipher.Encrypt("")
	if err != nil {
		t.Fatal(err)
	}
	up, err := h.store.CreateUpstream(ctx, "comfy", "comfyui", f.URL, enc, "")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := h.server.Sessions.Create(ctx, h.user.ID) // the harness user is an admin
	if err != nil {
		t.Fatal(err)
	}
	return &comfyRig{harness: h, fake: f, up: up, admin: admin}
}

func (rg *comfyRig) workflowsPath() string {
	return "/api/v1/admin/upstreams/" + rg.up.ID + "/comfyui/workflows"
}

// addTemplate saves a template through the admin API and makes its model
// usable: priced in the price builder, enabled and granted.
func (rg *comfyRig) addTemplate(t *testing.T, payload map[string]any, priceLine string, price float64) (*store.Model, map[string]any) {
	t.Helper()
	rec := rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), payload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Workflow map[string]any `json:"workflow"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	name, _ := out.Workflow["name"].(string)
	ctx := context.Background()
	model, err := rg.store.ModelByUpstreamAndName(ctx, rg.up.ID, name)
	if err != nil {
		t.Fatalf("the workflow %s was not discovered as a model: %v", name, err)
	}
	if model.Status != store.ModelPending {
		t.Fatalf("a new workflow's model is %s, want pending approval", model.Status)
	}
	if prec := rg.doAsSession(rg.admin, http.MethodPatch, "/api/v1/admin/models/"+model.ID, map[string]any{"price_lines": map[string]any{priceLine: price}}); prec.Code != http.StatusOK {
		t.Fatalf("price: %d %s", prec.Code, prec.Body.String())
	}
	if err := rg.store.SetModelStatus(ctx, model.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := rg.store.CreateGrant(ctx, model.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	rg.server.InvalidateConfigCache()
	return model, out.Workflow
}

func (rg *comfyRig) events(t *testing.T, path string) []*store.UsageEvent {
	t.Helper()
	time.Sleep(50 * time.Millisecond)
	_ = rg.server.Drain(context.Background())
	events, _, err := rg.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []*store.UsageEvent
	for _, e := range events {
		if strings.HasPrefix(e.EndpointPath, path) {
			out = append(out, e)
		}
	}
	return out
}

func (rg *comfyRig) lastGraph(t *testing.T) map[string]map[string]any {
	t.Helper()
	var g map[string]map[string]any
	rg.fake.Snapshot(func(s *comfyuitest.Server) {
		if len(s.Prompts) > 0 {
			g = s.Prompts[len(s.Prompts)-1]
		}
	})
	if g == nil {
		t.Fatal("nothing reached the engine")
	}
	return g
}

func nodeInput(g map[string]map[string]any, node, name string) any {
	in, _ := g[node]["inputs"].(map[string]any)
	return in[name]
}

func TestComfyImageTemplateIsAModel(t *testing.T) {
	rg := newComfyRig(t)
	rg.addTemplate(t, map[string]any{"starter": "sdxl-txt2img"}, usage.LineImage, 0.02)

	rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{
		"model": "example-sdxl-txt2img", "prompt": "a lighthouse at dawn", "n": 2, "size": "768x512", "seed": 7,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("generate: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
		Seed int64 `json:"seed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Data) != 2 || out.Seed != 7 {
		t.Fatalf("answer: %v %s", err, rec.Body.String())
	}
	for _, d := range out.Data {
		img, err := base64.StdEncoding.DecodeString(d.B64)
		if err != nil || http.DetectContentType(img) != "image/png" {
			t.Fatalf("image: %v %q", err, http.DetectContentType(img))
		}
	}
	// The request filled the template; the caller sent no graph.
	g := rg.lastGraph(t)
	if nodeInput(g, "6", "text") != "a lighthouse at dawn" || nodeInput(g, "5", "width") != float64(768) ||
		nodeInput(g, "5", "height") != float64(512) || nodeInput(g, "5", "batch_size") != float64(2) || nodeInput(g, "3", "seed") != float64(7) {
		t.Fatalf("filled graph: %v / %v / %v", g["6"], g["5"], g["3"])
	}
	if p, _ := nodeInput(g, "9", "filename_prefix").(string); !strings.HasPrefix(p, "janus/") {
		t.Fatalf("filename prefix %q", p)
	}
	// The engine's history entry was removed after the files were read.
	rg.fake.Snapshot(func(s *comfyuitest.Server) {
		if len(s.Forgot) != 1 || len(s.Views) != 2 {
			t.Errorf("forgot %v, views %v", s.Forgot, s.Views)
		}
	})
	// Billed per image through the price builder: 2 × $0.02.
	evs := rg.events(t, "/v1/images/generations")
	if len(evs) != 1 || evs[0].BilledQuantity != 2 || evs[0].CostNano != usage.NanoPerUSD/25 || evs[0].HTTPStatus != 200 {
		t.Fatalf("event: %+v", evs)
	}

	// response_format=url keeps the images as Janus files (P2).
	rec = rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "example-sdxl-txt2img", "prompt": "x", "response_format": "url"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/v1/media/file_janus_") || strings.Contains(rec.Body.String(), "b64_json") {
		t.Fatalf("url answer: %d %s", rec.Code, rec.Body.String())
	}

	// Limits, and a request that does not fit the template.
	for _, tc := range []struct {
		body  map[string]any
		param string
	}{
		{map[string]any{"model": "example-sdxl-txt2img", "prompt": "x", "size": "4096x4096"}, "size"},
		{map[string]any{"model": "example-sdxl-txt2img", "prompt": "x", "n": 9}, "n"},
		{map[string]any{"model": "example-sdxl-txt2img", "prompt": "x", "steps": 500}, "steps"},
		{map[string]any{"model": "example-sdxl-txt2img", "prompt": "x", "size": "big"}, "size"},
		{map[string]any{"model": "example-sdxl-txt2img"}, "prompt"},
	} {
		rec := rg.do(http.MethodPost, "/v1/images/generations", tc.body)
		var e struct {
			Error APIError `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &e)
		if rec.Code != http.StatusBadRequest || e.Error.Param != tc.param {
			t.Errorf("%v: %d %s, want 400 on %s", tc.body, rec.Code, rec.Body.String(), tc.param)
		}
	}
	if rec := rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "example-sdxl-txt2img", "prompt": "x"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "/v1/images/generations") {
		t.Fatalf("image model on /v1/videos: %d %s", rec.Code, rec.Body.String())
	}
}

// editWorkflow is an img2img graph with a LoadImage input.
const editWorkflow = `{
 "4": {"class_type": "CheckpointLoaderSimple", "inputs": {"ckpt_name": "sd_xl_base_1.0.safetensors"}},
 "10": {"class_type": "LoadImage", "inputs": {"image": "example.png", "upload": "image"}},
 "11": {"class_type": "VAEEncode", "inputs": {"pixels": ["10", 0], "vae": ["4", 2]}},
 "6": {"class_type": "CLIPTextEncode", "inputs": {"text": "x", "clip": ["4", 1]}},
 "7": {"class_type": "CLIPTextEncode", "inputs": {"text": "bad", "clip": ["4", 1]}},
 "3": {"class_type": "KSampler", "inputs": {"seed": 1, "steps": 20, "cfg": 7, "sampler_name": "euler", "scheduler": "normal", "denoise": 0.75,
   "model": ["4", 0], "positive": ["6", 0], "negative": ["7", 0], "latent_image": ["11", 0]}},
 "8": {"class_type": "VAEDecode", "inputs": {"samples": ["3", 0], "vae": ["4", 2]}},
 "9": {"class_type": "SaveImage", "inputs": {"filename_prefix": "ComfyUI", "images": ["8", 0]}}
}`

func multipartRequest(t *testing.T, token, path string, fields map[string]string, fileField string, file []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	if file != nil {
		fw, _ := mw.CreateFormFile(fileField, "photo.png")
		_, _ = fw.Write(file)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestComfyImageEditUploadsTheInputImage(t *testing.T) {
	rg := newComfyRig(t)
	// The editor's suggestion maps the LoadImage input and the strength.
	rec := rg.doAsSession(rg.admin, http.MethodPost, "/api/v1/admin/upstreams/"+rg.up.ID+"/comfyui/check", map[string]any{"workflow": editWorkflow})
	if rec.Code != http.StatusOK {
		t.Fatalf("check: %d %s", rec.Code, rec.Body.String())
	}
	var check struct {
		Report     comfyui.Report     `json:"report"`
		Suggestion comfyui.Suggestion `json:"suggestion"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &check)
	cfg := check.Suggestion.Config
	if !check.Report.OK() || cfg.Params["image"][0] != "10.inputs.image" || cfg.Params["denoise"][0] != "3.inputs.denoise" || cfg.Params["prompt"][0] != "6.inputs.text" {
		t.Fatalf("suggestion: %+v report %+v", cfg, check.Report)
	}
	rg.addTemplate(t, map[string]any{"name": "sdxl-edit", "modality": "image", "workflow": editWorkflow, "config": cfg}, usage.LineImage, 0.03)

	req := multipartRequest(t, rg.token, "/v1/images/edits", map[string]string{"model": "sdxl-edit", "prompt": "make it night", "strength": "0.5"}, "image", comfyuitest.PNG(9))
	rr := httptest.NewRecorder()
	rg.handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "b64_json") {
		t.Fatalf("edit: %d %s", rr.Code, rr.Body.String())
	}
	g := rg.lastGraph(t)
	img, _ := nodeInput(g, "10", "image").(string)
	var uploads []string
	rg.fake.Snapshot(func(s *comfyuitest.Server) { uploads = append(uploads, s.Uploads...) })
	if len(uploads) != 1 || uploads[0] != img || !strings.HasPrefix(img, "janus/janus_") {
		t.Fatalf("uploaded %v, LoadImage takes %q", uploads, img)
	}
	if nodeInput(g, "3", "denoise") != 0.5 || nodeInput(g, "6", "text") != "make it night" {
		t.Fatalf("sampler %v", g["3"])
	}
	// Without the input image the template cannot run.
	if rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "sdxl-edit", "prompt": "x"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "needs an input image") {
		t.Fatalf("no image: %d %s", rec.Code, rec.Body.String())
	}
}

func TestComfyVideoRunsAsAJanusJob(t *testing.T) {
	rg := newComfyRig(t)
	rg.addTemplate(t, map[string]any{"starter": "wan22-5b-t2v"}, usage.LineVideoSecond, 0.10)
	ctx := context.Background()
	rg.fake.Set(func(s *comfyuitest.Server) { s.Hold = true })

	rec := rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "example-wan22-5b-t2v", "prompt": "a fox in snow", "seconds": "3", "size": "832x480"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, janusVideoIDPrefix) || created["status"] != "queued" || created["seconds"] != "3" || created["size"] != "832x480" {
		t.Fatalf("created = %v", created)
	}
	if strings.Contains(rec.Body.String(), "|video|") {
		t.Fatalf("the engine's prompt id leaked: %s", rec.Body.String())
	}
	g := rg.lastGraph(t)
	if nodeInput(g, "55", "length") != float64(73) || nodeInput(g, "55", "width") != float64(832) {
		t.Fatalf("filled graph %v", g["55"])
	}
	if evs := rg.events(t, "/v1/videos"); len(evs) != 1 || evs[0].CostNano != 0 || evs[0].AccountingMode != usage.AccountingOnResult {
		t.Fatalf("create event = %+v", evs)
	}
	// Running on the engine.
	rg.server.FollowMediaJobs(ctx)
	if got := rg.do(http.MethodGet, "/v1/videos/"+id, nil); !strings.Contains(got.Body.String(), `"status":"in_progress"`) {
		t.Fatalf("poll: %s", got.Body.String())
	}
	rg.fake.Release()
	if n := rg.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d jobs, want 1", n)
	}
	got := rg.do(http.MethodGet, "/v1/videos/"+id+"/content", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), comfyuitest.MP4) {
		t.Fatalf("content: %d %d bytes", got.Code, got.Body.Len())
	}
	// Billed once for 3 s at $0.10.
	var billed []*store.UsageEvent
	for _, e := range rg.events(t, "/v1/videos") {
		if e.RequestID == "media_job:"+id {
			billed = append(billed, e)
		}
	}
	if len(billed) != 1 || billed[0].BilledQuantity != 3 || billed[0].CostNano != 3*usage.NanoPerUSD/10 {
		t.Fatalf("billed = %+v", billed)
	}
	rg.fake.Snapshot(func(s *comfyuitest.Server) {
		if len(s.Forgot) != 1 {
			t.Errorf("the engine's history was not cleaned up: %v", s.Forgot)
		}
	})

	// Deleting a running job stops it on the engine; a waiting one is
	// taken out of the queue.
	rg.fake.Set(func(s *comfyuitest.Server) { s.Hold = true })
	var ids []string
	for i := 0; i < 2; i++ {
		rec := rg.do(http.MethodPost, "/v1/videos", map[string]any{"model": "example-wan22-5b-t2v", "prompt": "a cat"})
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		ids = append(ids, created["id"].(string))
	}
	for _, id := range ids {
		if del := rg.do(http.MethodDelete, "/v1/videos/"+id, nil); del.Code != http.StatusOK {
			t.Fatalf("delete: %d %s", del.Code, del.Body.String())
		}
	}
	rg.fake.Snapshot(func(s *comfyuitest.Server) {
		// The first is stopped while running; the second then starts and is
		// stopped too (or taken out of the queue had it still waited).
		if len(s.Stopped) != 2 || len(s.Deleted) != 2 {
			t.Errorf("stopped %v deleted %v, want both stopped and both taken out of the queue", s.Stopped, s.Deleted)
		}
		if len(s.Prompts) != 3 {
			t.Errorf("prompts %d", len(s.Prompts))
		}
	})
	if q, _ := (comfyui.Client{D: comfyui.HTTPDoer{BaseURL: rg.fake.URL}}).Queue(ctx); q.Len() != 0 {
		t.Fatalf("engine queue after deleting both: %+v", q)
	}
}

func TestComfyTimeoutCancelsAndAnswers504(t *testing.T) {
	rg := newComfyRig(t)
	st, _ := comfyui.StarterByKey("sdxl-txt2img")
	st.Config.Limits.TimeoutSeconds = 1
	rg.addTemplate(t, map[string]any{"name": "slow-sdxl", "modality": "image", "workflow": st.Workflow, "config": st.Config}, usage.LineImage, 0.02)
	rg.fake.Set(func(s *comfyuitest.Server) { s.Hold = true })
	started := time.Now()
	rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "slow-sdxl", "prompt": "x"})
	if rec.Code != http.StatusGatewayTimeout || time.Since(started) > 5*time.Second {
		t.Fatalf("timeout: %d after %v: %s", rec.Code, time.Since(started), rec.Body.String())
	}
	var e struct {
		Error APIError `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	if e.Error.Code != CodeUpstreamDown || e.Error.Type != "server_error" || !strings.Contains(e.Error.Message, "did not finish within 1 seconds") {
		t.Fatalf("error = %+v", e.Error)
	}
	rg.fake.Snapshot(func(s *comfyuitest.Server) {
		if len(s.Stopped) != 1 || len(s.Deleted) != 1 {
			t.Errorf("the timed-out prompt was not cancelled on the engine: stopped %v deleted %v", s.Stopped, s.Deleted)
		}
	})
	evs := rg.events(t, "/v1/images/generations")
	if len(evs) != 1 || evs[0].HTTPStatus != http.StatusGatewayTimeout || evs[0].CostNano != 0 {
		t.Fatalf("event = %+v", evs)
	}

	// The same error is Google-shaped on the Gemini surface (WriteError).
	r := httptest.NewRequest(http.MethodPost, "/v1beta/models/x:generateContent", nil)
	w := httptest.NewRecorder()
	WriteError(w, r, errComfyTimeout("comfy", time.Second))
	if w.Code != http.StatusGatewayTimeout || !strings.Contains(w.Body.String(), `"status"`) {
		t.Fatalf("google shape: %d %s", w.Code, w.Body.String())
	}

	// A full engine queue is refused with Retry-After instead of queueing.
	rg.fake.Set(func(s *comfyuitest.Server) { s.Hold = true })
	cl := comfyui.Client{D: comfyui.HTTPDoer{BaseURL: rg.fake.URL}}
	g, _ := comfyui.ParseGraph(st.Workflow)
	for i := 0; i < 8; i++ {
		_ = cl.Submit(context.Background(), g, store.NewID(), "other")
	}
	rec = rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "slow-sdxl", "prompt": "x"})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "30" {
		t.Fatalf("busy: %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

func TestComfyAdminTemplates(t *testing.T) {
	rg := newComfyRig(t)
	ctx := context.Background()
	st, _ := comfyui.StarterByKey("sdxl-txt2img")
	var g map[string]any
	_ = json.Unmarshal(st.Workflow, &g)
	g["20"] = map[string]any{"class_type": "Load Text File", "inputs": map[string]any{"file_path": "/etc/passwd"}}
	payload := map[string]any{"name": "risky", "modality": "image", "workflow": g, "config": st.Config}

	// Deny-listed node: refused with the report.
	rec := rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), payload)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"denied":["Load Text File"]`) || !strings.Contains(rec.Body.String(), "reads any file") {
		t.Fatalf("deny list: %d %s", rec.Code, rec.Body.String())
	}
	// The administrator's override saves it, with a warning and an audit
	// record naming the unsafe node.
	payload["allow_unsafe_nodes"] = true
	rec = rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), payload)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "Allow unsafe nodes") {
		t.Fatalf("override: %d %s", rec.Code, rec.Body.String())
	}
	entries, _, _ := rg.store.ListAudit(ctx, store.AuditFilter{Action: "comfyui_workflow_created"})
	if len(entries) != 1 || !strings.Contains(entries[0].NewValue, "Load Text File") {
		t.Fatalf("audit = %+v", entries)
	}
	// The editor format and broken mappings are refused.
	rec = rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), map[string]any{"name": "ui", "modality": "image",
		"workflow": map[string]any{"nodes": []any{}, "links": []any{}}, "config": st.Config})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Export (API)") {
		t.Fatalf("ui format: %d %s", rec.Code, rec.Body.String())
	}
	bad := st.Config
	bad.Params = map[string][]string{"prompt": {"6.inputs.clip"}}
	rec = rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), map[string]any{"name": "bad", "modality": "image", "workflow": st.Workflow, "config": bad})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "wired to another node") {
		t.Fatalf("bad mapping: %d %s", rec.Code, rec.Body.String())
	}
	// A name is unique per upstream.
	if rec := rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), payload); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "already named") {
		t.Fatalf("duplicate: %d %s", rec.Code, rec.Body.String())
	}

	// Add an example and list.
	if rec := rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath(), map[string]any{"starter": "sdxl-txt2img"}); rec.Code != http.StatusCreated {
		t.Fatalf("starter: %d %s", rec.Code, rec.Body.String())
	}
	rec = rg.doAsSession(rg.admin, http.MethodGet, rg.workflowsPath(), nil)
	var list struct {
		Workflows   []comfyWorkflowView `json:"workflows"`
		Starters    []comfyui.Starter   `json:"starters"`
		DeniedNodes []string            `json:"denied_nodes"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK || len(list.Workflows) != 2 || len(list.Starters) != 2 || len(list.DeniedNodes) < 10 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var example comfyWorkflowView
	for _, w := range list.Workflows {
		if w.Name == "example-sdxl-txt2img" {
			example = w
		}
	}
	if !example.Example || example.ModelStatus != store.ModelPending || example.Config.Params["prompt"][0] != "6.inputs.text" {
		t.Fatalf("example = %+v", example)
	}
	// Discovery lists the templates, not the engine's checkpoints.
	models, _ := rg.store.ListModels(ctx, store.ModelFilter{UpstreamID: rg.up.ID})
	if len(models) != 2 || models[0].Modalities[0] != "image" {
		t.Fatalf("models = %+v", models)
	}

	// Test run: a sample from a short prompt, not billed.
	rec = rg.doAsSession(rg.admin, http.MethodPost, rg.workflowsPath()+"/"+example.ID+"/test", map[string]any{})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data_url":"data:image/png;base64,`) {
		t.Fatalf("test run: %d %.300s", rec.Code, rec.Body.String())
	}
	if evs := rg.events(t, "/v1/images"); len(evs) != 0 {
		t.Fatalf("a test run was recorded as usage: %+v", evs)
	}
	// Status.
	rec = rg.doAsSession(rg.admin, http.MethodGet, "/api/v1/admin/upstreams/"+rg.up.ID+"/comfyui/status", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":"0.23.0"`) || !strings.Contains(rec.Body.String(), `"queue_pending":0`) {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	// Rename: the old model goes stale, the new one appears.
	upd := map[string]any{"name": "sdxl-renamed", "modality": "image", "workflow": example.Workflow, "config": example.Config}
	if rec := rg.doAsSession(rg.admin, http.MethodPut, rg.workflowsPath()+"/"+example.ID, upd); rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if m, _ := rg.store.ModelByUpstreamAndName(ctx, rg.up.ID, "example-sdxl-txt2img"); m == nil || m.Status != store.ModelStale {
		t.Fatalf("old name = %+v, want stale", m)
	}
	// Delete: the model goes stale.
	if rec := rg.doAsSession(rg.admin, http.MethodDelete, rg.workflowsPath()+"/"+example.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if m, _ := rg.store.ModelByUpstreamAndName(ctx, rg.up.ID, "sdxl-renamed"); m == nil || m.Status != store.ModelStale {
		t.Fatalf("deleted = %+v, want stale", m)
	}
	// Not a ComfyUI upstream.
	if rec := rg.doAsSession(rg.admin, http.MethodGet, "/api/v1/admin/upstreams/"+rg.model.UpstreamID+"/comfyui/workflows", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("openai upstream: %d", rec.Code)
	}
	// A person who is not an admin cannot reach these routes.
	other := rg.sessionFor(t, "someone@example.com")
	if rec := rg.doAsSession(other, http.MethodGet, rg.workflowsPath(), nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", rec.Code)
	}
}

func TestComfyEngineDownIsUnavailable(t *testing.T) {
	rg := newComfyRig(t)
	rg.addTemplate(t, map[string]any{"starter": "sdxl-txt2img"}, usage.LineImage, 0.02)
	rg.fake.Set(func(s *comfyuitest.Server) { s.FailWith = "CUDA out of memory" })
	rec := rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "example-sdxl-txt2img", "prompt": "x"})
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "CUDA out of memory") || strings.Contains(rec.Body.String(), "File x.py") {
		t.Fatalf("engine failure: %d %s", rec.Code, rec.Body.String())
	}
	rg.fake.Set(func(s *comfyuitest.Server) { s.Down = true })
	rec = rg.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "example-sdxl-txt2img", "prompt": "x"})
	if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusBadGateway {
		t.Fatalf("engine down: %d %s", rec.Code, rec.Body.String())
	}
	// Discovery marks the upstream failing on /system_stats.
	res := rg.server.Discovery.RunFor(context.Background(), rg.up)
	if res.Error == "" {
		t.Fatal("discovery of a down engine succeeded")
	}
}
