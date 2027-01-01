package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/torvanis/janus/internal/safehttp"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Identity is the normalized result of a successful sign-in.
type Identity struct {
	Subject       string
	Email         string
	EmailVerified bool
	// EmailRefuted: the provider says the address is not verified, as opposed
	// to saying nothing about it.
	EmailRefuted bool
	// Provider is the slug of the added sign-in provider the person came
	// through, or "ldap"; empty for the main provider and Janus accounts.
	Provider string
	// DN is the directory entry's distinguished name (LDAP only): directory
	// sync may know the person by it.
	DN     string
	Name   string
	Groups []string
	// GroupsUnknown: this way of signing in says nothing about groups (a
	// password, a smart card), or the provider could not be asked. An empty
	// Groups then does not mean "in no groups": what the person's identity
	// provider last said stays.
	GroupsUnknown bool
}

// ProviderMetadata is the subset of the OIDC discovery document Janus uses.
type ProviderMetadata struct {
	Issuer        string `json:"issuer"`
	AuthURL       string `json:"authorization_endpoint"`
	TokenURL      string `json:"token_endpoint"`
	JWKSURL       string `json:"jwks_uri"`
	UserInfoURL   string `json:"userinfo_endpoint"`
	EndSessionURL string `json:"end_session_endpoint"`
}

// ClaimMapping tells the adapter which claims carry which fields.
type ClaimMapping struct {
	Email  string
	Name   string
	Groups string
}

// OIDCConfig configures the generic OIDC adapter.
type OIDCConfig struct {
	ProviderURL  string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	Scopes       []string
	Claims       ClaimMapping
}

// AuthState is one in-flight sign-in: everything the callback needs to finish
// the exchange, keyed by the single-use state value.
type AuthState struct {
	State       string
	Verifier    string
	Nonce       string
	RedirectTo  string
	RedirectURI string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// ErrStateNotFound indicates an expired, replayed, or unknown state value.
var ErrStateNotFound = fmt.Errorf("the sign-in request has expired or was already used; start again from the sign-in page")

// StateStore persists in-flight sign-ins. The database-backed implementation
// (NewDBOIDCStateStore) is the production one: it lets the OIDC callback land
// on any replica. The in-memory implementation backs tests and single-replica
// evaluation deployments.
type StateStore interface {
	Save(ctx context.Context, st *AuthState) error
	// Consume removes and returns the state atomically; a second call with the
	// same value must return ErrStateNotFound (single-use).
	Consume(ctx context.Context, state string) (*AuthState, error)
}

// MemoryStateStore keeps pending sign-ins in process memory.
type MemoryStateStore struct {
	mu      sync.Mutex
	pending map[string]*AuthState
	now     func() time.Time
}

// NewMemoryStateStore builds an in-process state store.
func NewMemoryStateStore() *MemoryStateStore {
	return &MemoryStateStore{pending: map[string]*AuthState{}, now: func() time.Time { return time.Now().UTC() }}
}

// Save records a pending sign-in and garbage-collects expired ones.
func (m *MemoryStateStore) Save(_ context.Context, st *AuthState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, v := range m.pending {
		if v.ExpiresAt.Before(now) {
			delete(m.pending, k)
		}
	}
	m.pending[st.State] = st
	return nil
}

// Consume removes and returns a pending sign-in.
func (m *MemoryStateStore) Consume(_ context.Context, state string) (*AuthState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.pending[state]
	if !ok {
		return nil, ErrStateNotFound
	}
	delete(m.pending, state) // state is single-use: a replay finds nothing
	if !st.ExpiresAt.After(m.now()) {
		return nil, ErrStateNotFound
	}
	return st, nil
}

// HealthCheckOptions tunes the IdP reachability check behind Healthy.
//
// The defaults (DefaultHealthCheckOptions) are chosen so that:
//
//   - one transient probe failure (a connection refused during an IdP pod
//     restart, a DNS blip, a dropped packet) never marks the IdP unhealthy:
//     a failed attempt is retried immediately within the same round, and the
//     cached verdict only turns unhealthy after FailureThreshold consecutive
//     failed rounds;
//   - a genuine, sustained outage is still reported within a bounded window.
//     From the moment the IdP stops answering, the worst case is the sum of
//     HealthyTTL (waiting out a healthy verdict), one failed round, and
//     (FailureThreshold-1) × (UnhealthyTTL plus one failed round), where a
//     round takes at most 2×ProbeTimeout+RetryDelay (and never more than the
//     caller's context allows — /readyz caps it at 3s). With the defaults
//     that is 30s + 3s + 5s + 3s ≈ 41s, and only ≈ 8s from the first probe
//     that observes the outage;
//   - recovery is noticed quickly: an unhealthy (or suspect) verdict is
//     re-probed after UnhealthyTTL, not pinned for the full HealthyTTL.
type HealthCheckOptions struct {
	// HealthyTTL is how long a healthy verdict is served from cache before
	// the provider is probed again.
	HealthyTTL time.Duration
	// UnhealthyTTL is how long an unhealthy verdict — or a healthy verdict
	// that has just seen a failed round — is served before re-probing. It is
	// deliberately much shorter than HealthyTTL so both outage confirmation
	// and recovery happen promptly.
	UnhealthyTTL time.Duration
	// FailureThreshold is the number of consecutive failed probe rounds
	// required before Healthy reports false. Must be at least 1.
	FailureThreshold int
	// ProbeTimeout bounds each individual HTTP attempt so a slow IdP cannot
	// stall the readiness endpoint.
	ProbeTimeout time.Duration
	// RetryDelay is the pause between the first failed attempt of a round and
	// its single in-round retry.
	RetryDelay time.Duration
}

// DefaultHealthCheckOptions returns the production tuning described on
// HealthCheckOptions.
func DefaultHealthCheckOptions() HealthCheckOptions {
	return HealthCheckOptions{
		HealthyTTL:       30 * time.Second,
		UnhealthyTTL:     5 * time.Second,
		FailureThreshold: 2,
		ProbeTimeout:     2 * time.Second,
		RetryDelay:       200 * time.Millisecond,
	}
}

// OIDCProvider implements Authorization Code + PKCE against any compliant IdP.
type OIDCProvider struct {
	cfg    OIDCConfig
	client *http.Client
	states StateStore

	// What discovery returned. jwks is nil until discovery has succeeded;
	// until then no sign-in can start or finish. Read through discovered.
	metaMu sync.RWMutex
	meta   ProviderMetadata
	jwks   *jwksCache
	// One discovery attempt at a time; callers that waited for a failed one
	// share its result instead of asking again.
	discoverMu  sync.Mutex
	discoverAt  time.Time
	discoverErr error

	nowFunc  func() time.Time
	stateTTL time.Duration
	logger   *slog.Logger

	// Cached IdP reachability. Readiness probes arrive at kubelet
	// frequency; the cache keeps them from hammering the provider while still
	// noticing an outage within the bounded window documented on
	// HealthCheckOptions. See Healthy for the state machine.
	healthMu        sync.Mutex
	healthOK        bool
	healthNextCheck time.Time // earliest time the cached verdict may be re-probed
	healthFailures  int       // consecutive failed probe rounds
	healthProbing   bool      // a probe round is in flight; callers reuse the cached verdict
	healthOpts      HealthCheckOptions
}

// ErrProviderUnavailable means the identity provider's settings could not be
// fetched, so no sign-in can start or be verified yet.
var ErrProviderUnavailable = errors.New("the identity provider is not responding")

// errProviderDocument is a discovery document that was read but cannot work,
// which is a wrong setting and not an outage.
var errProviderDocument = errors.New("unusable discovery document")

// NewOIDCProvider fetches the discovery document and prepares the adapter; it
// fails when that fails, with the exact URL.
func NewOIDCProvider(ctx context.Context, cfg OIDCConfig, client *http.Client) (*OIDCProvider, error) {
	p := newOIDCProvider(cfg, client)
	if err := p.discover(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// StartOIDCProvider is NewOIDCProvider for startup: when the provider does
// not answer, the adapter is returned all the same together with the reason
// (outage). It reports itself as unhealthy, refuses every sign-in with
// ErrProviderUnavailable, and works from the first discovery that succeeds:
// call KeepTrying. A setting that can never work is still an error.
func StartOIDCProvider(ctx context.Context, cfg OIDCConfig, client *http.Client) (p *OIDCProvider, outage, err error) {
	if u, perr := url.Parse(cfg.ProviderURL); perr != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, nil, fmt.Errorf("%q is not an http(s) URL", cfg.ProviderURL)
	}
	p = newOIDCProvider(cfg, client)
	if outage = p.discover(ctx); errors.Is(outage, errProviderDocument) {
		return nil, nil, outage
	}
	return p, outage, nil
}

func newOIDCProvider(cfg OIDCConfig, client *http.Client) *OIDCProvider {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: safehttp.CheckRedirect(nil)}
	}
	return &OIDCProvider{
		cfg:        cfg,
		client:     client,
		states:     NewMemoryStateStore(),
		nowFunc:    func() time.Time { return time.Now().UTC() },
		stateTTL:   10 * time.Minute,
		logger:     slog.Default(),
		healthOpts: DefaultHealthCheckOptions(),
	}
}

// discovered returns what discovery found; keys is nil when it has not
// succeeded yet.
func (p *OIDCProvider) discovered() (meta ProviderMetadata, keys *jwksCache) {
	p.metaMu.RLock()
	defer p.metaMu.RUnlock()
	return p.meta, p.jwks
}

// discover fetches the discovery document once, unless that has already
// succeeded. A success also makes the provider healthy.
func (p *OIDCProvider) discover(ctx context.Context) error {
	asked := time.Now()
	p.discoverMu.Lock()
	defer p.discoverMu.Unlock()
	if _, keys := p.discovered(); keys != nil {
		return nil
	}
	if p.discoverErr != nil && p.discoverAt.After(asked) {
		return p.discoverErr
	}
	meta, err := p.fetchMetadata(ctx)
	p.discoverAt, p.discoverErr = time.Now(), err
	if err != nil {
		return err
	}
	p.metaMu.Lock()
	p.meta, p.jwks = meta, newJWKSCache(meta.JWKSURL, p.client)
	p.metaMu.Unlock()
	p.healthMu.Lock()
	p.healthOK, p.healthFailures = true, 0
	p.healthNextCheck = p.nowFunc().Add(p.healthOpts.HealthyTTL)
	p.healthMu.Unlock()
	return nil
}

func (p *OIDCProvider) fetchMetadata(ctx context.Context) (ProviderMetadata, error) {
	var meta ProviderMetadata
	discoveryURL := strings.TrimRight(p.cfg.ProviderURL, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return meta, fmt.Errorf("build OIDC discovery request for %s: %w", discoveryURL, err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return meta, fmt.Errorf("reach the identity provider at %s: %w", discoveryURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return meta, fmt.Errorf("identity provider discovery at %s returned HTTP %d", discoveryURL, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta); err != nil {
		return meta, fmt.Errorf("parse OIDC discovery document from %s: %w", discoveryURL, err)
	}
	if meta.AuthURL == "" || meta.TokenURL == "" {
		return meta, fmt.Errorf("%w: the one from %s is missing authorization_endpoint or token_endpoint", errProviderDocument, discoveryURL)
	}
	if meta.JWKSURL == "" {
		// OIDC Core requires jwks_uri in the discovery document; without it no
		// ID token signature can ever be verified, so refuse at startup where
		// the operator sees the error immediately.
		return meta, fmt.Errorf("%w: the one from %s is missing jwks_uri; Janus requires it to verify ID token signatures", errProviderDocument, discoveryURL)
	}
	return meta, nil
}

// KeepTrying repeats discovery until it succeeds once or ctx ends: after 5
// seconds at first, then less often, up to once a minute.
func (p *OIDCProvider) KeepTrying(ctx context.Context) {
	for wait := 5 * time.Second; ; wait = min(2*wait, time.Minute) {
		if _, keys := p.discovered(); keys != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err := p.tryDiscovery(ctx); err != nil {
			p.logger.WarnContext(ctx, "identity provider still not usable; sign-in through it is unavailable", "error", err.Error())
			continue
		}
		p.logger.InfoContext(ctx, "identity provider ready", "issuer", p.Metadata().Issuer)
	}
}

// tryDiscovery is discover with a limit short enough for somebody waiting.
func (p *OIDCProvider) tryDiscovery(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return p.discover(ctx)
}

// ready returns what a sign-in needs, trying discovery once more when it has
// not succeeded yet.
func (p *OIDCProvider) ready(ctx context.Context) (ProviderMetadata, *jwksCache, error) {
	if _, keys := p.discovered(); keys == nil {
		if err := p.tryDiscovery(ctx); err != nil {
			return ProviderMetadata{}, nil, fmt.Errorf("%w: %w", ErrProviderUnavailable, err)
		}
	}
	meta, keys := p.discovered()
	return meta, keys, nil
}

// UseLogger routes health-probe diagnostics to the given logger (the server's
// structured logger in production). A nil logger keeps slog.Default().
func (p *OIDCProvider) UseLogger(l *slog.Logger) {
	if l != nil {
		p.logger = l
	}
}

// ConfigureHealthCheck replaces the reachability-check tuning. Zero or
// negative fields fall back to DefaultHealthCheckOptions, except the TTLs,
// which may legitimately be zero (probe on every call — useful in tests).
func (p *OIDCProvider) ConfigureHealthCheck(opts HealthCheckOptions) {
	def := DefaultHealthCheckOptions()
	if opts.HealthyTTL < 0 {
		opts.HealthyTTL = def.HealthyTTL
	}
	if opts.UnhealthyTTL < 0 {
		opts.UnhealthyTTL = def.UnhealthyTTL
	}
	if opts.FailureThreshold < 1 {
		opts.FailureThreshold = def.FailureThreshold
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = def.ProbeTimeout
	}
	if opts.RetryDelay < 0 {
		opts.RetryDelay = def.RetryDelay
	}
	p.healthMu.Lock()
	defer p.healthMu.Unlock()
	p.healthOpts = opts
	// Re-arm the cache against the new TTLs so a shorter HealthyTTL takes
	// effect immediately rather than after the previously scheduled check.
	ttl := opts.HealthyTTL
	if !p.healthOK || p.healthFailures > 0 {
		ttl = opts.UnhealthyTTL
	}
	p.healthNextCheck = p.nowFunc().Add(ttl)
}

// Healthy reports whether the identity provider currently answers its OIDC
// discovery endpoint. /readyz reports an unhealthy verdict as
// degraded (the replica stays ready) and /auth/health as sign-in unavailable.
//
// The verdict is cached so kubelet-frequency probes cannot hammer the
// provider, and the check is deliberately tolerant of transient faults so a
// single "connection refused" does not rotate a healthy replica out of
// service for the whole cache window:
//
//   - When the cache is fresh, the cached verdict is returned without a probe.
//   - Otherwise one probe *round* runs: an HTTP GET of the discovery document
//     with a short per-attempt timeout, retried once after RetryDelay if the
//     first attempt fails. A round that succeeds resets the failure count,
//     records a healthy verdict, and re-arms the cache for HealthyTTL.
//   - A round that fails increments the consecutive-failure count and re-arms
//     the cache for the much shorter UnhealthyTTL. The verdict only flips to
//     unhealthy once FailureThreshold consecutive rounds have failed, so an
//     outage is confirmed — and a recovery is detected — within the bounded
//     window documented on HealthCheckOptions.
//   - Every failed attempt is logged at warn level with the discovery URL and
//     the underlying error so operators can diagnose the cause from logs.
//     The success path logs nothing; only the unhealthy→healthy transition
//     emits a single info line.
//
// Concurrent callers never run overlapping rounds: while one probe is in
// flight the others receive the current cached verdict.
func (p *OIDCProvider) Healthy(ctx context.Context) bool {
	p.healthMu.Lock()
	if p.healthProbing || p.nowFunc().Before(p.healthNextCheck) {
		ok := p.healthOK
		p.healthMu.Unlock()
		return ok
	}
	p.healthProbing = true
	opts := p.healthOpts
	wasOK := p.healthOK
	p.healthMu.Unlock()

	discoveryURL := strings.TrimRight(p.cfg.ProviderURL, "/") + "/.well-known/openid-configuration"

	// One round: the first attempt plus a single immediate retry. A
	// millisecond-scale socket failure (IdP pod restart, DNS hiccup) is
	// almost always gone by the time the retry fires, so it never even
	// counts as a failed round.
	const attemptsPerRound = 2
	var roundErr error
	for attempt := 1; attempt <= attemptsPerRound; attempt++ {
		if attempt > 1 {
			if opts.RetryDelay > 0 {
				timer := time.NewTimer(opts.RetryDelay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
				}
			}
			if ctx.Err() != nil {
				// The caller's deadline is gone; a retry cannot succeed and
				// its failure would only be misattributed to the IdP. The
				// first attempt's error already describes what happened.
				break
			}
		}
		err := p.probeDiscovery(ctx, discoveryURL, opts.ProbeTimeout)
		if err == nil {
			roundErr = nil
			break
		}
		roundErr = err
		p.logger.WarnContext(ctx, "identity provider health probe failed",
			"url", discoveryURL,
			"error", err.Error(),
			"attempt", attempt,
			"attempts_per_round", attemptsPerRound,
		)
	}

	p.healthMu.Lock()
	defer p.healthMu.Unlock()
	p.healthProbing = false
	now := p.nowFunc()
	if roundErr == nil {
		p.healthFailures = 0
		p.healthOK = true
		p.healthNextCheck = now.Add(opts.HealthyTTL)
		if !wasOK {
			p.logger.InfoContext(ctx, "identity provider reachable again", "url", discoveryURL)
		}
		return true
	}

	p.healthFailures++
	p.healthNextCheck = now.Add(opts.UnhealthyTTL)
	if p.healthFailures >= opts.FailureThreshold {
		if p.healthOK {
			// Transition only: the per-attempt warnings above already carry
			// the error detail for every failed probe.
			p.logger.WarnContext(ctx, "identity provider marked unreachable; sign-in unavailable until it answers again",
				"url", discoveryURL,
				"consecutive_failed_rounds", p.healthFailures,
				"error", roundErr.Error(),
			)
		}
		p.healthOK = false
	}
	return p.healthOK
}

// probeDiscovery performs one bounded GET of the discovery document and
// returns nil when the response proves the provider is up. Any response
// counts as up except the two that make sign-in impossible: server errors
// and a vanished discovery document.
func (p *OIDCProvider) probeDiscovery(ctx context.Context, discoveryURL string, timeout time.Duration) error {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, keys := p.discovered(); keys == nil {
		// Never discovered: only a usable document makes sign-in possible.
		return p.discover(probeCtx)
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, discoveryURL, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("discovery endpoint returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// Metadata exposes the resolved provider endpoints.
// They are empty until discovery has succeeded.
func (p *OIDCProvider) Metadata() ProviderMetadata {
	meta, _ := p.discovered()
	return meta
}

// UseStateStore replaces the in-memory pending-sign-in store. Multi-replica
// deployments must install the database-backed store so the callback can land
// on any replica.
func (p *OIDCProvider) UseStateStore(ss StateStore) {
	if ss != nil {
		p.states = ss
	}
}

// AuthCodeURL starts a login: it mints state, nonce, and a PKCE challenge, and
// returns the provider URL to redirect the browser to.
func (p *OIDCProvider) AuthCodeURL(ctx context.Context, redirectTo string) (string, error) {
	meta, _, err := p.ready(ctx)
	if err != nil {
		return "", err
	}
	state, err := randomToken()
	if err != nil {
		return "", err
	}
	verifier, err := randomToken()
	if err != nil {
		return "", err
	}
	nonce, err := randomToken()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	now := p.nowFunc()
	if err := p.states.Save(ctx, &AuthState{
		State: state, Verifier: verifier, Nonce: nonce,
		RedirectTo: redirectTo, RedirectURI: p.cfg.RedirectURL,
		CreatedAt: now, ExpiresAt: now.Add(p.stateTTL),
	}); err != nil {
		return "", fmt.Errorf("record sign-in state: %w", err)
	}

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", p.cfg.ClientID)
	q.Set("redirect_uri", p.cfg.RedirectURL)
	q.Set("scope", strings.Join(p.cfg.Scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	return meta.AuthURL + "?" + q.Encode(), nil
}

// Exchange completes the callback: it validates single-use state, swaps the code
// for tokens, verifies the ID token, and maps claims onto an Identity.
func (p *OIDCProvider) Exchange(ctx context.Context, code, state string) (*Identity, string, error) {
	// Before the state is used up, so the person can try again.
	meta, keys, err := p.ready(ctx)
	if err != nil {
		return nil, "", err
	}
	req, err := p.states.Consume(ctx, state)
	if err != nil {
		return nil, "", err
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", req.RedirectURI)
	form.Set("client_id", p.cfg.ClientID)
	form.Set("client_secret", p.cfg.ClientSecret)
	form.Set("code_verifier", req.Verifier)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, meta.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, "", fmt.Errorf("build token request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, "", fmt.Errorf("exchange authorization code with the identity provider: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", fmt.Errorf("read token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("the identity provider rejected the authorization code (HTTP %d)", resp.StatusCode)
	}
	var tokens struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tokens); err != nil {
		return nil, "", fmt.Errorf("parse token response: %w", err)
	}
	if tokens.IDToken == "" {
		return nil, "", fmt.Errorf("the identity provider did not return an ID token; check that the 'openid' scope is granted to this client")
	}
	// Defense in depth: the token arrived over the client-authenticated
	// back-channel, and its signature must ALSO verify against the provider's
	// published JWKS keys.
	if err := keys.verifyIDTokenSignature(ctx, tokens.IDToken); err != nil {
		return nil, "", err
	}
	claims, err := parseIDTokenClaims(tokens.IDToken)
	if err != nil {
		return nil, "", err
	}
	if err := p.validateClaims(claims, req.Nonce); err != nil {
		return nil, "", err
	}
	identity := p.mapClaims(claims)
	if identity.Subject == "" {
		return nil, "", fmt.Errorf("the ID token has no 'sub' claim, so the user cannot be identified")
	}
	// OIDC Core 5.4: with this flow a provider may send the email, name and
	// groups only from its UserInfo endpoint.
	if (identity.Email == "" || !p.hasGroupsClaim(claims)) && tokens.AccessToken != "" {
		if err := p.enrichFromUserInfo(ctx, tokens.AccessToken, identity); err != nil {
			if identity.Email == "" && !errors.Is(err, errUserInfoRefused) {
				// Going on would overwrite the account's email with the
				// subject id. The next try can get the real one.
				return nil, "", fmt.Errorf("%w: read the UserInfo endpoint: %w", ErrProviderUnavailable, err)
			}
			// "Could not ask" is not "in no groups": what Janus has stays.
			identity.GroupsUnknown = !p.hasGroupsClaim(claims)
			p.logger.WarnContext(ctx, "the identity provider's UserInfo endpoint gave no usable answer; groups from earlier sign-ins are kept", "error", err.Error())
		}
	}
	identity.fillBlanks()
	return identity, req.RedirectTo, nil
}

func (p *OIDCProvider) validateClaims(claims map[string]any, nonce string) error {
	// iss, exp, and nonce are required outright: an ID token missing any of
	// them is either malformed or stripped, and either way is not acceptable.
	iss, _ := claims["iss"].(string)
	if iss == "" {
		return fmt.Errorf("the ID token carries no issuer claim")
	}
	if want := p.Metadata().Issuer; want != "" && iss != want {
		return fmt.Errorf("the ID token issuer %q does not match the configured provider %q", iss, want)
	}
	if !audienceMatches(claims["aud"], p.cfg.ClientID) {
		return fmt.Errorf("the ID token was issued for a different client; check JANUS_OIDC_CLIENT_ID")
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return fmt.Errorf("the ID token carries no expiry claim")
	}
	if p.nowFunc().After(time.Unix(int64(exp), 0).UTC()) {
		return fmt.Errorf("the ID token has expired; sign in again")
	}
	got, _ := claims["nonce"].(string)
	if got == "" {
		return fmt.Errorf("the ID token carries no nonce claim; Janus always sends one with the sign-in request")
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(nonce)) != 1 {
		return fmt.Errorf("the ID token nonce does not match the sign-in request")
	}
	return nil
}

func audienceMatches(aud any, clientID string) bool {
	switch v := aud.(type) {
	case string:
		return v == clientID
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == clientID {
				return true
			}
		}
	}
	// OIDC Core requires the aud claim on every ID token; a missing aud means
	// a malformed or tampered token and must never pass client binding.
	return false
}

func (p *OIDCProvider) mapClaims(claims map[string]any) *Identity {
	id := &Identity{}
	id.Subject, _ = claims["sub"].(string)
	id.Email, _ = claims[p.cfg.Claims.Email].(string)
	id.setVerified(claims)
	id.Name, _ = claims[p.cfg.Claims.Name].(string)
	if id.Name == "" {
		id.Name, _ = claims["preferred_username"].(string)
	}
	id.Groups = ExtractGroups(claims, p.cfg.Claims.Groups)
	return id
}

// setVerified reads what the provider says about the address it sent. Only a
// real true counts as verified; a no is a no in any form.
func (id *Identity) setVerified(claims map[string]any) {
	verified, _ := claims["email_verified"].(bool)
	id.EmailVerified = verified && strings.TrimSpace(id.Email) != ""
	id.EmailRefuted = strings.EqualFold(fmt.Sprint(claims["email_verified"]), "false")
}

// fillBlanks gives an identity without an email or name a label all the same.
func (id *Identity) fillBlanks() {
	if id.Email == "" {
		id.Email = id.Subject
	}
	if id.Name == "" {
		id.Name = id.Email
	}
}

// hasGroupsClaim reports that the claims say something about groups, even
// "none": the same claims ExtractGroups reads.
func (p *OIDCProvider) hasGroupsClaim(claims map[string]any) bool {
	for _, name := range []string{p.cfg.Claims.Groups, "groups", "memberOf"} {
		if _, ok := claims[name]; ok {
			return true
		}
	}
	return false
}

// errUserInfoRefused marks a UserInfo endpoint that answered, but not with
// claims about this person. Asking again would bring the same.
var errUserInfoRefused = errors.New("no claims for this sign-in")

// enrichFromUserInfo adds what the UserInfo endpoint says about the person. An
// error means that it said nothing usable and the identity is as it was:
// errUserInfoRefused when it refused, any other error when it did not answer.
// A provider without the endpoint is no error.
func (p *OIDCProvider) enrichFromUserInfo(ctx context.Context, accessToken string, id *Identity) error {
	endpoint := p.Metadata().UserInfoURL
	if endpoint == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", errUserInfoRefused, err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: HTTP %d", errUserInfoRefused, resp.StatusCode)
	}
	var claims map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&claims); err != nil {
		return fmt.Errorf("%w: the answer is not JSON", errUserInfoRefused)
	}
	// OIDC Core requires the UserInfo subject to match the verified ID token.
	// Reject all enrichment, including groups, if that binding is absent.
	if sub, ok := claims["sub"].(string); !ok || sub == "" || sub != id.Subject {
		return fmt.Errorf("%w: it does not name this person", errUserInfoRefused)
	}
	if email, ok := claims[p.cfg.Claims.Email].(string); ok && email != "" {
		id.Email = email
		id.setVerified(claims)
	}
	if id.Name == "" {
		id.Name, _ = claims[p.cfg.Claims.Name].(string)
	}
	if id.Name == "" {
		id.Name, _ = claims["preferred_username"].(string)
	}
	if len(id.Groups) == 0 {
		id.Groups = ExtractGroups(claims, p.cfg.Claims.Groups)
	}
	return nil
}

// ExtractGroups reads group memberships from a claim set, accepting both the
// configured claim and the common `memberOf` fallback, and normalizing LDAP
// distinguished names down to their common name.
func ExtractGroups(claims map[string]any, claimName string) []string {
	raw, ok := claims[claimName]
	if !ok {
		raw, ok = claims["groups"]
	}
	if !ok {
		raw = claims["memberOf"]
	}
	seen := map[string]bool{}
	out := []string{}
	add := func(v string) {
		v = normaliseGroup(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	switch v := raw.(type) {
	case string:
		for _, part := range strings.Split(v, ",") {
			if !strings.Contains(strings.ToUpper(part), "=") {
				add(part)
			}
		}
		if len(out) == 0 {
			add(v)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	case []string:
		for _, s := range v {
			add(s)
		}
	}
	return out
}

func normaliseGroup(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	// "CN=engineers,OU=groups,DC=corp" -> "engineers"
	if strings.Contains(strings.ToUpper(v), "CN=") {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(strings.ToUpper(part), "CN=") {
				return strings.TrimSpace(part[3:])
			}
		}
	}
	return v
}

// parseIDTokenClaims decodes the JWT payload. The signature has already been
// verified against the provider's JWKS keys by the time this runs (see
// jwksCache.verifyIDTokenSignature in Exchange); the transport-level trust of
// the client-authenticated, PKCE-bound back-channel is treated as a second
// layer, not the only one.
func parseIDTokenClaims(idToken string) (map[string]any, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("the ID token is not a well-formed JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("decode ID token payload: %w", err)
	}
	claims := map[string]any{}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("parse ID token claims: %w", err)
	}
	return claims, nil
}

// DevIdentity mints a deterministic local identity for evaluation deployments
// that have no identity provider yet (JANUS_DEV_AUTH=true).
func DevIdentity(email, name string, groups []string) *Identity {
	sum := sha256.Sum256([]byte("janus-dev:" + strings.ToLower(email)))
	return &Identity{
		Subject:       "dev|" + base64.RawURLEncoding.EncodeToString(sum[:12]),
		Email:         strings.ToLower(email),
		EmailVerified: true, // Explicit development-only authentication bypass.
		Name:          name,
		Groups:        groups,
	}
}

func init() {
	// Fail loudly during development if the crypto source is unusable rather
	// than silently issuing predictable session identifiers.
	buf := make([]byte, 1)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("crypto/rand unavailable: %v", err))
	}
}
