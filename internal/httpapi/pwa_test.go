package httpapi

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/torvanis/janus/web"
)

// The installable web app: the manifest, the service worker and the icons
// are served with the types and cache rules a browser needs to install it
// and to pick up a new build.
func TestManifestAndServiceWorkerServing(t *testing.T) {
	h := newHarness(t)
	h.server.WebAssets = fstest.MapFS{
		"index.html":                  {Data: []byte(testIndex)},
		"manifest.webmanifest":        {Data: []byte(`{"name":"Janus"}`)},
		"sw.js":                       {Data: []byte(`self.addEventListener('fetch', () => {});`)},
		"icons/icon-192.png":          {Data: []byte("\x89PNG\r\n\x1a\n")},
		"icons/apple-touch-icon.png":  {Data: []byte("\x89PNG\r\n\x1a\n")},
		"favicon.svg":                 {Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)},
		"assets/index-abc.js":         {Data: []byte(`console.log(1)`)},
		"assets/index-abc.css":        {Data: []byte(`body{}`)},
		"icons/icon-maskable-512.png": {Data: []byte("\x89PNG\r\n\x1a\n")},
	}
	cases := []struct {
		path, ctype, cache, swAllowed string
	}{
		{"/manifest.webmanifest", "application/manifest+json", "no-cache", ""},
		{"/sw.js", "text/javascript; charset=utf-8", "no-cache", "/"},
		{"/icons/icon-192.png", "image/png", "no-cache", ""},
		{"/icons/apple-touch-icon.png", "image/png", "no-cache", ""},
		{"/favicon.svg", "image/svg+xml", "no-cache", ""},
		{"/assets/index-abc.js", "text/javascript; charset=utf-8", "public, max-age=31536000, immutable", ""},
		{"/index.html", "text/html; charset=utf-8", "no-cache", ""},
		{"/chat/some-conversation", "text/html; charset=utf-8", "no-cache", ""},
	}
	for _, c := range cases {
		rec := h.do(http.MethodGet, c.path, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d", c.path, rec.Code)
			continue
		}
		if got := rec.Header().Get("Content-Type"); got != c.ctype {
			t.Errorf("GET %s Content-Type = %q, want %q", c.path, got, c.ctype)
		}
		if got := rec.Header().Get("Cache-Control"); got != c.cache {
			t.Errorf("GET %s Cache-Control = %q, want %q", c.path, got, c.cache)
		}
		if got := rec.Header().Get("Service-Worker-Allowed"); got != c.swAllowed {
			t.Errorf("GET %s Service-Worker-Allowed = %q, want %q", c.path, got, c.swAllowed)
		}
	}
	// API paths never fall back to the shell (the worker relies on this:
	// an API answer is JSON, never the cached page).
	if rec := h.do(http.MethodGet, "/api/v1/not-a-route", nil); rec.Code != http.StatusNotFound || strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Errorf("unknown API path: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// The console policy allows this server's manifest and service worker and
// nothing else's.
func TestConsolePolicyAllowsManifestAndServiceWorker(t *testing.T) {
	policy := cspFor(t, CSPEnforce).Get("Content-Security-Policy")
	directives := map[string]string{}
	for _, d := range strings.Split(policy, "; ") {
		name, _, _ := strings.Cut(d, " ")
		directives[name] = d
	}
	if directives["manifest-src"] != "manifest-src 'self'" {
		t.Errorf("manifest-src = %q", directives["manifest-src"])
	}
	if w := directives["worker-src"]; !strings.HasPrefix(w, "worker-src 'self'") || strings.Contains(w, "http") || strings.Contains(w, "*") {
		t.Errorf("worker-src = %q", w)
	}
}

// Administration → Settings → General "Offer to install Janus as an app":
// on by default, switchable, and visible to every signed-in person in
// /api/v1/me feature_flags (the web app reads it there).
func TestSettingOfferInstallAppRoundTrip(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	session, err := h.server.Sessions.Create(ctx, h.user.ID)
	if err != nil {
		t.Fatalf("create admin session: %v", err)
	}
	meFlag := func() (bool, bool) {
		t.Helper()
		rec := h.doAsSession(session, http.MethodGet, "/api/v1/me", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /me = %d: %s", rec.Code, rec.Body.String())
		}
		var doc struct {
			FeatureFlags map[string]bool `json:"feature_flags"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decode /me: %v", err)
		}
		on, ok := doc.FeatureFlags["offer_install_app"]
		return on, ok
	}
	if on, ok := meFlag(); !ok || !on {
		t.Fatalf("offer_install_app must ship on in /me, got %v (present=%v)", on, ok)
	}
	for _, want := range []bool{false, true} {
		rec := h.doAsSession(session, http.MethodPatch, "/api/v1/admin/features", map[string]any{"offer_install_app": want})
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH offer_install_app=%v = %d: %s", want, rec.Code, rec.Body.String())
		}
		if on, _ := meFlag(); on != want {
			t.Fatalf("/me offer_install_app = %v after PATCH %v", on, want)
		}
	}
}

// When the web bundle is built, the embedded assets carry everything the
// installable app needs. Skipped on a tree where the bundle is not built.
func TestManifestFilesAreEmbedded(t *testing.T) {
	assets, err := web.Assets()
	if err != nil {
		t.Skip("web bundle not built")
	}
	for _, name := range []string{"manifest.webmanifest", "sw.js", "favicon.svg", "icons/icon-192.png", "icons/icon-512.png", "icons/icon-maskable-512.png", "icons/apple-touch-icon.png"} {
		if _, err := fs.Stat(assets, name); err != nil {
			t.Errorf("embedded bundle lacks %s: %v", name, err)
		}
	}
	raw, err := fs.ReadFile(assets, "manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		StartURL  string `json:"start_url"`
		Scope     string `json:"scope"`
		Display   string `json:"display"`
		Icons     []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("manifest is not JSON: %v", err)
	}
	if m.Name != "Janus" || m.ShortName != "Janus" || m.Scope != "/" || m.Display != "standalone" || !strings.HasPrefix(m.StartURL, "/") {
		t.Errorf("manifest fields: %+v", m)
	}
	sizes := map[string]bool{}
	for _, icon := range m.Icons {
		sizes[icon.Sizes+" "+icon.Purpose] = true
		if _, err := fs.Stat(assets, strings.TrimPrefix(icon.Src, "/")); err != nil {
			t.Errorf("manifest icon %s is not in the bundle", icon.Src)
		}
	}
	for _, want := range []string{"192x192 any", "512x512 any", "512x512 maskable"} {
		if !sizes[want] {
			t.Errorf("manifest lacks a %s icon: %v", want, sizes)
		}
	}
	sw, err := fs.ReadFile(assets, "sw.js")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sw), "__JANUS_SW_MANIFEST__") {
		t.Error("sw.js still holds the build placeholder: the precache list was not written")
	}
}
