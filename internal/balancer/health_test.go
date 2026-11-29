package balancer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Engines that have no /health (NVIDIA NIM, ComfyUI, whisper.cpp, small
// TTS wrappers) are judged by the first health route they do have; a
// loading engine's 503 is not servable; the route that answered is
// remembered.
func TestHealthFallsBackAcrossEngineRoutes(t *testing.T) {
	cases := []struct {
		name    string
		routes  map[string]int
		healthy bool
		first   string
	}{
		{"vLLM", map[string]int{"/health": 200}, true, "/health"},
		{"NIM", map[string]int{"/v1/health/ready": 200}, true, "/v1/health/ready"},
		{"ComfyUI", map[string]int{"/system_stats": 200}, true, "/system_stats"},
		{"LocalAI", map[string]int{"/readyz": 200}, true, "/readyz"},
		{"whisper.cpp with a models list", map[string]int{"/v1/models": 200}, true, "/v1/models"},
		{"loading", map[string]int{"/health": 503}, false, "/health"},
		{"NIM loading", map[string]int{"/v1/health/ready": 503, "/v1/models": 200}, false, "/v1/health/ready"},
		{"nothing", map[string]int{}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var hits []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				hits = append(hits, r.URL.Path)
				mu.Unlock()
				if code, ok := c.routes[r.URL.Path]; ok {
					w.WriteHeader(code)
					_, _ = w.Write([]byte("{}"))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			reg := NewRegistry(srv.Client(), nil)
			target := Target{UpstreamID: "u1", BaseURL: srv.URL + "/v1"}
			p := reg.probe(context.Background(), target)
			if p.Healthy != c.healthy {
				t.Fatalf("healthy = %v (%s), want %v", p.Healthy, p.Error, c.healthy)
			}
			if !c.healthy && c.first != "" && !strings.Contains(p.Error, c.first) {
				t.Errorf("error %q does not name %s", p.Error, c.first)
			}
			if c.first == "" {
				return
			}
			// The second probe starts at the route that answered.
			mu.Lock()
			hits = nil
			mu.Unlock()
			reg.probe(context.Background(), target)
			mu.Lock()
			defer mu.Unlock()
			if len(hits) == 0 || hits[0] != c.first {
				t.Errorf("second probe asked %v first, want %s", hits, c.first)
			}
		})
	}
}
