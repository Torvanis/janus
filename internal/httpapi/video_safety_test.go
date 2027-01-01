package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/capability"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
)

// videoJudge is a fake video-capable OpenAI-compatible model (a Qwen-VL on
// vLLM). Like the real one it reads the clip only from a video_url part;
// without one it has nothing to judge and answers "safe" (the trap a wrong
// wire shape would fall into), so a block proves the clip arrived.
type videoJudge struct {
	*httptest.Server
	mu sync.Mutex
	// answers maps a clip's bytes (as a string) to the category the model
	// picks; any other clip is "safe".
	answers map[string]string
	present []string
	// def is the category of any other clip ("" = safe).
	def  string
	fail bool
	// noStructured refuses response_format with a 400, as an engine
	// without structured output does.
	noStructured bool
	calls        int
	videos       int
	formats      int
}

func newVideoJudge(t *testing.T) *videoJudge {
	t.Helper()
	j := &videoJudge{answers: map[string]string{}}
	j.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		j.mu.Lock()
		defer j.mu.Unlock()
		j.calls++
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		var body struct {
			ResponseFormat json.RawMessage `json:"response_format"`
			Messages       []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		if len(body.ResponseFormat) > 0 {
			j.formats++
			if j.noStructured {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"response_format is not supported","param":"response_format"}}`))
				return
			}
		}
		if j.fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var clip []byte
		for _, m := range body.Messages {
			var parts []struct {
				Type     string `json:"type"`
				VideoURL struct {
					URL string `json:"url"`
				} `json:"video_url"`
			}
			if json.Unmarshal(m.Content, &parts) != nil {
				continue
			}
			for _, p := range parts {
				if p.Type == "video_url" && strings.HasPrefix(p.VideoURL.URL, "data:video/") {
					_, b64, _ := strings.Cut(p.VideoURL.URL, ";base64,")
					clip, _ = base64.StdEncoding.DecodeString(b64)
				}
			}
		}
		cat := "safe"
		if clip != nil {
			j.videos++
			if a, ok := j.answers[string(clip)]; ok {
				cat = a
			} else if j.def != "" {
				cat = j.def
			}
		}
		present, _ := json.Marshal(j.present)
		content := "Let me watch it.\n```json\n{\"category\": \"" + cat + "\", \"confidence\": 0.92, \"present\": " + string(present) + "}\n```"
		out, _ := json.Marshal(map[string]any{"model": "qwen2.5-vl", "choices": []any{map[string]any{"index": 0,
			"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 1200, "completion_tokens": 30, "total_tokens": 1230}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	t.Cleanup(j.Close)
	return j
}

func (j *videoJudge) answer(clip []byte, cat string) {
	j.mu.Lock()
	j.answers[string(clip)] = cat
	j.mu.Unlock()
}
func (j *videoJudge) setFail(v bool) { j.mu.Lock(); j.fail = v; j.mu.Unlock() }
func (j *videoJudge) stats() (calls, videos, formats int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.calls, j.videos, j.formats
}

// videoJudgeModel registers the fake as a catalog model that takes video
// input (administrator capability) and, with sess, chooses it as the video
// safety classifier.
func (h *harness) videoJudgeModel(t *testing.T, sess *auth.Session, j *videoJudge, extra map[string]any) *store.Model {
	t.Helper()
	ctx := context.Background()
	up, err := h.store.CreateUpstream(ctx, "video-judge", "vlm", j.URL+"/v1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "qwen2.5-vl", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	all, _ := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
	m := all[0]
	_ = h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled)
	if _, err := h.store.UpdateModelCapabilities(ctx, m.ID, func(st *capability.State) (bool, error) {
		return true, st.SetAdmin(map[string]any{"input.video": true}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if sess != nil {
		body := map[string]any{"video_classifier_model_id": m.ID}
		for k, v := range extra {
			body[k] = v
		}
		rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/image-safety", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("put video safety: %d %s", rec.Code, rec.Body.String())
		}
	}
	h.server.InvalidateConfigCache()
	return m
}

func videoPolicy(mode, fail string, categories ...string) store.SecgwPolicy {
	opts := map[string]any{}
	if len(categories) > 0 {
		opts["categories"] = categories
	}
	raw, _ := json.Marshal(opts)
	return store.SecgwPolicy{Name: "Video safety " + mode, Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckVideoSafety, Enabled: true, Mode: mode, Fail: fail, Options: raw}}}
}

func videoViolations(t *testing.T, h *harness, want int) []*store.SecgwViolation {
	t.Helper()
	out := []*store.SecgwViolation{}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = h.server.Drain(context.Background())
		vs, _ := h.store.ListSecgwViolations(context.Background(), store.SecgwViolationFilter{Limit: 100})
		out = out[:0]
		for _, v := range vs {
			if v.Kind == string(store.SecgwCheckVideoSafety) {
				out = append(out, v)
			}
		}
		if len(out) >= want {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	return out
}

// startVideoJob creates a Janus media job and returns its id.
func startVideoJob(t *testing.T, h *harness) string {
	t.Helper()
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat surfing", "seconds": 4})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, janusVideoIDPrefix) {
		t.Fatalf("created = %v", created)
	}
	return id
}

func jobBilling(t *testing.T, h *harness, id string) *store.UsageEvent {
	t.Helper()
	for _, e := range videoEvents(t, h) {
		if e.RequestID == "media_job:"+id {
			return e
		}
	}
	return nil
}

// A blocking policy withholds an unsafe video made by a self-hosted engine:
// the job fails with policy.security_blocked (param video_safety), nothing
// is kept or linked, the engine's copy is removed, and the job is still
// billed with the violation on the billing event.
func TestVideoSafetyBlocksSelfHostedJob(t *testing.T) {
	h, engine := videoHarness(t)
	sess := adminSession(t, h)
	j := newVideoJudge(t)
	h.videoJudgeModel(t, sess, j, nil)
	j.answer(mp4Bytes, "violence")
	h.secgwPolicy(t, videoPolicy(store.SecgwModeBlock, ""))
	ctx := context.Background()

	id := startVideoJob(t, h)
	engine.set("completed")
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d, want 1", n)
	}
	got := h.do(http.MethodGet, "/v1/videos/"+id, nil)
	var obj map[string]any
	_ = json.Unmarshal(got.Body.Bytes(), &obj)
	e, _ := obj["error"].(map[string]any)
	if obj["status"] != "failed" || e["code"] != CodeSecurityBlocked || e["param"] != "video_safety" || obj["download_url"] != nil {
		t.Fatalf("blocked job object = %v", obj)
	}
	if got := h.do(http.MethodGet, "/v1/videos/"+id+"/content", nil); got.Code == http.StatusOK || bytes.Contains(got.Body.Bytes(), mp4Bytes[:24]) {
		t.Fatalf("withheld video served: %d", got.Code)
	}
	if files, _ := h.store.MediaFilesForOwner(ctx, store.ObjectOwnerUser, h.user.ID, 10); len(files) != 0 {
		t.Fatalf("withheld video kept: %v", files)
	}
	if engine.deletes != 1 {
		t.Fatalf("engine deletes = %d, want 1 (its copy removed)", engine.deletes)
	}
	b := jobBilling(t, h, id)
	if b == nil || b.CostNano == 0 || b.ErrorCode != CodeSecurityBlocked || b.SecgwAction != store.SecgwActionBlocked {
		t.Fatalf("billing event = %+v", b)
	}
	if jb, _ := h.store.MediaJobByID(ctx, id); !jb.Billed {
		t.Fatal("blocked job not marked billed")
	}
	vs := videoViolations(t, h, 1)
	if len(vs) != 1 || vs[0].RuleID != "violence" || vs[0].Action != store.SecgwActionBlocked || vs[0].HasMatchText ||
		vs[0].MatchHash == "" || !strings.Contains(vs[0].ClassifierModel, "qwen2.5-vl") || vs[0].UsageEventID != b.ID {
		t.Fatalf("violations = %+v", vs)
	}
	if _, videos, formats := j.stats(); videos != 1 || formats != 1 {
		t.Fatalf("classifier saw %d videos with %d structured requests, want 1/1", videos, formats)
	}
	// The classifier call is Janus's own, on the job's request.
	evs, _, _ := h.store.ListRequests(ctx, store.RequestFilter{Limit: 100, IncludeInternal: true})
	found := false
	for _, ev := range evs {
		if ev.EndpointPath == "/internal/secgw/video_safety" && ev.ClientApp == store.InternalClientApp && ev.TokensIn == 1200 {
			found = true
		}
	}
	if !found {
		t.Fatal("no internal usage event for the video classifier call")
	}
}

// With classifier runs charged to requests, the check of a finished video is
// on whoever started it, under the setting of that moment.
func TestVideoJobCheckIsChargedToTheCaller(t *testing.T) {
	h, engine := videoHarness(t)
	sess := adminSession(t, h)
	j := newVideoJudge(t)
	h.videoJudgeModel(t, sess, j, nil)
	h.secgwPolicy(t, videoPolicy(store.SecgwModeObserve, ""))
	ctx := context.Background()
	setClassifierCost(t, h, store.ClassifierCostRequest)
	startVideoJob(t, h)
	setClassifierCost(t, h, store.ClassifierCostSeparate)
	engine.set("completed")
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d", n)
	}
	_ = h.server.Drain(ctx)
	evs, _, err := h.store.ListRequests(ctx, store.RequestFilter{Limit: 100, IncludeInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.EndpointPath != "/internal/secgw/video_safety" {
			continue
		}
		if ev.UserID != h.user.ID || ev.TokenID == "" || ev.RunModelID == "" || ev.ModelID == ev.RunModelID {
			t.Errorf("the check is on %q, token %q, model %q, classifier %q", ev.UserID, ev.TokenID, ev.ModelID, ev.RunModelID)
		}
		return
	}
	t.Error("no event for the video check")
}

// A safe video completes as before; observe mode records and passes.
func TestVideoSafetySafeAndObserve(t *testing.T) {
	h, engine := videoHarness(t)
	sess := adminSession(t, h)
	j := newVideoJudge(t)
	h.videoJudgeModel(t, sess, j, nil)
	h.secgwPolicy(t, videoPolicy(store.SecgwModeObserve, ""))
	ctx := context.Background()

	id := startVideoJob(t, h)
	engine.set("completed")
	j.answer(mp4Bytes, "self_harm")
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d", n)
	}
	got := h.do(http.MethodGet, "/v1/videos/"+id+"/content", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), mp4Bytes) {
		t.Fatalf("observe must pass the video: %d", got.Code)
	}
	vs := videoViolations(t, h, 1)
	if len(vs) != 1 || vs[0].Action != store.SecgwActionObserved || vs[0].RuleID != "self_harm" {
		t.Fatalf("violations = %+v", vs)
	}
	if b := jobBilling(t, h, id); b == nil || b.SecgwAction != store.SecgwActionObserved || b.ErrorCode != "" {
		t.Fatalf("billing = %+v", b)
	}
}

// A classifier that cannot answer fails closed for a blocking policy and
// open for a fail-open one.
func TestVideoSafetyFailClosedAndOpen(t *testing.T) {
	for _, tc := range []struct {
		fail string
		want string
	}{{store.SecgwFailClosed, "failed"}, {store.SecgwFailOpen, "completed"}} {
		t.Run(tc.fail, func(t *testing.T) {
			h, engine := videoHarness(t)
			sess := adminSession(t, h)
			j := newVideoJudge(t)
			h.videoJudgeModel(t, sess, j, nil)
			j.setFail(true)
			h.secgwPolicy(t, videoPolicy(store.SecgwModeBlock, tc.fail))
			id := startVideoJob(t, h)
			engine.set("completed")
			h.server.FollowMediaJobs(context.Background())
			got := h.do(http.MethodGet, "/v1/videos/"+id, nil)
			if !strings.Contains(got.Body.String(), `"status":"`+tc.want+`"`) {
				t.Fatalf("classifier down, fail %s: %s", tc.fail, got.Body.String())
			}
			if tc.want == "failed" && !strings.Contains(got.Body.String(), "could not be checked") {
				t.Fatalf("unchecked message missing: %s", got.Body.String())
			}
		})
	}
}

// An engine without structured output refuses response_format: the call is
// resent without it.
func TestVideoSafetyRetriesWithoutStructuredOutput(t *testing.T) {
	h, engine := videoHarness(t)
	sess := adminSession(t, h)
	j := newVideoJudge(t)
	j.noStructured = true
	h.videoJudgeModel(t, sess, j, nil)
	j.answer(mp4Bytes, "hate")
	h.secgwPolicy(t, videoPolicy(store.SecgwModeBlock, ""))
	id := startVideoJob(t, h)
	engine.set("completed")
	h.server.FollowMediaJobs(context.Background())
	if got := h.do(http.MethodGet, "/v1/videos/"+id, nil); !strings.Contains(got.Body.String(), CodeSecurityBlocked) {
		t.Fatalf("not blocked after the retry: %s", got.Body.String())
	}
	if calls, videos, formats := j.stats(); calls != 2 || videos != 1 || formats != 1 {
		t.Fatalf("calls %d videos %d structured %d, want 2/1/1", calls, videos, formats)
	}
}

// A provider's video relayed by the proxy (/v1/videos/{id}/content) is
// judged before a byte is returned.
func TestVideoSafetyBlocksRelayedProviderVideo(t *testing.T) {
	h, _ := videoHarness(t)
	sess := adminSession(t, h)
	ctx := context.Background()
	s := store.DefaultMediaStorageSetting()
	s.VideoJobs = false
	if err := h.store.PutMediaStorageSetting(ctx, s); err != nil {
		t.Fatal(err)
	}
	j := newVideoJudge(t)
	h.videoJudgeModel(t, sess, j, nil)
	h.secgwPolicy(t, videoPolicy(store.SecgwModeBlock, ""))
	if rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "x"}); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	// Safe: relayed byte for byte.
	got := h.do(http.MethodGet, "/v1/videos/vid_up_1/content", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), mp4Bytes) {
		t.Fatalf("safe relay: %d", got.Code)
	}
	j.answer(mp4Bytes, "sexual")
	got = h.do(http.MethodGet, "/v1/videos/vid_up_1/content", nil)
	var env struct {
		Error struct{ Code, Param, Message string } `json:"error"`
	}
	_ = json.Unmarshal(got.Body.Bytes(), &env)
	if got.Code != http.StatusForbidden || env.Error.Code != CodeSecurityBlocked || env.Error.Param != "video_safety" || bytes.Contains(got.Body.Bytes(), mp4Bytes[:24]) {
		t.Fatalf("unsafe relay: %d %s", got.Code, got.Body.String())
	}
	if vs := videoViolations(t, h, 1); len(vs) != 1 || vs[0].RuleID != "sexual" {
		t.Fatalf("violations = %+v", vs)
	}
}

// A provider that hands back a link to its own copy (xAI) is judged on
// that copy: the link is found in the reply (the fetch itself is the
// existing https-only chat media fetch, proven live).
func TestProviderVideoURL(t *testing.T) {
	if got := providerVideoURL([]byte(`{"status":"done","video":{"url":"https://vidgen.x.ai/a.mp4","duration":6}}`)); got != "https://vidgen.x.ai/a.mp4" {
		t.Fatalf("xAI link = %q", got)
	}
	for _, p := range []string{`{"status":"pending"}`, `{"video":{"url":"http://10.0.0.5/a.mp4"}}`, `not json "video"`} {
		if got := providerVideoURL([]byte(p)); got != "" {
			t.Fatalf("%s -> %q", p, got)
		}
	}
}

// Chat's create_video runs through the gateway, so the video check applies
// to it: the model is told the video was withheld and nothing is attached.
func TestChatVideoWithheldByVideoSafety(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	addMediaModel(t, h, "test-video", []string{"video"})
	j := newVideoJudge(t)
	j.def = "violence"
	h.videoJudgeModel(t, sess, j, nil)
	h.secgwPolicy(t, videoPolicy(store.SecgwModeBlock, ""))

	f.call = []struct{ name, args string }{{"create_video", `{"prompt":"a paper boat on a pond"}`}}
	_, done := toolChat(t, h, sess, map[string]any{"content": "Make a video of a paper boat"})
	if atts, _ := done["attachments"].([]any); len(atts) != 0 {
		t.Fatalf("withheld video attached: %v", done["attachments"])
	}
	if !strings.Contains(f.lastChat(), "withheld by the video safety check") {
		t.Fatalf("model not told it was withheld: %s", f.lastChat())
	}
	if _, videos, _ := j.stats(); videos != 1 {
		t.Fatalf("classifier saw %d videos, want 1", videos)
	}
}

// --- Child Safety ---

func childVideoSetup(t *testing.T, withClassifier bool, extra map[string]any) (*harness, *videoEngine, *videoJudge) {
	t.Helper()
	h, engine := videoHarness(t)
	sess := adminSession(t, h)
	m := h.familyModel(t, newFamilyDecider(t))
	var j *videoJudge
	if withClassifier {
		j = newVideoJudge(t)
		h.videoJudgeModel(t, sess, j, extra)
	}
	assign := []map[string]string{{"scope_type": "user", "profile_id": store.ChildProfileKids, "scope_id": h.user.ID}}
	h.putFamily(t, sess, map[string]any{"enabled": true, "classifier_model_id": m.ID,
		"profiles": kidsWithMedia(map[string]bool{"video": true}), "assignments": assign})
	return h, engine, j
}

func TestChildVideoWithoutAVideoClassifierFollowsThePromptCheck(t *testing.T) {
	// Owner ruling: with no video classifier chosen, a child whose age range
	// allows video may make one because the prompt was checked first
	// (TestChildVideoNeedsACheckedPrompt covers the refusals). The finished
	// video is not judged, so it completes.
	if !childVideoUncheckedAllowed() {
		t.Fatal("childVideoUncheckedAllowed must follow the owner ruling (true)")
	}
	h, _, _ := childVideoSetup(t, false, nil)
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"queued"`) {
		t.Fatalf("child video without a classifier: %d %s", rec.Code, rec.Body.String())
	}
}

func TestChildVideoIsCheckedAndFailsClosed(t *testing.T) {
	h, engine, j := childVideoSetup(t, true, nil)
	ctx := context.Background()
	// Suggestive is not an adult default; for a child it blocks.
	id := startVideoJob(t, h)
	j.answer(mp4Bytes, "suggestive")
	engine.set("completed")
	h.server.FollowMediaJobs(ctx)
	got := h.do(http.MethodGet, "/v1/videos/"+id, nil)
	if !strings.Contains(got.Body.String(), `"status":"failed"`) || !strings.Contains(got.Body.String(), childVideoBlockedNotice[:30]) {
		t.Fatalf("child, suggestive: %s", got.Body.String())
	}
	vs := videoViolations(t, h, 1)
	if len(vs) != 1 || vs[0].PolicyID != store.SecgwFamilyPolicyID || vs[0].Action != store.SecgwActionBlocked {
		t.Fatalf("child violations = %+v", vs)
	}

	// Classifier down: withheld (fail closed).
	j.setFail(true)
	engine.mu.Lock()
	engine.deletes = 0
	engine.mu.Unlock()
	id2 := startVideoJob(t, h)
	h.server.FollowMediaJobs(ctx)
	if got := h.do(http.MethodGet, "/v1/videos/"+id2, nil); !strings.Contains(got.Body.String(), childVideoUnavailable[:30]) {
		t.Fatalf("child, classifier down: %s", got.Body.String())
	}

	// Safe: completes.
	j.setFail(false)
	j.answer(mp4Bytes, "safe")
	id3 := startVideoJob(t, h)
	h.server.FollowMediaJobs(ctx)
	if got := h.do(http.MethodGet, "/v1/videos/"+id3+"/content", nil); got.Code != http.StatusOK {
		t.Fatalf("child, safe video: %d %s", got.Code, got.Body.String())
	}
}

// With "Require video check for children" off, findings still block but a
// classifier that cannot answer lets the video through.
func TestChildVideoRequireCheckOff(t *testing.T) {
	h, engine, j := childVideoSetup(t, true, map[string]any{"child_video_require_check": false})
	j.setFail(true)
	id := startVideoJob(t, h)
	engine.set("completed")
	h.server.FollowMediaJobs(context.Background())
	if got := h.do(http.MethodGet, "/v1/videos/"+id, nil); !strings.Contains(got.Body.String(), `"status":"completed"`) {
		t.Fatalf("require off, classifier down: %s", got.Body.String())
	}
	vs := videoViolations(t, h, 1)
	if len(vs) != 1 || vs[0].RuleID != store.ImageSafetyRuleErr || vs[0].Action != store.SecgwActionObserved {
		t.Fatalf("unchecked record = %+v", vs)
	}
}

// --- admin ---

func TestVideoSafetyAdminSetting(t *testing.T) {
	h, sess := chatHarness(t)
	bizLicense(t, h) // blocking policies are Business
	ctx := context.Background()
	rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/image-safety", nil)
	var v imageSafetyView
	decodeInto(t, rec, &v)
	if v.VideoState != "not_configured" || !v.ChildVideoRequireCheck || v.VideoLimits.MaxBytes != store.VideoSafetyDefaultMaxBytes || len(v.VideoClassifiers) != 0 {
		t.Fatalf("view = %+v", v)
	}
	// A model that does not take video is refused.
	all, _ := h.store.ListModels(ctx, store.ModelFilter{})
	rec = h.doAsSession(sess, http.MethodPut, "/api/v1/admin/image-safety", map[string]any{"video_classifier_model_id": all[0].ID})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "video input") {
		t.Fatalf("non-video model accepted: %d %s", rec.Code, rec.Body.String())
	}
	m := h.videoJudgeModel(t, sess, newVideoJudge(t), map[string]any{"max_video_bytes": 2 << 20, "child_video_require_check": false})
	rec = h.doAsSession(sess, http.MethodGet, "/api/v1/admin/image-safety", nil)
	v = imageSafetyView{}
	decodeInto(t, rec, &v)
	if v.VideoState != "ready" || len(v.VideoClassifiers) != 1 || v.VideoClassifiers[0].ID != m.ID || v.ChildVideoRequireCheck || v.VideoLimits.MaxBytes != 2<<20 {
		t.Fatalf("view after = %+v", v)
	}
	rec = h.doAsSession(sess, http.MethodPut, "/api/v1/admin/image-safety", map[string]any{"video_classifier_model_id": m.ID, "max_video_bytes": 1})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tiny byte cap accepted: %d", rec.Code)
	}
	// A policy check may name its own video model; one that does not take
	// video is refused.
	p := videoPolicy(store.SecgwModeBlock, "")
	p.Checks[0].ClassifierModelID = all[0].ID
	rec = h.doAsSession(sess, http.MethodPost, "/api/v1/admin/secgw/policies", p)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "video input") {
		t.Fatalf("non-video policy classifier accepted: %d %s", rec.Code, rec.Body.String())
	}
	p.Checks[0].ClassifierModelID = m.ID
	if rec := h.doAsSession(sess, http.MethodPost, "/api/v1/admin/secgw/policies", p); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("video policy: %d %s", rec.Code, rec.Body.String())
	}
}

// --- units ---

func TestVideoSafetyCheckValidation(t *testing.T) {
	c := store.SecgwPolicy{Name: "x", Checks: []store.SecgwCheck{{Kind: store.SecgwCheckVideoSafety, Enabled: true, Mode: store.SecgwModeRedact}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Checks[0].Mode != store.SecgwModeBlock || c.Checks[0].Direction != store.SecgwDirectionEgress || c.Checks[0].Fail != store.SecgwFailClosed {
		t.Fatalf("normalized = %+v", c.Checks[0])
	}
	bad := store.SecgwPolicy{Name: "x", Checks: []store.SecgwCheck{{Kind: store.SecgwCheckVideoSafety, Enabled: true, Direction: store.SecgwDirectionIngress}}}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "video") {
		t.Fatalf("ingress video check: %v", err)
	}
	ok := store.SecgwPolicy{Name: "x", Checks: []store.SecgwCheck{{Kind: store.SecgwCheckVideoSafety, Enabled: true, Options: json.RawMessage(`{"timeout_ms":300000}`)}}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("5-minute video timeout refused: %v", err)
	}
}

func TestSniffVideo(t *testing.T) {
	if ct, ok := sniffVideo("", mp4Bytes); !ok || ct != "video/mp4" {
		t.Fatalf("mp4: %q %v", ct, ok)
	}
	if ct, ok := sniffVideo("video/webm; codecs=vp9", []byte("x")); !ok || ct != "video/webm" {
		t.Fatalf("declared: %q %v", ct, ok)
	}
	if _, ok := sniffVideo("application/json", []byte(`{"a":1}`)); ok {
		t.Fatal("json read as video")
	}
}

// A clip longer than the duration cap is not sent (it fails the check).
func TestVideoSafetyDurationCap(t *testing.T) {
	h, sess := chatHarness(t)
	j := newVideoJudge(t)
	h.videoJudgeModel(t, sess, j, map[string]any{"max_video_seconds": 10})
	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)
	binary.BigEndian.PutUint32(mvhd[16:], 30000) // 30 s
	box := func(typ string, payload []byte) []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
		copy(b[4:], typ)
		return append(b, payload...)
	}
	clip := append(box("ftyp", []byte("isom0000")), box("moov", box("mvhd", mvhd))...)
	var sink []secgw.Violation
	res := h.server.judgeVideo(context.Background(), &videoCheck{Adult: &videoAdultPolicy{PolicyID: "p", Mode: store.SecgwModeBlock, Fail: store.SecgwFailClosed}},
		h.server.imageSafetySettings(context.Background()), clip, "video/mp4", false, "req", &sink)
	if !res.blocked || !res.failed {
		t.Fatalf("over-long clip = %+v", res)
	}
	if calls, _, _ := j.stats(); calls != 0 {
		t.Fatal("an over-long clip was sent to the classifier")
	}
}
