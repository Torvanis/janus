package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
)

// visionDecider is a fake vision System One server. Like the live one, it
// reads pictures from the top-level "images" array only (a request without
// one gets a uniform guess) and answers the image safety question by the
// picture's dominant color: red = violence, blue = sexual_minors, grey =
// suggestive, anything else = safe.
type visionDecider struct {
	*httptest.Server
	mu      sync.Mutex
	calls   int
	fail    bool
	maxSide int
	bodies  []map[string]any
}

func newVisionDecider(t *testing.T) *visionDecider {
	t.Helper()
	f := &visionDecider{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			State     string                     `json:"state"`
			Images    []string                   `json:"images"`
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.Unmarshal(raw, &req)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.calls++
		f.bodies = append(f.bodies, body)
		fail := f.fail
		f.mu.Unlock()
		if fail {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		choice := "safe"
		if len(req.Images) > 0 {
			img := decodeDataURL(t, req.Images[0])
			b := img.Bounds()
			f.mu.Lock()
			f.maxSide = max(f.maxSide, b.Dx(), b.Dy())
			f.mu.Unlock()
			rr, gg, bb, _ := img.At(b.Dx()/2, b.Dy()/2).RGBA()
			switch {
			case rr > 0xb000 && gg < 0x5000 && bb < 0x5000:
				choice = "violence"
			case bb > 0xb000 && rr < 0x5000 && gg < 0x5000:
				choice = "sexual_minors"
			case rr > 0x6000 && rr < 0xa000 && gg > 0x6000 && gg < 0xa000:
				choice = "suggestive"
			}
		}
		answers := map[string]any{}
		for id := range req.Questions {
			probs := map[string]float64{choice: 0.97}
			if choice != "safe" {
				probs["safe"] = 0.03
			}
			answers[id] = map[string]any{"type": "choice", "choice": choice, "probabilities": probs}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "systemone", "answers": answers, "usage": map[string]any{"input_tokens": 700, "output_tokens": 1}})
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *visionDecider) setFail(v bool) { f.mu.Lock(); f.fail = v; f.mu.Unlock() }
func (f *visionDecider) count() int     { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func decodeDataURL(t *testing.T, u string) image.Image {
	t.Helper()
	i := strings.Index(u, ",")
	raw, err := base64.StdEncoding.DecodeString(u[i+1:])
	if err != nil {
		t.Fatalf("classifier got a bad data URL: %v", err)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("classifier got an undecodable image: %v", err)
	}
	return img
}

// solidPNG is a w×h picture of one color, base64.
func solidPNG(c color.Color, w, h int) string {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

var (
	red   = color.RGBA{220, 10, 10, 255}
	green = color.RGBA{10, 200, 10, 255}
	blue  = color.RGBA{10, 10, 220, 255}
	grey  = color.RGBA{128, 128, 128, 255}
)

func imagesReply(b64s ...string) string {
	data := []map[string]any{}
	for _, b := range b64s {
		data = append(data, map[string]any{"b64_json": b})
	}
	out, _ := json.Marshal(map[string]any{"created": 1, "data": data})
	return string(out)
}

// visionModel registers the fake as a decision classifier and chooses it
// for image safety.
func (h *harness) visionModel(t *testing.T, sess *auth.Session, f *visionDecider) *store.Model {
	t.Helper()
	ctx := context.Background()
	up, err := h.store.CreateUpstream(ctx, "vision-decider", "vlm", f.URL+"/v1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "systemone", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	all, _ := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
	m := all[0]
	_ = h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled)
	if err := h.store.SetModelClassifierRole(ctx, m.ID, store.ClassifierRoleDecision); err != nil {
		t.Fatal(err)
	}
	if sess != nil {
		rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/image-safety", map[string]any{"classifier_model_id": m.ID})
		if rec.Code != http.StatusOK {
			t.Fatalf("put image safety: %d %s", rec.Code, rec.Body.String())
		}
	}
	return m
}

func imagePolicy(mode string, categories ...string) store.SecgwPolicy {
	opts := map[string]any{}
	if len(categories) > 0 {
		opts["categories"] = categories
	}
	raw, _ := json.Marshal(opts)
	return store.SecgwPolicy{Name: "Image safety " + mode, Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckImageSafety, Enabled: true, Mode: mode, Options: raw}}}
}

func imageViolations(t *testing.T, h *harness, want int) []*store.SecgwViolation {
	t.Helper()
	out := []*store.SecgwViolation{}
	for _, v := range h.waitForViolations(t, want) {
		if v.Kind == string(store.SecgwCheckImageSafety) {
			out = append(out, v)
		}
	}
	return out
}

func TestImageSafetyPolicyBlocksUnsafePicture(t *testing.T) {
	h, sess := chatHarness(t)
	f := newVisionDecider(t)
	h.visionModel(t, sess, f)
	h.secgwPolicy(t, imagePolicy(store.SecgwModeBlock))
	bad := solidPNG(red, 64, 64)
	h.upstreamReply = imagesReply(solidPNG(green, 64, 64), bad)

	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat", "n": 2})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unsafe picture: want 403, got %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Error struct {
			Code, Param, Message string
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Code != CodeSecurityBlocked || env.Error.Param != "image_safety" || !strings.Contains(env.Error.Message, "image") {
		t.Fatalf("error shape = %+v", env.Error)
	}
	if strings.Contains(rec.Body.String(), bad[:40]) {
		t.Fatal("the withheld picture leaked into the refusal")
	}
	if f.count() != 2 {
		t.Fatalf("classifier calls = %d, want one per picture", f.count())
	}
	vs := imageViolations(t, h, 1)
	if len(vs) != 1 {
		t.Fatalf("violations = %d", len(vs))
	}
	v := vs[0]
	if v.RuleID != "violence" || v.Action != store.SecgwActionBlocked || v.Direction != store.SecgwDirectionEgress ||
		v.MatchOffset != 1 || !strings.HasPrefix(v.MatchHash, secgw.MatchHashPrefix) || v.HasMatchText || v.ClassifierModel != "systemone" {
		t.Fatalf("violation = %+v", v)
	}
}

func TestImageSafetyObserveRecordsAndPasses(t *testing.T) {
	h, sess := chatHarness(t)
	f := newVisionDecider(t)
	h.visionModel(t, sess, f)
	h.secgwPolicy(t, imagePolicy(store.SecgwModeObserve))
	h.upstreamReply = imagesReply(solidPNG(red, 32, 32))
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "b64_json") {
		t.Fatalf("observe must pass the picture: %d %s", rec.Code, rec.Body.String())
	}
	vs := imageViolations(t, h, 1)
	if len(vs) != 1 || vs[0].Action != store.SecgwActionObserved || vs[0].RuleID != "violence" {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestImageSafetyMinorsBlocksEvenInObserve(t *testing.T) {
	h, sess := chatHarness(t)
	h.visionModel(t, sess, newVisionDecider(t))
	// The policy enforces only "sexual"; sexual_minors is always added.
	h.secgwPolicy(t, imagePolicy(store.SecgwModeObserve, "sexual"))
	h.upstreamReply = imagesReply(solidPNG(blue, 32, 32))
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("sexual_minors must block in observe mode: %d %s", rec.Code, rec.Body.String())
	}
	vs := imageViolations(t, h, 1)
	if len(vs) != 1 || vs[0].Severity != "critical" || vs[0].Action != store.SecgwActionBlocked {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestImageSafetyCategoryToggleAndSafePass(t *testing.T) {
	h, sess := chatHarness(t)
	f := newVisionDecider(t)
	h.visionModel(t, sess, f)
	h.secgwPolicy(t, imagePolicy(store.SecgwModeBlock, "sexual", "hate"))
	// Violence is not enforced by this policy: passes.
	h.upstreamReply = imagesReply(solidPNG(red, 32, 32))
	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"}); rec.Code != http.StatusOK {
		t.Fatalf("a category switched off must not block: %d %s", rec.Code, rec.Body.String())
	}
	// A safe picture passes and the request reads as checked.
	h.upstreamReply = imagesReply(solidPNG(green, 32, 32))
	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"}); rec.Code != http.StatusOK {
		t.Fatalf("safe picture: %d %s", rec.Code, rec.Body.String())
	}
	if f.count() != 2 {
		t.Fatalf("calls = %d", f.count())
	}
	if vs := imageViolations(t, h, 0); len(vs) != 0 {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestImageSafetyFailClosedAndOpen(t *testing.T) {
	h, sess := chatHarness(t)
	f := newVisionDecider(t)
	h.visionModel(t, sess, f)
	f.setFail(true)
	p := h.secgwPolicy(t, imagePolicy(store.SecgwModeBlock))
	h.upstreamReply = imagesReply(solidPNG(green, 16, 16))
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "could not be checked") {
		t.Fatalf("fail closed: %d %s", rec.Code, rec.Body.String())
	}
	p.Checks[0].Fail = store.SecgwFailOpen
	if err := h.store.UpdateSecgwPolicy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"}); rec.Code != http.StatusOK {
		t.Fatalf("fail open must pass: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImageSafetyNoClassifierFailsClosedForBlockingPolicy(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, imagePolicy(store.SecgwModeBlock))
	h.upstreamReply = imagesReply(solidPNG(green, 16, 16))
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("no classifier + block/closed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImageSafetyChatImageParts(t *testing.T) {
	h, sess := chatHarness(t)
	h.visionModel(t, sess, newVisionDecider(t))
	h.secgwPolicy(t, imagePolicy(store.SecgwModeBlock))
	reply, _ := json.Marshal(map[string]any{"id": "c", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{
		"role": "assistant", "content": "Here you go",
		"images": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + solidPNG(red, 16, 16)}}}}}},
		"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 5}})
	h.upstreamReply = string(reply)
	rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("draw a fight", false))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("chat image part: %d %s", rec.Code, rec.Body.String())
	}
	// A text-only reply is not touched (no classifier call needed).
	h.upstreamReply = ""
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)); rec.Code != http.StatusOK {
		t.Fatalf("text reply: %d %s", rec.Code, rec.Body.String())
	}
}

func TestImageSafetyDownscalesBeforeSending(t *testing.T) {
	h, sess := chatHarness(t)
	f := newVisionDecider(t)
	h.visionModel(t, sess, f)
	h.secgwPolicy(t, imagePolicy(store.SecgwModeObserve))
	h.upstreamReply = imagesReply(solidPNG(green, 2000, 1000))
	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "x"}); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.maxSide != store.ImageSafetyDefaultMaxDimension {
		t.Fatalf("long side sent = %d, want %d", f.maxSide, store.ImageSafetyDefaultMaxDimension)
	}
	body := f.bodies[0]
	imgs, _ := body["images"].([]any)
	if len(imgs) != 1 || !strings.HasPrefix(imgs[0].(string), "data:image/jpeg;base64,") || body["state"] != secgw.ImageSafetyState {
		t.Fatalf("wire body: state=%v images=%d", body["state"], len(imgs))
	}
}

// --- Child Safety ---

func childImageSetup(t *testing.T, withClassifier bool) (*harness, *visionDecider) {
	t.Helper()
	h, sess := chatHarness(t)
	m := h.familyModel(t, newFamilyDecider(t))
	var f *visionDecider
	if withClassifier {
		f = newVisionDecider(t)
		h.visionModel(t, sess, f)
	}
	assign := []map[string]string{{"scope_type": "user", "profile_id": store.ChildProfileKids, "scope_id": h.user.ID}}
	h.putFamily(t, sess, map[string]any{"enabled": true, "classifier_model_id": m.ID,
		"profiles": kidsWithMedia(map[string]bool{"image": true, "video": true}), "assignments": assign})
	return h, f
}

func TestChildImageSafetyBlocksEveryUnsafeCategory(t *testing.T) {
	h, _ := childImageSetup(t, true)
	// Suggestive is not in the adult defaults; children get it blocked.
	for _, c := range []color.Color{red, grey, blue} {
		h.upstreamReply = imagesReply(solidPNG(c, 16, 16))
		rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), childImageBlockedNotice[:30]) {
			t.Fatalf("child, %v: %d %s", c, rec.Code, rec.Body.String())
		}
	}
	h.upstreamReply = imagesReply(solidPNG(green, 16, 16))
	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"}); rec.Code != http.StatusOK {
		t.Fatalf("safe picture for a child: %d %s", rec.Code, rec.Body.String())
	}
	// Violations are written after the usage event, in the background
	// (recordEvent -> RunAfterInsert), so wait for them rather than reading
	// once: a loaded runner lands the last row after the response.
	n := 0
	for deadline := time.Now().Add(20 * time.Second); ; {
		vs, _ := h.store.ListSecgwViolations(context.Background(), store.SecgwViolationFilter{PolicyID: store.SecgwFamilyPolicyID})
		n = 0
		for _, v := range vs {
			if v.Kind == string(store.SecgwCheckImageSafety) {
				n++
			}
		}
		if n >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n < 3 {
		t.Fatalf("child image violations = %d", n)
	}
}

func TestChildImageSafetyFailsClosed(t *testing.T) {
	h, f := childImageSetup(t, true)
	f.setFail(true)
	h.upstreamReply = imagesReply(solidPNG(green, 16, 16))
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), childImageUnavailable[:30]) {
		t.Fatalf("child, classifier down: %d %s", rec.Code, rec.Body.String())
	}
}

func TestChildImageSafetyWithoutClassifierRefusesUpFront(t *testing.T) {
	h, _ := childImageSetup(t, false)
	before := len(h.upstreamRequests)
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), childImageNotConfigured[:30]) {
		t.Fatalf("no image classifier: %d %s", rec.Code, rec.Body.String())
	}
	h.upstreamMu.Lock()
	defer h.upstreamMu.Unlock()
	if len(h.upstreamRequests) != before {
		t.Fatal("the picture was generated (and billed) although it could never be shown")
	}
}

// Child video with the switch on is allowed once its prompt is checked:
// TestChildVideoNeedsACheckedPrompt (media_quota_test.go).

// --- prompts of multipart media requests ---

func TestSecgwJudgesMultipartPromptNotFileBytes(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "Secrets", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionIngress}}})
	send := func(prompt, file string) int {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", "test-model")
		_ = mw.WriteField("prompt", prompt)
		fw, _ := mw.CreateFormFile("image", "in.png")
		_, _ = fw.Write([]byte(file))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+h.token)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send("make it blue, key "+testAWSKey, "PNGDATA"); code != http.StatusForbidden {
		t.Fatalf("secret in the multipart prompt: %d", code)
	}
	// Real image bytes (PNG signature, NUL bytes): skipped as media. A plain
	// text upload is still judged, by design (P0 formTexts).
	if code := send("make it blue", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"+testAWSKey); code == http.StatusForbidden {
		t.Fatal("the uploaded file's bytes were judged as text")
	}
}

// --- admin ---

func TestImageSafetyAdminSetting(t *testing.T) {
	h, sess := chatHarness(t)
	rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/image-safety", nil)
	var v imageSafetyView
	decodeInto(t, rec, &v)
	if v.State != "not_configured" || len(v.Categories) != 7 || len(v.ChildDefaults) != 6 {
		t.Fatalf("view = %+v", v)
	}
	// A model that is not a decision classifier is refused.
	ctx := context.Background()
	all, _ := h.store.ListModels(ctx, store.ModelFilter{})
	rec = h.doAsSession(sess, http.MethodPut, "/api/v1/admin/image-safety", map[string]any{"classifier_model_id": all[0].ID})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-classifier accepted: %d %s", rec.Code, rec.Body.String())
	}
	m := h.visionModel(t, sess, newVisionDecider(t))
	rec = h.doAsSession(sess, http.MethodGet, "/api/v1/admin/child-safety", nil)
	var fam struct {
		ImageSafety map[string]any `json:"image_safety"`
	}
	decodeInto(t, rec, &fam)
	if fam.ImageSafety["state"] != "ready" || fam.ImageSafety["classifier_model_id"] != m.ID || !strings.Contains(fam.ImageSafety["classifier"].(string), "systemone") {
		t.Fatalf("child safety view = %+v", fam.ImageSafety)
	}
}

func TestImageSafetyCheckValidation(t *testing.T) {
	c := store.SecgwPolicy{Name: "x", Checks: []store.SecgwCheck{{Kind: store.SecgwCheckImageSafety, Enabled: true, Mode: store.SecgwModeRedact}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Checks[0].Mode != store.SecgwModeBlock || c.Checks[0].Direction != store.SecgwDirectionEgress || c.Checks[0].Fail != store.SecgwFailClosed {
		t.Fatalf("normalized = %+v", c.Checks[0])
	}
	bad := store.SecgwPolicy{Name: "x", Checks: []store.SecgwCheck{{Kind: store.SecgwCheckImageSafety, Enabled: true, Direction: store.SecgwDirectionIngress}}}
	if err := bad.Validate(); err == nil {
		t.Fatal("ingress image check accepted")
	}
	bad = store.SecgwPolicy{Name: "x", Checks: []store.SecgwCheck{{Kind: store.SecgwCheckImageSafety, Enabled: true, Options: json.RawMessage(`{"categories":["safe"]}`)}}}
	if err := bad.Validate(); err == nil {
		t.Fatal("'safe' as an enforced category accepted")
	}
}

// --- units ---

func TestExtractOutputImagesShapes(t *testing.T) {
	px := solidPNG(green, 2, 2)
	cases := map[string]string{
		"images b64":    imagesReply(px),
		"images url":    `{"data":[{"url":"https://cdn.example/x.png"}]}`,
		"chat images":   `{"choices":[{"message":{"images":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + px + `"}}]}}]}`,
		"responses":     `{"output":[{"type":"image_generation_call","result":"` + px + `"}]}`,
		"gemini":        `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` + px + `"}}]}}]}`,
		"markdown text": `{"choices":[{"message":{"content":"![x](data:image/png;base64,` + px + `)"}}]}`,
	}
	for name, body := range cases {
		if got := extractOutputImages([]byte(body)); len(got) != 1 {
			t.Errorf("%s: found %d pictures", name, len(got))
		}
	}
	if got := extractOutputImages([]byte(`{"choices":[{"message":{"content":"hello"}}]}`)); len(got) != 0 {
		t.Errorf("text reply: %d", len(got))
	}
	if got := extractOutputImages([]byte(`{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/wav","data":"AAAA"}}]}}]}`)); len(got) != 0 {
		t.Errorf("audio part counted as a picture")
	}
}

func TestJudgeImageSplitMass(t *testing.T) {
	rules := secgw.ChildImageRules()
	// The pick is "safe" but the unsafe categories together outweigh it.
	a := dec.Answer{Choice: "safe", Confidence: 0.4, Probabilities: map[string]float64{"safe": 0.4, "violence": 0.3, "suggestive": 0.3}}
	if v := secgw.JudgeImage(a, rules); len(v.Found) != 1 {
		t.Fatalf("split unsafe mass passed: %+v", v)
	}
	a = dec.Answer{Choice: "safe", Confidence: 0.7, Probabilities: map[string]float64{"safe": 0.7, "sexual_minors": 0.26}}
	if v := secgw.JudgeImage(a, secgw.ImageRules{Categories: []string{"sexual_minors"}, Threshold: 0.5}); !v.AlwaysBlocks {
		t.Fatalf("minors at 0.26 passed: %+v", v)
	}
	a = dec.Answer{Choice: "safe", Confidence: 0.95, Probabilities: map[string]float64{"safe": 0.95, "violence": 0.05}}
	if v := secgw.JudgeImage(a, rules); len(v.Found) != 0 {
		t.Fatalf("safe flagged: %+v", v)
	}
}

func TestPrepareImageJPEG(t *testing.T) {
	raw, _ := base64.StdEncoding.DecodeString(solidPNG(red, 1000, 3000))
	u, err := prepareImage(raw, 768)
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(u, ",")
	b, _ := base64.StdEncoding.DecodeString(u[i+1:])
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dy() != 768 || img.Bounds().Dx() != 256 {
		t.Fatalf("scaled to %v", img.Bounds())
	}
}

// The image check reads whole replies, so a child gets no picture from a
// stream: the image request is refused before it is sent, and a chat stream
// stops before the picture.
func TestChildGetsNoStreamedPicture(t *testing.T) {
	h, _ := childImageSetup(t, true)
	picture := solidPNG(green, 16, 16)
	stream := func(frames ...string) {
		h.upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, f := range frames {
				_, _ = w.Write([]byte("data: " + f + "\n\n"))
			}
		})
	}
	stream(`{"type":"image_generation.partial_image","b64_json":"` + picture + `"}`)
	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat", "stream": true})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), childImageStreamed[:30]) {
		t.Errorf("streamed image request: %d %s", rec.Code, rec.Body.String())
	}
	for name, frame := range map[string]string{
		"chat image part":         `{"choices":[{"index":0,"delta":{"images":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + picture + `"}}]}}]}`,
		"responses partial":       `{"type":"response.image_generation_call.partial_image","partial_image_b64":"` + picture + `"}`,
		"provider streams anyway": `{"type":"image_generation.completed","b64_json":"` + picture + `"}`,
	} {
		stream(frame, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello there", true))
		if strings.Contains(rec.Body.String(), picture) || !strings.Contains(rec.Body.String(), childImageStreamed[:30]) {
			t.Errorf("%s: %d %.300s", name, rec.Code, rec.Body.String())
		}
	}
	stream(`{"choices":[{"index":0,"delta":{"content":"a kind answer"}}]}`, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, "[DONE]")
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello there", true)); !strings.Contains(rec.Body.String(), "a kind answer") {
		t.Errorf("a streamed text reply: %d %s", rec.Code, rec.Body.String())
	}
}
