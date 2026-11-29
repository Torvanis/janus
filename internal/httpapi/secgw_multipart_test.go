package httpapi

import (
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// A multipart media request is inspected by its prompt and other text
// fields: a secret in the prompt of an image edit is blocked, while the
// uploaded image's bytes are never scanned as text.
func TestSecgwReadsMultipartPromptNotTheUpload(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "block", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock},
	}})
	ct, body := mediaForm(t, map[string]string{"model": "test-model", "prompt": "draw my key " + testAWSKey}, "image", "cat.png", []byte("\x89PNG\r\n\x1a\n\x00\x00"))
	rec := h.doRaw(http.MethodPost, "/v1/images/edits", ct, body)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("secret in a multipart prompt: %d %s", rec.Code, rec.Body.String())
	}
	before := len(h.upstreamRequests)
	// The same text inside the uploaded image is image data, not a prompt.
	png := append([]byte("\x89PNG\r\n\x1a\n\x00\x00"), []byte(testAWSKey)...)
	ct, body = mediaForm(t, map[string]string{"model": "test-model", "prompt": "add a hat"}, "image", "cat.png", png)
	rec = h.doRaw(http.MethodPost, "/v1/images/edits", ct, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("binary upload scanned as text: %d %s", rec.Code, rec.Body.String())
	}
	if len(h.upstreamRequests) != before+1 {
		t.Fatalf("upstream requests %d -> %d", before, len(h.upstreamRequests))
	}
}
