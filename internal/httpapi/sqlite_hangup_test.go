package httpapi

import (
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// On a SQLite install, people opening the request log and leaving before it
// has loaded must not take the gateway down: 2,000 of them hang up at random
// moments while other people's requests go on, and all of those succeed.
func TestSQLiteGatewaySurvivesPeopleLeavingAPage(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, "sqlite://"+filepath.Join(t.TempDir(), "janus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	h := newHarnessOn(t, db)
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	call := func(c context.Context, method, path, body string) int {
		req, err := http.NewRequestWithContext(c, method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+h.token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			return 0
		}
		return resp.StatusCode
	}
	const chat = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
	const hangUps, every = 2000, 20
	chats := 0
	left := 0
	for i := 0; left < hangUps; i++ {
		c, cancel := context.WithTimeout(ctx, time.Duration(200+rand.Intn(3000))*time.Microsecond)
		if call(c, http.MethodGet, "/api/v1/requests", "") == 0 {
			left++
		}
		cancel()
		if i > 20*hangUps {
			t.Fatalf("only %d of %d page loads were abandoned", left, i)
		}
		if i%every != 0 {
			continue
		}
		if code := call(ctx, http.MethodGet, "/readyz", ""); code != http.StatusOK {
			t.Fatalf("/readyz = %d after %d hang-ups", code, left)
		}
		if code := call(ctx, http.MethodPost, "/v1/chat/completions", chat); code != http.StatusOK {
			t.Fatalf("chat = %d after %d hang-ups", code, left)
		}
		chats++
	}
	for i := 0; i < 20; i++ {
		if code := call(ctx, http.MethodGet, "/api/v1/requests", ""); code != http.StatusOK {
			t.Fatalf("request log = %d after the hang-ups", code)
		}
	}
	h.server.pending.Wait(context.Background())
	_, total, err := db.ListRequests(ctx, store.RequestFilter{Limit: 1})
	if err != nil || total != chats {
		t.Fatalf("request log rows = %d, %v; want one for each of the %d chats", total, err, chats)
	}
	t.Logf("%d hang-ups, %d chats", left, chats)
}
