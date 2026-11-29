package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

var tinyPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")

// A self-hosted image server (LocalAI) that answers with a link on its own
// host: Janus fetches the image through the upstream client, with the
// upstream's credentials and header policy, and returns it inline. A link
// on any other host is never fetched.
func TestUpstreamImageLinksAreFetchedAndInlined(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	var external atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		external.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(tinyPNG)
	}))
	t.Cleanup(cdn.Close)

	var fetchAuth, fetchPolicy atomic.Value
	var mode atomic.Value
	mode.Store("own")
	var self string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			b, _ := io.ReadAll(r.Body)
			if !bytes.Contains(b, []byte(`"prompt"`)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch mode.Load() {
			case "own":
				_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"`+self+`/generated-images/a.png"},{"url":"http://localhost:8080/generated-images/b.png"}]}`)
			case "external":
				_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://cdn.example.invalid/img.png"}]}`)
			case "missing":
				_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"`+self+`/generated-images/gone.png"}]}`)
			}
		case strings.HasPrefix(r.URL.Path, "/generated-images/"):
			fetchAuth.Store(r.Header.Get("Authorization"))
			fetchPolicy.Store(r.Header.Get("CF-Access-Client-Id"))
			if strings.HasSuffix(r.URL.Path, "gone.png") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(up.Close)
	self = up.URL
	key, _ := h.server.Cipher.Encrypt("sk-local")
	if err := h.store.UpdateUpstream(ctx, h.model.UpstreamID, up.URL, true, key, "sk-…al"); err != nil {
		t.Fatal(err)
	}
	// A header policy on the upstream (Cloudflare Access in production).
	h.accessPolicy(t, h.model.UpstreamID)
	h.server.InvalidateConfigCache()

	gen := func(format string) (*httptest.ResponseRecorder, []map[string]string) {
		t.Helper()
		body := map[string]any{"model": "test-model", "prompt": "a red fox"}
		if format != "" {
			body["response_format"] = format
		}
		rec := h.do(http.MethodPost, "/v1/images/generations", body)
		var out struct {
			Data []map[string]string `json:"data"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec, out.Data
	}

	rec, data := gen("")
	if rec.Code != http.StatusOK || len(data) != 2 {
		t.Fatalf("own links: %d %s", rec.Code, rec.Body.String())
	}
	for i, d := range data {
		if d["url"] != "" {
			t.Errorf("image %d still carries the internal link %q", i, d["url"])
		}
		if raw, err := base64.StdEncoding.DecodeString(d["b64_json"]); err != nil || !bytes.Equal(raw, tinyPNG) {
			t.Errorf("image %d not inlined: %v", i, err)
		}
	}
	if fetchAuth.Load() != "Bearer sk-local" || fetchPolicy.Load() != "client-id.access" {
		t.Errorf("fetch carried auth %q policy %q", fetchAuth.Load(), fetchPolicy.Load())
	}
	if strings.Contains(rec.Body.String(), up.URL) || strings.Contains(rec.Body.String(), "localhost") {
		t.Errorf("internal address leaked: %s", rec.Body.String())
	}

	// The caller asked for a link: Janus keeps the file (on by default) and
	// answers with its own signed link, still no internal address.
	_, data = gen("url")
	if len(data) != 2 || !strings.HasPrefix(data[0]["url"], "http://janus.test/v1/media/") || data[0]["b64_json"] != "" {
		t.Errorf("response_format url: %v", data)
	}

	// A link on another host (a provider's CDN) is returned as it came.
	// (httptest servers all listen on loopback, which counts as the
	// upstream's own address, so the CDN here is a name.)
	mode.Store("external")
	_, data = gen("")
	if len(data) != 1 || data[0]["url"] != "https://cdn.example.invalid/img.png" || external.Load() != 0 {
		t.Errorf("external link: %v fetched %d", data, external.Load())
	}

	// An own link that cannot be fetched is an error, never the link.
	mode.Store("missing")
	rec, _ = gen("")
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "gone.png") {
		t.Errorf("unfetchable own link: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMediaInlineOwnURL(t *testing.T) {
	mi := &mediaInline{}
	mi.base, _ = mustURL("http://localai.ai.svc:8080/v1")
	for raw, want := range map[string]string{
		"http://localai.ai.svc:8080/generated-images/x.png?a=1": "http://localai.ai.svc:8080/generated-images/x.png?a=1",
		"http://127.0.0.1:8080/generated-images/x.png":          "http://localai.ai.svc:8080/generated-images/x.png",
		"http://0.0.0.0:8080/x.png":                             "http://localai.ai.svc:8080/x.png",
		"http://localhost/x.png":                                "http://localai.ai.svc:8080/x.png",
		"http://localai.ai.svc:9999/x.png":                      "", // another port: another server
		"https://cdn.example.com/x.png":                         "",
		"http://10.0.0.5:8080/x.png":                            "", // a private address that is not the upstream
		"file:///etc/passwd":                                    "",
	} {
		got, ok := mi.ownURL(raw)
		if (want == "") == ok || (ok && got.String() != want) {
			t.Errorf("ownURL(%q) = %v %v, want %q", raw, got, ok, want)
		}
	}
}

func mustURL(raw string) (*url.URL, error) { return url.Parse(raw) }
