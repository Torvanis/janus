package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// The image check reads whole replies only. A picture that streams past it is
// not logged as checked; a stream without one is.
func TestStreamedPictureIsNotLoggedAsChecked(t *testing.T) {
	picture := solidPNG(red, 64, 64)
	stop := "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	chat := map[string]any(chatBody("draw a cat", true))
	image := map[string]any{"model": "test-model", "prompt": "a cat", "stream": true}
	for name, tc := range map[string]struct {
		path   string
		body   map[string]any
		stream string
		want   string
	}{
		"image generation": {"/v1/images/generations", image,
			"event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + picture + "\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}\n\n", store.SecgwActionPartlyChecked},
		"picture in a chat reply": {"/v1/chat/completions", chat,
			`data: {"choices":[{"index":0,"delta":{"content":"Here.","images":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + picture + `"}}]}}]}` + "\n\n" + stop, store.SecgwActionPartlyChecked},
		"link to a picture": {"/v1/chat/completions", chat,
			`data: {"choices":[{"index":0,"delta":{"images":[{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]}}]}` + "\n\n" + stop, store.SecgwActionPartlyChecked},
		"words only": {"/v1/chat/completions", chat,
			`data: {"choices":[{"index":0,"delta":{"content":"A cat."}}]}` + "\n\n" + stop, store.SecgwActionChecked},
	} {
		t.Run(name, func(t *testing.T) {
			h, sess := chatHarness(t)
			f := newVisionDecider(t)
			h.visionModel(t, sess, f)
			h.secgwPolicy(t, imagePolicy(store.SecgwModeBlock))
			h.upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.stream))
			})
			rec := h.do(http.MethodPost, tc.path, tc.body)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), strings.SplitN(tc.stream, "\n\n", 2)[0]) {
				t.Fatalf("HTTP %d %.200s", rec.Code, rec.Body.String())
			}
			if e := h.waitForUsageEvents(1)[0]; e.SecgwAction != tc.want {
				t.Errorf("logged as %q, want %q", e.SecgwAction, tc.want)
			}
			if f.count() != 0 {
				t.Errorf("the classifier was asked %d times", f.count())
			}
		})
	}
}
