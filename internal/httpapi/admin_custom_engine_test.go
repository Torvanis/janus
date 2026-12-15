package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/customengine"
	"github.com/torvanis/janus/internal/store"
)

func (rg *customRig) adminSession(t *testing.T) *auth.Session {
	t.Helper()
	sess, err := rg.server.Sessions.Create(context.Background(), rg.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func (rg *customRig) adminPath(rest string) string {
	return "/api/v1/admin/upstreams/" + rg.up.ID + "/custom-engine" + rest
}

func ceBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %d %s: %v", rec.Code, rec.Body.String(), err)
	}
	return out
}

func (rg *customRig) audits(t *testing.T, action string) []*store.AuditEntry {
	t.Helper()
	entries, _, err := rg.store.ListAudit(context.Background(), store.AuditFilter{Action: action, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestCustomEngineAdminCRUD(t *testing.T) {
	rg := newCustomRig(t)
	ctx := context.Background()
	admin := rg.adminSession(t)

	rec := rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models"), map[string]any{
		"name": "pixel-gen", "display_name": "Pixel", "description": "test engine", "template": json.RawMessage(customImageTemplate)})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	m := ceBody(t, rec)["model"].(map[string]any)
	if m["name"] != "pixel-gen" || m["version"] != float64(1) || len(m["operations"].([]any)) != 2 || m["operations"].([]any)[0] != "image" {
		t.Fatalf("created model = %v", m)
	}
	if _, ok := m["template"].(map[string]any)["operations"]; !ok {
		t.Fatalf("template is not the parsed object: %v", m["template"])
	}
	mid := m["id"].(string)
	// Discovery ran: the model is listed, not yet enabled.
	model, err := rg.store.ModelByUpstreamAndName(ctx, rg.up.ID, "pixel-gen")
	if err != nil || model.Status == store.ModelEnabled {
		t.Fatalf("discovered model = %+v %v", model, err)
	}
	list := ceBody(t, rg.doAsSession(admin, http.MethodGet, rg.adminPath("/models"), nil))
	if ms := list["models"].([]any); len(ms) != 1 || ms[0].(map[string]any)["model_id"] != model.ID {
		t.Fatalf("list = %v", list)
	}

	// A template stored as a string works too; a bad one is refused with every problem.
	bad := `{"modalities":{"in":["text"],"out":["image"]},"operations":{"image":{"request":{"method":"FETCH","path":"no-slash"},"response":{"result":{"type":"base64"}}}}}`
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models"), map[string]any{"name": "broken", "template": bad})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid: %d %s", rec.Code, rec.Body.String())
	}
	e := ceBody(t, rec)["error"].(map[string]any)
	problems, _ := e["problems"].([]any)
	if len(problems) < 2 || e["param"] != "template" || e["message"] == "" {
		t.Fatalf("problems = %v", e)
	}
	if p := problems[0].(map[string]any); p["where"] == "" || p["message"] == "" {
		t.Fatalf("problem = %v", p)
	}
	// Unknown fields are a parse problem.
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models"), map[string]any{"name": "typo", "template": map[string]any{"modalitys": 1}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"problems"`) {
		t.Fatalf("unknown field: %d %s", rec.Code, rec.Body.String())
	}
	// Duplicate name.
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models"), map[string]any{"name": "pixel-gen", "template": json.RawMessage(customImageTemplate)})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate: %d %s", rec.Code, rec.Body.String())
	}

	// Update: the template changes, the version grows.
	rec = rg.doAsSession(admin, http.MethodPut, rg.adminPath("/models/"+mid), map[string]any{"name": "pixel-gen", "template": json.RawMessage(customSyncVideoTemplate)})
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if m := ceBody(t, rec)["model"].(map[string]any); m["version"] != float64(2) || m["operations"].([]any)[0] != "video" {
		t.Fatalf("updated = %v", m)
	}

	// Audit rows: small, no template.
	for _, action := range []string{"custom_engine_model_created", "custom_engine_model_updated"} {
		got := rg.audits(t, action)
		if len(got) != 1 || !strings.Contains(got[0].NewValue, `"version"`) || !strings.Contains(got[0].NewValue, `"operations"`) || strings.Contains(got[0].NewValue, "/api/") {
			t.Fatalf("%s audit = %+v", action, got)
		}
	}

	// Delete.
	if rec := rg.doAsSession(admin, http.MethodDelete, rg.adminPath("/models/"+mid), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if got := rg.audits(t, "custom_engine_model_deleted"); len(got) != 1 || got[0].ResourceID != mid {
		t.Fatalf("delete audit = %+v", got)
	}
	if rec := rg.doAsSession(admin, http.MethodDelete, rg.adminPath("/models/"+mid), nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete: %d", rec.Code)
	}

	// Another kind of upstream: 404.
	enc, _ := rg.server.Cipher.Encrypt("k")
	other, err := rg.store.CreateUpstream(ctx, "plain", "openai", "http://127.0.0.1:1", enc, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec := rg.doAsSession(admin, http.MethodGet, "/api/v1/admin/upstreams/"+other.ID+"/custom-engine/models", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("non custom upstream: %d %s", rec.Code, rec.Body.String())
	}
	// Not an administrator: 403.
	plain := rg.sessionFor(t, "plain@example.com")
	for _, path := range []string{rg.adminPath("/models"), "/api/v1/admin/custom-engine/presets"} {
		if rec := rg.doAsSession(plain, http.MethodGet, path, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin %s: %d", path, rec.Code)
		}
	}
}

func TestCustomEngineAdminTestImage(t *testing.T) {
	rg := newCustomRig(t)
	admin := rg.adminSession(t)
	rec := rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models"), map[string]any{"name": "pixel-gen", "template": json.RawMessage(customImageTemplate)})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	mid := ceBody(t, rec)["model"].(map[string]any)["id"].(string)

	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models/"+mid+"/test"), map[string]any{"operation": "image"})
	if rec.Code != http.StatusOK {
		t.Fatalf("test: %d %s", rec.Code, rec.Body.String())
	}
	out := ceBody(t, rec)
	if errs := out["errors"].([]any); len(errs) != 0 || out["status"] != float64(200) {
		t.Fatalf("report = %v", out)
	}
	req := out["request"].(map[string]any)
	body := req["body"].(map[string]any)
	if req["method"] != "POST" || req["path"] != "/api/generate" || body["w"] != float64(256) || body["h"] != float64(256) ||
		body["count"] != float64(1) || body["text"] != customEngineTestDefaultPrompt {
		t.Fatalf("request = %v", req)
	}
	headers, _ := json.Marshal(req["headers"])
	if !strings.Contains(string(headers), "Authorization") || strings.Contains(rec.Body.String(), "engine-secret") {
		t.Fatalf("headers = %s", headers)
	}
	if raw := out["raw_response"].(string); !strings.Contains(raw, "pictures") || !strings.Contains(raw, "bytes base64>") {
		t.Fatalf("raw = %s", raw)
	}
	norm := out["normalized"].(map[string]any)
	media := norm["media"].([]any)
	if norm["kind"] != "image" || len(media) != 1 || !strings.HasPrefix(media[0].(map[string]any)["preview_data_url"].(string), "data:image/png;base64,") {
		t.Fatalf("normalized = %v", norm)
	}
	// Inputs override the smallest request.
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models/"+mid+"/test"), map[string]any{"inputs": map[string]any{"prompt": "a cat", "size": "512x384", "n": 2}})
	if b, _ := rg.engine.last(); rec.Code != http.StatusOK || b["text"] != "a cat" || b["w"] != float64(512) || b["count"] != float64(2) {
		t.Fatalf("override: %d %v", rec.Code, b)
	}
	if media := ceBody(t, rec)["normalized"].(map[string]any)["media"].([]any); len(media) != 2 {
		t.Fatalf("n=2 media = %v", media)
	}
	// An engine refusal is reported, not thrown.
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models/"+mid+"/test"), map[string]any{"inputs": map[string]any{"prompt": "forbidden"}})
	out = ceBody(t, rec)
	if rec.Code != http.StatusOK || out["status"] != float64(422) || !strings.Contains(rec.Body.String(), "text is not allowed here") {
		t.Fatalf("refusal: %d %s", rec.Code, rec.Body.String())
	}
	// Image edit: a test image is sent as the file part, its bytes hidden.
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/models/"+mid+"/test"), map[string]any{"operation": "image_edit"})
	parts, _ := ceBody(t, rec)["request"].(map[string]any)["body"].([]any)
	if rec.Code != http.StatusOK || len(parts) != 2 || parts[1].(map[string]any)["field"] != "init" ||
		!strings.HasSuffix(parts[1].(map[string]any)["value"].(string), " bytes>") {
		t.Fatalf("edit test: %d %s", rec.Code, rec.Body.String())
	}
	if got := rg.audits(t, "custom_engine_model_tested"); len(got) != 4 {
		t.Fatalf("tested audits = %d", len(got))
	}
	// Never billed: no usage rows.
	if evs := rg.events(t, "/v1/"); len(evs) != 0 {
		t.Fatalf("usage rows: %+v", evs)
	}
}

func TestCustomEngineAdminTestUnsavedJobVideo(t *testing.T) {
	rg := newCustomRig(t)
	admin := rg.adminSession(t)
	rg.engine.mu.Lock()
	rg.engine.finished = true
	rg.engine.mu.Unlock()
	tpl := strings.Replace(customVideoTemplate, `"limits":`, `"usage": {"seconds": "$.meta.length"}, "limits":`, 1)
	rec := rg.doAsSession(admin, http.MethodPost, rg.adminPath("/test"), map[string]any{"template": json.RawMessage(tpl), "operation": "video", "model_name": "wan"})
	if rec.Code != http.StatusOK {
		t.Fatalf("test: %d %s", rec.Code, rec.Body.String())
	}
	out := ceBody(t, rec)
	if errs := out["errors"].([]any); len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
	// The shortest length the frame rule allows (4k+1 -> 5) at the default fps.
	if b, _ := rg.engine.last(); b["frames"] != float64(5) || b["fps"] != float64(16) {
		t.Fatalf("engine got %v", b)
	}
	norm := out["normalized"].(map[string]any)
	job := norm["job"].(map[string]any)
	if norm["kind"] != "video" || job["engine_job_id"] != "tk-1" || job["final_state"] != "completed" || job["polls"] != float64(1) || job["usage_seconds"] != 4.5 {
		t.Fatalf("normalized = %v", norm)
	}
	media := norm["media"].([]any)
	if len(media) != 1 || media[0].(map[string]any)["content_type"] != "video/mp4" || !strings.HasPrefix(media[0].(map[string]any)["preview_data_url"].(string), "data:video/mp4;base64,") {
		t.Fatalf("media = %v", media)
	}
	// Nothing recorded: no usage rows, no media jobs.
	if evs := rg.events(t, "/v1/"); len(evs) != 0 {
		t.Fatalf("usage rows: %+v", evs)
	}
	if n := rg.server.FollowMediaJobs(context.Background()); n != 0 {
		t.Fatalf("media jobs followed: %d", n)
	}
	// An invalid unsaved template: 400 with problems.
	rec = rg.doAsSession(admin, http.MethodPost, rg.adminPath("/test"), map[string]any{"template": map[string]any{"operations": map[string]any{"bogus": map[string]any{}}}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"problems"`) {
		t.Fatalf("invalid unsaved: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomEngineAdminEngineModels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		routes map[string]string
		want   []string
	}{
		{"openai list", map[string]string{"/v1/models": `{"object":"list","data":[{"id":"wan-2.1"},{"id":"flux"}]}`}, []string{"wan-2.1", "flux"}},
		{"plain array at /models", map[string]string{"/models": `["sdxl", {"name": "ltx"}, {"id": "sdxl"}]`}, []string{"sdxl", "ltx"}},
		{"nothing", map[string]string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rg := newCustomRig(t)
			var auth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth = r.Header.Get("Authorization")
				if body, ok := tc.routes[r.URL.Path]; ok {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(body))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			enc, _ := rg.server.Cipher.Encrypt("engine-secret")
			up, err := rg.store.CreateUpstream(context.Background(), "lister", "custom_engine", srv.URL, enc, "")
			if err != nil {
				t.Fatal(err)
			}
			rec := rg.doAsSession(rg.adminSession(t), http.MethodGet, "/api/v1/admin/upstreams/"+up.ID+"/custom-engine/engine-models", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			out := ceBody(t, rec)
			got, _ := json.Marshal(out["models"])
			want, _ := json.Marshal(tc.want)
			if string(got) != string(want) || auth != "Bearer engine-secret" {
				t.Fatalf("models = %s (want %s), auth %q, message %v", got, want, auth, out["message"])
			}
			if len(tc.want) == 0 && out["message"] == "" {
				t.Fatalf("no message: %v", out)
			}
		})
	}
}

func TestCustomEngineAdminPresetsAndCurlImport(t *testing.T) {
	rg := newCustomRig(t)
	admin := rg.adminSession(t)
	rec := rg.doAsSession(admin, http.MethodGet, "/api/v1/admin/custom-engine/presets", nil)
	var presets []struct {
		ID       string          `json:"id"`
		Label    string          `json:"label"`
		Template json.RawMessage `json:"template"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &presets) != nil || len(presets) < 5 {
		t.Fatalf("presets: %d %s", rec.Code, rec.Body.String())
	}
	for _, p := range presets {
		tpl, err := customengine.Parse(p.Template)
		if err != nil {
			t.Fatalf("preset %s: %v", p.ID, err)
		}
		if _, err := customengine.Validate(tpl); err != nil {
			t.Fatalf("preset %s: %v", p.ID, err)
		}
	}

	curl := `curl -X POST https://engine.example/v1/gen -H 'Authorization: Bearer sk-abc' -H 'Content-Type: application/json' -d '{"prompt": "a cat sitting on a mat in the sun", "width": 512, "height": 512}'`
	rec = rg.doAsSession(admin, http.MethodPost, "/api/v1/admin/custom-engine/import-curl", map[string]any{"curl": curl, "operation": "image"})
	if rec.Code != http.StatusOK {
		t.Fatalf("import: %d %s", rec.Code, rec.Body.String())
	}
	out := ceBody(t, rec)
	sec := out["section"].(map[string]any)
	if sec["request"].(map[string]any)["path"] != "/v1/gen" || len(out["guesses"].([]any)) < 3 ||
		!strings.Contains(rec.Body.String(), "kept out") || strings.Contains(rec.Body.String(), "sk-abc") {
		t.Fatalf("import = %s", rec.Body.String())
	}
	rec = rg.doAsSession(admin, http.MethodPost, "/api/v1/admin/custom-engine/import-curl", map[string]any{"curl": `curl 'https://x`, "operation": "image"})
	if rec.Code != http.StatusBadRequest || errorOf(rec).Param != "curl" {
		t.Fatalf("bad curl: %d %s", rec.Code, rec.Body.String())
	}
}
