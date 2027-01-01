package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// addTestModel adds a granted model "name" on a fake upstream of one adapter type.
func addTestModel(t *testing.T, h *harness, adapterType, name string, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	up, err := h.store.CreateUpstream(ctx, "up-"+name, adapterType, srv.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, name, []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	all, _ := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
	if err := h.store.SetModelStatus(ctx, all[0].ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, all[0].ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	return srv
}

func postAs(h *harness, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// A request the provider cannot serve is the caller's to fix: 400 with the
// field, never "could not be reached", which clients retry.
func TestUntranslatableRequestIsABadRequest(t *testing.T) {
	h := newHarness(t)
	calls := 0
	addTestModel(t, h, "anthropic", "claude-opus-5-6", func(http.ResponseWriter, *http.Request) { calls++ })
	for body, param := range map[string]string{
		`{"model":"claude-opus-5-6","n":2,"messages":[{"role":"user","content":"hi"}]}`:                                                                           "n",
		`{"model":"claude-opus-5-6","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]}`:                "messages",
		`{"model":"claude-opus-5-6","messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]}]}`: "messages",
	} {
		rec := postAs(h, "/v1/chat/completions", body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"param":"`+param+`"`) {
			t.Errorf("%s\nanswered %d: %s", body, rec.Code, rec.Body.String())
		}
	}
	if calls != 0 {
		t.Errorf("the provider was called %d times", calls)
	}
}

// Headers that belong to one connection stay on it, in both directions, and
// the provider cannot set cookies under Janus's address.
func TestProxyDropsConnectionHeadersAndCookies(t *testing.T) {
	h := newHarness(t)
	var got http.Header
	addTestModel(t, h, "vlm", "self", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			got = r.Header.Clone()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=upstream")
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("Connection", "X-Upstream-Hop")
		w.Header().Set("X-Upstream-Hop", "1")
		w.Header().Set("Retry-After", "7")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"self","messages":[{"role":"user","content":"hi"}]}`))
	for k, v := range map[string]string{
		"Content-Type": "application/json", "Authorization": "Bearer " + h.token,
		"Proxy-Authorization": "Basic c2VjcmV0", "Connection": "X-Hop, close", "X-Hop": "1", "Te": "trailers", "X-Kept": "1",
	} {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	for _, name := range []string{"Proxy-Authorization", "X-Hop", "Te"} {
		if got.Get(name) != "" {
			t.Errorf("%s reached the provider", name)
		}
	}
	for _, name := range []string{"Set-Cookie", "Keep-Alive", "X-Upstream-Hop"} {
		if rec.Header().Get(name) != "" {
			t.Errorf("%s came back to the caller", name)
		}
	}
	if got.Get("X-Kept") != "1" || rec.Header().Get("Retry-After") != "7" {
		t.Errorf("ordinary headers were lost: to the provider %v, to the caller %v", got, rec.Header())
	}
}
