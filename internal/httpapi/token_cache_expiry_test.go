package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// ageTokenEntry makes the cache entry under key look loaded cachedAgo ago
// and last confirmed by the database verifiedAgo ago.
func (h *harness) ageTokenEntry(key string, cachedAgo, verifiedAgo time.Duration) {
	h.t.Helper()
	cached, ok := h.server.tokenCache.Load(key)
	if !ok {
		h.t.Fatalf("no cache entry for %q", key)
	}
	now := time.Now()
	switch e := cached.(type) {
	case cachedToken:
		e.cachedAt, e.verifiedAt = now.Add(-cachedAgo), now.Add(-verifiedAgo)
		h.server.tokenCache.Store(key, e)
	case cachedServiceToken:
		e.cachedAt, e.verifiedAt = now.Add(-cachedAgo), now.Add(-verifiedAgo)
		h.server.tokenCache.Store(key, e)
	}
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status() != status {
		t.Fatalf("err = %v, want a %d APIError", err, status)
	}
}

// TestExpiredTokenCacheEntryRidesOutDatabaseOutage is a primary-crash
// regression from failover testing: a token cache entry reached its 60-second TTL
// during the PostgreSQL failover, was deleted, and the reload by digest had
// no outage fallback, so every request on that replica got 503 "could not
// verify your credentials" until the new primary was up (22-26 per crash).
// The expired entry, confirmed by the database seconds ago, must be honored
// while the reload fails because the database is unreachable.
func TestExpiredTokenCacheEntryRidesOutDatabaseOutage(t *testing.T) {
	h := outageHarness(t)
	h.ageTokenEntry(store.HashToken(h.token), tokenCacheTTL+time.Second, 2*time.Second)
	h.breakDatabase()
	rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("during the outage", false))
	if rec.Code != http.StatusOK {
		t.Fatalf("expired entry confirmed 2 s ago, database down: %d %s", rec.Code, rec.Body.String())
	}
}

func TestExpiredTokenCacheEntry(t *testing.T) {
	ctx := context.Background()

	t.Run("past the stale grace is 503", func(t *testing.T) {
		h := newHarness(t)
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatal(err)
		}
		h.ageTokenEntry(store.HashToken(h.token), tokenCacheTTL+time.Second, tokenStaleGrace+time.Second)
		h.breakDatabase()
		assertAuthUnavailable(t, h.do(http.MethodGet, "/v1/models", nil))
	})

	t.Run("successful re-check renews the entry", func(t *testing.T) {
		h := newHarness(t)
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatal(err)
		}
		key := store.HashToken(h.token)
		h.ageTokenEntry(key, tokenCacheTTL-time.Second, tokenCacheTTL-time.Second)
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatal(err)
		}
		v, _ := h.server.tokenCache.Load(key)
		e := v.(cachedToken)
		if time.Since(e.cachedAt) > 5*time.Second || time.Since(e.verifiedAt) > 5*time.Second {
			t.Fatalf("re-checked entry not renewed: cachedAt %s ago, verifiedAt %s ago", time.Since(e.cachedAt), time.Since(e.verifiedAt))
		}
		// So an entry in use is still within the stale grace when an
		// outage begins right after its old TTL would have run out.
		h.breakDatabase()
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatalf("renewed entry during an outage: %v", err)
		}
	})

	t.Run("revoked at reload is 401 and dropped", func(t *testing.T) {
		h := newHarness(t)
		tok, _, err := h.server.resolveToken(ctx, h.token)
		if err != nil {
			t.Fatal(err)
		}
		key := store.HashToken(h.token)
		h.ageTokenEntry(key, tokenCacheTTL+time.Second, time.Second)
		if err := h.store.RevokeToken(ctx, tok.ID); err != nil {
			t.Fatal(err)
		}
		_, _, err = h.server.resolveToken(ctx, h.token)
		wantStatus(t, err, http.StatusUnauthorized)
		if _, ok := h.server.tokenCache.Load(key); ok {
			t.Fatal("a token the database reported revoked must leave the cache")
		}
		h.breakDatabase()
		_, _, err = h.server.resolveToken(ctx, h.token)
		wantStatus(t, err, http.StatusServiceUnavailable)
	})

	t.Run("owner disabled at reload is 403 and dropped", func(t *testing.T) {
		h := newHarness(t)
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatal(err)
		}
		key := store.HashToken(h.token)
		h.ageTokenEntry(key, tokenCacheTTL+time.Second, time.Second)
		if err := h.store.UpdateUser(ctx, h.user.ID, h.user.Role, false); err != nil {
			t.Fatal(err)
		}
		_, _, err := h.server.resolveToken(ctx, h.token)
		wantStatus(t, err, http.StatusForbidden)
		if _, ok := h.server.tokenCache.Load(key); ok {
			t.Fatal("a token whose owner the database reported disabled must leave the cache")
		}
	})

	t.Run("not found at reload is 401, never stale", func(t *testing.T) {
		h := newHarness(t)
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatal(err)
		}
		// An expired entry under a digest the database does not know: the
		// answer "not found" wins over the cached entry.
		v, _ := h.server.tokenCache.Load(store.HashToken(h.token))
		unknown := "janus_not_in_the_database"
		h.server.tokenCache.Store(store.HashToken(unknown), v)
		h.ageTokenEntry(store.HashToken(unknown), tokenCacheTTL+time.Second, time.Second)
		_, _, err := h.server.resolveToken(ctx, unknown)
		wantStatus(t, err, http.StatusUnauthorized)
		if _, ok := h.server.tokenCache.Load(store.HashToken(unknown)); ok {
			t.Fatal("an entry the database does not know must leave the cache")
		}
	})
}

func TestExpiredServiceTokenCacheEntry(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*harness, *store.ServiceToken, string, string) {
		h := newHarness(t)
		svc, plaintext, err := h.store.CreateServiceToken(ctx, "nightly", "batch job", h.user.ID, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.server.resolveServiceToken(ctx, plaintext); err != nil {
			t.Fatalf("warm-up: %v", err)
		}
		return h, svc, plaintext, serviceTokenCacheKey(store.HashToken(plaintext))
	}

	t.Run("rides out an outage within the grace", func(t *testing.T) {
		h, _, plaintext, key := setup(t)
		h.ageTokenEntry(key, tokenCacheTTL+time.Second, 2*time.Second)
		h.breakDatabase()
		if _, err := h.server.resolveServiceToken(ctx, plaintext); err != nil {
			t.Fatalf("expired entry confirmed 2 s ago, database down: %v", err)
		}
	})

	t.Run("past the grace is 503", func(t *testing.T) {
		h, _, plaintext, key := setup(t)
		h.ageTokenEntry(key, tokenCacheTTL+time.Second, tokenStaleGrace+time.Second)
		h.breakDatabase()
		_, err := h.server.resolveServiceToken(ctx, plaintext)
		wantStatus(t, err, http.StatusServiceUnavailable)
	})

	t.Run("successful re-check renews the entry", func(t *testing.T) {
		h, _, plaintext, key := setup(t)
		h.ageTokenEntry(key, tokenCacheTTL-time.Second, tokenCacheTTL-time.Second)
		if _, err := h.server.resolveServiceToken(ctx, plaintext); err != nil {
			t.Fatal(err)
		}
		v, _ := h.server.tokenCache.Load(key)
		if e := v.(cachedServiceToken); time.Since(e.cachedAt) > 5*time.Second {
			t.Fatalf("re-checked entry not renewed: cachedAt %s ago", time.Since(e.cachedAt))
		}
	})

	t.Run("revoked at reload is 401 and dropped", func(t *testing.T) {
		h, svc, plaintext, key := setup(t)
		h.ageTokenEntry(key, tokenCacheTTL+time.Second, time.Second)
		if err := h.store.RevokeServiceToken(ctx, svc.ID); err != nil {
			t.Fatal(err)
		}
		_, err := h.server.resolveServiceToken(ctx, plaintext)
		wantStatus(t, err, http.StatusUnauthorized)
		if _, ok := h.server.tokenCache.Load(key); ok {
			t.Fatal("a revoked service token must leave the cache")
		}
	})
}

// TestUpstreamLookupDatabaseOutage: failover testing got one 503
// upstream.unavailable ("The upstream provider vllm-a could not be reached")
// during the crash failover, with the cause not logged. A database that
// cannot be read is the retryable database 503, never a claim that the
// provider is down; an upstream row loaded shortly before the outage keeps
// serving.
func TestUpstreamLookupDatabaseOutage(t *testing.T) {
	ageUpstream := func(h *harness, ago time.Duration) {
		h.t.Helper()
		n := 0
		h.server.configCache.entries.Range(func(k, v any) bool {
			if strings.HasPrefix(k.(string), "upstream|") {
				e := v.(configCacheEntry)
				e.cachedAt = time.Now().Add(-ago)
				h.server.configCache.entries.Store(k, e)
				n++
			}
			return true
		})
		if n == 0 {
			h.t.Fatal("no cached upstream row")
		}
	}

	t.Run("expired row within the grace is served", func(t *testing.T) {
		h := outageHarness(t)
		ageUpstream(h, defaultConfigCacheTTL+time.Second)
		h.breakDatabase()
		if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)); rec.Code != http.StatusOK {
			t.Fatalf("upstream row expired 1 s ago, database down: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("past the grace is the database 503", func(t *testing.T) {
		h := outageHarness(t)
		ageUpstream(h, defaultConfigCacheTTL+configStaleGrace+time.Second)
		h.breakDatabase()
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false))
		assertDatabaseUnavailable(t, rec)
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body.Error.Code == CodeUpstreamDown {
			t.Fatalf("a database outage must not read as the upstream being down: %s", rec.Body.String())
		}
	})
}
