package httpapi

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Go puts the whole address into the error of a failed request, and with it
// what people searched for and the signatures of download links. None of it
// may reach the log, the database or an alert.
func TestFailedCallsKeepAddressesOutOfLogAndDatabase(t *testing.T) {
	ctx := context.Background()
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	dead.Close()

	t.Run("web search", func(t *testing.T) {
		h := newHarness(t)
		var log bytes.Buffer
		h.server.Logger = slog.New(slog.NewJSONHandler(&log, nil))
		_, err := h.server.chatSearch(ctx, store.ChatSearchSettings{Provider: "searxng", URL: dead.URL, MaxResults: 5}, "blueberry allergy")
		if err == nil || strings.Contains(err.Error(), "blueberry") {
			t.Fatalf("the search failed with: %v", err)
		}
		var saved string
		if err := h.store.DB().QueryRowContext(ctx, `SELECT last_error FROM failed_check WHERE name = ?`, store.ChatSearchCheck).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if saved == "" || strings.Contains(saved+log.String(), "blueberry") {
			t.Errorf("stored %q, logged %s", saved, log.String())
		}
	})
	t.Run("a provider's picture or video link", func(t *testing.T) {
		h := newHarness(t)
		link := dead.URL + "/a.png?sig=blueberry"
		if _, err := h.server.chatImageBytes(ctx, "", link); err == nil || strings.Contains(err.Error(), "blueberry") {
			t.Errorf("picture: %v", err)
		}
		if _, err := h.server.chatFetchMedia(ctx, link); err == nil || strings.Contains(err.Error(), "blueberry") {
			t.Errorf("video: %v", err)
		}
	})
	t.Run("a pool member that is away", func(t *testing.T) {
		h := newHarness(t)
		var log syncBuffer
		h.server.Logger = slog.New(slog.NewJSONHandler(&log, nil))
		_, engines := seedPool(t, h, "round_robin", "off", "a", "b")
		engines[0].srv.Close()
		for range 6 {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?note=blueberry", strings.NewReader(`{"model":"qwen-pool","messages":[{"role":"user","content":"x"}]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+h.token)
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatal(rec.Code, rec.Body)
			}
		}
		h.server.pending.Wait(context.Background())
		out, err := h.store.PoolMemberEjections(ctx, time.Now().UTC())
		if err != nil || len(out) != 1 {
			t.Fatalf("ejections %+v, %v", out, err)
		}
		if !strings.HasPrefix(out[0].Reason, "unreachable: ") || strings.Contains(out[0].Reason, "blueberry") {
			t.Errorf("stored reason %q", out[0].Reason)
		}
		for _, line := range strings.Split(log.String(), "\n") {
			if strings.Contains(line, "pool member ejected") && strings.Contains(line, "blueberry") {
				t.Errorf("logged %s", line)
			}
		}
	})
}
