package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/store"
)

// breakDatabase closes the harness store, so every later query fails the way
// it does while the PostgreSQL primary is switched over: with an error that
// is not store.ErrNotFound.
func (h *harness) breakDatabase() {
	h.t.Helper()
	if err := h.store.Close(); err != nil {
		h.t.Fatalf("close store: %v", err)
	}
}

// assertAuthUnavailable checks the retryable 503 a credential that could not
// be checked must get: Retry-After, the OpenAI-style envelope, and no
// "do not retry" hint.
func assertAuthUnavailable(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	if rec.Header().Get("X-Should-Retry") == "false" {
		t.Fatal("a 503 for an unreachable database must not tell clients not to retry")
	}
	var body struct {
		Error struct {
			Message    string `json:"message"`
			Type       string `json:"type"`
			Code       string `json:"code"`
			RetryAfter int    `json:"retry_after"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, rec.Body.String())
	}
	if body.Error.Type != "server_error" || body.Error.Code != CodeServerError || body.Error.RetryAfter != 2 || body.Error.Message == "" {
		t.Fatalf("error envelope = %+v", body.Error)
	}
}

// ageVerification makes the cached entry for presented look last confirmed
// by the database `ago` ago.
func (h *harness) ageVerification(key string, ago time.Duration) {
	h.t.Helper()
	cached, ok := h.server.tokenCache.Load(key)
	if !ok {
		h.t.Fatalf("no cache entry for %q", key)
	}
	switch e := cached.(type) {
	case cachedToken:
		e.verifiedAt = time.Now().Add(-ago)
		h.server.tokenCache.Store(key, e)
	case cachedServiceToken:
		e.verifiedAt = time.Now().Add(-ago)
		h.server.tokenCache.Store(key, e)
	}
}

// TestTokenDatabaseErrorIsRetryable503 is the CloudNativePG switchover
// regression: a database error while checking an API token used to answer
// 401 "This API token is no longer active." (cache hit) or a generic 500
// (cache miss). It must be a retryable 503, while a revoked token stays 401.
func TestTokenDatabaseErrorIsRetryable503(t *testing.T) {
	t.Run("cache miss", func(t *testing.T) {
		h := newHarness(t)
		h.breakDatabase()
		assertAuthUnavailable(t, h.do(http.MethodGet, "/v1/models", nil))
		assertAuthUnavailable(t, h.do(http.MethodPost, "/v1/chat/completions", map[string]any{
			"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}},
		}))
	})

	t.Run("cache hit past the stale grace", func(t *testing.T) {
		h := newHarness(t)
		if rec := h.do(http.MethodGet, "/v1/models", nil); rec.Code != http.StatusOK {
			t.Fatalf("warm-up: %d %s", rec.Code, rec.Body.String())
		}
		h.ageVerification(store.HashToken(h.token), tokenStaleGrace+time.Second)
		h.breakDatabase()
		assertAuthUnavailable(t, h.do(http.MethodGet, "/v1/models", nil))
	})

	t.Run("recently verified token keeps resolving", func(t *testing.T) {
		h := newHarness(t)
		ctx := context.Background()
		want, _, err := h.server.resolveToken(ctx, h.token)
		if err != nil {
			t.Fatalf("warm-up: %v", err)
		}
		h.breakDatabase()
		got, user, err := h.server.resolveToken(ctx, h.token)
		if err != nil {
			t.Fatalf("a token verified seconds ago must ride out the outage, got %v", err)
		}
		if got.ID != want.ID || user.ID != h.user.ID {
			t.Fatalf("stale entry = token %s user %s", got.ID, user.ID)
		}
		// Past the grace the same entry is refused, as a 503.
		h.ageVerification(store.HashToken(h.token), tokenStaleGrace+time.Second)
		_, _, err = h.server.resolveToken(ctx, h.token)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status() != http.StatusServiceUnavailable {
			t.Fatalf("past the grace: err = %v, want 503", err)
		}
	})

	t.Run("revoked token is still 401", func(t *testing.T) {
		h := newHarness(t)
		ctx := context.Background()
		tok, _, err := h.server.resolveToken(ctx, h.token)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.RevokeToken(ctx, tok.ID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		rec := h.do(http.MethodGet, "/v1/models", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("revoked token: %d %s", rec.Code, rec.Body.String())
		}
		// The revocation evicted the entry: a later outage cannot revive it.
		if _, ok := h.server.tokenCache.Load(store.HashToken(h.token)); ok {
			t.Fatal("a revoked token must leave the cache")
		}
		h.breakDatabase()
		assertAuthUnavailable(t, h.do(http.MethodGet, "/v1/models", nil))
	})

	t.Run("unknown token is still 401", func(t *testing.T) {
		h := newHarness(t)
		h.token = "janus_definitely_not_a_token"
		if rec := h.do(http.MethodGet, "/v1/models", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unknown token: %d %s", rec.Code, rec.Body.String())
		}
	})
}

func TestServiceTokenDatabaseErrorIsRetryable503(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	_, plaintext, err := h.store.CreateServiceToken(ctx, "nightly", "batch job", h.user.ID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.resolveServiceToken(ctx, plaintext); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	h.breakDatabase()
	// Verified seconds ago: honored through the outage.
	if _, err := h.server.resolveServiceToken(ctx, plaintext); err != nil {
		t.Fatalf("recently verified service token: %v", err)
	}
	// Past the grace, and for a credential never seen: 503 on /v1, not 401.
	h.ageVerification(serviceTokenCacheKey(store.HashToken(plaintext)), tokenStaleGrace+time.Second)
	h.token = plaintext
	assertAuthUnavailable(t, h.do(http.MethodGet, "/v1/models", nil))
	h.token = store.ServiceTokenPrefix + "never_seen_before"
	assertAuthUnavailable(t, h.do(http.MethodGet, "/v1/models", nil))
}

// TestSessionDatabaseErrorIsRetryable503: a browser session that cannot be
// checked must not read as "You are not signed in" (the app would drop the
// person to the sign-in page during a switchover).
func TestSessionDatabaseErrorIsRetryable503(t *testing.T) {
	t.Run("user lookup fails", func(t *testing.T) {
		h := newHarness(t)
		session, err := h.server.Sessions.Create(context.Background(), h.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rec := h.doAsSession(session, http.MethodGet, "/api/v1/me", nil); rec.Code != http.StatusOK {
			t.Fatalf("warm-up: %d %s", rec.Code, rec.Body.String())
		}
		h.breakDatabase()
		assertAuthUnavailable(t, h.doAsSession(session, http.MethodGet, "/api/v1/me", nil))
	})

	t.Run("session store fails", func(t *testing.T) {
		h := newHarness(t)
		h.server.Sessions = auth.NewDBSessionStore(h.store, time.Hour, time.Hour)
		session, err := h.server.Sessions.Create(context.Background(), h.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rec := h.doAsSession(session, http.MethodGet, "/api/v1/me", nil); rec.Code != http.StatusOK {
			t.Fatalf("warm-up: %d %s", rec.Code, rec.Body.String())
		}
		h.breakDatabase()
		rec := h.doAsSession(session, http.MethodGet, "/api/v1/me", nil)
		assertAuthUnavailable(t, rec)
		if rec.Header().Get("X-Janus-Session-Ended") != "" {
			t.Fatal("a database error must not end the session")
		}
	})

	t.Run("no credential is still 401", func(t *testing.T) {
		h := newHarness(t)
		h.breakDatabase()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// TestBearerOnAppAPIDatabaseError: a bearer token presented on the app API
// (not /v1) that cannot be checked gets the 503 from the route guard.
func TestBearerOnAppAPIDatabaseError(t *testing.T) {
	h := newHarness(t)
	h.breakDatabase()
	assertAuthUnavailable(t, h.do(http.MethodGet, "/api/v1/me", nil))
}

// TestProxyCredentialDatabaseError: the inspecting proxy and the tool hooks
// share AuthenticateProxyCredential; a database error must reach them as
// a 503, marked for the proxy with inspectproxy.ErrAuthUnavailable.
func TestProxyCredentialDatabaseError(t *testing.T) {
	h := newHarness(t)
	h.breakDatabase()
	_, err := h.server.AuthenticateProxyCredential(context.Background(), h.token)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status() != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want a 503 APIError", err)
	}
	if !errors.Is(err, inspectproxy.ErrAuthUnavailable) {
		t.Fatalf("err = %v, want it to wrap inspectproxy.ErrAuthUnavailable", err)
	}
}
