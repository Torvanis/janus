package httpapi

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// principalCache remembers, per credential, the group and team context the
// database last returned for it (principalContext). It is a fallback, not a
// read-through cache: every request still reads the database, and only when
// that read fails because the database is unreachable (a PostgreSQL primary
// failover) is the remembered context used, and only if the database
// confirmed it within tokenStaleGrace, the same bound that keeps the
// credential itself working (staleCredentialUsable). Without it, a request
// whose token rode out the outage on the token cache was still refused one
// step later, when its group membership could not be read.
type principalCache struct {
	entries sync.Map // principalCacheKey -> cachedPrincipal
	stores  atomic.Uint64
}

type cachedPrincipal struct {
	userID     string
	groupIDs   []string
	teamIDs    []string
	verifiedAt time.Time
}

// principalPruneEvery is how many stores pass between sweeps of entries too
// old to be used, so sessions and tokens that stopped calling do not
// accumulate.
const principalPruneEvery = 1024

// principalCacheKey identifies the credential a request came with: the
// selected team depends on it (an API token carries its own team, a browser
// session has a selected team), so the context is remembered per credential,
// not per user. The token's team is part of the key, so a token moved to
// another team never falls back to its old team's context.
func principalCacheKey(ctx context.Context, user *store.User) string {
	if token := TokenFrom(ctx); token != nil {
		return "tok|" + token.ID + "|" + token.TeamID + "|" + user.ID
	}
	if session := SessionFrom(ctx); session != nil {
		return sessionPrincipalKeyPrefix + session.ID + "|" + user.ID
	}
	return "user|" + user.ID
}

const sessionPrincipalKeyPrefix = "sess|"

func (c *principalCache) remember(key, userID string, groupIDs, teamIDs []string) {
	c.entries.Store(key, cachedPrincipal{
		userID:     userID,
		groupIDs:   append([]string(nil), groupIDs...),
		teamIDs:    append([]string(nil), teamIDs...),
		verifiedAt: time.Now(),
	})
	if c.stores.Add(1)%principalPruneEvery == 0 {
		c.prune()
	}
}

// recent returns the remembered context for key if the database confirmed
// it within tokenStaleGrace.
func (c *principalCache) recent(key, userID string) (cachedPrincipal, bool) {
	v, ok := c.entries.Load(key)
	if !ok {
		return cachedPrincipal{}, false
	}
	entry := v.(cachedPrincipal)
	if entry.userID != userID || time.Since(entry.verifiedAt) >= tokenStaleGrace {
		return cachedPrincipal{}, false
	}
	return entry, true
}

func (c *principalCache) forget(key string) { c.entries.Delete(key) }

// forgetSession drops what is remembered for a browser session, after its
// selected team changed.
func (c *principalCache) forgetSession(sessionID string) {
	prefix := sessionPrincipalKeyPrefix + sessionID + "|"
	c.entries.Range(func(k, _ any) bool {
		if key, _ := k.(string); strings.HasPrefix(key, prefix) {
			c.entries.Delete(k)
		}
		return true
	})
}

func (c *principalCache) clear() {
	c.entries.Range(func(k, _ any) bool {
		c.entries.Delete(k)
		return true
	})
}

func (c *principalCache) prune() {
	c.entries.Range(func(k, v any) bool {
		if time.Since(v.(cachedPrincipal).verifiedAt) >= tokenStaleGrace {
			c.entries.Delete(k)
		}
		return true
	})
}

// principalContext returns the caller's group and team ids, which nearly
// every authorization decision needs.
//
// When the database cannot be reached, the context the database returned
// for this credential within tokenStaleGrace is used instead (see
// principalCache); without one the error is ErrDatabaseUnavailable, a
// retryable 503. Any answer from the database (including "not a member of
// that team") replaces or drops the remembered context.
func (s *Server) principalContext(ctx context.Context, user *store.User) (groupIDs []string, teamIDs []string, err error) {
	key := principalCacheKey(ctx, user)
	groupIDs, teamIDs, err = s.loadPrincipalContext(ctx, user)
	if err == nil {
		s.principals.remember(key, user.ID, groupIDs, teamIDs)
		return groupIDs, teamIDs, nil
	}
	if !store.IsUnavailableError(err) {
		s.principals.forget(key)
		return nil, nil, err
	}
	if cached, ok := s.principals.recent(key, user.ID); ok {
		if s.Logger != nil {
			s.Logger.WarnContext(ctx, "database unreachable; using recently verified group and team membership",
				"user_id", user.ID, "error", err.Error())
		}
		return append([]string(nil), cached.groupIDs...), append([]string(nil), cached.teamIDs...), nil
	}
	return nil, nil, s.databaseUnavailable(ctx, "group and team membership", err)
}

// databaseUnavailable logs a lookup that failed because the database is
// unreachable and returns the retryable 503 for it.
func (s *Server) databaseUnavailable(ctx context.Context, what string, err error) *APIError {
	if s.Logger != nil {
		s.Logger.WarnContext(ctx, "request refused: database unavailable", "lookup", what, "error", err.Error(), "request_id", RequestIDFrom(ctx))
	}
	return ErrDatabaseUnavailable()
}

// lookupError maps a failed database lookup on a request path: a retryable
// 503 (ErrDatabaseUnavailable) when the database is unreachable, the generic
// 500 otherwise.
func (s *Server) lookupError(ctx context.Context, what string, err error) *APIError {
	if store.IsUnavailableError(err) {
		return s.databaseUnavailable(ctx, what, err)
	}
	if s.Logger != nil {
		s.Logger.ErrorContext(ctx, "request lookup failed", "lookup", what, "error", err.Error(), "request_id", RequestIDFrom(ctx))
	}
	return ErrInternal()
}
