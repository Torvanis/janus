package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Image generation answers only when the image is ready, so its first byte
// IS the whole generation. The TTFB limit that catches a hung text upstream
// must not cut it off; the total timeout still bounds it. A chat request to
// the same slow upstream must still be cut off by the TTFB limit.
func TestProxyImageGenerationOutlivesTTFBTimeout(t *testing.T) {
	h := newHarness(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(700 * time.Millisecond) // "generating"
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/images/generations" {
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"aGk="}],"usage":{"input_tokens":10,"output_tokens":1000}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"late"}}]}`))
	}))
	t.Cleanup(up.Close)
	if err := h.store.UpdateUpstream(context.Background(), h.model.UpstreamID, up.URL, true, "", ""); err != nil {
		t.Fatal(err)
	}
	h.server.Config.UpstreamTTFBTimeout = 200 * time.Millisecond
	h.server.Config.UpstreamTotalTimeout = 5 * time.Second

	rec := h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code != http.StatusOK {
		t.Fatalf("image generation cut off by the TTFB limit: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if rec.Code == http.StatusOK {
		t.Fatalf("a chat request outlived the TTFB limit: the limit no longer applies to text")
	}

	// The total timeout still bounds image generation.
	h.server.Config.UpstreamTotalTimeout = 300 * time.Millisecond
	rec = h.do(http.MethodPost, "/v1/images/generations", map[string]any{"model": "test-model", "prompt": "a cat"})
	if rec.Code == http.StatusOK {
		t.Fatalf("image generation outlived the total timeout")
	}
}

// A music model answers on /v1/chat/completions but sends nothing until the
// whole track is made (lyria-3.5: ~30 s for a ~150 s song, live 2026-12),
// so its call must wait like media: the text TTFB limit cut the first
// create_music of a chat off with a 503. A plain chat model on a slow
// upstream is still cut off by that limit.
func TestProxyMusicModelChatOutlivesTTFBTimeout(t *testing.T) {
	h := newHarness(t)
	f := lyriaUpstream(t, h)
	f.mu.Lock()
	f.delay = 700 * time.Millisecond
	f.mu.Unlock()
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(700 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"late"}}]}`))
	}))
	t.Cleanup(plain.Close)
	if err := h.store.UpdateUpstream(context.Background(), h.model.UpstreamID, plain.URL, true, "", ""); err != nil {
		t.Fatal(err)
	}
	h.server.Config.UpstreamTTFBTimeout = 200 * time.Millisecond
	h.server.Config.UpstreamTotalTimeout = 5 * time.Second
	song := map[string]any{"model": "lyria-3.5", "messages": []map[string]string{{"role": "user", "content": "calm piano"}}}

	if rec := h.do(http.MethodPost, "/v1/chat/completions", song); rec.Code != http.StatusOK {
		t.Fatalf("music model cut off by the text TTFB limit: %d %.300s", rec.Code, rec.Body.String())
	}
	if path, _ := f.last(); path != "/v1beta/models/lyria-3.5:generateContent" {
		t.Fatalf("upstream call = %s, want the native generateContent", path)
	}
	if rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}}}); rec.Code == http.StatusOK {
		t.Fatalf("a plain chat request outlived the TTFB limit: the limit no longer applies to text")
	}

	// The total timeout still bounds a song.
	h.server.Config.UpstreamTotalTimeout = 300 * time.Millisecond
	if rec := h.do(http.MethodPost, "/v1/chat/completions", song); rec.Code == http.StatusOK {
		t.Fatalf("music model outlived the total timeout")
	}
}
