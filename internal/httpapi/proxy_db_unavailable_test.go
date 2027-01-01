package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// agePrincipal makes every remembered group/team context look last
// confirmed by the database `ago` ago.
func (h *harness) agePrincipal(ago time.Duration) {
	h.t.Helper()
	n := 0
	h.server.principals.entries.Range(func(k, v any) bool {
		e := v.(cachedPrincipal)
		e.verifiedAt = time.Now().Add(-ago)
		h.server.principals.entries.Store(k, e)
		n++
		return true
	})
	if n == 0 {
		h.t.Fatal("no remembered principal context to age")
	}
}

// outageHarness is a harness whose quota rules are cached as in production
// (JANUS_CONFIG_CACHE_TTL_SECONDS) and whose caller has made one successful
// request, so the token, principal context and configuration are warm.
func outageHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.server.Quota.SetRuleCacheTTL(defaultConfigCacheTTL)
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("warm up", false)); rec.Code != http.StatusOK {
		t.Fatalf("warm-up: %d %s", rec.Code, rec.Body.String())
	}
	h.waitForUsageEvents(1)
	return h
}

// TestProxyRidesOutDatabaseOutageForRecentPrincipal is a primary-crash
// regression from CloudNativePG failover testing: once the token check honored a
// recently verified credential, the request still failed one step later with
// a 500, because group/team membership was read from the database on every
// request and any error was ErrInternal. A caller seen seconds ago must keep
// working through a short outage.
func TestProxyRidesOutDatabaseOutageForRecentPrincipal(t *testing.T) {
	h := outageHarness(t)
	h.breakDatabase()
	rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("during the outage", false))
	if rec.Code != http.StatusOK {
		t.Fatalf("recently verified caller during an outage: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.do(http.MethodGet, "/v1/models", nil); rec.Code != http.StatusServiceUnavailable {
		// The catalog is read uncached; it must be a retryable 503, not 500.
		t.Fatalf("/v1/models during an outage: %d %s", rec.Code, rec.Body.String())
	}
}

// TestProxyRidesOutDatabaseOutageOnExpiredConfiguration: configuration
// whose cache TTL ran out just before the outage (blocking rules, grants,
// models, quota rule lists) is reused within configStaleGrace instead of
// failing every request once the 5-second TTL passes.
func TestProxyRidesOutDatabaseOutageOnExpiredConfiguration(t *testing.T) {
	h := outageHarness(t)
	h.server.configCache.entries.Range(func(k, v any) bool {
		e := v.(configCacheEntry)
		e.cachedAt = time.Now().Add(-(defaultConfigCacheTTL + time.Second))
		h.server.configCache.entries.Store(k, e)
		return true
	})
	// The quota rule list (rulesFor) keeps its own TTL; its stale path is
	// covered in internal/quota (TestRuleListOutlivesShortDatabaseOutage).
	h.breakDatabase()
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("during the outage", false)); rec.Code != http.StatusOK {
		t.Fatalf("expired configuration within the stale grace: %d %s", rec.Code, rec.Body.String())
	}
}

// TestProxyDatabaseOutageIs503 covers every step that can't be decided
// without the database: each must be a retryable 503 with Retry-After, never
// a 500 and never a 401.
func TestProxyDatabaseOutageIs503(t *testing.T) {
	t.Run("principal context past the stale grace", func(t *testing.T) {
		h := outageHarness(t)
		h.agePrincipal(tokenStaleGrace + time.Second)
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)))
	})

	t.Run("expired configuration past the stale grace", func(t *testing.T) {
		h := outageHarness(t)
		h.ageConfigCache(defaultConfigCacheTTL + configStaleGrace + time.Second)
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)))
	})

	t.Run("quota counters fail closed", func(t *testing.T) {
		h := newHarness(t)
		h.server.Quota.SetRuleCacheTTL(defaultConfigCacheTTL)
		// A rolling window is summed from the request log. The sum is kept
		// for a few seconds; once it has run out, nothing can answer.
		q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricRequests, Limit: 100, Window: store.WindowRolling24, BreachBehavior: store.BreachLetFinish}
		if err := h.store.CreateQuota(context.Background(), q); err != nil {
			t.Fatal(err)
		}
		if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("warm up", false)); rec.Code != http.StatusOK {
			t.Fatalf("warm-up: %d %s", rec.Code, rec.Body.String())
		}
		h.waitForUsageEvents(1)
		count := func() int {
			h.upstreamMu.Lock()
			defer h.upstreamMu.Unlock()
			return len(h.upstreamRequests)
		}
		upstreamBefore := count()
		// The first request counts itself after its event is written.
		if err := h.server.Drain(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.server.Quota.ForgetCounters()
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodPost, "/v1/chat/completions", chatBody("free usage?", false)))
		if got := count(); got != upstreamBefore {
			t.Fatalf("a request whose quota could not be checked reached the upstream (%d -> %d)", upstreamBefore, got)
		}
	})
}

// ageConfigCache makes every hot-path configuration entry look loaded `ago` ago.
func (h *harness) ageConfigCache(ago time.Duration) {
	h.t.Helper()
	h.server.configCache.entries.Range(func(k, v any) bool {
		e := v.(configCacheEntry)
		e.cachedAt = time.Now().Add(-ago)
		h.server.configCache.entries.Store(k, e)
		return true
	})
}

func assertDatabaseUnavailable(t *testing.T, rec interface {
	Result() *http.Response
}) {
	t.Helper()
	res := rec.Result()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", res.StatusCode)
	}
	if got := res.Header.Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
}

// TestPrincipalContextFallback pins the rules of the outage fallback itself.
func TestPrincipalContextFallback(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	groups, teams, err := h.server.principalContext(ctx, h.user)
	if err != nil {
		t.Fatal(err)
	}

	// Another user never gets this user's remembered context, even under
	// the same key (a key collision would be a bug, but must stay safe).
	other := *h.user
	other.ID = "someone-else"
	h.server.principals.entries.Store(principalCacheKey(ctx, &other), cachedPrincipal{userID: h.user.ID, verifiedAt: time.Now()})

	h.breakDatabase()
	got, gotTeams, err := h.server.principalContext(ctx, h.user)
	if err != nil {
		t.Fatalf("recently verified context during an outage: %v", err)
	}
	if len(got) != len(groups) || len(gotTeams) != len(teams) {
		t.Fatalf("fallback = %v/%v, want %v/%v", got, gotTeams, groups, teams)
	}
	if _, _, err := h.server.principalContext(ctx, &other); err == nil {
		t.Fatal("a remembered context must only serve its own user")
	}

	// Invalidation (a group change on this replica) drops it.
	h.server.InvalidateTokenCache()
	_, _, err = h.server.principalContext(ctx, h.user)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status() != http.StatusServiceUnavailable {
		t.Fatalf("after invalidation: err = %v, want a 503 APIError", err)
	}
}

// TestCachedReadServesStaleOnlyWhenUnavailable: an expired entry stands in
// for a failed reload only while the database is unreachable, and only
// within configStaleGrace.
func TestCachedReadServesStaleOnlyWhenUnavailable(t *testing.T) {
	var c configCache
	c.ttl = time.Second
	c.entries.Store("k", configCacheEntry{value: "old", cachedAt: time.Now().Add(-2 * time.Second)})
	unavailable := errors.New("sql: database is closed")
	if v, err := cachedRead(&c, "k", func() (string, error) { return "", unavailable }); err != nil || v != "old" {
		t.Fatalf("unavailable within grace = %q, %v; want the stale value", v, err)
	}
	broken := errors.New("syntax error")
	if _, err := cachedRead(&c, "k", func() (string, error) { return "", broken }); !errors.Is(err, broken) {
		t.Fatalf("a non-connection error must surface, got %v", err)
	}
	c.entries.Store("k", configCacheEntry{value: "old", cachedAt: time.Now().Add(-(time.Second + configStaleGrace + time.Second))})
	if _, err := cachedRead(&c, "k", func() (string, error) { return "", unavailable }); err == nil {
		t.Fatal("an entry past the stale grace must not be served")
	}
	if v, err := cachedRead(&c, "k", func() (string, error) { return "new", nil }); err != nil || v != "new" {
		t.Fatalf("reload = %q, %v", v, err)
	}
}
