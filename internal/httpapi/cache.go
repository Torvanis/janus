package httpapi

import (
	"context"
	"github.com/torvanis/janus/internal/usage"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// defaultConfigCacheTTL bounds how stale the proxy hot path may see
// slow-changing configuration (blocking rules, feature flags such as
// spend_emphasis and per_user_rate_limits_enabled, rate-limit
// rules, models, grants, upstreams, rate cards). Without a cache every
// proxied request issued ~7 database queries for data that changes on admin
// timescales — untenable against Postgres at the 10k req/min target. The
// replica that processes an admin write clears its own cache immediately
// (InvalidateConfigCache); every other replica converges within this TTL,
// which is why the default is 5s: an admin
// enabling or disabling a model is visible to users within 5 seconds even on
// multi-replica deployments. Operators can tune it with
// JANUS_CONFIG_CACHE_TTL_SECONDS (config.ConfigCacheTTL). Quota checks are
// deliberately NOT cached: they are correctness-critical and consumption
// moves per request.
const defaultConfigCacheTTL = 5 * time.Second

// configCache is a tiny read-through cache for hot-path configuration reads,
// following the tokenCache pattern (server.go). Values are stored whole and
// never mutated after insertion; errors are never cached.
type configCache struct {
	entries sync.Map // string key -> configCacheEntry
	loads   sync.Map // string key -> chan struct{}, closed when that load ends
	// ttl overrides defaultConfigCacheTTL when positive; set once from
	// config.ConfigCacheTTL before the server starts handling requests.
	ttl time.Duration
}

// effectiveTTL returns the configured TTL, or the 5s default when unset.
func (c *configCache) effectiveTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return defaultConfigCacheTTL
}

type configCacheEntry struct {
	value    any
	cachedAt time.Time
}

// invalidate drops every entry. Admin writes are rare and the cache is small,
// so wholesale invalidation is simpler and safer than tracking which keys a
// given write could affect (a group-membership change, for example, alters
// grant resolution for every member).
func (c *configCache) invalidate() {
	c.entries.Range(func(k, _ any) bool {
		c.entries.Delete(k)
		return true
	})
	// A load that began before the change must not answer readers that come
	// after it.
	c.loads.Range(func(k, _ any) bool {
		c.loads.Delete(k)
		return true
	})
}

// configStaleGrace is how long past its TTL an expired entry may still be
// served when reloading it fails because the database is unreachable (a
// PostgreSQL primary failover). It matches tokenStaleGrace: the outage
// fallback never extends one replica's view of configuration further than
// it extends the credentials themselves. Writes are impossible while the
// database is down, so the only change this can miss is one made on another
// replica within the last TTL before the outage.
const configStaleGrace = tokenStaleGrace

// cachedRead returns the cached value for key when fresh, otherwise calls load
// and caches the result. Load errors are returned as-is and never cached, so a
// transient database failure does not pin a zero value for a TTL. When the
// load fails because the database is unreachable (store.IsUnavailableError),
// an entry that expired less than configStaleGrace ago is returned instead.
// Invalidation deletes entries, so nothing an admin write invalidated on this
// replica is ever served this way.
func cachedRead[T any](c *configCache, key string, load func() (T, error)) (T, error) {
	return cachedReadIf(c, key, nil, load)
}

// cachedReadIf is cachedRead with a currency check: an entry for which
// current returns false is never served as fresh (it is reloaded), but it
// still stands in for a reload that fails because the database is
// unreachable, within the same configStaleGrace. A nil current accepts every
// entry.
//
// One request loads a key at a time: the others wait for its result (at most
// configLoadWait, then they load for themselves), so an entry that expires
// under load costs one reload, not one per request in flight.
func cachedReadIf[T any](c *configCache, key string, current func(T) bool, load func() (T, error)) (T, error) {
	var stale *T
	fresh := func() (T, bool) {
		var zero T
		stale = nil
		v, ok := c.entries.Load(key)
		if !ok {
			return zero, false
		}
		entry := v.(configCacheEntry)
		value, typed := entry.value.(T)
		age := time.Since(entry.cachedAt)
		switch {
		case !typed:
			c.entries.Delete(key)
		case age < c.effectiveTTL() && (current == nil || current(value)):
			return value, true
		case age < c.effectiveTTL()+configStaleGrace:
			stale = &value
		default:
			c.entries.Delete(key)
		}
		return zero, false
	}
	if value, ok := fresh(); ok {
		return value, nil
	}
	done := make(chan struct{})
	if other, busy := c.loads.LoadOrStore(key, done); busy {
		wait := time.NewTimer(configLoadWait)
		select {
		case <-other.(chan struct{}):
		case <-wait.C:
		}
		wait.Stop()
		if value, ok := fresh(); ok {
			return value, nil
		}
	} else {
		defer func() {
			c.loads.CompareAndDelete(key, done)
			close(done)
		}()
	}
	value, err := load()
	if err != nil {
		if stale != nil && store.IsUnavailableError(err) {
			return *stale, nil
		}
		var zero T
		return zero, err
	}
	c.entries.Store(key, configCacheEntry{value: value, cachedAt: time.Now()})
	return value, nil
}

// configLoadWait bounds how long a reader waits for another request that is
// already loading the same key. It is short on purpose: the loader may need a
// database connection the waiting request holds.
const configLoadWait = 250 * time.Millisecond

// fallbackRead always calls load: it is not a cache, the database stays the
// source of truth on every call. It only remembers the last successful
// result, so that when load fails because the database is unreachable a
// result loaded less than configStaleGrace ago can be returned instead. Use
// it for hot-path reads that must reflect a change at once on every replica
// in normal operation but need not fail a request during a primary
// switchover. Invalidation (InvalidateConfigCache) drops the remembered
// results with the rest of the cache.
func fallbackRead[T any](c *configCache, key string, load func() (T, error)) (T, error) {
	key = "fallback|" + key
	value, err := load()
	if err == nil {
		c.entries.Store(key, configCacheEntry{value: value, cachedAt: time.Now()})
		return value, nil
	}
	if store.IsUnavailableError(err) {
		if v, ok := c.entries.Load(key); ok {
			entry := v.(configCacheEntry)
			if remembered, typed := entry.value.(T); typed && time.Since(entry.cachedAt) < configStaleGrace {
				return remembered, nil
			}
		}
	}
	var zero T
	return zero, err
}

// InvalidateConfigCache drops cached hot-path configuration so an admin write
// takes effect on this replica at once rather than after the cache TTL.
func (s *Server) InvalidateConfigCache() {
	s.configCache.invalidate()
	s.principals.clear()
}

// invalidateQuotaRules drops this replica's cached quota rule lists after a
// rule write; other replicas converge within the config cache TTL.
func (s *Server) invalidateQuotaRules() {
	if s.Quota != nil {
		s.Quota.InvalidateRules()
	}
}

// --- cached hot-path reads ----------------------------------------------------
//
// These wrappers exist for the proxy hot path only. Admin and dashboard
// handlers keep reading the store directly so operators always see fresh data.

func (s *Server) cachedBlockingRules(ctx context.Context) ([]*store.BlockingRule, error) {
	return cachedRead(&s.configCache, "blocking_rules", func() ([]*store.BlockingRule, error) {
		return s.Store.ListBlockingRules(ctx)
	})
}

func (s *Server) cachedFeatureFlags(ctx context.Context) (map[string]bool, error) {
	return cachedRead(&s.configCache, "feature_flags", func() (map[string]bool, error) {
		return s.Store.FeatureFlags(ctx)
	})
}

// cachedUpstreamTimeoutOverrides reads the administrator-set upstream timeout
// overrides through the config cache, so every proxied request can check for
// a change without a database round trip and every replica converges on a new
// value within the cache TTL (the acting replica is flushed immediately by the
// PATCH handler).
func (s *Server) cachedUpstreamTimeoutOverrides(ctx context.Context) (store.UpstreamTimeoutOverrides, error) {
	return cachedRead(&s.configCache, "upstream_timeouts", func() (store.UpstreamTimeoutOverrides, error) {
		return s.Store.UpstreamTimeoutOverrides(ctx)
	})
}

func (s *Server) cachedRateLimitRules(ctx context.Context) ([]*store.RateLimitRule, error) {
	return cachedRead(&s.configCache, "rate_limit_rules", func() ([]*store.RateLimitRule, error) {
		return s.Store.ListRateLimitRules(ctx)
	})
}

// modelNameCacheKey is the configCache key for a plain model-by-name lookup.
// Nothing populates it today — the hot path resolves through
// resolvedModelCacheKey — but InvalidateModelNameCache still flushes it on
// rename so a future per-name reader cannot serve a dropped alias.
func modelNameCacheKey(name string) string { return "model|" + name }

// resolvedModelCacheKey namespaces the full resolution (real model OR managed
// alias) separately from the plain model lookup above, so the two cannot
// shadow each other.
func resolvedModelCacheKey(name string) string { return "resolved|" + name }

// cachedResolveModel resolves a caller-supplied model name — real model or
// managed alias — on the proxy hot path.
//
// A managed model that an admin has just repointed must take effect promptly;
// the write path calls InvalidateResolvedModelCache so the acting replica is
// never stale, and every other replica converges within the config-cache TTL
// (5s by default), the same visibility bound as model
// enable/disable.
//
// ErrManagedModelBroken is deliberately NOT cached (cachedRead never caches
// errors): a broken alias is a transient configuration fault an admin is
// probably fixing right now, and caching it would keep serving the failure
// after the repair.
func (s *Server) cachedResolveModel(ctx context.Context, name string) (store.ResolvedModel, error) {
	return cachedModelRead(&s.configCache, s.Store.ModelRevision(), resolvedModelCacheKey(name), func() (store.ResolvedModel, error) { return s.Store.ResolveModelForRequest(ctx, name) })
}

// InvalidateResolvedModelCache drops the cached resolution for the given
// names so a managed-model create, rename, repoint, or delete takes effect on
// this replica immediately rather than one cache TTL later. Empty names are
// ignored.
func (s *Server) InvalidateResolvedModelCache(names ...string) {
	for _, name := range names {
		if name == "" {
			continue
		}
		s.configCache.entries.Delete(resolvedModelCacheKey(name))
	}
}

// InvalidateModelNameCache drops the cachedModelByName entries for the given
// names so a display-name change takes effect on this replica immediately —
// not one cache TTL later (cross-replica staleness is bounded at
// ≤5s; the replica that processed the write must not be stale at all).
// Callers pass every key a rename could have populated: the old display name
// (so stale lookups miss), the native upstream name (it may be cached as the
// fallback resolution), and the new display name (so an entry cached between
// the database write and this flush cannot pin a pre-rename model). Empty
// names are ignored.
func (s *Server) InvalidateModelNameCache(names ...string) {
	for _, name := range names {
		if name == "" {
			continue
		}
		s.configCache.entries.Delete(modelNameCacheKey(name))
	}
}

func (s *Server) cachedGrantedModelIDs(ctx context.Context, userID string, groupIDs []string) (map[string]string, error) {
	key := "grants|" + userID + "|" + strings.Join(groupIDs, ",")
	return cachedRead(&s.configCache, key, func() (map[string]string, error) {
		return s.Store.GrantedModelIDs(ctx, userID, groupIDs)
	})
}

// cachedGrantedIDs resolves the effective access set for whichever principal
// kind is calling. The cache key namespaces the two so a service token and a
// user can never read each other's grant set.
func (s *Server) cachedGrantedIDs(ctx context.Context, subject store.GrantSubject) (map[string]string, error) {
	if subject.TeamID != "" {
		// Team grants are read fresh on every request; only the outage
		// fallback remembers them, per user, team and group set.
		key := "grants|team|" + subject.TeamID + "|" + subject.UserID + "|" + subject.ServiceTokenID + "|" + strings.Join(subject.GroupIDs, ",")
		return fallbackRead(&s.configCache, key, func() (map[string]string, error) {
			return s.Store.GrantedIDsFor(ctx, subject)
		})
	}
	if subject.IsServiceToken() {
		key := "grants|svc|" + subject.ServiceTokenID
		return cachedRead(&s.configCache, key, func() (map[string]string, error) {
			return s.Store.GrantedModelIDsForServiceToken(ctx, subject.ServiceTokenID)
		})
	}
	return s.cachedGrantedModelIDs(ctx, subject.UserID, subject.GroupIDs)
}

// cachedUpstreamByID reads the upstream row a resolved model points at,
// fresh within the config-cache TTL. When the database is unreachable the
// expired entry is served within configStaleGrace past its TTL (cachedRead,
// the same outage fallback the model resolution has), so a primary failover
// does not become 503 upstream.unavailable for a provider that is up.
// Callers map a remaining error with upstreamLookupError.
func (s *Server) cachedUpstreamByID(ctx context.Context, id string) (*store.Upstream, error) {
	return cachedRead(&s.configCache, "upstream|"+id, func() (*store.Upstream, error) {
		return s.Store.UpstreamByID(ctx, id)
	})
}

// upstreamLookupError maps a failed upstream-row lookup on the proxy path,
// logging the cause: a database that cannot be reached is the retryable
// database 503 (ErrDatabaseUnavailable, Retry-After), not a claim that the
// provider is down; a row that is gone is upstream.unavailable; anything else
// is upstream.unavailable too, with the error logged.
func (s *Server) upstreamLookupError(ctx context.Context, upstreamName string, err error) *APIError {
	if store.IsUnavailableError(err) {
		return s.databaseUnavailable(ctx, "upstream", err)
	}
	if s.Logger != nil {
		s.Logger.ErrorContext(ctx, "upstream lookup failed", "upstream", upstreamName, "error", err.Error(), "request_id", RequestIDFrom(ctx))
	}
	return ErrUpstreamUnavailable(upstreamName)
}

// cachedRates carries the rate card resolved for a model. A scheduled rate
// change (effective_from in the near future) applies at most one TTL late,
// which is well inside admin expectations for the 5s default TTL.
type cachedRates struct {
	In, Out, Cached            int64
	CacheWrite5m, CacheWrite1h int64
	// Lines are the price lines in force with the rates (usage/lines.go).
	Lines map[string]int64
	OK    bool
}

// rates is the card as the cost functions take it.
func (c cachedRates) rates() usage.Rates {
	return usage.Rates{InNano: c.In, OutNano: c.Out, CachedNano: c.Cached, CacheWrite5mNano: c.CacheWrite5m, CacheWrite1hNano: c.CacheWrite1h, Lines: c.Lines}
}

func (s *Server) cachedRateCard(ctx context.Context, modelID string) cachedRates {
	rates, err := cachedModelRead(&s.configCache, s.Store.ModelRevision(), "ratecard|"+modelID, func() (cachedRates, error) {
		rc, err := s.Store.RateCardAt(ctx, modelID, time.Now().UTC())
		if err != nil {
			return cachedRates{}, err
		}
		return cachedRates{
			In: rc.RateInNano, Out: rc.RateOutNano, Cached: rc.RateCachedNano,
			CacheWrite5m: rc.RateCacheWrite5mNano, CacheWrite1h: rc.RateCacheWrite1hNano,
			Lines: rc.Lines, OK: true,
		}, nil
	})
	if err != nil {
		return cachedRates{}
	}
	return rates
}

// Revision tags invalidate model and billing caches after scheduled discovery.
// A load that finishes after a write keeps its old tag and is reloaded by the
// next read, so it cannot undo invalidation by repopulating an old value.
type modelRevisionCache[T any] struct {
	revision uint64
	value    T
}

// cachedModelRead is cachedRead for catalog data tagged with the store's
// model revision: an entry from an older revision is reloaded rather than
// served as fresh. It is not deleted, though: when the reload fails because
// the database is unreachable, it is still served within configStaleGrace,
// exactly like an expired entry. The revision moves on any catalog write in
// this process (scheduled discovery, stale marking), and deleting on a
// mismatch left the proxy's model resolution with nothing to fall back on in
// an outage that began shortly after one, which is what turned planned
// PostgreSQL switchovers into 503s in failover testing. Admin writes on this replica
// still delete the entries they affect (InvalidateConfigCache,
// InvalidateResolvedModelCache), so a change made here is never undone by
// this fallback; a change made on another replica can be missed for at most
// configStaleGrace more, the bound every other cached read already has.
func cachedModelRead[T any](cache *configCache, revision uint64, key string, load func() (T, error)) (T, error) {
	entry, err := cachedReadIf(cache, key, func(e modelRevisionCache[T]) bool { return e.revision == revision }, func() (modelRevisionCache[T], error) {
		value, err := load()
		return modelRevisionCache[T]{revision: revision, value: value}, err
	})
	return entry.value, err
}
