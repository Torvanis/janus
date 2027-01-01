package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/torvanis/janus/internal/usage"
	"math"
	"time"

	"github.com/torvanis/janus/internal/capability"
)

// nowUTC is the single clock source for the store, kept swappable for tests.
var nowUTC = func() time.Time { return time.Now().UTC() }

// NewID returns a RFC 4122-shaped random identifier.
func NewID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is unrecoverable and must not be papered over.
		panic(fmt.Sprintf("generate id: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Role values, ordered least to most privileged.
const (
	RoleUser     = "user"
	RoleTeamLead = "team_lead"
	RoleAdmin    = "admin"
)

// User is an authenticated principal, auto-created on first successful sign-in.
type User struct {
	ID     string `json:"id"`
	AuthID string `json:"-"`
	Email  string `json:"email"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	// AdminViaGroup records that the user's most recent sign-in carried
	// membership in a configured administrator group at the identity
	// provider. Unlike Role it is transient: it is re-evaluated on every
	// sign-in, so leaving the group revokes the capability at the next
	// sign-in. It never modifies Role.
	AdminViaGroup bool      `json:"admin_via_group"`
	IsActive      bool      `json:"is_active"`
	Timezone      string    `json:"timezone"`
	Locale        string    `json:"locale"`
	CreatedAt     time.Time `json:"created_at"`
	LastLoginAt   time.Time `json:"last_login_at"`
	// DeletedAt is set while a deleted account's content is held; it is
	// purged at HeldUntil unless the person is restored first.
	DeletedAt       *time.Time `json:"deleted_at,omitempty"`
	HeldUntil       *time.Time `json:"held_until,omitempty"`
	ContentPurgedAt *time.Time `json:"content_purged_at,omitempty"`
}

// IsAdmin reports whether the user may reach the /admin/v1 surface.
// Administrator capability composes from three sources with OR: an explicit
// role grant (sticky), the bootstrap email list (promotes Role, sticky), and
// IdP admin-group membership (AdminViaGroup, re-evaluated per sign-in).
func (u *User) IsAdmin() bool { return u != nil && (u.Role == RoleAdmin || u.AdminViaGroup) }

// Group is either mirrored from IdP token claims (read-only) or created in-app.
type Group struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	FromIDP     bool      `json:"from_idp"`
	MemberCount int       `json:"member_count"`
	CreatedAt   time.Time `json:"created_at"`
	// SubscriptionTools is "allow" or "block": whether members may use AI
	// tools signed in with a vendor subscription through the inspecting
	// proxy (SubscriptionToolsAllow / SubscriptionToolsBlock).
	SubscriptionTools string `json:"subscription_tools"`
}

type TeamMembershipSource struct {
	SourceType string `json:"source_type"`
	SourceID   string `json:"source_id"`
}

type TeamMember struct {
	ID      string                 `json:"id"`
	UserID  string                 `json:"user_id"`
	Email   string                 `json:"email"`
	Name    string                 `json:"name"`
	Role    string                 `json:"role"`
	Sources []TeamMembershipSource `json:"sources"`
}

// Team owns quotas and gives its members a shared dashboard.
type Team struct {
	Listed            bool      `json:"listed"`
	ArchivedAt        time.Time `json:"archived_at"`
	Role              string    `json:"my_role,omitempty"`
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	LeadUserID        string    `json:"lead_user_id"`
	LeadName          string    `json:"lead_name"`
	LeadCanEditQuotas bool      `json:"lead_can_edit_quotas"`
	MemberCount       int       `json:"member_count"`
	CreatedAt         time.Time `json:"created_at"`
}

// Token is a downstream API credential. Only the SHA-256 digest is stored.
type Token struct {
	TeamID      string    `json:"team_id"`
	ID          string    `json:"id"`
	UserID      string    `json:"user_id"`
	Prefix      string    `json:"prefix"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	LastUsedAt  time.Time `json:"last_used_at"`
	RevokedAt   time.Time `json:"revoked_at"` // zero value = active; MarshalJSON emits "" (never the RFC 3339 zero time)
	// Kind is "" for user-created tokens and TokenKindChat for the hidden
	// credential that attributes Janus Chat traffic.
	Kind string `json:"-"`
}

// Revoked reports whether the token has been withdrawn.
func (t *Token) Revoked() bool { return !t.RevokedAt.IsZero() }

// MarshalJSON emits revoked_at as an empty string while the token is active.
// time.Time's default encoding renders the zero value as
// "0001-01-01T00:00:00Z" — a non-empty (truthy) string that API consumers
// misread as a real revocation timestamp, badging active tokens as revoked.
// Serializing the zero value as "" mirrors the schema intent
// (revoked_at TEXT NOT NULL DEFAULT ”: empty until revoked) so clients can
// treat the field as falsy for active tokens and as an RFC 3339 timestamp
// for revoked ones.
func (t Token) MarshalJSON() ([]byte, error) {
	// alias drops Token's methods so the nested json.Marshal cannot recurse.
	type alias Token
	revokedAt := ""
	if t.Revoked() {
		revokedAt = t.RevokedAt.UTC().Format(time.RFC3339Nano)
	}
	return json.Marshal(struct {
		alias
		RevokedAt string `json:"revoked_at"`
	}{alias: alias(t), RevokedAt: revokedAt})
}

// Upstream is a configured provider endpoint.
type Upstream struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	AdapterType   string    `json:"adapter_type"`
	BaseURL       string    `json:"base_url"`
	APIKeyMask    string    `json:"api_key_mask"`
	HasAPIKey     bool      `json:"has_api_key"`
	Enabled       bool      `json:"enabled"`
	LastCheckAt   time.Time `json:"last_check_at"`
	LastError     string    `json:"last_error"`
	LastLatencyMs int       `json:"last_latency_ms"`
	ModelCount    int       `json:"model_count"`
	CreatedAt     time.Time `json:"created_at"`
	// AllowUntrustedTLS skips TLS certificate verification for this
	// upstream's host. Refused by the FIPS edition and the STIG profile.
	AllowUntrustedTLS bool `json:"allow_untrusted_tls"`
	// BillingConditions are how this account is billed when the
	// provider's responses cannot say so (tier=spot, tier=private,
	// geo=us): price lines and catalog modifiers naming them apply to its
	// requests. A tier or location a response reports wins.
	BillingConditions map[string]string `json:"billing_conditions,omitempty"`

	encryptedKey string
}

// EncryptedKey exposes the stored ciphertext to the crypto layer only.
func (u *Upstream) EncryptedKey() string { return u.encryptedKey }

// Model status values.
const (
	ModelPending  = "pending_approval"
	ModelEnabled  = "enabled"
	ModelDisabled = "disabled"
	ModelStale    = "stale"
)

// Model is a model discovered on an upstream and curated by an admin.
type Model struct {
	Metadata         map[string]MetadataField `json:"metadata"`
	MetadataWarnings []string                 `json:"metadata_warnings"`
	metadataState    metadataState
	ID               string `json:"id"`
	UpstreamID       string `json:"upstream_id"`
	UpstreamName     string `json:"upstream_name"`
	AdapterType      string `json:"adapter_type"`
	// UpstreamEnabled mirrors the owning upstream's enabled switch, read in
	// the same join as UpstreamName. See Live.
	UpstreamEnabled bool     `json:"upstream_enabled"`
	Name            string   `json:"name"`
	DisplayName     string   `json:"display_name"`
	Status          string   `json:"status"`
	Modalities      []string `json:"modalities"`
	RateInNano      int64    `json:"rate_in_nanousd"`
	RateOutNano     int64    `json:"rate_out_nanousd"`
	RateCachedNano  int64    `json:"rate_cached_nanousd"`
	// RateCacheWrite5mNano and RateCacheWrite1hNano price prompt-cache writes
	// (5-minute and 1-hour TTL entries) the way some upstreams bill them.
	// Models priced before migration 0013 carry 0, which is what was billed.
	RateCacheWrite5mNano int64 `json:"rate_cache_write_5m_nanousd"`
	RateCacheWrite1hNano int64 `json:"rate_cache_write_1h_nanousd"`
	// ContextWindow is the model's context window size in tokens. 0 means
	// "unknown" — rows created before migration 0014 and models the bundled
	// seed does not cover carry 0, and the UI shows a neutral placeholder.
	ContextWindow int64 `json:"context_window"`
	// ClassifierRole marks this model as a Security Gateway guard
	// classifier (ClassifierRole* constants). Non-empty removes the model
	// from the servable catalog, /v1/models and grant targeting; it is
	// reachable only from the gateway's internal filter path.
	ClassifierRole string `json:"classifier_role,omitempty"`
	// Capabilities is what the model can take, give and be asked: the value
	// in force for each known key, with the source it came from (see
	// internal/capability). A key that is absent is unknown.
	Capabilities map[string]capability.Resolved `json:"capabilities"`
	// CapabilityProbe is the last probe run, nil when never probed.
	CapabilityProbe *capability.ProbeRun `json:"capability_probe,omitempty"`
	// ThinkingOff is how Janus turns this model's thinking off: the
	// thinking.off switch it sends for "no thinking", "never" when the
	// model always thinks, empty when not known. Resolved at read time for
	// the user's model list (Chat offers "Off" from it); never persisted.
	ThinkingOff     string `json:"thinking_off,omitempty"`
	capabilityState capability.State
	// CostQuoted says the model's provider quotes the cost of each call,
	// which is then the call's cost (adapter.QuotesCallCost). Resolved at
	// read time for the admin model list; never persisted.
	CostQuoted bool `json:"cost_quoted,omitempty"`
	// CatalogAligned: the model has no administrator prices and follows the
	// Janus price catalog (prices the provider publishes through its API
	// still apply over it). Editing a price turns it off.
	CatalogAligned bool `json:"catalog_aligned"`
	// BillingConditions are this model's own billing conditions
	// (tier=private, geo=us), overriding its upstream's per condition.
	BillingConditions map[string]string `json:"billing_conditions,omitempty"`

	RateEffectiveFrom time.Time `json:"rate_effective_from"`
	DiscoveredAt      time.Time `json:"discovered_at"`
	GrantCount        int       `json:"grant_count"`
	GrantSource       string    `json:"grant_source,omitempty"`

	// Health telemetry. Every field below is resolved at read time for
	// catalog responses (see Store.ModelHealthStats and Model.SetHealth) and
	// is never persisted on the model row.
	//
	// RequestCount10m / ErrorCount10m count the proxied requests addressed
	// to this model over the trailing ModelHealthWindow, and the
	// upstream-attributable failures among them. ErrorRatePercent is
	// ErrorCount10m / RequestCount10m × 100, rounded to one decimal; 0 when
	// there was no traffic.
	RequestCount10m  int64   `json:"request_count_10m"`
	ErrorCount10m    int64   `json:"error_count_10m"`
	ErrorRatePercent float64 `json:"error_rate_percent"`
	// UpstreamReachable mirrors the admin Upstreams page: true when the last
	// health probe of the owning upstream succeeded. UpstreamLastCheckAt is
	// the zero time when the upstream has never been probed.
	UpstreamReachable     bool      `json:"upstream_reachable"`
	UpstreamLastCheckAt   time.Time `json:"upstream_last_check_at"`
	UpstreamLastError     string    `json:"upstream_last_error"`
	UpstreamLastLatencyMs int       `json:"upstream_last_latency_ms"`
	// Health is the derived verdict (ModelHealth* constants) so every
	// consumer agrees on what "down" means. Empty until SetHealth runs.
	Health string `json:"health,omitempty"`
	// Activity is the 7-day jobs/day trend and generation speed shown on the
	// user's model card (see ModelActivityStats). Resolved at read time for
	// the web catalog only; nil elsewhere.
	Activity *ModelActivity `json:"activity,omitempty"`
}

// Model health verdicts, from best to worst. "unknown" means the upstream has
// never been probed and the model saw no traffic in the window — there is
// simply nothing to judge yet.
const (
	ModelHealthHealthy  = "healthy"
	ModelHealthDegraded = "degraded"
	ModelHealthDown     = "down"
	ModelHealthUnknown  = "unknown"
)

// ModelHealthWindow is the trailing window the per-model error rollup covers.
const ModelHealthWindow = 10 * time.Minute

// Thresholds for deriving a Model's health verdict from its error rollup.
const (
	// modelHealthDegradedPercent is the error rate at or above which a model
	// with traffic is badged degraded.
	modelHealthDegradedPercent = 10.0
	// modelHealthDownMinRequests is how many requests must have failed in the
	// window before a 100% error rate alone marks a model down. Below this a
	// couple of unlucky calls only count as degraded.
	modelHealthDownMinRequests = 3
)

// ModelHealthStats is the per-model rollup of usage events over the health
// window: how many requests reached (or tried to reach) the upstream and how
// many of those failed for an upstream-attributable reason.
type ModelHealthStats struct {
	Requests int64
	Errors   int64
}

// ErrorRatePercent is Errors / Requests as a percentage rounded to one
// decimal; 0 when there were no requests.
func (h ModelHealthStats) ErrorRatePercent() float64 {
	if h.Requests <= 0 {
		return 0
	}
	return math.Round(float64(h.Errors)/float64(h.Requests)*1000) / 10
}

// TrafficDown is the traffic-only half of the "down" verdict: at least
// modelHealthDownMinRequests requests in the window and every one of them
// failed. Exposed so routing decisions (managed-model fallback) apply exactly
// the rule the health badge shows.
func (h ModelHealthStats) TrafficDown() bool {
	return h.Requests >= modelHealthDownMinRequests && h.Errors >= h.Requests
}

// Degraded reports an error rate at or above modelHealthDegradedPercent on
// any traffic — the same rule as the "degraded" health verdict.
func (h ModelHealthStats) Degraded() bool {
	return h.Requests > 0 && h.ErrorRatePercent() >= modelHealthDegradedPercent
}

// Reachable reports whether the upstream's most recent probe succeeded. An
// upstream that has never been probed is neither reachable nor unreachable;
// callers that need a verdict should also consult LastCheckAt.
func (u *Upstream) Reachable() bool {
	return u != nil && !u.LastCheckAt.IsZero() && u.LastError == ""
}

// ProbedUnreachable reports a probe that has run and failed — the signal a
// managed-model fallback treats as "the whole provider is down".
func (u *Upstream) ProbedUnreachable() bool {
	return u != nil && !u.LastCheckAt.IsZero() && u.LastError != ""
}

// SetHealth attaches an upstream's probe state and the model's error rollup
// to the model and derives the Health verdict:
//
//   - down: the owning upstream's last probe failed, OR at least
//     modelHealthDownMinRequests requests in the window and every one of
//     them failed.
//   - degraded: any traffic with an error rate ≥ modelHealthDegradedPercent
//     (including a 100% rate on fewer than modelHealthDownMinRequests calls).
//   - unknown: no probe has ever run and no traffic in the window.
//   - healthy: everything else.
//
// A nil upstream (deleted underneath the model) is treated as never probed.
func (m *Model) SetHealth(up *Upstream, stats ModelHealthStats) {
	m.RequestCount10m = stats.Requests
	m.ErrorCount10m = stats.Errors
	m.ErrorRatePercent = stats.ErrorRatePercent()
	probed := false
	if up != nil {
		probed = !up.LastCheckAt.IsZero()
		m.UpstreamReachable = probed && up.LastError == ""
		m.UpstreamLastCheckAt = up.LastCheckAt
		m.UpstreamLastError = up.LastError
		m.UpstreamLastLatencyMs = up.LastLatencyMs
	} else {
		m.UpstreamReachable = false
		m.UpstreamLastCheckAt = time.Time{}
		m.UpstreamLastError = ""
		m.UpstreamLastLatencyMs = 0
	}
	switch {
	case probed && !m.UpstreamReachable:
		m.Health = ModelHealthDown
	case stats.Requests >= modelHealthDownMinRequests && stats.Errors >= stats.Requests:
		m.Health = ModelHealthDown
	case stats.Requests > 0 && m.ErrorRatePercent >= modelHealthDegradedPercent:
		m.Health = ModelHealthDegraded
	case !probed && stats.Requests == 0:
		m.Health = ModelHealthUnknown
	default:
		m.Health = ModelHealthHealthy
	}
}

// HasRates reports whether the model may be enabled (a rate card is mandatory
// so a model can never be served without cost attribution).
func (m *Model) HasRates() bool { return m.RateInNano > 0 || m.RateOutNano > 0 }

// PublicName is the name presented to downstream callers: the admin-set
// display name when one exists, otherwise the native upstream name. It is
// never empty for a persisted model.
func (m *Model) PublicName() string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.Name
}

// Live reports whether the model can be offered to callers: enabled, on an
// upstream that is enabled. A model on a disabled upstream keeps its status
// and grants (re-enabling the upstream brings it back unchanged); it is only
// left out of user-facing lists. Admin listings show it regardless.
func (m *Model) Live() bool {
	return m != nil && m.Status == ModelEnabled && m.UpstreamEnabled
}

// ValidationError reports a rejected write together with the offending field,
// so the API layer can map it to a 400 with a param instead of a generic 500.
type ValidationError struct {
	Field   string
	Message string
}

// Error renders "field: message".
func (e *ValidationError) Error() string { return fmt.Sprintf("%s: %s", e.Field, e.Message) }

// RateCard is one versioned pricing entry for a model: all five billing
// dimensions in nano-USD per million tokens (1 USD/MTok = 1e9 nano-USD).
// Versions are immutable; changing rates appends a new version and historical
// usage keeps the price that was in force when it ran.
type RateCard struct {
	EffectiveFrom        time.Time `json:"effective_from"`
	RateInNano           int64     `json:"rate_in_nanousd"`
	RateOutNano          int64     `json:"rate_out_nanousd"`
	RateCachedNano       int64     `json:"rate_cached_nanousd"`
	RateCacheWrite5mNano int64     `json:"rate_cache_write_5m_nanousd"`
	RateCacheWrite1hNano int64     `json:"rate_cache_write_1h_nanousd"`
	// Lines are the price lines in force with these rates (usage/lines.go).
	Lines map[string]int64 `json:"lines,omitempty"`
}

// ErrNegativeRate is returned by SetModelRates when any dimension is below
// zero. Zero itself is a valid, explicitly saved price (self-hosted models).
var ErrNegativeRate = errors.New("rates must be zero or positive")

// Grantee types for model access.
//
// GranteeAllUsers covers every authenticated *human* principal and
// deliberately does NOT reach service tokens: granting "everyone" a model
// must never silently hand that model to every unattended integration in the
// organization. Service tokens are reached only by the two explicit grantee
// types below.
const (
	GranteeUser     = "user"
	GranteeGroup    = "group"
	GranteeAllUsers = "all_users"
	// GranteeServiceToken grants one named service token.
	GranteeServiceToken = "service_token"
	// GranteeAllServiceTokens grants every service token, present and future.
	GranteeAllServiceTokens = "all_service_tokens"
)

// Model kinds a grant can target. A grant on ModelKindManaged references a
// managed_model row (an alias); a grant on ModelKindModel references a real
// catalog model.
const (
	ModelKindModel   = "model"
	ModelKindManaged = "managed"
)

// Grant links a model — real or managed — to a user, a group, everyone, a
// service token, or every service token.
type Grant struct {
	ID        string `json:"id"`
	ModelID   string `json:"model_id"`
	ModelKind string `json:"model_kind"`
	ModelName string `json:"model_name"`
	// UpstreamName is the upstream serving the granted model, so grants on
	// same-named models from different upstreams can be told apart. Empty for
	// managed aliases, which are not tied to one upstream.
	UpstreamName string    `json:"upstream_name,omitempty"`
	GranteeType  string    `json:"grantee_type"`
	GranteeID    string    `json:"grantee_id"`
	GranteeName  string    `json:"grantee_name"`
	CreatedAt    time.Time `json:"created_at"`
	// ChatName / ChatDescription are how this grant presents the model in
	// the Janus Chat picker; empty = the catalog name.
	ChatName        string `json:"chat_name"`
	ChatDescription string `json:"chat_description"`
}

// ServiceTokenPrefix marks a credential as belonging to a service token rather
// than a user, so an operator can tell the two apart at a glance in logs and
// configuration files.
const ServiceTokenPrefix = "janus_svc_"

// ServiceToken is a credential that authenticates a non-human integration.
//
// It belongs to no user. Usage is attributed to Name the way a user's usage is
// attributed to their identity, but service-token traffic is excluded from
// people-oriented reporting by construction (usage_event.user_id is empty and
// service_token_id is set) while still counting toward org-wide totals.
//
// Service tokens reach the OpenAI-compatible proxy surface (/v1/*) and nothing
// else: an unattended credential embedded in a website or agent must not be
// able to read dashboards or enumerate the organization.
type ServiceToken struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Prefix      string `json:"prefix"`
	CreatedBy   string `json:"created_by_user_id"`
	// CreatedByLabel is resolved at read time for the admin list; it is
	// never persisted on the service_token row.
	CreatedByLabel string    `json:"created_by_label,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	LastUsedAt     time.Time `json:"last_used_at"`
	// ExpiresAt is optional. A zero value means the credential never
	// expires; MarshalJSON emits "" for it so clients can treat the field
	// as falsy rather than parsing Go's RFC 3339 zero time.
	ExpiresAt time.Time `json:"expires_at"`
	RevokedAt time.Time `json:"revoked_at"`
	// GrantCount is resolved at read time for the admin list.
	GrantCount int `json:"grant_count"`
}

// Revoked reports whether the credential has been withdrawn by an admin.
func (t *ServiceToken) Revoked() bool { return t != nil && !t.RevokedAt.IsZero() }

// Expired reports whether the credential's optional lifetime has elapsed.
func (t *ServiceToken) Expired(at time.Time) bool {
	return t != nil && !t.ExpiresAt.IsZero() && !at.Before(t.ExpiresAt)
}

// Usable reports whether the credential may authenticate a request right now.
func (t *ServiceToken) Usable(at time.Time) bool {
	return t != nil && !t.Revoked() && !t.Expired(at)
}

// Status renders the credential's lifecycle state for the admin UI.
func (t *ServiceToken) Status(at time.Time) string {
	switch {
	case t == nil:
		return "unknown"
	case t.Revoked():
		return "revoked"
	case t.Expired(at):
		return "expired"
	default:
		return "active"
	}
}

// MarshalJSON emits the optional timestamps as empty strings when unset, for
// the same reason Token.MarshalJSON does: time.Time's zero value encodes as
// "0001-01-01T00:00:00Z", a truthy string that clients misread as a real
// revocation or expiry. It also publishes the derived lifecycle state so every
// consumer agrees on what "active" means.
func (t ServiceToken) MarshalJSON() ([]byte, error) {
	// alias drops ServiceToken's methods so the nested Marshal cannot recurse.
	type alias ServiceToken
	format := func(v time.Time) string {
		if v.IsZero() {
			return ""
		}
		return v.UTC().Format(time.RFC3339Nano)
	}
	return json.Marshal(struct {
		alias
		LastUsedAt string `json:"last_used_at"`
		ExpiresAt  string `json:"expires_at"`
		RevokedAt  string `json:"revoked_at"`
		Status     string `json:"status"`
	}{
		alias:      alias(t),
		LastUsedAt: format(t.LastUsedAt),
		ExpiresAt:  format(t.ExpiresAt),
		RevokedAt:  format(t.RevokedAt),
		Status:     t.Status(nowUTC()),
	})
}

// Managed model statuses. A managed model is enabled (servable and offered in
// catalogs) or disabled (retained, granted, but not servable).
const (
	ManagedModelEnabled  = "enabled"
	ManagedModelDisabled = "disabled"
)

// Failure modes that can send a managed model's traffic to its fallback. The
// hard part of "fall back when unavailable" is deciding what unavailable
// means: one caller's 503 must not reroute everyone, while a dead upstream
// should. Each trigger is a DIFFERENT, independently observable signal, so an
// admin picks the sensitivity per alias:
//
//   - FallbackTriggerTargetUnavailable: configuration — the target model is
//     gone or disabled, or its upstream is disabled. Deterministic; every
//     request would fail.
//   - FallbackTriggerUpstreamUnreachable: the target's upstream failed its
//     most recent reachability probe (discovery records last_error). A
//     whole-provider outage seen from outside any single request.
//   - FallbackTriggerModelDown: the target model's recent traffic (last 10
//     minutes, at least 3 requests) has ALL failed with upstream-side errors.
//     Genuine outage, never a single unlucky caller.
//   - FallbackTriggerModelDegraded: the target's recent error rate is at or
//     above the degraded threshold (10%). The most sensitive option; off by
//     default because a noisy tenant can trip it.
const (
	FallbackTriggerTargetUnavailable   = "target_unavailable"
	FallbackTriggerUpstreamUnreachable = "upstream_unreachable"
	FallbackTriggerModelDown           = "model_down"
	FallbackTriggerModelDegraded       = "model_degraded"
	// FallbackTriggerPoolExhausted: every member of a load-balanced pool is
	// out of service. Not admin-selectable: a pool with a fallback always
	// uses it in that case, because there is nothing else to serve from.
	FallbackTriggerPoolExhausted = "pool_exhausted"
)

// AllFallbackTriggers is every recognized trigger, in display order.
var AllFallbackTriggers = []string{
	FallbackTriggerTargetUnavailable,
	FallbackTriggerUpstreamUnreachable,
	FallbackTriggerModelDown,
	FallbackTriggerModelDegraded,
}

// DefaultFallbackTriggers are the failure modes a fallback reacts to when the
// admin sets one without choosing: the three that indicate a genuine outage,
// not the error-rate one that transient noise can trip.
var DefaultFallbackTriggers = []string{
	FallbackTriggerTargetUnavailable,
	FallbackTriggerUpstreamUnreachable,
	FallbackTriggerModelDown,
}

// HasFallbackTrigger reports whether the alias reacts to the given failure
// mode. An alias without a fallback reacts to nothing.
func (m *ManagedModel) HasFallbackTrigger(trigger string) bool {
	if m == nil || m.FallbackModelID == "" {
		return false
	}
	for _, t := range m.FallbackTriggers {
		if t == trigger {
			return true
		}
	}
	return false
}

// ManagedModel is an admin-defined stable alias for a real catalog model.
//
// Users select the alias ("current-best", "best-coder") and never have to track
// which underlying model is in force; an admin repoints it at any time without
// the caller changing a line of configuration. The indirection is deliberately
// NOT a secret: the catalog surfaces the alias's current target so a user can
// always see what they are actually talking to.
//
// Reporting always reflects the underlying model. A proxied request records the
// target's model_id and model_name on usage_event, and the alias name lands in
// the separate requested_model_name column.
type ManagedModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Status      string `json:"status"`
	// Kind is ManagedKindAlias (a stable name for one model or a pool) or
	// ManagedKindRouter (auto-routing: a classifier picks one of several
	// routes per request). Grants, security bindings and quotas treat both
	// the same way.
	Kind string `json:"kind"`
	// TargetModelID is the real catalog model this alias currently resolves
	// to. It is never another managed model: aliases do not chain.
	TargetModelID string `json:"target_model_id"`
	// FallbackModelID optionally names a real catalog model to serve when
	// the target is unavailable. Like the target it is never another
	// managed model, so a fallback can never chain into a second fallback.
	// Empty means no fallback: an unavailable target fails the request.
	FallbackModelID string `json:"fallback_model_id"`
	// FallbackTriggers lists the failure modes (FallbackTrigger*) that count
	// as "unavailable" for THIS alias. Defaults to DefaultFallbackTriggers
	// when a fallback is set and none are chosen. Empty when no fallback.
	FallbackTriggers []string `json:"fallback_triggers"`
	// Pool is the alias's balancing configuration and its member models
	// (always at least one; TargetModelID mirrors the primary member).
	Pool ManagedModelPool `json:"pool"`
	// The remaining fields are resolved from the target at read time and are
	// never persisted on the managed_model row. They are what the SPA needs
	// to render a transparent model card.
	TargetName         string   `json:"target_model_name"`
	TargetDisplayName  string   `json:"target_display_name,omitempty"`
	TargetPublicName   string   `json:"target_public_name"`
	TargetStatus       string   `json:"target_status"`
	TargetUpstreamID   string   `json:"target_upstream_id"`
	TargetUpstreamName string   `json:"target_upstream_name"`
	Modalities         []string `json:"modalities"`
	ContextWindow      int64    `json:"context_window"`
	// Servable reports whether a request to this alias can succeed right
	// now: the alias is enabled AND its target still exists and is enabled.
	Servable bool `json:"servable"`
	// Broken reports that the target has gone away or is no longer enabled,
	// so the admin UI can badge the alias for repair instead of letting it
	// fail silently at request time. Reason carries the human explanation.
	Broken       bool   `json:"broken"`
	BrokenReason string `json:"broken_reason,omitempty"`
	// Fallback presentation, resolved at read time like the target fields.
	// FallbackBroken reports a fallback that has itself gone away or been
	// disabled — the alias will still serve from its target, but the safety
	// net the admin configured is gone and the UI should say so.
	FallbackName         string    `json:"fallback_model_name,omitempty"`
	FallbackPublicName   string    `json:"fallback_public_name,omitempty"`
	FallbackStatus       string    `json:"fallback_status,omitempty"`
	FallbackUpstreamID   string    `json:"fallback_upstream_id,omitempty"`
	FallbackUpstreamName string    `json:"fallback_upstream_name,omitempty"`
	FallbackBroken       bool      `json:"fallback_broken"`
	FallbackBrokenReason string    `json:"fallback_broken_reason,omitempty"`
	GrantCount           int       `json:"grant_count"`
	CreatedBy            string    `json:"created_by_user_id"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
	// GrantSource labels how the caller obtained access ("direct", "all
	// service tokens", …), mirroring Model.GrantSource. It is set only on
	// caller-scoped catalog responses.
	GrantSource string `json:"grant_source,omitempty"`
	// Activity is the current target's 7-day figures (alias traffic is
	// recorded against the target model). Web catalog only; nil elsewhere.
	Activity *ModelActivity `json:"activity,omitempty"`
}

// Quota metrics and windows.
const (
	MetricTokensIn  = "tokens_in"
	MetricTokensOut = "tokens_out"
	MetricCostUSD   = "cost_usd"
	MetricRequests  = "requests"

	WindowDaily     = "daily"
	WindowWeekly    = "weekly"
	WindowMonthly   = "monthly"
	WindowRolling24 = "rolling_24h"
	WindowRolling7  = "rolling_7d"
	WindowRolling30 = "rolling_30d"

	BreachLetFinish = "let_finish"
	BreachHardKill  = "hard_kill"
)

// Quota is an enforcement rule. Limit is expressed in the metric's own unit;
// cost_usd limits are stored in nano-USD like every other money value.
type Quota struct {
	ID             string `json:"id"`
	SubjectType    string `json:"subject_type"`
	SubjectID      string `json:"subject_id"`
	SubjectName    string `json:"subject_name"`
	ModelID        string `json:"model_id"`
	ModelName      string `json:"model_name"`
	Metric         string `json:"metric"`
	Limit          int64  `json:"limit_value"`
	Window         string `json:"window"`
	BreachBehavior string `json:"breach_behavior"`
	// AlertThresholds are the admin-configured warning percentages for this
	// rule, sorted ascending. Empty means the 80/95 defaults apply.
	// The 100% breach alert always fires regardless of this list.
	AlertThresholds []int     `json:"alert_thresholds"`
	CreatedAt       time.Time `json:"created_at"`

	CurrentValue int64     `json:"current_value"`
	ResetAt      time.Time `json:"reset_at"`
}

// HTTPStatusStopped is the status recorded for a request the caller stopped
// before it finished (the conventional 499 "client closed request"): a Chat
// reply the person stopped, or an API client that hung up. A stop is not an
// error: it is left out of error counts, error rates and model health.
const HTTPStatusStopped = 499

// ErrorStatusSQL is the SQL predicate for an error status: any 4xx/5xx
// except a stop. Every error count over usage_event and usage_rollup uses
// it so the request log, dashboards and reports agree.
const ErrorStatusSQL = "(http_status >= 400 AND http_status <> 499)"

// IsErrorStatus is ErrorStatusSQL in Go.
func IsErrorStatus(status int) bool { return status >= 400 && status != HTTPStatusStopped }

// UsageEvent is the immutable per-request record. Prompt and response bodies are
// never present here or anywhere else in the system.
type UsageEvent struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UserID    string    `json:"user_id"`
	// ServiceTokenID attributes the request to a service token instead of a
	// user. Exactly one of UserID / ServiceTokenID is non-empty on any event
	// recorded after migration 0015: that mutual exclusion is what keeps
	// service-token traffic out of people-oriented reporting by construction
	// while leaving it fully counted in org-wide totals.
	ServiceTokenID string   `json:"service_token_id,omitempty"`
	TokenID        string   `json:"token_id"`
	TeamIDs        string   `json:"team_ids"`
	TeamNames      []string `json:"team_names"`
	// GroupIDs is admission-time membership, persisted only in the reporting
	// snapshot. nil is unknown, while a non-nil empty slice is known empty.
	GroupIDs []string `json:"-"`
	// Optional reporting labels and classifications captured by the caller at
	// admission. The catalog currently has numeric metadata only, so missing
	// taxonomy stays unavailable rather than guessed from model names.
	Project       string `json:"project,omitempty"`
	CostCenter    string `json:"cost_center,omitempty"`
	ModelFamily   string `json:"model_family,omitempty"`
	ModelProvider string `json:"model_provider,omitempty"`
	ModelHosting  string `json:"model_hosting,omitempty"`
	// CostStatus is an explicit admission-time signal: known_free, priced,
	// unpriced, disabled, or unknown. Zero recorded cost alone proves nothing.
	CostStatus string `json:"cost_status,omitempty"`
	// SubscriptionID names the user's own connected provider plan that
	// served the request (subscription_connection.id). Empty for every
	// request served by an organization upstream. The organization pays
	// nothing for these requests, so they record zero cost.
	SubscriptionID string `json:"subscription_id,omitempty"`
	UpstreamID     string `json:"upstream_id"`
	// QuotedBy names the upstream that quoted the cost of a row recorded
	// under usage.AccountingUpstreamCost ("Cost quoted by OpenRouter").
	// Filled when rows are read for the request log; not stored.
	QuotedBy  string `json:"cost_quoted_by,omitempty"`
	ModelID   string `json:"model_id"`
	ModelName string `json:"model"`
	// RequestedModelName records the model name the caller actually asked
	// for: the managed-model alias when the request was addressed to one,
	// otherwise the model id as sent. ModelName always carries the
	// UNDERLYING model, so model reporting keeps reflecting real models;
	// this field lets admins see alias adoption and what each client asked
	// for. Rows written before every proxied request recorded it (and
	// internal calls that name no model) leave it empty.
	RequestedModelName string `json:"requested_model_name,omitempty"`
	EndpointPath       string `json:"endpoint_path"`
	HTTPMethod         string `json:"http_method"`
	Modality           string `json:"modality"`
	Streaming          bool   `json:"streaming"`
	RequestBytes       int64  `json:"request_bytes"`
	ResponseBytes      int64  `json:"response_bytes"`
	AttachmentCount    int    `json:"attachment_count"`
	// TokensIn is the whole prompt, the way providers bill it: fresh
	// input, cache reads and cache writes, for every provider (see
	// adapter.Usage). TokensCached (cache reads) and TokensCacheWrite5m /
	// TokensCacheWrite1h (cache writes with 5-minute and 1-hour TTLs) are
	// parts of it billed at their own rates; persisted per event so
	// historical usage keeps its own counts if a rate is ever repriced.
	// The canonical cache-hit rate is TokensCached / TokensIn — see
	// store.Totals for the aggregate form.
	TokensIn           int64  `json:"tokens_in"`
	TokensOut          int64  `json:"tokens_out"`
	TokensCached       int64  `json:"tokens_cached"`
	TokensCacheWrite5m int64  `json:"tokens_cache_write_5m"`
	TokensCacheWrite1h int64  `json:"tokens_cache_write_1h"`
	AccountingMode     string `json:"token_accounting_method"`
	// BilledUnit and BilledQuantity are what was measured for a request
	// billed by something other than tokens ("image" 2, "video_second" 8,
	// "character" 1500); BilledLine is the price line that priced it, empty
	// when the model has none for the unit. Empty / 0 for token billing.
	BilledUnit     string  `json:"billed_unit,omitempty"`
	BilledQuantity float64 `json:"billed_quantity,omitempty"`
	BilledLine     string  `json:"billed_line,omitempty"`
	// MediaKind, MediaCount and MediaSeconds are what the request made, for
	// the media quotas (media_quota.go): "image" 4, "video" 1 / 8 s,
	// "sound" 1 / 12 s, "transcription" 1 / 90 s of audio. A video Janus
	// runs as a job records its kind with 0 here when it is started and the
	// count and length on the event that bills it when it finishes.
	MediaKind    string  `json:"media_kind,omitempty"`
	MediaCount   int64   `json:"media_count,omitempty"`
	MediaSeconds float64 `json:"media_seconds,omitempty"`
	// QuotaHoldRef names the media quota holds this request made; they are
	// released once the event is written. MediaJobStarted marks a video
	// create Janus turned into its own job (counted when the job ends);
	// SoundSeconds is the length of the sound a reply carried, when Janus
	// could read it. None is stored.
	QuotaHoldRef    string  `json:"-"`
	MediaJobStarted bool    `json:"-"`
	SoundSeconds    float64 `json:"-"`
	// MusicReply marks a buffered reply from a music model (Lyria) whose
	// tracks Janus counted: MusicTracks of them, 0 when the provider
	// blocked the prompt. Neither is stored.
	MusicReply  bool `json:"-"`
	MusicTracks int  `json:"-"`
	// Measured is the measurement the proxy took, priced by applyUsage;
	// StatusCheck marks a request that only asked how a provider job is
	// going. Neither is stored.
	Measured       *usage.UnitUse `json:"-"`
	StatusCheck    bool           `json:"-"`
	BilledOnResult bool           `json:"-"`
	// ProviderCalls is how many requests this one became at the provider
	// (embeddings sent one input at a time); 0 is one. SpokenPart marks a
	// piece of speech Janus asked for itself (Read aloud, a sentence of a
	// voice call, a voice sample): no sound clip that somebody made. Neither
	// is stored.
	ProviderCalls int64 `json:"-"`
	SpokenPart    bool  `json:"-"`
	// ClaimResultBill says, for a StatusCheck whose reply quotes the job's
	// cost, whether this read is the one to bill: a finished result can be
	// read any number of times. Nil: bill it.
	ClaimResultBill func() bool `json:"-"`
	// SearchFeeNano is what the provider is known to charge for one hosted
	// web search (adapter.WebSearchFeeNano), for a response that does not
	// say what its searches cost. 0: not known. Not stored.
	SearchFeeNano int64 `json:"-"`
	// PromptBytes is the size of the prompt's text for the byte estimate
	// used when the provider reports no usage: RequestBytes without the
	// files sent inside it (usage.PromptTextBytes). Nil: RequestBytes. It
	// holds the request body, so it is dropped before the event is queued.
	PromptBytes func() int64 `json:"-"`
	// BillingConditions are the request's billing conditions (tier, geo)
	// that price lines and catalog modifiers match: set before applyUsage
	// from what Janus knows about the upstream and model, then joined by
	// what the response says (adapter.Usage.BillingConditions, which wins).
	// Not stored.
	BillingConditions map[string]string `json:"-"`
	// BillingConditionSources says where each of BillingConditions came
	// from before the response was read (ConditionFromUpstream,
	// ConditionFromModel). Not stored.
	BillingConditionSources map[string]string `json:"-"`
	// BillingDetail is what was billed beyond plain text tokens (modality
	// slices, conditions, searches); nil when nothing more. Stored as JSON
	// in billing_detail.
	BillingDetail *BillingDetail `json:"billing_detail,omitempty"`
	// CostNano is the request's cost in nano-USD, computed once at recording
	// time. In local-only mode (JANUS_LOCAL_ONLY) cost tracking is off and
	// new events record 0 here; the column and any historical values are kept
	// untouched, so disabling the mode simply resumes cost tracking.
	CostNano int64 `json:"cost_nanousd"`
	// EstimatedCostNano is Janus's own price for a call whose cost the
	// provider quoted (usage.AccountingUpstreamCost), computed at recording
	// time with the same engine and the rates in force then, for the
	// pricing accuracy report. It never changes what the call is billed
	// (CostNano). nil means no estimate: every unquoted call (its cost IS
	// Janus's price), a quoted call recorded before estimates existed whose
	// price history could not price it, a job result that measures nothing
	// on its own request, a personal subscription, local-only mode. 0 on a
	// quoted call means Janus has no price that applies (no rate card, or no
	// line for the measured unit).
	EstimatedCostNano *int64 `json:"estimated_cost_nanousd,omitempty"`
	// ClassifierRuns and ClassifierCostNano are the classifier runs whose cost
	// was added to this request ("Add to the request"). Each run has a usage
	// event of its own, so CostNano does not contain them. Set at read time in
	// a person's own request log (Store.AttachClassifierCost), never stored.
	ClassifierRuns     int64 `json:"classifier_runs,omitempty"`
	ClassifierCostNano int64 `json:"classifier_cost_nanousd,omitempty"`

	FinishReason  string `json:"finish_reason"`
	HTTPStatus    int    `json:"http_status"`
	LatencyMs     int    `json:"latency_ms"`
	TTFBMs        int    `json:"ttfb_ms"`
	UpstreamMs    int    `json:"upstream_latency_ms"`
	UserAgent     string `json:"client_user_agent"`
	ClientIP      string `json:"client_ip"`
	XForwardedFor string `json:"x_forwarded_for"`
	Referer       string `json:"referer"`
	// ClientApp names the calling application — an agent harness, IDE
	// plugin, or app — when it identifies itself via an attribution header.
	// User-Agent only ever reveals the SDK, so this is the only way to tell
	// two different agents apart. Caller-supplied and untrusted: a reporting
	// label, never an authorization input.
	ClientApp      string `json:"client_app"`
	ErrorCode      string `json:"error_code"`
	QuotaViolated  bool   `json:"quota_violated"`
	BlockingRuleID string `json:"blocking_rule_id"`
	RequestID      string `json:"request_id"`
	// Throughput as returned to the caller in the X-Janus-*Per-Second
	// headers. ThroughputSource is usage.ThroughputUpstream when the
	// provider measured it, usage.ThroughputCalculated when the gateway
	// derived it from token counts and its own clock, "" when neither was
	// possible (no tokens, or unmetered). Kept so historical analysis can
	// separate provider speed from network-inclusive gateway timing.
	TokensInPerSecond  float64 `json:"tokens_in_per_second"`
	TokensOutPerSecond float64 `json:"tokens_out_per_second"`
	ThroughputSource   string  `json:"throughput_source"`
	// FallbackReason is the FallbackTrigger* that sent this request to the
	// managed alias's fallback model (ModelName is then the fallback,
	// RequestedModelName the alias). Empty when the target served.
	FallbackReason string `json:"fallback_reason,omitempty"`
	// ReasoningAdjustment says how Janus changed the requested reasoning
	// effort to fit a personal-subscription model ("medium→omitted: model
	// takes no reasoning setting"); empty when it went out unchanged.
	ReasoningAdjustment string `json:"reasoning_adjustment,omitempty"`
	// PoolReason says why a load-balanced alias sent this request to the
	// member that served it (policy, affinity, spill, moved, retry, only);
	// PoolAttempts counts members tried (>1 = pre-byte retry).
	PoolReason   string `json:"pool_reason,omitempty"`
	PoolAttempts int    `json:"pool_attempts,omitempty"`
	// ClassifierMs is how long this request waited on classifiers before
	// it was forwarded: Security Gateway guards and inline prompt
	// classification, end to end (calls that ran in parallel count once).
	// Background classification never delays a request and is not here;
	// its own timing is on its classification_result row.
	ClassifierMs int `json:"classifier_ms,omitempty"`
	// ClassifierCalls is the number of classifier requests this request
	// waited for (inline). Background calls are counted on the request's
	// classification_result row.
	ClassifierCalls int `json:"classifier_calls,omitempty"`
	// ManagedModelID is the managed model (alias or router) the caller
	// addressed, so quotas scoped to it count its traffic; empty when a
	// catalog model was addressed directly.
	ManagedModelID string `json:"managed_model_id,omitempty"`
	// RouteReason says how an auto-routing router chose the model that
	// served ("matched:coding", "timeout", "sticky", "shadow"); empty for
	// requests that did not go through a router.
	RouteReason string `json:"route_reason,omitempty"`
	// ServedManagedModelID is the alias or pool an auto-routing route
	// served through (empty otherwise), so quotas scoped to that alias
	// count routed traffic and rebuild correctly from the event log.
	ServedManagedModelID string `json:"served_managed_model_id,omitempty"`
	// ChatMessageID ties a Janus Chat call to the reply it was made for
	// (every round and sub-call of one reply carries it), so the reply
	// shows the whole reply's tokens and cost. Empty for API traffic.
	ChatMessageID string `json:"chat_message_id,omitempty"`
	// ChatSubcall marks a Chat call after the first of one user action
	// (tool rounds, retries, media and title calls): its tokens and cost
	// count in full, but it is not counted again as a request.
	ChatSubcall bool `json:"chat_subcall,omitempty"`
	// Refused marks a request Janus did not send on (a quota, a policy, a
	// wrong model name). It is listed, but request quotas do not count it.
	Refused bool `json:"-"`
	// RunModelID and RunModelName name the classifier of a classifier run
	// whose cost was put on the request: ModelID and ModelName are then the
	// request's (classifier_cost.go).
	RunModelID   string `json:"run_model_id,omitempty"`
	RunModelName string `json:"run_model_name,omitempty"`
	// VoiceCallID ties a request to the voice call in Chat it was made
	// for: the id of that call's own row, which carries it too.
	VoiceCallID string `json:"voice_call_id,omitempty"`
	// Classification is the label given to the request ("coding/rust")
	// when it was classified inline. Background labels are written later,
	// to classification_result, and joined onto the request log by
	// request_id.
	Classification string `json:"classification,omitempty"`
	// SecgwAction summarizes what the Security Gateway did to this
	// request ('' = no policy applied; checked, partly_checked = nothing
	// matched; observed, redacted, blocked, stream_cut). SecgwViolations counts the matched
	// checks. Both exist so the request log can show the outcome without a
	// join, and so the troubleshooting filter can key on it.
	SecgwAction     string `json:"secgw_action,omitempty"`
	SecgwViolations int    `json:"secgw_violations,omitempty"`

	// UserEmail and UserName identify the owning user on admin cross-user
	// request-log queries (scope=all / user_id overrides). They are resolved
	// by the API layer from app_user at read time — never persisted on the
	// usage_event row — and omitted entirely from user-scoped responses.
	UserEmail string `json:"user_email,omitempty"`
	UserName  string `json:"user_name,omitempty"`
	// ServiceTokenName is the resolved display name of the service token
	// that made the request, for the admin request log. Like UserEmail it is
	// resolved at read time and never persisted on the event row.
	ServiceTokenName string `json:"service_token_name,omitempty"`
	// HasCapture marks events whose request/response payloads were captured
	// by troubleshooting mode, so the admin request log can offer a
	// download. Resolved at read time by the API layer; never persisted.
	HasCapture bool `json:"has_capture,omitempty"`
	// ClassificationTag is how Usage insights labeled the request (admin
	// log only; attached on read, not stored on the event).
	ClassificationTag *ClassificationTag `json:"classification_tag,omitempty"`
	// Ledger is what this event adds to quota counters, written in the same
	// transaction as the row. Not stored on it.
	Ledger []LedgerAdd `json:"-"`
	// AfterInsert, when set, runs on the goroutine that inserted the row,
	// after the insert, with the row's ID populated. Used to write
	// dependent rows (Security Gateway violations) without a second
	// goroutine reading the event concurrently. Never persisted.
	AfterInsert func(ctx context.Context) `json:"-"`
	// WriteQueued is set once the event has been handed to the usage writer,
	// so a request that crashes afterwards is not recorded a second time.
	WriteQueued bool `json:"-"`
	// AfterInsertHeaders writes the request's header log. Separate from
	// AfterInsert because Security Gateway hooks REPLACE AfterInsert (each
	// carries the cumulative violation list) and must not drop it.
	AfterInsertHeaders func(ctx context.Context) `json:"-"`
}

// RunAfterInsert invokes AfterInsert and AfterInsertHeaders once, if set.
func (e *UsageEvent) RunAfterInsert(ctx context.Context) {
	if h := e.AfterInsertHeaders; h != nil {
		e.AfterInsertHeaders = nil
		h(ctx)
	}
	if e.AfterInsert != nil {
		f := e.AfterInsert
		e.AfterInsert = nil
		f(ctx)
	}
}

// AuditEntry records one administrative change. The table is append-only.
type AuditEntry struct {
	ID           string `json:"id"`
	ActorUserID  string `json:"actor_user_id"`
	ActorLabel   string `json:"actor_label"`
	Action       string `json:"action"`
	ResourceType string `json:"resource_type"`
	ResourceID   string `json:"resource_id"`
	OldValue     string `json:"old_value"`
	NewValue     string `json:"new_value"`
	// SourceIP is the client address (authentication and access events,
	// and administrative changes made over HTTP).
	SourceIP string `json:"source_ip,omitempty"`
	// Outcome is success or failure ("" for older rows: success).
	Outcome   string    `json:"outcome,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// BlockingRule is a composable policy control. Every signal except the bearer
// token is client-supplied and therefore spoofable; the UI says so.
type BlockingRule struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Combinator string       `json:"combinator"`
	Reason     string       `json:"reason"`
	Enabled    bool         `json:"enabled"`
	Clauses    []RuleClause `json:"clauses"`
	HitCount   int64        `json:"hit_count"`
	LastHitAt  time.Time    `json:"last_hit_at"`
	CreatedAt  time.Time    `json:"created_at"`
}

// RuleClause is one signal test inside a blocking rule.
type RuleClause struct {
	Type    string `json:"type"`
	Pattern string `json:"pattern"`
	Header  string `json:"header,omitempty"`
	Negate  bool   `json:"negate,omitempty"`
}

// Blocking rule clause types (8 signals).
const (
	ClauseUserAgent  = "user_agent_pattern"
	ClauseSourceIP   = "source_ip_cidr"
	ClauseXFF        = "x_forwarded_for_cidr"
	ClauseEndpoint   = "endpoint_regex"
	ClauseMethod     = "http_method"
	ClauseHeader     = "header_match"
	ClauseTokenMatch = "downstream_token_pattern"
	ClauseModelName  = "model_name"
)

// AlertRule configures how a trigger is delivered.
type AlertRule struct {
	ID         string    `json:"id"`
	Trigger    string    `json:"trigger"`
	Severity   string    `json:"severity"`
	Channels   []string  `json:"channels"`
	WebhookURL string    `json:"webhook_url"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
}

// Notification is the always-on in-app delivery channel.
type Notification struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Severity  string    `json:"severity"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	ReadAt    time.Time `json:"read_at"`
	CreatedAt time.Time `json:"created_at"`
}

// DocsFeedback is anonymous page-level feedback from the documentation site.
type DocsFeedback struct {
	ID         string    `json:"id"`
	Page       string    `json:"page"`
	Helpful    bool      `json:"helpful"`
	Note       string    `json:"note"`
	ResolvedAt time.Time `json:"resolved_at"`
	CreatedAt  time.Time `json:"created_at"`
}
