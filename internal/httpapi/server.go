package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/torvanis/janus/internal/balancer"
	"github.com/torvanis/janus/internal/headerpolicy"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/blobstore"
	"github.com/torvanis/janus/internal/config"
	"github.com/torvanis/janus/internal/crypto"
	"github.com/torvanis/janus/internal/discovery"
	"github.com/torvanis/janus/internal/fipsmode"
	"github.com/torvanis/janus/internal/license"
	"github.com/torvanis/janus/internal/listenertls"
	"github.com/torvanis/janus/internal/pricecatalog"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/reportdelivery"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
	"github.com/torvanis/janus/internal/troubleshoot"
	"github.com/torvanis/janus/internal/updates"
)

// Server wires every dependency behind one HTTP handler.
type Server struct {
	Config   *config.Config
	Store    *store.Store
	Sessions auth.SessionStore
	OIDC     *auth.OIDCProvider
	// Registry serves admin-configured OIDC providers (Business: multi_oidc).
	Registry    *auth.Registry
	Cipher      *crypto.Cipher
	Quota       *quota.Engine
	RateLimits  *quota.RateLimiter
	Metrics     *telemetry.Metrics
	Trace       *telemetry.OTLP
	Alerts      *alerting.Dispatcher
	Discovery   *discovery.Service
	License     *license.Manager
	LicenseSync *license.SyncEngine
	// Updates is the opt-in version checker; nil when disabled at build.
	Updates *updates.Checker
	// PriceCatalog is the price catalog in use and its opt-in refresh;
	// built lazily from Config when nil (price_catalog.go).
	PriceCatalog     *pricecatalog.Manager
	priceCatalogOnce sync.Once
	Logger           *slog.Logger
	WebAssets        fs.FS
	StartedAt        time.Time
	// Troubleshoot persists request/response captures while an
	// administrator has a troubleshooting session enabled (see
	// troubleshoot.go). Optional: when nil one is built lazily from Store,
	// Cipher and Config so test wiring needs nothing extra.
	Troubleshoot *troubleshoot.Recorder

	troubleshootOnce sync.Once

	// Blobs is the admin-configured file storage (database or
	// S3-compatible) shared by chat attachments and troubleshooting
	// captures. Optional: built lazily from Store, Cipher and Config
	// (storage.go) when nil.
	Blobs *blobstore.Manager
	// ReportDelivery sends scheduled report deliveries and admin tests.
	// Optional: built lazily from Store, Cipher, Alerts and Config
	// (reports_delivery.go) when nil.
	ReportDelivery     *reportdelivery.Sender
	reportDeliveryOnce sync.Once
	// ListenerTLS is the certificate Janus serves on its own listener (nil
	// or mode none when a proxy terminates TLS).
	ListenerTLS *listenertls.Provider
	// AuditForwarder is the syslog/SIEM forwarder (nil: not available).
	AuditForwarder        AuditForwarding
	blobsOnce             sync.Once
	troubleshootBlobsOnce sync.Once

	// Janus Chat run registry (chat.go), built on first use.
	chatOnce sync.Once
	// chatAdminCache holds the Chat admin settings briefly (chat_admin.go).
	chatAdminMu    sync.Mutex
	chatAdminCache *chatSettingsCache
	chat           *chatRuntime

	// Security Gateway classifier resolver, built lazily on first use so
	// test wiring needs nothing extra; holds one circuit breaker per
	// classifier model.
	secgwOnce     sync.Once
	secgwResolver *classifierResolver
	tokenCache    sync.Map    // digest -> cachedToken
	touched       sync.Map    // credential id -> time.Time of the last last_used_at write
	configCache   configCache // hot-path configuration reads (see cache.go)
	// perfCache holds the read-time model performance rollups (60s TTL): a
	// 14-day scan per catalog view is wasteful, and the figures are daily.
	perfCache configCache
	router    http.Handler

	// pending tracks post-response background writers (usage events, quota
	// ledger updates) so shutdown can drain them after the HTTP listener has
	// finished its own in-flight handlers. Without this a SIGTERM landing
	// between the response and the async insert silently loses the event.
	pending sync.WaitGroup
	// benchRuns are this replica's running classifier benchmarks; Drain
	// stops them so shutdown is not held for their ten-minute limit.
	benchRuns benchmarkRuns

	// Performance is the startup performance-mode decision; batcher is its
	// usage writer (nil in normal mode). See performance_mode.go.
	Performance PerformanceMode
	batcher     *usageBatcher

	// upstreamClient is the pooled client for every upstream call, tagged
	// with the timeout set it was built for. The proxy compares that tag with
	// the currently effective timeouts (environment defaults merged with the
	// administrator's stored overrides) on each request and rebuilds the
	// client when they differ, so a runtime timeout change applies to the
	// next request without a restart. upstreamClientMu serializes rebuilds;
	// the pointer itself is lock-free on the hot path.
	upstreamClientMu sync.Mutex
	upstreamClient   atomic.Pointer[upstreamClientState]
	// upstreamMediaClient is the same for image/video generation, whose
	// time-to-first-byte is the whole generation (see upstreamHTTPClientFor).
	upstreamMediaClient atomic.Pointer[upstreamClientState]

	// pools is this replica's load-balancer state (probes, in-flight
	// counts, breakers); built on first use.
	poolOnce sync.Once
	// discoveryOnce guards WireDiscovery.
	discoveryOnce sync.Once
	pools         *balancer.Registry
}

// upstreamClientState pairs a built client with the timeouts baked into its
// transport, so a change can be detected by simple value comparison.
type upstreamClientState struct {
	timeouts config.UpstreamTimeouts
	client   *http.Client
}

type cachedToken struct {
	token    *store.Token
	user     *store.User
	cachedAt time.Time
}

// cachedServiceToken is the service-credential counterpart of cachedToken.
// It carries no user because a service token has no owning principal.
type cachedServiceToken struct {
	token    *store.ServiceToken
	cachedAt time.Time
}

// tokenCacheTTL bounds how long a revoked or disabled credential can keep
// working on a replica other than the one that processed the revocation: the
// revoking replica clears its own cache immediately (InvalidateTokenCache),
// and every other replica re-reads the database within this TTL. Operators
// who need faster cross-replica revocation can lower it at the cost of more
// database reads on the proxy hot path.
const tokenCacheTTL = 60 * time.Second

// MetricsHandler serves Prometheus metrics and nothing else. It is mounted on
// its own listener (JANUS_METRICS_ADDR), never on the port that faces users:
// metrics name every upstream and model and carry spend and usage totals.
func (s *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", s.Metrics.Handler())
	return mux
}

// WireDiscovery makes model discovery carry each upstream's header policy:
// discovery is a call to the upstream like any other. It must run before
// the discovery service starts; Handler also calls it, so a server that is
// only ever asked for its handler (tests) is wired too.
func (s *Server) WireDiscovery() {
	s.discoveryOnce.Do(func() {
		if s.Discovery == nil {
			return
		}
		shared := s.Discovery.Client()
		s.Discovery.SetClientFor(func(up *store.Upstream) *http.Client {
			return headerpolicy.Client(shared, up.BaseURL, s.upstreamPolicy(up.ID))
		})
		// New models take their catalog prices from the catalog in use.
		s.Discovery.SetPriceCatalog(s.priceCatalog().Current)
	})
}

// Handler builds (once) and returns the routed handler.
func (s *Server) Handler() http.Handler {
	if s.RateLimits == nil {
		s.RateLimits = quota.NewRateLimiter()
	}
	if s.router == nil {
		if s.Config != nil {
			// cross-replica config staleness is bounded by this
			// TTL (JANUS_CONFIG_CACHE_TTL_SECONDS, default 5s).
			s.configCache.ttl = s.Config.ConfigCacheTTL
		}
		s.perfCache.ttl = modelPerfCacheTTL
		s.WireDiscovery()
		s.router = s.buildRouter()
	}
	return s.router
}

func (s *Server) buildRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(RequestContext())
	r.Use(Recoverer())
	cspMode := CSPReportOnly
	if s.Config != nil && s.Config.ContentSecurityPolicy != "" {
		cspMode = s.Config.ContentSecurityPolicy
	}
	r.Use(SecurityHeaders(s.Config != nil && s.Config.CookieSecure, cspMode, s.WebAssets))
	r.Use(AccessLog(s.Logger))
	r.Use(s.resolvePrincipal)

	// Operational endpoints, deliberately unauthenticated for probes. Metrics
	// are not here: they are served by MetricsHandler on a listener of their
	// own, so the port that faces users never exposes them.
	// /healthz is liveness (no dependency checks); /readyz is readiness and
	// consults the database and the identity provider — see handleReadyz for
	// the dependency semantics and the documented outage/recovery timing.
	r.Get(previewFramePath, s.handlePreviewFrame)
	r.Post(cspReportPath, s.handleCSPReport)
	r.Get("/healthz", s.handleHealthz)
	// Claude Code sends HEAD {base}/api/hello (UA Bun) to its base URL
	// before any work, as a reachability check. Answer it like Anthropic
	// does: 200, empty body, no credential needed, not access-logged.
	r.Head(clientProbePath, handleClientProbe)
	r.Get(clientProbePath, handleClientProbe)
	r.Get("/readyz", s.handleReadyz)
	// The certificate tools trust for the inspecting proxy: public, like
	// any CA certificate, so a fresh laptop can fetch it before sign-in.
	r.Get(inspectCAPath, s.handleInspectProxyCA)
	s.mountSCIMRoutes(r)

	// Identity.
	// The sign-in *page* is a client route; /auth/start initiates the flow so the
	// two never shadow each other.
	r.Get("/auth/start", s.handleLogin)
	r.Get("/auth/callback", s.handleCallback)
	r.Get("/auth/providers", s.handleAuthProviders)
	r.Get("/auth/start/{slug}", s.handleProviderLogin)
	r.Get("/auth/callback/{slug}", s.handleProviderCallback)
	r.Get("/auth/health", s.handleAuthHealth)
	r.Post("/auth/logout", s.handleLogout)
	// Notice and consent banner (before any sign-in) and smart cards.
	r.Get("/auth/banner", s.handleBanner)
	r.Post("/auth/banner/ack", s.handleBannerAck)
	r.Get("/auth/pki", s.handleSmartCardLogin)
	// Local accounts (email + password, optional TOTP). JSON endpoints; the
	// SPA sign-in page drives them. See local_auth.go.
	s.mountLocalAuthRoutes(r)

	// Application API (browser sessions and bearer tokens both work).
	r.Route("/api/v1", func(api chi.Router) {
		api.Use(s.auditAccessDenied)
		api.Use(CSRFGuard)
		// STIG profile: an administrative change commits only together with
		// its audit record (audit_failclosed.go). Inert otherwise.
		api.Use(s.failClosedAudit(func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, ErrAuditWriteFailed()) }))
		api.Get("/config", s.handlePublicConfig)
		api.Post("/docs/feedback", s.handleDocsFeedback)
		// Built-in tool checks: coding tools' prompt and tool hooks. They
		// authenticate with a Janus key in Authorization (tool_hooks.go).
		api.Post("/hooks/claude-code", s.handleClaudeCodeHook)
		api.Post("/hooks/codex", s.handleCodexHook)
		api.Post("/hooks/gemini-cli", s.handleGeminiCLIHook)
		api.Post("/hooks/cursor", s.handleCursorHook)
		api.Post("/hooks/copilot", s.handleCopilotHook)

		api.Group(func(pr chi.Router) {
			pr.Use(RequireUser)
			pr.Get("/me", s.handleMe)
			pr.Put("/me/active-team", s.handleSetActiveTeam)
			s.mountTeamRoutes(pr)
			s.mountReportRoutes(pr)
			s.mountReportRevisionRoutes(pr)
			s.mountReportClassificationRoutes(pr)
			pr.Patch("/me/preferences", s.handleUpdatePreferences)
			pr.Post("/me/sessions/revoke", s.handleRevokeSessions)
			pr.Get("/me/inspect-proxy", s.handleMyInspectProxy)
			pr.Get("/me/tool-checks", s.handleMyToolChecks)
			s.mountLocalAccountRoutes(pr)

			pr.Get("/tokens", s.handleListTokens)
			pr.Post("/tokens", s.gateCreate("token", s.handleCreateToken))
			pr.Get("/tokens/{id}", s.handleTokenDetail)
			pr.Put("/tokens/{id}/team", s.handleChangeTokenTeam)
			pr.Post("/tokens/{id}/reissue", s.gateCreate("token", s.handleReissueToken))
			pr.Delete("/tokens/{id}", s.handleRevokeToken)

			pr.Get("/models", s.handleListModels)
			pr.Get("/models/{id}/performance", s.handleModelPerformance)
			pr.Get("/requests", s.handleListRequests)
			pr.Get("/requests/facets", s.handleRequestFacets)
			pr.Get("/requests.csv", s.handleExportRequests)

			pr.Get("/dashboard/personal", s.handlePersonalDashboard)
			pr.Get("/dashboard/quota", s.handleQuotaDashboard)
			pr.Get("/dashboard/team", s.handleTeamDashboard)
			pr.Get("/dashboard/global", s.handleGlobalDashboard)
			pr.Get("/dashboard/tokens/{id}", s.handleTokenUsage)

			pr.Get("/notifications", s.handleListNotifications)
			pr.Post("/notifications/read", s.handleMarkNotificationsRead)

			pr.Get("/help/{topic}", s.handleHelpTopic)

			s.mountSubscriptionRoutes(pr)
			s.mountChatRoutes(pr)
			s.mountMediaRoutes(pr)

			// delegated team-quota management for team leads. The
			// handlers authorize per team (lead + lead_can_edit_quotas), so no
			// admin role gate applies here.
			pr.Get("/lead/teams", s.handleLeadTeams)
			// Roster management is available to a lead regardless of the
			// quota delegation flag: deciding who is on the team is a
			// separate concern from controlling its budget.
			pr.Get("/lead/teams/{id}/members", s.handleLeadTeamMembers)
			pr.Put("/lead/teams/{id}/members", s.handleLeadSetTeamMembers)
			pr.Post("/lead/teams/{id}/quotas", s.gateCreate("quota", s.handleLeadCreateQuota))
			pr.Put("/lead/teams/{id}/quotas/{quotaID}", s.handleLeadUpdateQuota)
			pr.Delete("/lead/teams/{id}/quotas/{quotaID}", s.handleLeadDeleteQuota)
		})

		api.Group(func(ar chi.Router) {
			ar.Use(RequireAdmin)
			s.mountAdminRoutes(ar)
			s.mountSCIMAdminRoutes(ar)
			s.mountSubscriptionAdminRoutes(ar)
			s.mountChatAdminRoutes(ar)
			s.mountInspectProxyAdminRoutes(ar)
			s.mountToolHookAdminRoutes(ar)
			s.mountMediaAdminRoutes(ar)
			s.mountReportOpsAdminRoutes(ar)
		})
	})

	// Decision APIs (OpenAI Decisions and System One dialects), served
	// before the generic proxy so they get their own pipeline.
	s.mountDecisionRoutes(r)

	// Generated files Janus keeps (media_files.go): the owner's key or a
	// signed link.
	r.Get("/v1/media/{id}", s.handleMediaFile)
	// OpenAI-compatible proxy surface. /v1/* is the sole proxy namespace.
	r.Handle("/v1/*", http.HandlerFunc(s.handleProxy))
	// Google's native Gemini API (Gemini CLI, google-genai SDKs).
	r.Handle("/v1beta/*", http.HandlerFunc(s.handleGeminiNative))
	r.Handle("/v1alpha/*", http.HandlerFunc(s.handleGeminiNative))

	// Single-page app and documentation site.
	r.NotFound(s.serveWebApp)
	return r
}

// resolvePrincipal attaches the caller identity from a session cookie, a user
// bearer token, or a service token, without rejecting anonymous requests
// (route guards do that).
//
// The three are mutually exclusive. A service token is identified by its
// prefix, so the two credential kinds are told apart before any database work
// and a user-token lookup is never attempted with a service credential.
func (s *Server) resolvePrincipal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		started := time.Now()

		presented, hasCredential := "", false
		// Gemini CLI and the google-genai SDKs (GEMINI_API_KEY) send the
		// key as x-goog-api-key, REST samples as ?key=. Both are removed
		// from the request whatever else is presented.
		gemKey := ""
		if isGeminiNativePath(r.URL.Path) {
			gemKey = geminiKey(r)
		}
		if header := r.Header.Get("Authorization"); strings.HasPrefix(header, "Bearer ") {
			presented, hasCredential = strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")), true
		} else if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" && isAnthropicNativeRoute(r.URL.Path) {
			// Anthropic SDKs and Claude Code (ANTHROPIC_API_KEY) send the
			// key as x-api-key. Accept it on the Anthropic-shaped routes
			// only, resolved exactly like a bearer token, and drop it so
			// the Janus credential is never relayed to a provider.
			presented, hasCredential = key, true
			r.Header.Del("X-Api-Key")
		} else if gemKey != "" {
			presented, hasCredential = gemKey, true
		}
		if hasCredential {
			if strings.HasPrefix(presented, store.ServiceTokenPrefix) {
				svc, err := s.resolveServiceToken(ctx, presented)
				switch {
				case err != nil:
					// Surface credential failures immediately on the proxy
					// surface, exactly as user tokens do, so an unattended
					// integration gets a precise 401 it can log and alert on.
					if strings.HasPrefix(r.URL.Path, "/v1/") || isGeminiNativePath(r.URL.Path) {
						s.rejectCredential(w, r, err, started)
						return
					}
				default:
					ctx = context.WithValue(ctx, ctxServiceToken, svc)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			} else {
				token, user, err := s.resolveToken(ctx, presented)
				switch {
				case err != nil:
					// Surface credential failures immediately on the proxy surface so
					// clients see a precise 401 rather than a generic sign-in prompt.
					if strings.HasPrefix(r.URL.Path, "/v1/") || isGeminiNativePath(r.URL.Path) {
						s.rejectCredential(w, r, err, started)
						return
					}
				default:
					ctx = context.WithValue(ctx, ctxUser, user)
					ctx = context.WithValue(ctx, ctxToken, token)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}
		}

		if cookie, err := r.Cookie(auth.SessionCookie); err == nil && cookie.Value != "" {
			sctx := ctx
			if r.Header.Get(auth.ActivityHeader) == "background" {
				// The app polling by itself is not the person being active.
				sctx = auth.WithBackground(ctx)
			}
			session, err := s.Sessions.Get(sctx, cookie.Value)
			if err == nil {
				if user, err := s.Store.UserByID(ctx, session.UserID); err == nil {
					ctx = context.WithValue(ctx, ctxUser, user)
					ctx = context.WithValue(ctx, ctxSession, session)
				}
			} else {
				s.sessionEnded(r, err)
				if te := (*auth.TimeoutError)(nil); errors.As(err, &te) {
					w.Header().Set("X-Janus-Session-Ended", te.Reason)
				}
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// clientProbePath is the connectivity probe Claude Code sends to its base
// URL before it starts.
const clientProbePath = "/api/hello"

func handleClientProbe(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

// isAnthropicNativeRoute reports the routes an Anthropic client calls with
// its key in x-api-key: Messages, token counting and the model list.
func isAnthropicNativeRoute(path string) bool {
	switch strings.TrimSuffix(path, "/") {
	case "/v1/messages", "/v1/messages/count_tokens", "/v1/models":
		return true
	}
	return false
}

// rejectCredential answers a /v1 call whose presented credential did not
// resolve. No usage_event is written (there is no principal to charge), so
// the refusal is counted under janus_policy_rejections_total{code} and the
// gateway request metrics, the same series a missing credential feeds.
func (s *Server) rejectCredential(w http.ResponseWriter, r *http.Request, err error, started time.Time) {
	var apiErr *APIError
	if s.Metrics != nil && errors.As(err, &apiErr) {
		s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
		s.Metrics.ObserveGateway("/v1/*", "", "", r.Method, apiErr.Status(), time.Since(started))
	}
	WriteError(w, r, err)
}

// serviceTokenCacheKey namespaces service credentials inside the shared token
// cache so a service digest can never collide with a user digest entry.
func serviceTokenCacheKey(digest string) string { return "svc|" + digest }

// resolveServiceToken validates a presented service credential, using the same
// short-lived cache the user-token path uses so the proxy hot path stays off
// the database.
//
// Revocation and expiry are re-checked on every call, including on cache
// hits: a cached entry must not keep a revoked (on another replica) or
// expired credential alive for the remainder of the TTL.
func (s *Server) resolveServiceToken(ctx context.Context, presented string) (*store.ServiceToken, error) {
	if presented == "" {
		return nil, ErrTokenInvalid("")
	}
	digest := store.HashToken(presented)
	key := serviceTokenCacheKey(digest)
	if cached, ok := s.tokenCache.Load(key); ok {
		entry := cached.(cachedServiceToken)
		if time.Since(entry.cachedAt) < tokenCacheTTL {
			s.Metrics.TokenCacheHits.Inc()
			// Revocation and an expiry change must be immediate on every
			// replica, as for user tokens: the cache only saves the digest
			// lookup, the row itself is re-read on each use.
			current, err := s.Store.ServiceTokenByID(ctx, entry.token.ID)
			if err != nil || current.Revoked() {
				s.tokenCache.Delete(key)
				return nil, ErrTokenInvalid("This service token is no longer active.")
			}
			if current.Expired(time.Now().UTC()) {
				return nil, ErrServiceTokenExpired(current.ExpiresAt)
			}
			return current, nil
		}
		s.tokenCache.Delete(key)
	}
	s.Metrics.TokenCacheMisses.Inc()

	svc, err := s.Store.ServiceTokenByDigest(ctx, digest)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrTokenInvalid("")
	}
	if err != nil {
		return nil, err
	}
	if svc.Revoked() {
		return nil, ErrTokenInvalid("This service token has been revoked. Ask a Janus administrator to issue a replacement.")
	}
	if svc.Expired(time.Now().UTC()) {
		return nil, ErrServiceTokenExpired(svc.ExpiresAt)
	}
	s.tokenCache.Store(key, cachedServiceToken{token: svc, cachedAt: time.Now()})
	if !s.shouldTouch("svc|" + svc.ID) {
		return svc, nil
	}
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.Store.TouchServiceToken(bg, svc.ID); err != nil {
			s.Logger.Warn("record service token last use", "error", err.Error())
		}
	}()
	return svc, nil
}

// resolveToken validates a presented credential, using a short-lived cache to
// keep the proxy hot path off the database.
func (s *Server) resolveToken(ctx context.Context, presented string) (*store.Token, *store.User, error) {
	if presented == "" {
		return nil, nil, ErrTokenInvalid("")
	}
	digest := store.HashToken(presented)
	if cached, ok := s.tokenCache.Load(digest); ok {
		entry := cached.(cachedToken)
		if time.Since(entry.cachedAt) < tokenCacheTTL {
			s.Metrics.TokenCacheHits.Inc()
			// Revocation and SCIM deactivation must be immediate on every replica.
			currentToken, err := s.Store.TokenByID(ctx, entry.token.ID)
			if err != nil || currentToken.Revoked() {
				return nil, nil, ErrTokenInvalid("This API token is no longer active.")
			}
			currentUser, err := s.Store.UserByID(ctx, entry.user.ID)
			if err != nil {
				return nil, nil, ErrTokenInvalid("")
			}
			if !currentUser.IsActive {
				return nil, nil, ErrUserDisabled()
			}
			return currentToken, currentUser, nil
		}
		s.tokenCache.Delete(digest)
	}
	s.Metrics.TokenCacheMisses.Inc()

	token, err := s.Store.TokenByDigest(ctx, digest)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, ErrTokenInvalid("")
	}
	if err != nil {
		return nil, nil, err
	}
	if token.Revoked() {
		return nil, nil, ErrTokenInvalid("This API token has been revoked. Generate a new one from the Janus tokens page.")
	}
	user, err := s.Store.UserByID(ctx, token.UserID)
	if err != nil {
		return nil, nil, ErrTokenInvalid("")
	}
	if !user.IsActive {
		return nil, nil, ErrUserDisabled()
	}
	s.tokenCache.Store(digest, cachedToken{token: token, user: user, cachedAt: time.Now()})
	if !s.shouldTouch("tok|" + token.ID) {
		return token, user, nil
	}
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.Store.TouchToken(bg, token.ID); err != nil {
			s.Logger.Warn("record token last use", "error", err.Error())
		}
	}()
	return token, user, nil
}

// touchInterval bounds last_used_at writes per credential per replica. When a
// cached credential expires, every in-flight request on the replica misses at
// once; without this each one queued an UPDATE on the same row.
const touchInterval = 30 * time.Second

// shouldTouch reports whether this replica should record last use for key now.
func (s *Server) shouldTouch(key string) bool {
	now := time.Now()
	if v, ok := s.touched.Load(key); ok && now.Sub(v.(time.Time)) < touchInterval {
		return false
	}
	prev, loaded := s.touched.Swap(key, now)
	return !loaded || now.Sub(prev.(time.Time)) >= touchInterval
}

// Drain blocks until every tracked post-response writer (usage events, quota
// ledger updates) has finished, or the context expires. Running classifier
// benchmarks are stopped first (and recorded as failed). main.go calls it after
// httpServer.Shutdown so the final requests before a SIGTERM are never lost
// from metering.
func (s *Server) Drain(ctx context.Context) error {
	s.stopBenchmarks()
	done := make(chan struct{})
	go func() {
		s.pending.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// InvalidateTokenCache drops cached credentials so a revocation takes effect at
// once rather than after the cache TTL.
func (s *Server) InvalidateTokenCache() {
	s.tokenCache.Range(func(k, _ any) bool {
		s.tokenCache.Delete(k)
		return true
	})
}

// --- Operational handlers ----------------------------------------------------

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleReadyz is the Kubernetes readiness probe. It answers 200 only
// when every dependency the replica needs to serve traffic is usable, and 503
// otherwise, with a per-dependency `checks` map explaining which one failed.
//
// Three checks run, each bounded by a shared 3 s deadline so a slow dependency
// cannot stall the kubelet:
//
//   - database: a single Store.Ping. Deliberately not retried or cached — the
//     database is local to the deployment and a failed ping is a real signal.
//   - identity_provider: in dev-auth mode always ok ("local evaluation
//     sign-in"); otherwise OIDC.Healthy, whose verdict is cached and tolerant
//     of transient faults. One failed discovery probe is retried immediately
//     and never flips the replica unready; only consecutive failed probe
//     rounds report "unreachable". A genuine outage therefore turns this
//     endpoint to 503 within the bounded window documented on
//     auth.HealthCheckOptions (≈40 s from the IdP going down with the
//     defaults, ≈8 s after the first probe that observes it), and a
//     recovered IdP clears the 503 within the shorter unhealthy re-check
//     interval (≈5 s) rather than the 30 s healthy cache TTL. Every failed
//     probe is logged at WARN with the discovery URL and error.
//
// /auth/health consumes the same OIDC.Healthy verdict, so the two never
// disagree about the identity provider.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	checks := map[string]any{}
	ready := true

	// Database: single-shot, uncached (see the doc comment above).
	if err := s.Store.Ping(ctx); err != nil {
		checks["database"] = map[string]any{"ok": false, "detail": "unreachable"}
		ready = false
	} else {
		checks["database"] = map[string]any{"ok": true}
	}
	if s.Config.DevAuth() {
		checks["identity_provider"] = map[string]any{"ok": true, "detail": "local evaluation sign-in"}
	} else if s.OIDC == nil {
		// No IdP is a supported shape since local accounts exist: people
		// sign in with email + password (or first-run setup). Not a
		// readiness failure — the database check above already covers
		// whether that path can work.
		checks["identity_provider"] = map[string]any{"ok": true, "detail": "local accounts"}
	} else if !s.OIDC.Healthy(ctx) {
		// a replica whose IdP is unreachable cannot sign users in and
		// must be rotated out rather than serve failing logins.
		checks["identity_provider"] = map[string]any{"ok": false, "detail": "unreachable"}
		ready = false
	} else {
		checks["identity_provider"] = map[string]any{"ok": true}
	}

	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	WriteJSON(w, status, map[string]any{"ready": ready, "checks": checks})
}

func (s *Server) handlePublicConfig(w http.ResponseWriter, r *http.Request) {
	flags, err := s.Store.FeatureFlags(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"public_url":     s.Config.PublicURL,
		"version":        s.Config.BuildVersion,
		"build":          s.Config.BuildSHA,
		"dev_auth":       s.Config.DevAuth(),
		"edition":        fipsmode.Edition(),
		"feature_flags":  flags,
		"provider_label": s.providerLabel(),
	})
}

func (s *Server) providerLabel() string {
	if s.Config.DevAuth() {
		return "Local evaluation sign-in"
	}
	if s.OIDC != nil {
		if issuer := s.OIDC.Metadata().Issuer; issuer != "" {
			return issuer
		}
	}
	return s.Config.OIDCProviderURL
}

// --- helpers ----------------------------------------------------------------

func decodeJSON(r *http.Request, dst any) error {
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20)) }()
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return ErrInvalidRequest("The request body is not valid JSON: " + err.Error())
	}
	return nil
}

func queryInt(r *http.Request, key string, def int) int {
	if v := r.URL.Query().Get(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// rangeBounds resolves the ?range= / ?start= / ?end= trio used by every
// dashboard endpoint into concrete UTC bounds.
func rangeBounds(r *http.Request) (start, end time.Time, label string) {
	now := time.Now().UTC()
	end = now
	label = r.URL.Query().Get("range")
	switch label {
	case "week":
		start = now.AddDate(0, 0, -7)
	case "month":
		start = now.AddDate(0, -1, 0)
	case "quarter":
		start = now.AddDate(0, -3, 0)
	case "custom":
		if v := r.URL.Query().Get("start"); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				start = t.UTC()
			}
		}
		if v := r.URL.Query().Get("end"); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				end = t.UTC()
			}
		}
		if start.IsZero() {
			start = now.AddDate(0, 0, -7)
		}
	default:
		label = "day"
		start = now.AddDate(0, 0, -1)
	}
	return start, end, label
}
