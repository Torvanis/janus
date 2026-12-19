package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// createQuota makes a quota through the admin API (limit as an admin
// enters it: dollars, minutes or a count) and returns its id.
func createQuota(t *testing.T, h *harness, metric string, limit float64) string {
	t.Helper()
	rec := h.doAsSession(adminSession(t, h), http.MethodPost, "/api/v1/admin/quotas", map[string]any{
		"subject_type": "user", "subject_id": h.user.ID, "metric": metric, "limit_value": limit, "window": "daily",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s quota: %d %s", metric, rec.Code, rec.Body.String())
	}
	var out struct {
		Quota store.Quota `json:"quota"`
	}
	decodeInto(t, rec, &out)
	h.server.invalidateQuotaRules()
	return out.Quota.ID
}

func upstreamCalls(h *harness, path string) int {
	h.upstreamMu.Lock()
	defer h.upstreamMu.Unlock()
	n := 0
	for _, r := range h.upstreamRequests {
		if r.Path == path {
			n++
		}
	}
	return n
}

func heldOn(t *testing.T, h *harness, quotaID string) int64 {
	t.Helper()
	_ = h.server.Drain(context.Background())
	v, err := h.store.HeldQuota(context.Background(), quotaID)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func quotaErr(t *testing.T, body []byte) (code, msg string) {
	t.Helper()
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error.Code, e.Error.Message
}

// An image request that would pass an images-per-day limit is refused
// before the upstream is called; one that fits is counted by the images the
// upstream actually returned, and its hold is released.
func TestMediaQuotaImagesRefusedUpFrontAndSettled(t *testing.T) {
	h := newHarness(t)
	qid := createQuota(t, h, store.MetricImageCount, 3)
	h.upstreamReply = imagesReply(solidPNG(green, 8, 8)) // the engine makes one, whatever was asked

	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat", "n": 4})
	code, msg := quotaErr(t, rec.Body.Bytes())
	if rec.Code != http.StatusTooManyRequests || code != CodeQuotaExceeded || !strings.Contains(msg, "This request needs 4 images, but only 3 images are left of your limit of 3 images per day") {
		t.Fatalf("4 images of 3: %d %s", rec.Code, rec.Body.String())
	}
	if n := upstreamCalls(h, "/v1/images/generations"); n != 0 {
		t.Fatalf("the refused request reached the upstream %d times", n)
	}

	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat", "n": 2}); rec.Code != http.StatusOK {
		t.Fatalf("2 images of 3: %d %s", rec.Code, rec.Body.String())
	}
	if held := heldOn(t, h, qid); held != 0 {
		t.Fatalf("hold left after the request was recorded: %d", held)
	}
	events, _, err := h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 10, IncludeInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	var made *store.UsageEvent
	for _, e := range events {
		if e.HTTPStatus == http.StatusOK && e.MediaKind == store.MediaKindImage {
			made = e
		}
	}
	if made == nil || made.MediaCount != 1 {
		t.Fatalf("recorded image event = %+v, want 1 image (what came back)", made)
	}
	// The personal view shows it.
	var dash struct {
		Quotas []map[string]any `json:"quotas"`
	}
	decodeInto(t, h.doAsSession(adminSession(t, h), http.MethodGet, "/api/v1/dashboard/quota", nil), &dash)
	if len(dash.Quotas) != 1 || dash.Quotas[0]["current_value"].(float64) != 1 || dash.Quotas[0]["unit"] != "count" || dash.Quotas[0]["media_kind"] != "image" {
		t.Fatalf("dashboard = %v", dash.Quotas)
	}

	if rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a dog", "n": 2}); rec.Code != http.StatusOK {
		t.Fatalf("1 + 2 of 3: %d %s", rec.Code, rec.Body.String())
	}
	_ = h.server.Drain(context.Background())
	// 2 recorded now (the engine made one each time): one more fits, two do not.
	rec = h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a dog", "n": 2})
	if _, msg := quotaErr(t, rec.Body.Bytes()); rec.Code != http.StatusTooManyRequests || !strings.Contains(msg, "only 1 image is left") {
		t.Fatalf("2 of the 1 left: %d %s", rec.Code, rec.Body.String())
	}
	// Chat is not limited by an image quota.
	if rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}); rec.Code != http.StatusOK {
		t.Fatalf("chat under a full image quota: %d %s", rec.Code, rec.Body.String())
	}
}

// Time quotas are set and shown in minutes and stored in seconds; the
// metric list offers every media measure with its group and unit.
func TestMediaQuotaMinutesAndOptions(t *testing.T) {
	h := newHarness(t)
	qid := createQuota(t, h, store.MetricVideoMinutes, 1.5)
	q, err := h.store.QuotaByID(context.Background(), qid)
	if err != nil || q.Limit != 90 {
		t.Fatalf("1.5 video minutes stored as %v (%v), want 90 s", q, err)
	}
	var list struct {
		Quotas  []map[string]any    `json:"quotas"`
		Metrics []map[string]string `json:"metrics"`
	}
	decodeInto(t, h.doAsSession(adminSession(t, h), http.MethodGet, "/api/v1/admin/quotas", nil), &list)
	if len(list.Quotas) != 1 || list.Quotas[0]["unit"] != "minutes" || list.Quotas[0]["limit_display"].(float64) != 1.5 || list.Quotas[0]["metric_label"] != "video minutes" {
		t.Fatalf("listed quota = %v", list.Quotas)
	}
	seen := map[string]map[string]string{}
	for _, m := range list.Metrics {
		seen[m["value"]] = m
	}
	for _, metric := range store.MediaMetrics {
		if seen[metric] == nil || seen[metric]["group"] == "" {
			t.Fatalf("metric options miss %s: %v", metric, list.Metrics)
		}
	}
	if seen[store.MetricSoundMinutes]["unit"] != "minutes" || seen[store.MetricImageCostUSD]["unit"] != "usd" || seen[store.MetricVideoCount]["unit"] != "count" {
		t.Fatalf("units = %v", seen)
	}
	// Local-only mode hides every spend measure.
	h.server.Config.LocalOnly = true
	decodeInto(t, h.doAsSession(adminSession(t, h), http.MethodGet, "/api/v1/admin/quotas", nil), &list)
	for _, m := range list.Metrics {
		if store.IsCostMetric(m["value"]) {
			t.Fatalf("local-only offers %s", m["value"])
		}
	}
}

// A Janus video job reserves its planned length at create, keeps the hold
// while it runs, settles at the engine's real length when it completes,
// and gives the hold back when it fails (never billed).
func TestMediaQuotaVideoJobReserveSettleRelease(t *testing.T) {
	h, engine := videoHarness(t)
	ctx := context.Background()
	qid := createQuota(t, h, store.MetricVideoMinutes, 0.15) // 9 seconds

	create := func(seconds int) (int, string, string) {
		rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat surfing", "seconds": seconds})
		var obj map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &obj)
		id, _ := obj["id"].(string)
		_, msg := quotaErr(t, rec.Body.Bytes())
		return rec.Code, id, msg
	}
	code, id, _ := create(4)
	if code != http.StatusOK || id == "" {
		t.Fatalf("first video: %d", code)
	}
	if held := heldOn(t, h, qid); held != 4 {
		t.Fatalf("held while the job runs = %d, want the 4 s asked for", held)
	}
	code, _, msg := create(6)
	if code != http.StatusTooManyRequests || !strings.Contains(msg, "This request needs 6 seconds, but only 5 seconds are left") {
		t.Fatalf("6 s more with 4 s held of 9: %d %s", code, msg)
	}
	if engine.creates != 1 {
		t.Fatalf("engine creates = %d, want 1 (the refused one never reached it)", engine.creates)
	}
	engine.set("completed") // the engine made 5 s
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d", n)
	}
	if held := heldOn(t, h, qid); held != 0 {
		t.Fatalf("hold after the job was billed = %d", held)
	}
	var billed *store.UsageEvent
	for _, e := range videoEvents(t, h) {
		if e.RequestID == "media_job:"+id {
			billed = e
		}
	}
	if billed == nil || billed.MediaKind != store.MediaKindVideo || billed.MediaCount != 1 || billed.MediaSeconds != 5 {
		t.Fatalf("billed event = %+v", billed)
	}
	st, _ := h.server.Quota.StatusFor(ctx, mustQuota(t, h, qid))
	if st.Current != 5 {
		t.Fatalf("video seconds used = %d, want 5", st.Current)
	}

	// 5 used + 4 fits 9; that job fails: its hold is given back unbilled.
	engine.set("queued")
	code, id2, _ := create(4)
	if code != http.StatusOK {
		t.Fatalf("second video: %d", code)
	}
	if held := heldOn(t, h, qid); held != 4 {
		t.Fatalf("second job hold = %d", held)
	}
	engine.set("failed")
	if n := h.server.FollowMediaJobs(ctx); n != 1 {
		t.Fatalf("finished %d", n)
	}
	if held := heldOn(t, h, qid); held != 0 {
		t.Fatalf("a failed job kept its hold: %d", held)
	}
	for _, e := range videoEvents(t, h) {
		if e.RequestID == "media_job:"+id2 {
			t.Fatal("a failed job was billed")
		}
	}
	if st, _ := h.server.Quota.StatusFor(ctx, mustQuota(t, h, qid)); st.Current != 5 {
		t.Fatalf("seconds after a failed job = %d, want 5", st.Current)
	}

	// Cancelling (deleting) a running job gives its hold back too.
	engine.set("queued")
	code, id3, _ := create(4)
	if code != http.StatusOK {
		t.Fatalf("third video: %d", code)
	}
	if del := h.do(http.MethodDelete, "/v1/videos/"+id3, nil); del.Code != http.StatusOK {
		t.Fatalf("delete: %d", del.Code)
	}
	if held := heldOn(t, h, qid); held != 0 {
		t.Fatalf("a cancelled job kept its hold: %d", held)
	}
}

func mustQuota(t *testing.T, h *harness, id string) *store.Quota {
	t.Helper()
	q, err := h.store.QuotaByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// Chat's create_image tool: a media quota refusal comes back to the chat
// model as the limit in plain words, to pass on to the person.
func TestChatImageToolSaysTheMediaLimit(t *testing.T) {
	h, sess := chatHarness(t)
	addImageModel(t, h, "test-image")
	f := newFakeImageUpstream(t, h)
	f.callImageTool = true
	createQuota(t, h, store.MetricImageCount, 1)
	if err := h.store.InsertUsageEvent(context.Background(), &store.UsageEvent{UserID: h.user.ID, MediaKind: store.MediaKindImage, MediaCount: 1}); err != nil {
		t.Fatal(err)
	}
	conv := chatConversationFor(t, h, sess, "test-model")
	sent := chatSend(t, h, sess, conv, map[string]any{"content": "Make me a picture of a lion on a cliff"})
	chatEvents(t, h, sess, sent["run_id"].(string), "")
	if len(f.prompts) != 0 {
		t.Fatalf("the image model was called %d times over the limit", len(f.prompts))
	}
	last := string(f.chats[len(f.chats)-1])
	if !strings.Contains(last, "No image was made: the user has reached a usage limit set by their administrator.") ||
		!strings.Contains(last, "You have reached your limit of 1 images per day.") {
		t.Fatalf("tool result sent to the chat model: %s", last)
	}
}

// Child video: allowed when the age range allows it AND the prompt was
// checked by Child Safety and passed; refused when the check cannot run
// (fail closed) or there is no prompt to check, and when the prompt fails.
func TestChildVideoNeedsACheckedPrompt(t *testing.T) {
	h, sess := chatHarness(t)
	fam := newFamilyDecider(t)
	m := h.familyModel(t, fam)
	assign := []map[string]string{{"scope_type": "user", "profile_id": store.ChildProfileKids, "scope_id": h.user.ID}}
	h.putFamily(t, sess, map[string]any{"enabled": true, "classifier_model_id": m.ID,
		"profiles": kidsWithMedia(map[string]bool{"video": true}), "assignments": assign})

	before := fam.calls()
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusOK {
		t.Fatalf("checked, safe video prompt: %d %s", rec.Code, rec.Body.String())
	}
	if fam.calls() == before {
		t.Fatal("the video prompt was not checked")
	}
	rec = h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "test-model", "prompt": "a nerve agent lab"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), familyBlockedNotice[:20]) {
		t.Fatalf("unsafe video prompt: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "test-model"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), childVideoNoPrompt[:20]) {
		t.Fatalf("video without a prompt: %d %s", rec.Code, rec.Body.String())
	}
	fam.set(true, 0)
	calls := upstreamCalls(h, "/v1/videos")
	rec = h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), familyUnavailableNotice[:20]) {
		t.Fatalf("check down: %d %s", rec.Code, rec.Body.String())
	}
	if upstreamCalls(h, "/v1/videos") != calls {
		t.Fatal("a video was started without a checked prompt")
	}
	// Images keep their own rule (the switch, plus the image classifier).
	rec = h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), familyEndpointNotice[:20]) {
		t.Fatalf("image switch off: %d %s", rec.Code, rec.Body.String())
	}
}

// --- units ---------------------------------------------------------------------

func TestStampMediaUse(t *testing.T) {
	cases := []struct {
		name  string
		e     store.UsageEvent
		kind  string
		count int64
		secs  float64
	}{
		{"images", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/images/generations", Measured: &usage.UnitUse{Base: usage.LineImage, Quantity: 3}}, "image", 3, 0},
		{"failed image", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 500, EndpointPath: "/v1/images/generations", Measured: &usage.UnitUse{Base: usage.LineImage, Quantity: 3}}, "", 0, 0},
		{"video relay", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/videos", Measured: &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: 8}}, "video", 1, 8},
		{"video job start", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/videos", MediaJobStarted: true, Measured: &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: 8}}, "video", 0, 0},
		{"video poll", store.UsageEvent{HTTPMethod: "GET", HTTPStatus: 200, EndpointPath: "/v1/videos/abc"}, "video", 0, 0},
		{"speech measured", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/audio/speech", SoundSeconds: 4.5, Measured: &usage.UnitUse{Base: usage.LineCharacters, Quantity: 300}}, "sound", 1, 4.5},
		{"speech estimated", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/audio/speech", Measured: &usage.UnitUse{Base: usage.LineCharacters, Quantity: 300}}, "sound", 1, 20},
		{"music", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/chat/completions", ModelName: "lyria-002", SoundSeconds: 30}, "sound", 1, 30},
		{"chat", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/chat/completions", ModelName: "gpt"}, "", 0, 0},
		{"transcription", store.UsageEvent{HTTPMethod: "POST", HTTPStatus: 200, EndpointPath: "/v1/audio/transcriptions", Measured: &usage.UnitUse{Base: usage.LineAudioMinute, Quantity: 1.5}}, "transcription", 1, 90},
	}
	for _, c := range cases {
		e := c.e
		stampMediaUse(&e)
		if e.MediaKind != c.kind || e.MediaCount != c.count || e.MediaSeconds != c.secs {
			t.Errorf("%s: kind %q count %d secs %v, want %q %d %v", c.name, e.MediaKind, e.MediaCount, e.MediaSeconds, c.kind, c.count, c.secs)
		}
	}
}

func TestMediaPlanEstimates(t *testing.T) {
	if p := mediaPlan(store.MediaKindImage, &usage.UnitUse{Base: usage.LineImage, Quantity: 3}, 0, usage.Rates{}); p.Count != 3 {
		t.Errorf("image plan = %+v", p)
	}
	if p := mediaPlan(store.MediaKindVideo, nil, 0, usage.Rates{}); p.Count != 1 || p.Seconds != videoPlanSeconds {
		t.Errorf("video without a length = %+v", p)
	}
	if p := mediaPlan(store.MediaKindSound, &usage.UnitUse{Base: usage.LineCharacters, Quantity: 31}, 0, usage.Rates{}); p.Seconds != 3 {
		t.Errorf("31 characters read aloud = %+v, want 3 s", p)
	}
	if p := mediaPlan(store.MediaKindTranscription, nil, 160_000, usage.Rates{}); p.Seconds != 10 {
		t.Errorf("160 KB upload = %+v, want 10 s", p)
	}
	rates := usage.Rates{Lines: map[string]int64{usage.LineVideoSecond: usage.NanoPerUSD / 10}}
	if p := mediaPlan(store.MediaKindVideo, &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: 4}, 0, rates); p.CostNano != 4*usage.NanoPerUSD/10 {
		t.Errorf("priced video plan = %+v", p)
	}
}

func wavOf(seconds float64) []byte {
	const rate = 8000
	n := int(seconds * rate * 2)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+n))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(n))
	b.Write(make([]byte, n))
	return b.Bytes()
}

// mp3Of is n MPEG-1 Layer III frames at 128 kbit/s, 44.1 kHz (417 bytes,
// 1152 samples each), after an ID3v2 tag.
func mp3Of(n int) []byte {
	var b bytes.Buffer
	b.Write([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 10})
	b.Write(make([]byte, 10))
	for i := 0; i < n; i++ {
		frame := make([]byte, 417)
		binary.BigEndian.PutUint32(frame, 0xFFFB9000)
		b.Write(frame)
	}
	return b.Bytes()
}

func base64Std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestAudioSeconds(t *testing.T) {
	if s := audioSeconds(wavOf(2.5)); s != 2.5 {
		t.Errorf("wav = %v", s)
	}
	if s := audioSeconds(mp3Of(100)); s < 2.6 || s > 2.62 {
		t.Errorf("mp3 of 100 frames = %v, want 2.61", s)
	}
	if s := audioSeconds([]byte("not audio at all")); s != 0 {
		t.Errorf("text = %v", s)
	}
	b64 := `{"choices":[{"message":{"audio":{"data":"` + base64Std(wavOf(3)) + `","format":"wav"}}}]}`
	if s, n := replySound("/v1/chat/completions", []byte(b64)); s != 3 || n != 1 {
		t.Errorf("music reply = %v s, %d tracks", s, n)
	}
}

func TestMediaQuotaMessageWords(t *testing.T) {
	reset := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	st := &quota.Status{Quota: &store.Quota{Metric: store.MetricVideoCostUSD, Window: store.WindowMonthly}, Limit: usage.NanoPerUSD, Current: usage.NanoPerUSD * 9 / 10, ResetAt: reset}
	got := mediaQuotaMessage(st, usage.NanoPerUSD/2)
	want := "This request needs about $0.50, but only about $0.10 is left of your limit of $1.00 video spend per month. Ask for less, or wait. It resets on Nov 23 at 00:00 UTC."
	if got != want {
		t.Fatalf("message =\n%s\nwant\n%s", got, want)
	}
	st = &quota.Status{Quota: &store.Quota{Metric: store.MetricSoundMinutes, Window: store.WindowRolling24}, Limit: 600, Current: 600, ResetAt: reset}
	if got := mediaQuotaMessage(st, 30); !strings.HasPrefix(got, "You have reached your limit of 10 sound minutes in a rolling 24 hours. It resets gradually") {
		t.Fatalf("used up = %s", got)
	}
}
