package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/authz"
	"github.com/torvanis/janus/internal/store"
)

type ctxKey string

const (
	ctxRequestID    ctxKey = "request_id"
	ctxUser         ctxKey = "user"
	ctxSession      ctxKey = "session"
	ctxToken        ctxKey = "token"
	ctxServiceToken ctxKey = "service_token"
	// ctxAuthUnavailable carries the *APIError for a credential that could
	// not be checked because the database was unreachable.
	ctxAuthUnavailable ctxKey = "auth_unavailable"
	ctxAccessInfo      ctxKey = "access_info"
)

// accessInfo is what the handlers further in learn about a request and the
// access log, which wraps them, reports.
type accessInfo struct{ userID string }

// noteAccessUser names the signed-in person on the request's access-log line.
func noteAccessUser(ctx context.Context, userID string) {
	if info, ok := ctx.Value(ctxAccessInfo).(*accessInfo); ok {
		info.userID = userID
	}
}

// withAuthUnavailable records that the request's credential could not be
// checked because the database was unreachable, so route guards answer with
// that retryable 503 instead of "not signed in". Other credential errors
// (unknown, revoked, expired) leave ctx unchanged.
func withAuthUnavailable(ctx context.Context, err error) context.Context {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status() == http.StatusServiceUnavailable {
		return context.WithValue(ctx, ctxAuthUnavailable, apiErr)
	}
	return ctx
}

// authUnavailableFrom returns the error recorded by withAuthUnavailable, or nil.
func authUnavailableFrom(ctx context.Context) *APIError {
	if v, ok := ctx.Value(ctxAuthUnavailable).(*APIError); ok {
		return v
	}
	return nil
}

// RequestIDFrom returns the correlation id attached to a request context.
func RequestIDFrom(ctx context.Context) string {
	if v, ok := ctx.Value(ctxRequestID).(string); ok {
		return v
	}
	return ""
}

// UserFrom returns the authenticated principal, or nil.
func UserFrom(ctx context.Context) *store.User {
	if v, ok := ctx.Value(ctxUser).(*store.User); ok {
		return v
	}
	return nil
}

// ServiceTokenFrom returns the service credential that authenticated the
// request, or nil for human principals. A request never carries both a user
// and a service token: they are mutually exclusive kinds of principal.
func ServiceTokenFrom(ctx context.Context) *store.ServiceToken {
	if v, ok := ctx.Value(ctxServiceToken).(*store.ServiceToken); ok {
		return v
	}
	return nil
}

// SessionFrom returns the browser session, or nil for bearer-token calls.
func SessionFrom(ctx context.Context) *auth.Session {
	if v, ok := ctx.Value(ctxSession).(*auth.Session); ok {
		return v
	}
	return nil
}

// TokenFrom returns the API credential used, or nil for browser sessions.
func TokenFrom(ctx context.Context) *store.Token {
	if v, ok := ctx.Value(ctxToken).(*store.Token); ok {
		return v
	}
	return nil
}

// responseRecorder captures status and byte count for logging and metrics.
type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *responseRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
		r.ResponseWriter.WriteHeader(status)
	}
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

// Flush forwards to the underlying writer so SSE streams are not buffered.
func (r *responseRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap gives access to the connection itself, which a WebSocket takes over.
func (r *responseRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// RequestContext assigns a correlation id and echoes it on the response.
func RequestContext() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A caller may bring its own correlation id, but the value is
			// stored on usage rows, indexed, logged and exported: anything
			// that is not a short plain token is replaced, not trusted.
			id := r.Header.Get("X-Janus-Request-ID")
			if !validRequestID(id) {
				id = store.NewID()
			}
			w.Header().Set("X-Janus-Request-ID", id)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxRequestID, id)))
		})
	}
}

// maxRequestIDLen bounds a caller-supplied correlation id.
const maxRequestIDLen = 128

// validRequestID reports whether a caller-supplied X-Janus-Request-ID may be
// used as is: 1 to 128 characters from letters, digits and . _ : -. That
// covers UUIDs, ULIDs, trace ids and prefixed ids, and excludes anything a
// spreadsheet, a log line or a database index could choke on.
func validRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// AccessLog emits one structured line per request. Secrets are never included:
// the Authorization header and all request bodies are excluded by construction.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &responseRecorder{ResponseWriter: w}
			info := &accessInfo{}
			r = r.WithContext(context.WithValue(r.Context(), ctxAccessInfo, info))
			finished := false
			// Deferred, so a request that panics leaves its line too. The
			// Recoverer outside answers it with a 500 unless a response had
			// already begun.
			defer func() {
				if rec.status == 0 {
					rec.status = http.StatusOK
					if !finished {
						rec.status = http.StatusInternalServerError
					}
				}
				if r.URL.Path == clientProbePath && rec.status == http.StatusOK {
					// A coding tool's startup reachability probe: one per CLI
					// launch, nothing worth a log line.
					return
				}
				level := slog.LevelInfo
				if rec.status >= 500 || !finished {
					level = slog.LevelError
				} else if rec.status >= 400 && rec.status != StatusClientClosedRequest {
					level = slog.LevelWarn
				}
				logger.LogAttrs(r.Context(), level, "http request",
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.Int("status", rec.status),
					slog.Int64("bytes", rec.bytes),
					slog.Int64("duration_ms", time.Since(start).Milliseconds()),
					slog.String("request_id", RequestIDFrom(r.Context())),
					slog.String("user_id", info.userID),
				)
			}()
			next.ServeHTTP(rec, r)
			finished = true
		})
	}
}

// Recoverer converts a panic into the standard 500 envelope so a single bad
// request can never take the process down or leak a stack trace to the client.
// The stack goes to the log: without it the fault cannot be located.
func Recoverer() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					slog.ErrorContext(r.Context(), "panic recovered",
						"panic", rec, "path", r.URL.Path, "request_id", RequestIDFrom(r.Context()), "stack", string(debug.Stack()))
					WriteError(w, r, ErrInternal())
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// ClientIP resolves the caller address, honoring X-Forwarded-For only when the
// immediate peer is a configured trusted proxy. Each proxy appends the address
// it was called from, and whatever comes before that was written by the caller,
// so the list is read from the right: the first address that is not itself a
// trusted proxy is the caller.
func ClientIP(r *http.Request, trusted []*net.IPNet) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil {
		return host
	}
	isTrusted := func(ip net.IP) bool {
		return slices.ContainsFunc(trusted, func(n *net.IPNet) bool { return n.Contains(ip) })
	}
	if !isTrusted(peer) {
		return host
	}
	caller := host
	chain := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for _, entry := range slices.Backward(chain) {
		entry = authz.ForwardedAddress(entry)
		ip := net.ParseIP(entry)
		if ip == nil {
			break
		}
		caller = entry
		if !isTrusted(ip) {
			break
		}
	}
	return caller
}

// RequireUser rejects unauthenticated callers.
//
// A service token is authenticated but is NOT a user: it may reach only the
// /v1 proxy surface. Rejecting it here (rather than letting it fall through as
// "unauthenticated") gives the operator an accurate, actionable message
// instead of a misleading sign-in prompt.
func RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if svc := ServiceTokenFrom(r.Context()); svc != nil {
			WriteError(w, r, ErrServiceTokenScope())
			return
		}
		user := UserFrom(r.Context())
		if user == nil {
			if unavailable := authUnavailableFrom(r.Context()); unavailable != nil {
				WriteError(w, r, unavailable)
				return
			}
			WriteError(w, r, ErrUnauthenticated())
			return
		}
		if !user.IsActive {
			WriteError(w, r, ErrUserDisabled())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAdmin rejects callers without the admin role. Service tokens can
// never hold the admin role, and are refused with the same scope error the
// user-level guard uses.
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if svc := ServiceTokenFrom(r.Context()); svc != nil {
			WriteError(w, r, ErrServiceTokenScope())
			return
		}
		user := UserFrom(r.Context())
		if user == nil {
			if unavailable := authUnavailableFrom(r.Context()); unavailable != nil {
				WriteError(w, r, unavailable)
				return
			}
			WriteError(w, r, ErrUnauthenticated())
			return
		}
		// A disabled or deleted administrator holds no authority, whatever
		// credential the request carries: the role alone is not enough.
		if !user.IsActive {
			WriteError(w, r, ErrUserDisabled())
			return
		}
		if !user.IsAdmin() {
			WriteError(w, r, ErrForbidden("This action requires the administrator role."))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// CSRFGuard enforces double-submit verification on state-changing requests that
// authenticate with an ambient cookie. Bearer-token calls carry no ambient
// authority and are therefore exempt.
func CSRFGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		session := SessionFrom(r.Context())
		if session == nil {
			next.ServeHTTP(w, r)
			return
		}
		presented := r.Header.Get(auth.CSRFHeader)
		if presented == "" || subtle.ConstantTimeCompare([]byte(presented), []byte(session.CSRFToken)) != 1 {
			WriteError(w, r, ErrForbidden("This request could not be verified. Reload the page and try again."))
			return
		}
		next.ServeHTTP(w, r)
	})
}
