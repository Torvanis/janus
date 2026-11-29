package store

import (
	"context"
	"fmt"
	"time"
)

// inspectProxyEventMigration adds the record of calls the inspecting forward
// proxy (internal/inspectproxy) observed: AI API calls a person made with
// their own vendor sign-in (a Claude, ChatGPT or Google seat) through the
// proxy. These calls are kept out of usage_event on purpose: the vendor seat
// pays for them, so they must never count against Janus quotas, budgets or
// spend reports, and they have no Janus upstream or model row to point at.
// No credential is stored: credential_fingerprint is the first 12 hex of
// the SHA-256 of the presented vendor credential, and path never carries
// the query string (Gemini puts API keys there).
var inspectProxyEventMigration = migration{name: "0087_inspect_proxy_event", stmt: []string{
	`CREATE TABLE IF NOT EXISTS inspect_proxy_event (
		id TEXT PRIMARY KEY,
		created_at TEXT NOT NULL,
		user_id TEXT NOT NULL DEFAULT '',
		token_id TEXT NOT NULL DEFAULT '',
		service_token_id TEXT NOT NULL DEFAULT '',
		host TEXT NOT NULL DEFAULT '',
		method TEXT NOT NULL DEFAULT '',
		path TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL DEFAULT '',
		protocol TEXT NOT NULL DEFAULT '',
		billing_mode TEXT NOT NULL DEFAULT '',
		client_app TEXT NOT NULL DEFAULT '',
		client_user_agent TEXT NOT NULL DEFAULT '',
		client_ip TEXT NOT NULL DEFAULT '',
		requested_model TEXT NOT NULL DEFAULT '',
		streaming INTEGER NOT NULL DEFAULT 0,
		http_status INTEGER NOT NULL DEFAULT 0,
		request_bytes BIGINT NOT NULL DEFAULT 0,
		response_bytes BIGINT NOT NULL DEFAULT 0,
		tokens_in BIGINT NOT NULL DEFAULT 0,
		tokens_out BIGINT NOT NULL DEFAULT 0,
		tokens_cached BIGINT NOT NULL DEFAULT 0,
		tokens_cache_write_5m BIGINT NOT NULL DEFAULT 0,
		tokens_cache_write_1h BIGINT NOT NULL DEFAULT 0,
		usage_reported INTEGER NOT NULL DEFAULT 0,
		finish_reason TEXT NOT NULL DEFAULT '',
		credential_kind TEXT NOT NULL DEFAULT '',
		credential_fingerprint TEXT NOT NULL DEFAULT '',
		provider_account_id TEXT NOT NULL DEFAULT '',
		provider_session_id TEXT NOT NULL DEFAULT '',
		latency_ms BIGINT NOT NULL DEFAULT 0,
		ttfb_ms BIGINT NOT NULL DEFAULT 0,
		observe_note TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_inspect_proxy_event_time ON inspect_proxy_event(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_inspect_proxy_event_user_time ON inspect_proxy_event(user_id, created_at)`,
}, down: []string{
	`DROP TABLE IF EXISTS inspect_proxy_event`,
}}

// inspectProxyPolicyMigration adds the policy outcome of a proxied call and
// lets a Security Gateway violation say which path found it. decision is
// allow, block or error (the check failed and the fail mode decided);
// empty for calls no policy check ran on (unrecognized paths). policy_reason
// is the blocking check kind or failure reason, never matched text.
// secgw_violation.source is empty for the /v1 gateway and "inspect_proxy"
// for the inspecting proxy, whose rows point at an inspect_proxy_event
// through request_id rather than at a usage event.
var inspectProxyPolicyMigration = migration{name: "0088_inspect_proxy_policy", stmt: []string{
	`ALTER TABLE inspect_proxy_event ADD COLUMN decision TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE inspect_proxy_event ADD COLUMN policy_reason TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE secgw_violation ADD COLUMN source TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE secgw_violation DROP COLUMN source`,
	`ALTER TABLE inspect_proxy_event DROP COLUMN policy_reason`,
	`ALTER TABLE inspect_proxy_event DROP COLUMN decision`,
}}

// inspectProxyCanonicalMigration rewrites calls recorded before the proxy
// named the vendor of every decrypted host and one id per tool: side calls
// and refused calls on a known host get that host's provider, and the
// User-Agent product tokens of known tools become the tool's id
// (claude-cli and claude-code are both claude-code). It mirrors
// inspectproxy.hostProvider and inspectproxy.clientApp. Data only, so
// forward-only: the old values were never distinct facts worth restoring.
var inspectProxyCanonicalMigration = migration{name: "0090_inspect_proxy_canonical", stmt: []string{
	`UPDATE inspect_proxy_event SET provider = CASE LOWER(host)
		WHEN 'api.anthropic.com' THEN 'anthropic'
		WHEN 'api.openai.com' THEN 'openai'
		WHEN 'chatgpt.com' THEN 'openai'
		WHEN 'api.x.ai' THEN 'xai'
		WHEN 'api.mistral.ai' THEN 'mistral'
		WHEN 'generativelanguage.googleapis.com' THEN 'google'
		WHEN 'cloudcode-pa.googleapis.com' THEN 'google'
		ELSE provider END
	WHERE provider = ''`,
	`UPDATE inspect_proxy_event SET client_app = CASE
		WHEN LOWER(client_app) IN ('claude-cli', 'claude-code') THEN 'claude-code'
		WHEN LOWER(client_app) LIKE 'codex%' THEN 'codex'
		WHEN LOWER(client_app) LIKE 'geminicli%' OR LOWER(client_app) = 'gemini-cli' THEN 'gemini-cli'
		WHEN LOWER(client_app) = 'grok-shell' THEN 'grok'
		WHEN LOWER(client_app) = 'qwencode' THEN 'qwen-code'
		WHEN LOWER(client_app) = 'opencode' THEN 'opencode'
		WHEN LOWER(client_app) = 'mistral-vibe' THEN 'mistral-vibe'
		ELSE client_app END
	WHERE LOWER(client_app) IN ('claude-cli', 'claude-code', 'gemini-cli', 'grok-shell', 'qwencode', 'opencode', 'mistral-vibe')
		OR LOWER(client_app) LIKE 'codex%' OR LOWER(client_app) LIKE 'geminicli%'`,
}}

// Inspect proxy policy decisions (InspectProxyEvent.Decision).
const (
	InspectDecisionAllow = "allow"
	InspectDecisionBlock = "block"
	InspectDecisionError = "error"
)

// SecgwSourceInspectProxy marks a violation the inspecting proxy found.
const SecgwSourceInspectProxy = "inspect_proxy"

// BillingModeSubscription marks a call paid for by the person's own vendor
// seat (Claude, ChatGPT or Google sign-in); BillingModeProviderKey a call
// made with a vendor API key the person holds. Neither is charged by Janus.
const (
	BillingModeSubscription = "subscription"
	BillingModeProviderKey  = "provider_api_key"
)

// InspectProxyEvent is one AI API call observed by the inspecting proxy.
type InspectProxyEvent struct {
	ID             string    `json:"id"`
	CreatedAt      time.Time `json:"created_at"`
	UserID         string    `json:"user_id"`
	TokenID        string    `json:"token_id"`
	ServiceTokenID string    `json:"service_token_id,omitempty"`
	Host           string    `json:"host"`
	Method         string    `json:"method"`
	// Path is the request path without its query string.
	Path        string `json:"path"`
	Provider    string `json:"provider"`
	Protocol    string `json:"protocol"`
	BillingMode string `json:"billing_mode"`
	ClientApp   string `json:"client_app"`
	UserAgent   string `json:"client_user_agent"`
	ClientIP    string `json:"client_ip"`
	// RequestedModel is the model named in the request body (or path).
	RequestedModel     string `json:"requested_model"`
	Streaming          bool   `json:"streaming"`
	HTTPStatus         int    `json:"http_status"`
	RequestBytes       int64  `json:"request_bytes"`
	ResponseBytes      int64  `json:"response_bytes"`
	TokensIn           int64  `json:"tokens_in"`
	TokensOut          int64  `json:"tokens_out"`
	TokensCached       int64  `json:"tokens_cached"`
	TokensCacheWrite5m int64  `json:"tokens_cache_write_5m"`
	TokensCacheWrite1h int64  `json:"tokens_cache_write_1h"`
	UsageReported      bool   `json:"usage_reported"`
	FinishReason       string `json:"finish_reason"`
	// CredentialKind says how the client authenticated to the vendor
	// (oauth, api_key); CredentialFingerprint is the first 12 hex of the
	// SHA-256 of the credential. The credential itself is never stored.
	CredentialKind        string `json:"credential_kind"`
	CredentialFingerprint string `json:"credential_fingerprint"`
	// ProviderAccountID is the vendor account the request names (Anthropic
	// metadata.user_id account, ChatGPT-Account-Id header).
	ProviderAccountID string `json:"provider_account_id"`
	ProviderSessionID string `json:"provider_session_id"`
	LatencyMs         int64  `json:"latency_ms"`
	TTFBMs            int64  `json:"ttfb_ms"`
	// ObserveNote explains a partial observation (request_truncated,
	// response_encoding_unsupported, upstream_error, …).
	ObserveNote string `json:"observe_note,omitempty"`
	// Decision is the policy outcome (InspectDecision*); empty when no
	// policy check ran. PolicyReason names the blocking check kind or the
	// failure, never the matched text.
	Decision     string `json:"decision,omitempty"`
	PolicyReason string `json:"policy_reason,omitempty"`
}

const inspectProxyColumns = `id, created_at, user_id, token_id, service_token_id, host, method, path, provider, protocol,
	billing_mode, client_app, client_user_agent, client_ip, requested_model, streaming, http_status, request_bytes,
	response_bytes, tokens_in, tokens_out, tokens_cached, tokens_cache_write_5m, tokens_cache_write_1h, usage_reported,
	finish_reason, credential_kind, credential_fingerprint, provider_account_id, provider_session_id, latency_ms,
	ttfb_ms, observe_note, decision, policy_reason`

// InsertInspectProxyEvent records one observed call. It never touches
// usage_event, quotas or spend.
func (s *Store) InsertInspectProxyEvent(ctx context.Context, e *InspectProxyEvent) error {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = nowUTC()
	}
	args := storableArgs([]any{e.ID, FormatTime(e.CreatedAt), e.UserID, e.TokenID, e.ServiceTokenID, e.Host, e.Method,
		e.Path, e.Provider, e.Protocol, e.BillingMode, e.ClientApp, e.UserAgent, e.ClientIP, e.RequestedModel,
		boolInt(e.Streaming), e.HTTPStatus, e.RequestBytes, e.ResponseBytes, e.TokensIn, e.TokensOut, e.TokensCached,
		e.TokensCacheWrite5m, e.TokensCacheWrite1h, boolInt(e.UsageReported), e.FinishReason, e.CredentialKind,
		e.CredentialFingerprint, e.ProviderAccountID, e.ProviderSessionID, e.LatencyMs, e.TTFBMs, e.ObserveNote,
		e.Decision, e.PolicyReason})
	if err := s.exec(ctx, `INSERT INTO inspect_proxy_event (`+inspectProxyColumns+`) VALUES (`+placeholders(len(args))+`)`, args...); err != nil {
		return fmt.Errorf("insert inspect proxy event: %w", err)
	}
	return nil
}

// ListInspectProxyEvents returns the newest observed calls first, at most
// limit (1–1000). userID narrows to one person when non-empty.
func (s *Store) ListInspectProxyEvents(ctx context.Context, userID string, limit int) ([]*InspectProxyEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	q := `SELECT ` + inspectProxyColumns + ` FROM inspect_proxy_event`
	args := []any{}
	if userID != "" {
		q += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list inspect proxy events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*InspectProxyEvent
	for rows.Next() {
		var e InspectProxyEvent
		var created string
		var streaming, reported int
		if err := rows.Scan(&e.ID, &created, &e.UserID, &e.TokenID, &e.ServiceTokenID, &e.Host, &e.Method, &e.Path,
			&e.Provider, &e.Protocol, &e.BillingMode, &e.ClientApp, &e.UserAgent, &e.ClientIP, &e.RequestedModel,
			&streaming, &e.HTTPStatus, &e.RequestBytes, &e.ResponseBytes, &e.TokensIn, &e.TokensOut, &e.TokensCached,
			&e.TokensCacheWrite5m, &e.TokensCacheWrite1h, &reported, &e.FinishReason, &e.CredentialKind,
			&e.CredentialFingerprint, &e.ProviderAccountID, &e.ProviderSessionID, &e.LatencyMs, &e.TTFBMs,
			&e.ObserveNote, &e.Decision, &e.PolicyReason); err != nil {
			return nil, fmt.Errorf("scan inspect proxy event: %w", err)
		}
		e.CreatedAt = ParseTime(created)
		e.Streaming = streaming != 0
		e.UsageReported = reported != 0
		out = append(out, &e)
	}
	return out, rows.Err()
}

// PurgeInspectProxyEvents deletes observed calls older than before; they
// follow the usage retention window.
func (s *Store) PurgeInspectProxyEvents(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.runner(ctx).ExecContext(ctx, s.rebind(`DELETE FROM inspect_proxy_event WHERE created_at < ?`), FormatTime(before))
	if err != nil {
		return 0, fmt.Errorf("purge inspect proxy events: %w", err)
	}
	return res.RowsAffected()
}
