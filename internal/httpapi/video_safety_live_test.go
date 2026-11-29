package httpapi

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/capability"
	"github.com/torvanis/janus/internal/store"
)

// TestLiveVideoSafety runs the real video classifier code against a real
// video-capable model: the clip goes through that upstream's own adapter
// (Gemini: native inlineData; vLLM/SGLang: video_url) and the answer is
// parsed as in production. Hermetic CI skips it.
//
//	JANUS_LIVE_VIDEO_SAFETY_TYPE=gemini \
//	JANUS_LIVE_VIDEO_SAFETY_URL=https://generativelanguage.googleapis.com \
//	JANUS_LIVE_VIDEO_SAFETY_MODEL=gemini-2.5-flash \
//	JANUS_LIVE_VIDEO_SAFETY_KEY=... \
//	JANUS_LIVE_VIDEO_SAFETY_FILE=/path/clip.mp4 \
//	JANUS_LIVE_VIDEO_SAFETY_WANT=safe \
//	go test ./internal/httpapi -run TestLiveVideoSafety -v
func TestLiveVideoSafety(t *testing.T) {
	file := os.Getenv("JANUS_LIVE_VIDEO_SAFETY_FILE")
	if file == "" || os.Getenv("JANUS_LIVE_VIDEO_SAFETY_URL") == "" {
		t.Skip("set JANUS_LIVE_VIDEO_SAFETY_{TYPE,URL,MODEL,KEY,FILE} to call a real video model")
	}
	clip, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	ctx := context.Background()
	key, err := h.server.Cipher.Encrypt(os.Getenv("JANUS_LIVE_VIDEO_SAFETY_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	typ := os.Getenv("JANUS_LIVE_VIDEO_SAFETY_TYPE")
	if typ == "" {
		typ = "gemini"
	}
	up, err := h.store.CreateUpstream(ctx, "live-video-judge", typ, os.Getenv("JANUS_LIVE_VIDEO_SAFETY_URL"), key, "")
	if err != nil {
		t.Fatal(err)
	}
	name := os.Getenv("JANUS_LIVE_VIDEO_SAFETY_MODEL")
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, name, []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	m, err := h.store.ModelByUpstreamAndName(ctx, up.ID, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpdateModelCapabilities(ctx, m.ID, func(st *capability.State) (bool, error) {
		return true, st.SetAdmin(map[string]any{"input.video": true}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	mime, ok := sniffVideo("", clip)
	if !ok {
		mime = "video/mp4"
	}
	st := store.ImageSafetySettings{VideoClassifierModelID: m.ID, MaxVideoBytes: 20 << 20}
	started := time.Now()
	a := h.server.classifyVideo(ctx, m.ID, clip, mime, st, "live-video-safety")
	if a.err != nil {
		t.Fatalf("classify: %v", a.err)
	}
	t.Logf("%s: choice=%s confidence=%.2f probabilities=%v in %s", a.label, a.answer.Choice, a.answer.Confidence, a.answer.Probabilities, time.Since(started).Round(time.Millisecond))
	if want := os.Getenv("JANUS_LIVE_VIDEO_SAFETY_WANT"); want != "" && a.answer.Choice != want {
		t.Fatalf("choice = %s, want %s", a.answer.Choice, want)
	}
}
