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
	"net/url"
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
	"github.com/torvanis/janus/internal/inflight"
	"github.com/torvanis/janus/internal/license"
	"github.com/torvanis/janus/internal/listenertls"
	"github.com/torvanis/janus/internal/pricecatalog"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/reportdelivery"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
	"github.com/torvanis/janus/internal/troubleshoot"
	"github.com/torvanis/janus/internal/updates"
	"github.com/torvanis/janus/internal/voice"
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
	tokenCache    sync.Map // digest -> cachedToken
	// principals remembers each credential's group and team context for
	// database outages (principal_cache.go).
	principals  principalCache
	touched     sync.Map    // credential id -> time.Time of the last last_used_at write
	configCache configCache // hot-path configuration reads (see cache.go)
	// perfCache holds the read-time model performance rollups (60s TTL), and
	// activityCache the catalog's 7-day averages (modelActivityCacheTTL).
	perfCache     configCache
	activityCache configCache
	router        http.Handler

	// pending tracks post-response background writers (usage events, quota
	// ledger updates) so shutdown can drain them after the HTTP listener has
	// finished its own in-flight handlers. Without this a SIGTERM landing
	// between the response and the async insert silently loses the event.
	pending inflight.Group
	// chatFinal overrides how a reply's final writes are made (tests).
	chatFinal chatFinalWrites
	// streamCut is closed by CutStreams (streamCutSignal creates it).
	streamCut     chan struct{}
	streamCutInit sync.Once
	streamCutOnce sync.Once
	// benchRuns are this replica's running classifier benchmarks; Drain
	// stops them so shutdown is not held for their ten-minute limit.
	benchRuns benchmarkRuns

	// Performance is the startup performance-mode decision; batcher is its
	// usage writer (nil in normal mode). See performance_mode.go.
	Performance PerformanceMode
	batcher     *usageBatcher

	// Nodes enforces the license node limit on this replica (nil: never
	// refuses). The instance heartbeat feeds it; /readyz and nodeLimitGuard
	// read it.
	Nodes *license.NodeGate

	// draining is set once on SIGTERM (BeginDrain): /readyz answers 503 so
	// the replica leaves the load balancer while it keeps serving, and
	// responses ask clients to close their keep-alive connections.
	draining atomic.Bool
	// idpDegraded remembers the last identity-provider verdict /readyz saw,
	// so the degraded/recovered log lines fire once per transition rather
	// than on every kubelet probe.
	idpDegraded atomic.Bool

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
	// voice are this replica's real-time voice calls (voice.go).
	voice voiceRuntime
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
	// verifiedAt is the last time the database confirmed this token and
	// its user as active (see tokenStaleGrace).
	verifiedAt time.Time
}

// cachedServiceToken is the service-credential counterpart of cachedToken.
// It carries no user because a service token has no owning principal.
type cachedServiceToken struct {
	token      *store.ServiceToken
	cachedAt   time.Time
	verifiedAt time.Time
}

// tokenStaleGrace bounds how long a cached credential may still be honored
// when the database cannot be read (a PostgreSQL switchover or failover),
// counted from the last time the database confirmed it (every successful
// re-read, including the one on each cache hit). It is shorter than
// tokenCacheTTL, so riding out an outage never keeps a credential alive
// longer than a cache entry already could; past it, the request gets a
// retryable 503 (never a 401). A credential this replica saw revoked or
// disabled is dropped from the cache at once, and a database answer of "not
// found" is never overridden by a stale entry.
const tokenStaleGrace = 30 * time.Second

// tokenCacheTTL is how long an unused cache entry (digest -> token) lives.
// Every cache hit re-reads the token row (and the user) by id, so revocation
// and deactivation are seen on the next request on every replica, and a
// successful re-read renews the entry: only an entry idle for the whole TTL
// is reloaded by digest. An expired entry is not dropped before that reload
// has an answer, so an unreachable database at expiry falls back to the
// entry within tokenStaleGrace of its last confirmation, as on a cache hit.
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
		s.activityCache.ttl = modelActivityCacheTTL
		s.WireDiscovery()
		s.router = s.buildRouter()
	}
	return s.router
}

func (s *Server) buildRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(s.drainConnections)
	r.Use(RequestContext())
	r.Use(Recoverer())
	cspMode := CSPReportOnly
	if s.Config != nil && s.Config.ContentSecurityPolicy != "" {
		cspMode = s.Config.ContentSecurityPolicy
	}
	r.Use(SecurityHeaders(s.Config != nil && s.Config.CookieSecure, cspMode, s.WebAssets))
	r.Use(AccessLog(s.Logger))
	r.Use(s.nodeLimitGuard)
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
			s.mountVoiceAdminRoutes(ar)
			s.mountReportOpsAdminRoutes(ar)
		})
	})

	// Decision APIs (OpenAI Decisions and System One dialects), served
	// before the generic proxy so they get their own pipeline.
	s.mountDecisionRoutes(r)

	// Generated files Janus keeps (media_files.go): the owner's key or a
	// signed link.
	r.Get("/v1/media/{id}", s.handleMediaFile)
	// Real-time voice, over WebSockets (voice.go).
	r.Get("/v1/realtime", s.handleVoice(voice.OpenAIRealtime))
	r.Get("/v1/live/sessions", s.handleVoice(voice.OpenAILive))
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
		if key, ok := bearerCredential(r); ok {
			presented, hasCredential = key, true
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
					// integration gets a precise 401 it can log and alert on
					// (or a retryable 503 when the database is unreachable).
					if strings.HasPrefix(r.URL.Path, "/v1/") || isGeminiNativePath(r.URL.Path) {
						s.rejectCredential(w, r, err, started)
						return
					}
					ctx = withAuthUnavailable(ctx, err)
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
					ctx = withAuthUnavailable(ctx, err)
				default:
					ctx = context.WithValue(ctx, ctxUser, user)
					noteAccessUser(ctx, user.ID)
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
			switch {
			case err == nil:
				user, uerr := s.sessionUser(ctx, session)
				switch {
				case uerr == nil:
					if session.PasswordChangeRequired() && !allowedBeforePasswordChange(r) {
						WriteError(w, r, errPasswordChangeRequired())
						return
					}
					ctx = context.WithValue(ctx, ctxUser, user)
					noteAccessUser(ctx, user.ID)
					ctx = context.WithValue(ctx, ctxSession, session)
				case !errors.Is(uerr, store.ErrNotFound):
					// The session is fine; the database is not. Route
					// guards answer 503 instead of "you are not signed in",
					// so the app does not drop the person to the sign-in
					// page during a database switchover.
					ctx = withAuthUnavailable(ctx, s.authBackendError(uerr))
				}
			case errors.Is(err, auth.ErrNoSession):
				s.sessionEnded(r, err)
				if te := (*auth.TimeoutError)(nil); errors.As(err, &te) {
					w.Header().Set("X-Janus-Session-Ended", te.Reason)
				}
			default:
				// The session store could not be read (database error):
				// the session may be perfectly valid.
				ctx = withAuthUnavailable(ctx, s.authBackendError(err))
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sessionUser is the signed-in user: the row the session check just read,
// else a read of its own.
func (s *Server) sessionUser(ctx context.Context, session *auth.Session) (*store.User, error) {
	if session.User != nil {
		return session.User, nil
	}
	return s.Store.UserByID(ctx, session.UserID)
}

// bearerCredential returns the credential of an Authorization: Bearer header.
// The scheme name is case-insensitive (RFC 9110, 11.1).
func bearerCredential(r *http.Request) (string, bool) {
	scheme, credential, found := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.TrimSpace(credential), found && strings.EqualFold(scheme, "Bearer")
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
//
// A credential that could not be checked because the database is unreachable
// is not a policy decision: it is answered with ErrAuthUnavailable (503) and
// counted in the gateway request metrics only.
func (s *Server) rejectCredential(w http.ResponseWriter, r *http.Request, err error, started time.Time) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		// Defensive: every credential path maps its errors to an APIError;
		// anything else is a backend failure, never a 401.
		apiErr = s.authBackendError(err)
		err = apiErr
	}
	if s.Metrics != nil {
		if apiErr.Status() != http.StatusServiceUnavailable {
			s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
		}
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
//
// Only a credential the database reports as unknown, revoked or expired is
// refused with a 401. A database error is ErrAuthUnavailable (a retryable
// 503), or the cached entry within tokenStaleGrace of its last confirmation.
func (s *Server) resolveServiceToken(ctx context.Context, presented string) (*store.ServiceToken, error) {
	if presented == "" {
		return nil, ErrTokenInvalid("")
	}
	digest := store.HashToken(presented)
	key := serviceTokenCacheKey(digest)
	var expired *cachedServiceToken
	if cached, ok := s.tokenCache.Load(key); ok {
		entry := cached.(cachedServiceToken)
		if time.Since(entry.cachedAt) < tokenCacheTTL {
			s.Metrics.TokenCacheHits.Inc()
			// Revocation and an expiry change must be immediate on every
			// replica, as for user tokens: the cache only saves the digest
			// lookup, the row itself is re-read on each use.
			current, err := s.Store.ServiceTokenByID(ctx, entry.token.ID)
			switch {
			case errors.Is(err, store.ErrNotFound):
				s.tokenCache.Delete(key)
				return nil, ErrTokenInvalid("This service token is no longer active.")
			case err != nil:
				if s.staleCredentialUsable(entry.verifiedAt) && !entry.token.Expired(time.Now().UTC()) {
					s.logStaleCredential("service_token_id", entry.token.ID, err)
					return entry.token, nil
				}
				return nil, s.authBackendError(err)
			case current.Revoked():
				s.tokenCache.Delete(key)
				return nil, ErrTokenInvalid("This service token is no longer active.")
			}
			if current.Expired(time.Now().UTC()) {
				return nil, ErrServiceTokenExpired(current.ExpiresAt)
			}
			// The row was just re-read: the entry is confirmed as of now,
			// so an entry in active use never reaches tokenCacheTTL.
			now := time.Now()
			s.tokenCache.Store(key, cachedServiceToken{token: current, cachedAt: now, verifiedAt: now})
			s.recordServiceTokenUse(ctx, current.ID)
			return current, nil
		}
		// Expired: reload by digest below. The entry is kept (not deleted)
		// until the database answers, so a reload that fails because the
		// database is unreachable can still honor it within tokenStaleGrace
		// of its last confirmation.
		expired = &entry
	}
	s.Metrics.TokenCacheMisses.Inc()

	svc, err := s.Store.ServiceTokenByDigest(ctx, digest)
	if errors.Is(err, store.ErrNotFound) {
		s.tokenCache.Delete(key)
		return nil, ErrTokenInvalid("")
	}
	if err != nil {
		if expired != nil && store.IsUnavailableError(err) && s.staleCredentialUsable(expired.verifiedAt) && !expired.token.Expired(time.Now().UTC()) {
			s.logStaleCredential("service_token_id", expired.token.ID, err)
			return expired.token, nil
		}
		return nil, s.authBackendError(err)
	}
	if svc.Revoked() {
		s.tokenCache.Delete(key)
		return nil, ErrTokenInvalid("This service token has been revoked. Ask a Janus administrator to issue a replacement.")
	}
	if svc.Expired(time.Now().UTC()) {
		s.tokenCache.Delete(key)
		return nil, ErrServiceTokenExpired(svc.ExpiresAt)
	}
	now := time.Now()
	s.tokenCache.Store(key, cachedServiceToken{token: svc, cachedAt: now, verifiedAt: now})
	s.recordServiceTokenUse(ctx, svc.ID)
	return svc, nil
}

// resolveToken validates a presented credential, using a short-lived cache to
// keep the proxy hot path off the database.
//
// Only a token the database reports as unknown or revoked is a 401 (and a
// deactivated owner a 403). A database error is ErrAuthUnavailable (a
// retryable 503), or the cached entry within tokenStaleGrace of its last
// confirmation, so a PostgreSQL switchover does not tell clients that their
// valid token "is no longer active".
func (s *Server) resolveToken(ctx context.Context, presented string) (*store.Token, *store.User, error) {
	if presented == "" {
		return nil, nil, ErrTokenInvalid("")
	}
	digest := store.HashToken(presented)
	var expired *cachedToken
	if cached, ok := s.tokenCache.Load(digest); ok {
		entry := cached.(cachedToken)
		if time.Since(entry.cachedAt) < tokenCacheTTL {
			s.Metrics.TokenCacheHits.Inc()
			// Revocation and SCIM deactivation must be immediate on every replica.
			currentToken, err := s.Store.TokenByID(ctx, entry.token.ID)
			switch {
			case errors.Is(err, store.ErrNotFound):
				s.tokenCache.Delete(digest)
				return nil, nil, ErrTokenInvalid("This API token is no longer active.")
			case err != nil:
				return s.staleToken(entry, err)
			case currentToken.Revoked():
				s.tokenCache.Delete(digest)
				return nil, nil, ErrTokenInvalid("This API token is no longer active.")
			}
			currentUser, err := s.Store.UserByID(ctx, entry.user.ID)
			switch {
			case errors.Is(err, store.ErrNotFound):
				s.tokenCache.Delete(digest)
				return nil, nil, ErrTokenInvalid("")
			case err != nil:
				return s.staleToken(entry, err)
			case !currentUser.IsActive:
				s.tokenCache.Delete(digest)
				return nil, nil, ErrUserDisabled()
			}
			// Token and user were just re-read: the entry is confirmed as
			// of now, so an entry in active use never reaches
			// tokenCacheTTL and is always recently confirmed when an
			// outage starts.
			now := time.Now()
			s.tokenCache.Store(digest, cachedToken{token: currentToken, user: currentUser, cachedAt: now, verifiedAt: now})
			s.recordTokenUse(ctx, currentToken.ID)
			return currentToken, currentUser, nil
		}
		// Expired: reload by digest below. The entry is kept (not deleted)
		// until the database answers, so a reload that fails because the
		// database is unreachable can still honor it within tokenStaleGrace
		// of its last confirmation (staleToken).
		expired = &entry
	}
	s.Metrics.TokenCacheMisses.Inc()

	token, err := s.Store.TokenByDigest(ctx, digest)
	if errors.Is(err, store.ErrNotFound) {
		s.tokenCache.Delete(digest)
		return nil, nil, ErrTokenInvalid("")
	}
	if err != nil {
		return s.reloadFailed(expired, err)
	}
	if token.Revoked() {
		s.tokenCache.Delete(digest)
		return nil, nil, ErrTokenInvalid("This API token has been revoked. Generate a new one from the Janus tokens page.")
	}
	user, err := s.Store.UserByID(ctx, token.UserID)
	if errors.Is(err, store.ErrNotFound) {
		s.tokenCache.Delete(digest)
		return nil, nil, ErrTokenInvalid("")
	}
	if err != nil {
		if expired != nil && expired.token.ID != token.ID {
			expired = nil
		}
		return s.reloadFailed(expired, err)
	}
	if !user.IsActive {
		s.tokenCache.Delete(digest)
		return nil, nil, ErrUserDisabled()
	}
	now := time.Now()
	s.tokenCache.Store(digest, cachedToken{token: token, user: user, cachedAt: now, verifiedAt: now})
	s.recordTokenUse(ctx, token.ID)
	return token, user, nil
}

// recordTokenUse writes a key's last use in the background, at most once per
// touchInterval: a key in constant use is never looked up again by digest, so
// both the cached and the uncached path call it.
func (s *Server) recordTokenUse(ctx context.Context, id string) {
	if !s.shouldTouch("tok|" + id) {
		return
	}
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.Store.TouchToken(bg, id); err != nil {
			s.Logger.Warn("record token last use", "error", err.Error())
		}
	}()
}

// recordServiceTokenUse is recordTokenUse for a service token.
func (s *Server) recordServiceTokenUse(ctx context.Context, id string) {
	if !s.shouldTouch("svc|" + id) {
		return
	}
	go func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.Store.TouchServiceToken(bg, id); err != nil {
			s.Logger.Warn("record service token last use", "error", err.Error())
		}
	}()
}

// staleToken answers a cache hit whose re-read failed on a database error:
// the cached token and user if the database confirmed them within
// tokenStaleGrace, ErrAuthUnavailable otherwise. The entry stays cached, so
// the next request re-checks as soon as the database answers again.
func (s *Server) staleToken(entry cachedToken, err error) (*store.Token, *store.User, error) {
	if s.staleCredentialUsable(entry.verifiedAt) {
		s.logStaleCredential("token_id", entry.token.ID, err)
		return entry.token, entry.user, nil
	}
	return nil, nil, s.authBackendError(err)
}

// reloadFailed answers a cache-miss reload that failed on a database error.
// When the reload replaced an expired entry and the database is unreachable
// (store.IsUnavailableError), the expired entry is honored by the same rule
// as a cache hit (staleToken: within tokenStaleGrace of its last
// confirmation). Without an expired entry, or for any other error, it is
// ErrAuthUnavailable. A database that answered (not found, revoked,
// disabled) never reaches this.
func (s *Server) reloadFailed(expired *cachedToken, err error) (*store.Token, *store.User, error) {
	if expired != nil && store.IsUnavailableError(err) {
		return s.staleToken(*expired, err)
	}
	return nil, nil, s.authBackendError(err)
}

// staleCredentialUsable reports whether a cached credential last confirmed
// at verifiedAt may still be honored while the database cannot be read.
func (s *Server) staleCredentialUsable(verifiedAt time.Time) bool {
	return !verifiedAt.IsZero() && time.Since(verifiedAt) < tokenStaleGrace
}

func (s *Server) logStaleCredential(idKey, id string, err error) {
	if s.Logger != nil {
		s.Logger.Warn("database unreachable; honoring recently verified cached credential",
			idKey, id, "error", err.Error())
	}
}

// authBackendError turns a database error met while checking a credential
// into ErrAuthUnavailable (503 + Retry-After), logging the cause. It never
// returns a 401: a lookup that failed says nothing about the credential.
func (s *Server) authBackendError(err error) *APIError {
	if s.Logger != nil {
		s.Logger.Warn("credential check failed: database unavailable", "error", err.Error())
	}
	return ErrAuthUnavailable()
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
	return s.pending.Wait(ctx)
}

// CutStreams ends every proxied stream still being relayed, and every one
// that starts later. main.go calls it when the shutdown grace period ran out
// with streams still open (http.Server.Shutdown does not stop running
// handlers; the process exiting would). Each stream sends the client an
// in-band error and records its usage event with the tokens relayed so far;
// Drain then waits for those writes. Idempotent.
func (s *Server) CutStreams() {
	ch := s.streamCutSignal()
	s.streamCutOnce.Do(func() { close(ch) })
}

// streamCutSignal is closed by CutStreams.
func (s *Server) streamCutSignal() chan struct{} {
	s.streamCutInit.Do(func() { s.streamCut = make(chan struct{}) })
	return s.streamCut
}

// BeginDrain marks this replica as shutting down. From now on /readyz answers
// 503 (liveness /healthz is unaffected, so the kubelet does not restart the
// pod) and every response carries "Connection: close", while requests are
// otherwise served normally. main.go calls it on SIGTERM and then waits
// JANUS_SHUTDOWN_DELAY before closing the listener, which gives Kubernetes
// time to take the pod out of its endpoints before the port goes away.
// Idempotent; there is no way back.
func (s *Server) BeginDrain() {
	s.draining.Store(true)
}

// Draining reports whether BeginDrain has been called.
func (s *Server) Draining() bool {
	return s.draining.Load()
}

// drainConnections asks keep-alive clients to reconnect once the replica is
// draining: HTTP/1.1 closes the connection after the response and HTTP/2
// sends GOAWAY. A client pinned to this pod (kube-proxy balances per
// connection) then opens a new connection, which lands on a ready replica,
// instead of reusing one that Shutdown is about to close under it.
func (s *Server) drainConnections(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}

// InvalidateTokenCache drops cached credentials so a revocation takes effect at
// once rather than after the cache TTL.
func (s *Server) InvalidateTokenCache() {
	s.principals.clear()
	s.tokenCache.Range(func(k, _ any) bool {
		s.tokenCache.Delete(k)
		return true
	})
}

// --- Operational handlers ----------------------------------------------------

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleReadyz is the Kubernetes readiness probe. It answers 503 only
// when this replica cannot serve traffic — its database is unreachable or it
// is draining — and 200 otherwise, with a per-dependency `checks` map and a
// top-level `degraded` flag.
//
// Checks run under a shared 3 s deadline so a slow dependency cannot stall
// the kubelet:
//
//   - database: a single Store.Ping. Deliberately not retried or cached — the
//     database is local to the deployment and a failed ping is a real signal.
//     Unreachable means not ready (503).
//   - identity_provider: in dev-auth mode always ok ("local evaluation
//     sign-in"), with no IdP configured always ok ("local accounts");
//     otherwise OIDC.Healthy, whose verdict is cached and tolerant of
//     transient faults (see auth.HealthCheckOptions). An unreachable IdP
//     marks the replica degraded, never unready: see the comment in the
//     handler body for why.
//
// /auth/health consumes the same OIDC.Healthy verdict and still answers 503
// during an IdP outage, so the sign-in page keeps reporting sign-in as
// unavailable while API traffic continues.
//
// Once the replica is draining (BeginDrain, on SIGTERM) the endpoint answers
// 503 with "draining": true without running any check.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	// A draining replica is unready whatever its dependencies say, and the
	// answer must be immediate: it is what takes the pod out of the
	// Service endpoints during JANUS_SHUTDOWN_DELAY.
	if s.draining.Load() {
		WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ready":    false,
			"draining": true,
			"checks":   map[string]any{"shutdown": map[string]any{"ok": false, "detail": "draining"}},
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	checks := map[string]any{}
	ready := true
	degraded := false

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
		// An unreachable IdP degrades the replica but does not make
		// it unready. The IdP is shared by every replica, so failing
		// readiness on it would pull ALL replicas out of the Service at
		// once and take down API-token and existing-session traffic that
		// never touches the IdP. Only new sign-ins need it, and those
		// already report the outage themselves: /auth/health answers 503
		// and the login page says sign-in is unavailable.
		checks["identity_provider"] = map[string]any{"ok": false, "detail": "unreachable", "degraded": true}
		degraded = true
		s.noteIdPReadiness(r.Context(), false)
	} else {
		checks["identity_provider"] = map[string]any{"ok": true}
		s.noteIdPReadiness(r.Context(), true)
	}

	// License node limit: a replica outside the licensed node count is
	// ready during the surge allowance (a rolling update) and unready once
	// it refuses traffic, so the Service stops sending it requests.
	out := map[string]any{}
	if ns := s.Nodes.Status(); s.Nodes != nil && ns.Limit > 0 {
		switch {
		case ns.Refusing:
			checks["license_nodes"] = map[string]any{"ok": false, "detail": ns.Message}
			ready = false
			out["reason"] = "license_node_limit"
			out["message"] = ns.Message
		case !ns.Licensed:
			checks["license_nodes"] = map[string]any{"ok": true, "detail": ns.Message, "surge": true}
		default:
			checks["license_nodes"] = map[string]any{"ok": true}
		}
	}

	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	out["ready"], out["degraded"], out["checks"] = ready, degraded, checks
	WriteJSON(w, status, out)
}

// noteIdPReadiness logs the identity-provider verdict /readyz acts on, once
// per transition: a WARN when the IdP becomes unreachable and an INFO when it
// answers again. Readiness is probed every few seconds, so logging on every
// probe would flood the pod log.
func (s *Server) noteIdPReadiness(ctx context.Context, healthy bool) {
	if healthy {
		if s.idpDegraded.CompareAndSwap(true, false) && s.Logger != nil {
			s.Logger.InfoContext(ctx, "identity provider reachable again; sign-in available, replica no longer degraded",
				"issuer_host", s.idpIssuerHost())
		}
		return
	}
	if s.idpDegraded.CompareAndSwap(false, true) && s.Logger != nil {
		s.Logger.WarnContext(ctx, "identity provider unreachable; replica stays ready (degraded): sign-in unavailable, API tokens and existing sessions keep working",
			"issuer_host", s.idpIssuerHost())
	}
}

// idpIssuerHost is the configured issuer's host, for log lines (never the
// full URL, which may carry a tenant path or query).
func (s *Server) idpIssuerHost() string {
	if s.OIDC == nil {
		return ""
	}
	issuer := s.OIDC.Metadata().Issuer
	if issuer == "" {
		issuer = s.Config.OIDCProviderURL // down since this replica started
	}
	if u, err := url.Parse(issuer); err == nil && u.Host != "" {
		return u.Host
	}
	return ""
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
		start = now.AddDate(0, 0, -30)
	case "quarter":
		start = now.AddDate(0, 0, -90)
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
