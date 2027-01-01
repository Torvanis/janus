package httpapi

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// handleMe returns the caller's profile with groups, teams, and effective role.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	groups, err := s.Store.GroupNamesForUser(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	teams, err := s.Store.TeamsForUser(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	sessionCount, err := s.Sessions.Count(r.Context(), user.ID)
	if err != nil {
		sessionCount = 1
	}
	flags, err := s.Store.FeatureFlags(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	activeTeam, err := s.selectedTeamID(r.Context(), user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	personalSubs, err := s.subscriptionsAvailable(r.Context())
	if err != nil {
		// A settings read failure must not break /me; the page just hides.
		s.Logger.WarnContext(r.Context(), "read personal subscription setting", "error", err.Error())
		personalSubs = false
	}
	leads := []string{}
	for _, t := range teams {
		if t.Role == "leader" {
			leads = append(leads, t.ID)
		}
	}
	chatOK, chatWhy := s.chatAllowedFor(r.Context(), user)
	WriteJSON(w, http.StatusOK, map[string]any{
		// The EFFECTIVE role, not the stored column. A user promoted through
		// an admin group has full admin capability at the API, but their
		// sticky role stays "user" — reporting that here made the SPA hide
		// the admin navigation from someone the gateway was already treating
		// as an administrator. stored_role and admin_via_group travel
		// alongside so the UI can explain WHERE the capability comes from
		// rather than leaving the viewer to guess.
		"id": user.ID, "email": user.Email, "name": user.Name, "role": effectiveRole(user),
		"stored_role":     user.Role,
		"admin_via_group": user.AdminViaGroup,
		"is_active":       user.IsActive, "timezone": user.Timezone, "locale": user.Locale,
		"created_at": user.CreatedAt, "last_login_at": user.LastLoginAt,
		"groups": groups, "teams": teams, "leads_teams": leads, "active_team_id": activeTeam,
		"active_sessions": sessionCount, "feature_flags": flags,
		"endpoint": s.Config.PublicURL + "/v1",
		// Local-only mode (JANUS_LOCAL_ONLY): the SPA hides every
		// cost/spend/pricing surface when true.
		"local_only": s.Config.LocalOnly,
		// chat_enabled is Administration → Chat's on/off switch for the
		// instance; chat_available is whether this person may use Chat
		// (that switch plus any access restriction). Shared chats open
		// whenever chat_enabled is true.
		"chat_enabled":   s.chatAdmin(r.Context()).Enabled,
		"chat_available": chatOK,
		// Why Chat is unavailable (instance off / not in the allowed
		// groups), so the SPA can explain instead of hiding silently.
		"chat_unavailable_reason": chatWhy,
		// Whether the Subscriptions page (personal vendor plans) is offered:
		// the administrator's switch, and never in offline mode.
		"personal_subscriptions": personalSubs,
		"content_capture":        s.contentCaptureNotice(r.Context(), user),
		// Whether the inspecting proxy is on, so the SPA offers the
		// "Connect a subscription tool" page.
		"inspect_proxy": s.inspectProxyOn(),
		// Whether coding tools sent Janus built-in checks in the last 30
		// days, so the SPA offers the JANUS_API_KEY step of "Connect a tool".
		"tool_checks": s.toolHooksInUse(r.Context()),
		// License banner state for the shell (edition/status only; the full
		// claims are admin-only under /admin/system/license).
		"license": s.licenseSummary(),
		// Session limits in force, so the app can warn before an idle
		// sign-out and send the person to the sign-in page when it happens.
		"session": s.sessionInfo(r),
		// This session was opened with a temporary or expired password: the
		// app shows only the change-password page.
		"password_change_required": SessionFrom(r.Context()).PasswordChangeRequired(),
		// The password rules local accounts must meet (forms show them).
		"password_policy": s.Store.SecurityPolicy(r.Context()).Passwords,
	})
}

// handleUpdatePreferences stores viewer-owned display settings.
func (s *Server) handleUpdatePreferences(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	var body struct {
		Timezone string `json:"timezone"`
		Locale   string `json:"locale"`
	}
	// Start from the stored values: a field the caller leaves out is kept.
	body.Timezone, body.Locale = user.Timezone, user.Locale
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if len(body.Timezone) > 64 || len(body.Locale) > 32 {
		WriteError(w, r, ErrInvalidRequest("Timezone and locale values are too long.").WithParam("timezone"))
		return
	}
	if err := s.Store.UpdateUserPreferences(r.Context(), user.ID, body.Timezone, body.Locale); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"timezone": body.Timezone, "locale": body.Locale})
}

// handleRevokeSessions signs the caller out of every browser.
func (s *Server) handleRevokeSessions(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	if err := s.Sessions.DeleteForUser(r.Context(), user.ID); err != nil {
		WriteError(w, r, err)
		return
	}
	s.authAudit(r, "sign_out_everywhere", user, "", store.AuditSuccess, nil)
	WriteJSON(w, http.StatusOK, map[string]any{"revoked": true})
}

// --- Tokens ------------------------------------------------------------------

// handleListTokens returns the caller's credentials, each with its 30-day
// usage aggregate. "Which of my tokens is actually doing the work" is the
// question this page exists to answer, and a last-used timestamp alone cannot:
// it distinguishes a token used once from one serving thousands of requests.
//
// Tokens serialize via store.Token.MarshalJSON, which emits revoked_at as ""
// while a token is active — the UI relies on the field being falsy to
// badge/filter tokens as active rather than revoked. The usage fields are
// merged on top of that encoding rather than replacing it.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	tokens, err := s.Store.ListTokens(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	now := time.Now().UTC()
	start := now.AddDate(0, 0, -30)
	// One grouped query for every token's figures, not two per token.
	window := store.UsageScope{UserID: user.ID, Start: start, End: now}
	totalsByToken, err := s.Store.AggregateUsageBy(r.Context(), window, "token")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	modelsByToken, err := s.Store.BreakdownUsageBy(r.Context(), window, "token", "model")
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rows := make([]map[string]any, 0, len(tokens))
	for _, tok := range tokens {
		// Re-encode through the token's own MarshalJSON so the revoked_at ==
		// "" contract above is preserved exactly, then decorate.
		encoded, err := json.Marshal(tok)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		row := map[string]any{}
		if err := json.Unmarshal(encoded, &row); err != nil {
			WriteError(w, r, err)
			return
		}
		totals := totalsByToken[tok.ID]
		models := modelsByToken[tok.ID]
		topModel := ""
		if len(models) > 0 {
			topModel = models[0].Key
		}
		row["requests_30d"] = totals.Requests
		row["tokens_in_30d"] = totals.TokensIn
		row["tokens_out_30d"] = totals.TokensOut
		row["errors_30d"] = totals.ErrorCount
		row["spend_30d_usd"] = usage.USD(totals.CostNano)
		row["top_model_30d"] = topModel
		row["model_count_30d"] = len(models)
		rows = append(rows, row)
	}
	WriteJSON(w, http.StatusOK, map[string]any{"tokens": rows})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	var body struct {
		Description string `json:"description"`
		TeamID      string `json:"team_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	body.Description = strings.TrimSpace(body.Description)
	if body.Description == "" {
		WriteError(w, r, ErrInvalidRequest("Give the token a description so you can recognize it later.").WithParam("description"))
		return
	}
	if len(body.Description) > 100 {
		WriteError(w, r, ErrInvalidRequest("Descriptions are limited to 100 characters.").WithParam("description"))
		return
	}
	token, plaintext, err := s.Store.CreateTeamToken(r.Context(), user.ID, body.Description, body.TeamID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// A new credential is always on the record, with how it was asked for: a
	// token minted with another token (allowed, for automation that rotates
	// its own credentials) names the token that minted it.
	created := map[string]any{"description": token.Description, "prefix": token.Prefix, "created_with": "browser session"}
	if token.TeamID != "" {
		created["team_id"] = token.TeamID
	}
	if via := TokenFrom(r.Context()); via != nil {
		created["created_with"] = "api token"
		created["created_with_token_id"] = via.ID
		created["created_with_token_prefix"] = via.Prefix
	}
	s.audit(r, "token_created", "token", token.ID, nil, created)
	WriteJSON(w, http.StatusCreated, map[string]any{
		"token": token,
		// Returned exactly once: only the digest is persisted.
		"value":   plaintext,
		"warning": "Copy this value now. Janus stores only a hash and cannot show it again.",
	})
}

func (s *Server) handleTokenDetail(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	token, err := s.Store.TokenByID(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && token.Kind != "") {
		// Gateway-owned credentials (Janus Chat attribution) are not user
		// tokens: they cannot be viewed, revoked or reported on here.
		WriteError(w, r, ErrNotFoundf("That token"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if token.UserID != user.ID && !user.IsAdmin() {
		WriteError(w, r, ErrForbidden("That token belongs to another user."))
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"token": token})
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	id := chi.URLParam(r, "id")
	token, err := s.Store.TokenByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && token.Kind != "") {
		// Gateway-owned credentials (Janus Chat attribution) are not user
		// tokens: they cannot be viewed, revoked or reported on here.
		WriteError(w, r, ErrNotFoundf("That token"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if token.UserID != user.ID && !user.IsAdmin() {
		WriteError(w, r, ErrForbidden("That token belongs to another user."))
		return
	}
	if err := s.Store.RevokeToken(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	// Revocation must be immediate, so the credential cache is dropped at once.
	s.InvalidateTokenCache()
	if err := s.appendAudit(r.Context(), &store.AuditEntry{
		ActorUserID: user.ID, ActorLabel: user.Email, Action: "token_revoked",
		ResourceType: "token", ResourceID: id, OldValue: `{"revoked":false}`, NewValue: `{"revoked":true}`,
	}); err != nil {
		s.Logger.ErrorContext(r.Context(), "audit token revocation", "error", err.Error())
	}
	WriteJSON(w, http.StatusOK, map[string]any{"id": id, "revoked_at": time.Now().UTC()})
}

// handleReissueToken mints a new token with the same name and context as an
// existing one and returns its value once, like create. When revoke_old is
// true and the old token is still active it is revoked in the same
// transaction. Browser session only (the same rule as changing a token's
// team): a leaked key must not be able to rotate itself out from under its
// owner. Owner only: an admin would otherwise receive someone else's secret.
func (s *Server) handleReissueToken(w http.ResponseWriter, r *http.Request) {
	if SessionFrom(r.Context()) == nil || TokenFrom(r.Context()) != nil {
		WriteError(w, r, ErrForbidden("Sign in to Janus to re-issue a token."))
		return
	}
	var body struct {
		RevokeOld bool `json:"revoke_old"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	user := UserFrom(r.Context())
	res, err := s.Store.ReissueToken(r.Context(), chi.URLParam(r, "id"), user.ID, body.RevokeOld)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That token"))
		return
	}
	var invalid *store.ValidationError
	if errors.As(err, &invalid) && invalid.Field == "team_id" {
		WriteError(w, r, ErrInvalidRequest("You are no longer an active member of this token's team, so it cannot be re-issued there. Create a new token in another context instead.").WithParam("team_id"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if res.RevokedOld {
		// Revocation must be immediate, so the credential cache is dropped at once.
		s.InvalidateTokenCache()
	}
	// The same two records as create and revoke, so the Audit page's existing
	// filters find them; each names the other token.
	created := map[string]any{
		"description": res.Token.Description, "prefix": res.Token.Prefix, "created_with": "browser session",
		"reissued_from": res.Old.ID, "reissued_from_prefix": res.Old.Prefix,
	}
	if res.Token.TeamID != "" {
		created["team_id"] = res.Token.TeamID
	}
	s.audit(r, "token_created", "token", res.Token.ID, nil, created)
	if res.RevokedOld {
		s.audit(r, "token_revoked", "token", res.Old.ID,
			map[string]any{"revoked": false},
			map[string]any{"revoked": true, "reason": "reissued", "replaced_by": res.Token.ID, "replaced_by_prefix": res.Token.Prefix})
	}
	WriteJSON(w, http.StatusCreated, map[string]any{
		"token": res.Token,
		// Returned exactly once: only the digest is persisted.
		"value":       res.Plaintext,
		"warning":     "Copy this value now. Janus stores only a hash and cannot show it again.",
		"revoked_old": res.RevokedOld,
	})
}

// --- Models ------------------------------------------------------------------

// handleListModels returns the models the caller may use, filtered by grants.
// Each entry carries both the native upstream name ("name") and the admin-set
// alias ("display_name", empty when never renamed) so the catalog UI can show
// the friendly name while keeping provider provenance visible — and so users
// can correlate a renamed model with the provider's own documentation.
//
// Managed models are returned in a parallel "managed_models" list rather than
// merged into "models": they are a different kind of thing (an alias with a
// visible target) and the UI renders them as their own card so a user can see
// what the alias currently points at.
//
// Each real model also carries live health: the owning upstream's last probe
// result (the same reachable/latency verdict the admin Upstreams page shows)
// and the model's own error rate over the trailing store.ModelHealthWindow, so
// a user can tell "this model is down right now" from "I am doing it wrong"
// before they open a ticket. See attachModelHealth.
func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	catalog, err := s.grantedCatalog(r.Context(), user, nil)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.attachModelHealth(r.Context(), catalog.Models); err != nil {
		WriteError(w, r, err)
		return
	}
	// Chat asks every minute and does not show them.
	if r.URL.Query().Get("activity") != "false" {
		if err := s.attachModelActivity(r.Context(), catalog); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	// The same answer the proxy acts on, so Chat offers "Off" exactly
	// where it will be honored.
	for _, m := range catalog.Models {
		m.ThinkingOff = thinkingOffSwitch(m)
	}
	// The caller's own connected plans (my/<provider>/<model>), the same
	// list /v1/models appends. They are not grants and never depend on the
	// "Working under" selection: the owner's plan pays, wherever they work.
	// A failure here hides them rather than failing the whole catalog.
	personal, err := s.personalCatalog(r.Context(), user)
	if err != nil {
		s.Logger.WarnContext(r.Context(), "list personal subscription models", "error", err.Error())
		personal = nil
	}
	if personal == nil {
		personal = []map[string]any{}
	}
	s.childFilterCatalog(r.Context(), user, &catalog, &personal)
	WriteJSON(w, http.StatusOK, map[string]any{
		"models":          catalog.Models,
		"managed_models":  catalog.Managed,
		"personal_models": personal,
	})
}

// attachModelHealth fills the health fields of every model in place: upstream
// probe state joined from the upstream table, and the 10-minute error rollup
// from usage_event (two queries total, whatever the catalog size). It is
// deliberately NOT part of grantedCatalog, which also backs the hot
// OpenAI-compatible GET /v1/models listing where SDKs neither need nor
// understand these fields.
func (s *Server) attachModelHealth(ctx context.Context, models []*store.Model) error {
	if len(models) == 0 {
		return nil
	}
	upstreams, err := s.Store.ListUpstreams(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]*store.Upstream, len(upstreams))
	for _, up := range upstreams {
		byID[up.ID] = up
	}
	stats, err := s.Store.ModelHealthStats(ctx, time.Now().Add(-store.ModelHealthWindow))
	if err != nil {
		return err
	}
	for _, m := range models {
		m.SetHealth(byID[m.UpstreamID], stats[m.ID])
	}
	return nil
}

const (
	// modelPerfCacheTTL bounds how stale a model's response figures may be.
	modelPerfCacheTTL = time.Minute
	// modelActivityCacheTTL is the same for the catalog's 7-day averages,
	// which take a read of the last 14 days of the request log.
	modelActivityCacheTTL = 10 * time.Minute
)

// attachModelActivity fills each catalog entry's 7-day jobs/day trend and
// generation speed. Aliases show their current target's figures, because
// alias traffic is recorded against the model it resolved to.
func (s *Server) attachModelActivity(ctx context.Context, catalog GrantedCatalog) error {
	if len(catalog.Models) == 0 && len(catalog.Managed) == 0 {
		return nil
	}
	stats, err := cachedRead(&s.activityCache, "model_activity", func() (map[string]store.ModelActivity, error) {
		return s.Store.ModelActivityStats(ctx, time.Now())
	})
	if err != nil {
		return err
	}
	for _, m := range catalog.Models {
		a := stats[m.ID]
		m.Activity = &a
	}
	for _, mm := range catalog.Managed {
		a := stats[mm.TargetModelID]
		mm.Activity = &a
	}
	return nil
}

// modelPerfDays and modelPerfBucket shape a model's figures on the user's
// model pop-up: a seven-day average plus one point per day.
const (
	modelPerfDays   = 7
	modelPerfBucket = 24 * time.Hour
)

// ModelPerformanceSummary is one model's response figures for the user
// catalog: org-wide aggregates only (no per-user rows), the same definitions
// as the admin Overview's model charts (store.ModelPerformance).
type ModelPerformanceSummary struct {
	ModelID       string     `json:"model_id"`
	Days          int        `json:"days"`
	Buckets       []string   `json:"buckets"`
	BucketSeconds int64      `json:"bucket_seconds"`
	Requests      int64      `json:"requests"`
	AvgTTFTMs     *float64   `json:"avg_ttft_ms"`
	TTFTSamples   int64      `json:"ttft_samples"`
	TTFTSer       []*float64 `json:"ttft_ms_series"`
	AvgOutput     *float64   `json:"avg_output_tokens"`
	OutputSer     []*float64 `json:"output_tokens_series"`
	CacheReported bool       `json:"cache_reported"`
	CacheHitRate  *float64   `json:"cache_hit_rate"`
	CacheHitSer   []*float64 `json:"cache_hit_rate_series"`
}

// handleModelPerformance serves GET /api/v1/models/{id}/performance: the
// last seven days of time to first token, output size and cache hit rate for
// one model the caller can see. {id} is a model id or a managed model id (an
// alias shows its current target's figures, like the catalog's activity).
// Anything outside the caller's catalog, including a model a Family profile
// blocks, is a 404, so the endpoint never confirms a model exists.
func (s *Server) handleModelPerformance(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	id := chi.URLParam(r, "id")
	catalog, err := s.grantedCatalog(r.Context(), user, nil)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.childFilterCatalog(r.Context(), user, &catalog, nil)
	modelID := ""
	for _, m := range catalog.Models {
		if m.ID == id {
			modelID = m.ID
		}
	}
	for _, mm := range catalog.Managed {
		if mm.ID == id {
			modelID = mm.TargetModelID
		}
	}
	if modelID == "" {
		WriteError(w, r, ErrNotFoundf("Model"))
		return
	}
	out, err := cachedRead(&s.perfCache, "model_performance:"+modelID, func() (ModelPerformanceSummary, error) {
		now := time.Now().UTC()
		series, err := s.Store.ModelPerformanceSeriesFor(r.Context(),
			store.UsageScope{Start: now.Add(-modelPerfBucket * modelPerfDays), End: now},
			modelPerfBucket, modelPerfDays, store.PerfSelect{ModelIDs: []string{modelID}, OnlyChosen: true})
		if err != nil {
			return ModelPerformanceSummary{}, err
		}
		sum := ModelPerformanceSummary{
			ModelID: modelID, Days: modelPerfDays, Buckets: series.Buckets, BucketSeconds: series.BucketSeconds,
			TTFTSer: make([]*float64, modelPerfDays), OutputSer: make([]*float64, modelPerfDays), CacheHitSer: make([]*float64, modelPerfDays),
		}
		if len(series.Models) == 1 {
			m := series.Models[0]
			sum.Requests = m.Requests
			sum.AvgTTFTMs, sum.TTFTSamples, sum.TTFTSer = m.AvgTTFTMs, m.TTFTSamples, m.TTFTSer
			sum.AvgOutput, sum.OutputSer = m.AvgOutputTokens, m.OutputTokensSer
			sum.CacheReported, sum.CacheHitRate, sum.CacheHitSer = m.CacheReported, m.CacheHitRate, m.CacheHitSer
		}
		return sum, nil
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, out)
}

// GrantedCatalog is everything a principal may address: real models and
// managed aliases, each already labeled with how access was obtained.
type GrantedCatalog struct {
	Models  []*store.Model
	Managed []*store.ManagedModel
}

// grantedCatalog resolves the full addressable catalog for either principal
// kind. It is the single source of truth for "what may this caller use",
// shared by GET /api/v1/models and GET /v1/models so the web catalog and the
// OpenAI-compatible listing can never disagree.
//
// A managed alias is included only when it is servable: a disabled alias, or
// one whose underlying model has gone missing or been disabled, is withheld
// rather than advertised as usable. Broken aliases are an admin's problem to
// see (the admin console badges them), not something to offer to callers who
// would only get an error.
//
// The same goes for upstreams: a model whose upstream is disabled is left
// out even when granted (store.Model.Live), and so is a managed model none of
// whose targets is live (store.ManagedModel.ServesLive; a router counts when
// its default or any route can serve). Grants are untouched, so re-enabling
// the upstream brings everything back. A request that names a hidden model
// still fails exactly as before (upstream unavailable).
func (s *Server) grantedCatalog(ctx context.Context, user *store.User, serviceToken *store.ServiceToken) (GrantedCatalog, error) {
	l := lookupsFrom(ctx)
	if l == nil || user == nil || serviceToken != nil {
		return s.readGrantedCatalog(ctx, user, serviceToken)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c, ok := l.catalogs[user.ID]; ok {
		return c, nil
	}
	c, err := s.readGrantedCatalog(ctx, user, nil)
	if err == nil {
		l.catalogs[user.ID] = c
	}
	return c, err
}

func (s *Server) readGrantedCatalog(ctx context.Context, user *store.User, serviceToken *store.ServiceToken) (GrantedCatalog, error) {
	subject := store.GrantSubject{}
	if serviceToken != nil {
		subject.ServiceTokenID = serviceToken.ID
	} else if user != nil {
		groupIDs, teamIDs, err := s.principalContext(ctx, user)
		if err != nil {
			return GrantedCatalog{}, err
		}
		subject.UserID = user.ID
		subject.GroupIDs = groupIDs
		if len(teamIDs) > 0 {
			subject.TeamID = teamIDs[0]
		}
	}
	granted, err := s.Store.GrantedIDsFor(ctx, subject)
	if err != nil {
		return GrantedCatalog{}, err
	}

	out := GrantedCatalog{Models: []*store.Model{}, Managed: []*store.ManagedModel{}}
	// Every live model, granted or not: managed models are judged by
	// their targets, which the caller need not hold a grant on.
	models, err := s.Store.ListModels(ctx, store.ModelFilter{Status: store.ModelEnabled, Live: true})
	if err != nil {
		return GrantedCatalog{}, err
	}
	live := make(map[string]bool, len(models))
	for _, m := range models {
		live[m.ID] = true
		if source, ok := granted[m.ID]; ok {
			m.GrantSource = source
			out.Models = append(out.Models, m)
		}
	}
	managed, err := s.Store.ListManagedModels(ctx, store.ManagedModelFilter{Status: store.ManagedModelEnabled})
	if err != nil {
		return GrantedCatalog{}, err
	}
	liveTarget := s.managedRule(ctx, managed, live, (*store.ManagedModel).ServesLive)
	for _, mm := range managed {
		source, ok := granted[mm.ID]
		if !ok || !mm.Servable || !liveTarget(mm) {
			continue
		}
		mm.GrantSource = source
		out.Managed = append(out.Managed, mm)
	}
	return out, nil
}

// managedRule returns the test grantedCatalog applies to each enabled
// managed model: can any of its targets serve, given which catalog models
// are live? (Or, for Chat, which respond: serves is the rule for one alias or
// pool.) Everything is read from the lists already loaded (routers' route
// tables come through the revision-tagged config cache), so the catalog stays
// a fixed number of queries whatever its size.
func (s *Server) managedRule(ctx context.Context, managed []*store.ManagedModel, live map[string]bool,
	serves func(*store.ManagedModel, func(string) bool) bool) func(*store.ManagedModel) bool {
	byID := make(map[string]*store.ManagedModel, len(managed))
	for _, mm := range managed {
		byID[mm.ID] = mm
	}
	isLive := func(id string) bool { return live[id] }
	// aliasLive judges a non-router managed model (alias or pool).
	aliasLive := func(mm *store.ManagedModel) bool {
		return mm.Kind != store.ManagedKindRouter && serves(mm, isLive)
	}
	return func(mm *store.ManagedModel) bool {
		if mm.Kind != store.ManagedKindRouter {
			return aliasLive(mm)
		}
		_, cfg, err := s.routerConfig(ctx, mm.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			// A storage blip must not hide a router that may well serve.
			s.Logger.WarnContext(ctx, "router config unavailable; listing router", "router", mm.Name, "error", err.Error())
			return true
		}
		for _, id := range store.RouterModelIDs(mm, cfg) {
			if live[id] {
				return true
			}
			// Disabled aliases are not in byID: they cannot serve a route.
			if target, ok := byID[id]; ok && target.Status == store.ManagedModelEnabled && aliasLive(target) {
				return true
			}
		}
		return false
	}
}

func (s *Server) grantedModels(r *http.Request, user *store.User) ([]*store.Model, error) {
	catalog, err := s.grantedCatalog(r.Context(), user, nil)
	if err != nil {
		return nil, err
	}
	return catalog.Models, nil
}

// --- Request log -------------------------------------------------------------

// requestFilter builds the store.RequestFilter for the request-log endpoints.
// It is user-scoped by default (UserID = caller); admins may widen it with
// scope=all or retarget it with user_id=<id> (see the override notes below).
func (s *Server) requestFilter(r *http.Request, user *store.User) store.RequestFilter {
	start, end, _ := rangeBounds(r)
	f := store.RequestFilter{
		UserID:   user.ID,
		TokenID:  r.URL.Query().Get("token_id"), // Narrows the authorized user scope; never widens it.
		Model:    r.URL.Query().Get("model"),
		Modality: r.URL.Query().Get("modality"),
		Status:   r.URL.Query().Get("status"),
		Sort:     r.URL.Query().Get("sort"),
		Limit:    queryInt(r, "limit", 50),
		Offset:   queryInt(r, "offset", 0),
		// accounting=<token_accounting_method> lists the requests behind
		// one metering outcome (the System page links here for gaps).
		Accounting: r.URL.Query().Get("accounting"),
		Source:     r.URL.Query().Get("source"),
		// Usage-insights labels are an admin view of org traffic.
		Classified: adminOnly(user, r.URL.Query().Get("classified")),
	}
	// request_id=<id> finds one request (the pricing accuracy report and
	// Security link to it). A request id names one request whenever it ran,
	// so the time range does not apply.
	f.RequestID = r.URL.Query().Get("request_id")
	f.VoiceCallID = r.URL.Query().Get("voice_call_id")
	if r.URL.Query().Get("range") != "" && f.RequestID == "" {
		f.Start, f.End = start, end
	}
	// The gateway's own classifier calls are hidden unless asked for: they
	// share the caller's request_id so their cost stays attributable, but
	// they are platform overhead, not requests a person made. A request's
	// detail drawer shows its own classifier runs regardless.
	if user.IsAdmin() && r.URL.Query().Get("include_internal") == "true" {
		f.IncludeInternal = true
	}
	applyTokenSizeParams(r, &f)
	// Admins arriving from a report narrow by the report's team and model
	// keys (team_id: the team recorded on each request; model_id: the
	// reports' model dimension).
	if user.IsAdmin() {
		if v := r.URL.Query().Get("team_id"); v != "" {
			f.TeamIDs = []string{v}
		}
		f.ModelKey = r.URL.Query().Get("model_id")
	}
	// A user's own request log is human traffic by definition: service-token
	// requests belong to no user, so they can never appear here.
	//
	// Admin overrides: scope=all widens to every user; user_id narrows to one
	// specific user and wins over scope=all so the admin log viewer can keep
	// scope=all in the URL while filtering by person.
	if user.IsAdmin() && r.URL.Query().Get("scope") == "all" {
		f.UserID = ""
		// scope=all means "everything the gateway served", including
		// integration traffic — an admin investigating an incident must be
		// able to see service-token requests in the same timeline.
		f.Principal = store.PrincipalAny
	}
	if user.IsAdmin() && r.URL.Query().Get("user_id") != "" {
		f.UserID = r.URL.Query().Get("user_id")
		f.Principal = store.PrincipalUsers
	}
	// Admins may narrow the log to one integration credential, which is what
	// the service-token detail page links into.
	if user.IsAdmin() && r.URL.Query().Get("service_token_id") != "" {
		f.UserID = ""
		f.ServiceTokenID = r.URL.Query().Get("service_token_id")
		f.Principal = store.PrincipalAny
	}
	// principal=service_tokens shows only integration traffic across the org.
	if user.IsAdmin() {
		switch r.URL.Query().Get("principal") {
		case "service_tokens":
			f.UserID = ""
			f.Principal = store.PrincipalServiceTokens
		case "users":
			f.Principal = store.PrincipalUsers
		}
	}
	return f
}

// applyTokenSizeParams reads the token-size threshold query parameters
// (tokens_in_gt, tokens_in_lt, tokens_out_gt, tokens_out_lt) onto a request
// filter. Each is a strict comparison; a missing or non-numeric value leaves
// that bound unset rather than failing the whole request, because these are
// optional narrowing filters on a read-only listing.
func applyTokenSizeParams(r *http.Request, f *store.RequestFilter) {
	parse := func(key string) *int64 {
		raw := strings.TrimSpace(r.URL.Query().Get(key))
		if raw == "" {
			return nil
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil
		}
		return &n
	}
	f.TokensInGT = parse("tokens_in_gt")
	f.TokensInLT = parse("tokens_in_lt")
	f.TokensOutGT = parse("tokens_out_gt")
	f.TokensOutLT = parse("tokens_out_lt")
}

// isAdminCrossUserRequestQuery reports whether the caller is an admin using
// one of the cross-user request-log overrides (scope=all or user_id). Only
// such responses carry the owning user's identity per event.
func isAdminCrossUserRequestQuery(r *http.Request, user *store.User) bool {
	if !user.IsAdmin() {
		return false
	}
	q := r.URL.Query()
	return q.Get("scope") == "all" || q.Get("user_id") != "" ||
		q.Get("service_token_id") != "" || q.Get("principal") != ""
}

// attachRequestOwners resolves each event's owning user into the transient
// UserEmail/UserName fields so admins can tell whose request a row is.
// Lookups are memoised per call; a deleted/unknown owner simply stays blank.
func (s *Server) attachRequestOwners(ctx context.Context, events []*store.UsageEvent) {
	cache := map[string]*store.User{}
	// Service-token names are resolved once for the whole page: a log of 500
	// integration requests should not issue 500 lookups.
	var serviceNames map[string]string
	for _, e := range events {
		if e.ServiceTokenID != "" {
			if serviceNames == nil {
				names, err := s.Store.ServiceTokenNames(ctx)
				if err != nil {
					names = map[string]string{}
				}
				serviceNames = names
			}
			if name, ok := serviceNames[e.ServiceTokenID]; ok {
				e.ServiceTokenName = name
			} else {
				e.ServiceTokenName = "Deleted service token"
			}
			continue
		}
		owner, seen := cache[e.UserID]
		if !seen {
			u, err := s.Store.UserByID(ctx, e.UserID)
			if err != nil {
				u = nil
			}
			owner = u
			cache[e.UserID] = owner
		}
		if owner != nil {
			e.UserEmail = owner.Email
			e.UserName = owner.Name
		}
	}
}

// adminOnly returns v for an administrator and "" for anyone else.
func adminOnly(user *store.User, v string) string {
	if user == nil || !user.IsAdmin() {
		return ""
	}
	return v
}

// attachClassificationTags adds each request's Usage insights label (and
// how it was produced: inline or background, timing, classifier) to an
// admin request-log page.
func (s *Server) attachClassificationTags(ctx context.Context, events []*store.UsageEvent) {
	ids := make([]string, 0, len(events))
	for _, e := range events {
		ids = append(ids, e.RequestID)
	}
	tags, err := s.Store.ClassificationTagsForRequests(ctx, ids)
	if err != nil {
		s.Logger.WarnContext(ctx, "classification: request tags", "error", err.Error())
		return
	}
	for _, e := range events {
		if t, ok := tags[e.RequestID]; ok {
			t := t
			e.ClassificationTag = &t
		}
	}
}

// handleListRequests serves GET /api/v1/requests. Responses are user-scoped
// unless an admin uses the scope=all / user_id overrides, in which case each
// event is enriched with the owning user's identity for the admin log viewer.
func (s *Server) handleListRequests(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	filter := s.requestFilter(r, user)
	if v := r.URL.Query().Get("count_up_to"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1_000_000 {
			WriteError(w, r, ErrInvalidRequest("count_up_to must be a whole number from 1 to 1000000.").WithParam("count_up_to"))
			return
		}
		filter.CountUpTo = n
	}
	events, total, err := s.Store.ListRequests(r.Context(), filter)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	more := filter.CountUpTo > 0 && total > filter.CountUpTo
	if more {
		total = filter.CountUpTo
	}
	if isAdminCrossUserRequestQuery(r, user) {
		s.attachRequestOwners(r.Context(), events)
		s.attachCaptureMarkers(r.Context(), events)
		s.attachClassificationTags(r.Context(), events)
	}
	out := map[string]any{"requests": events, "total_count": total, "total_is_more": more}
	runs, err := s.ownClassifierCost(r, user, filter, events)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if runs.Runs > 0 {
		out["classifier_cost"] = runs
	}
	WriteJSON(w, http.StatusOK, out)
}

// ownClassifierCost puts on a page of a person's own request log what the
// classifier runs of each request cost them, and returns the sum for the whole
// log. All of it is empty unless the administrator chose, now or earlier, to
// add the runs to the request. Administrators who look at the log of others
// have the runs themselves.
func (s *Server) ownClassifierCost(r *http.Request, user *store.User, f store.RequestFilter, events []*store.UsageEvent) (store.ChargedRuns, error) {
	if s.Config.LocalOnly || f.IncludeInternal || isAdminCrossUserRequestQuery(r, user) {
		return store.ChargedRuns{}, nil
	}
	runs, err := s.Store.ChargedRuns(r.Context(), f)
	if err != nil || runs.Runs == 0 {
		return runs, err
	}
	return runs, s.Store.AttachClassifierCost(r.Context(), f, events)
}

// handleRequestFacets lists the (kind, model) pairs with request counts in
// the caller's current request-log scope, ignoring the kind and model
// filters themselves, so the page's filters offer only what happened.
func (s *Server) handleRequestFacets(w http.ResponseWriter, r *http.Request) {
	facets, err := s.Store.RequestFacets(r.Context(), s.requestFilter(r, UserFrom(r.Context())))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"facets": facets})
}

// handleExportRequests streams the current filter as CSV. Under an admin
// cross-user query (scope=all / user_id) the header gains user identity
// columns; the user-scoped export keeps its historical column set.
func (s *Server) handleExportRequests(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	filter := s.requestFilter(r, user)
	// Export up to 5000 rows. The store clamps any page larger than 500, so
	// page through it rather than asking for one oversized page (a single
	// Limit:5000 call would be silently clamped to the 50-row default).
	const exportCap = 5000
	const pageSize = 500
	var events []*store.UsageEvent
	total := 0
	for len(events) < exportCap {
		filter.Limit = pageSize
		filter.Offset = len(events)
		page, t, err := s.Store.ListRequests(r.Context(), filter)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		total = t
		events = append(events, page...)
		if len(page) < pageSize {
			break
		}
	}
	if len(events) > exportCap {
		events = events[:exportCap]
	}
	runs, err := s.ownClassifierCost(r, user, filter, nil)
	for start := 0; err == nil && runs.Runs > 0 && start < len(events); start += pageSize {
		err = s.Store.AttachClassifierCost(r.Context(), filter, events[start:min(start+pageSize, len(events))])
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="janus-requests.csv"`)
	truncated := total > len(events)
	if truncated {
		// Machine-readable signal for API consumers; the marker row below is
		// the human-visible one (the browser download can't surface headers).
		w.Header().Set("X-Janus-Truncated", "true")
		w.Header().Set("X-Janus-Total-Rows", strconv.Itoa(total))
	}
	// Admin cross-user exports carry the owning user's identity per row; the
	// user-scoped export keeps its historical column set unchanged.
	crossUser := isAdminCrossUserRequestQuery(r, user)
	if crossUser {
		s.attachRequestOwners(r.Context(), events)
	}
	cw := csv.NewWriter(w)
	defer cw.Flush()
	// tokens_in is the whole prompt (cached tokens and cache writes
	// included, as providers bill them); the cache columns beside it are its
	// parts, so the canonical cache hit rate — tokens_cached / tokens_in — is
	// reproducible from the exported rows alone.
	// requested_model records the managed-model alias the caller addressed,
	// when one was used. It sits beside "model" (which always carries the
	// underlying model that actually ran) so an export can answer both
	// "what did we run" and "what did people ask for".
	header := []string{"timestamp", "model", "requested_model", "modality", "status", "latency_ms", "tokens_in", "tokens_out",
		"tokens_cached", "tokens_cache_write_5m", "tokens_cache_write_1h", "cost_usd", "error_code", "request_id", "charged_team_ids", "charged_team"}
	if crossUser {
		header = append([]string{"timestamp", "user_email", "user_name", "service_token"}, header[1:]...)
	}
	// Only where runs were added to requests: the export of everyone else
	// keeps its columns.
	if runs.Runs > 0 {
		header = append(header, "classifier_cost_usd")
	}
	_ = cw.Write(header)
	for _, e := range events {
		row := []string{
			e.CreatedAt.Format(time.RFC3339), csvSafe(e.ModelName), csvSafe(e.RequestedModelName), csvSafe(e.Modality), strconv.Itoa(e.HTTPStatus),
			strconv.Itoa(e.LatencyMs), strconv.FormatInt(e.TokensIn, 10), strconv.FormatInt(e.TokensOut, 10),
			strconv.FormatInt(e.TokensCached, 10), strconv.FormatInt(e.TokensCacheWrite5m, 10),
			strconv.FormatInt(e.TokensCacheWrite1h, 10), exactUSD(e.CostNano), csvSafe(e.ErrorCode), csvSafe(e.RequestID), csvSafe(e.TeamIDs), csvSafe(requestChargedTeamLabel(e)),
		}
		if crossUser {
			row = append([]string{row[0], csvSafe(e.UserEmail), csvSafe(e.UserName), csvSafe(e.ServiceTokenName)}, row[1:]...)
		}
		if runs.Runs > 0 {
			row = append(row, exactUSD(e.ClassifierCostNano))
		}
		_ = cw.Write(row)
	}
	if runs.UnlistedRuns > 0 {
		// The runs of no request in this file, so that it adds up to the
		// dashboard.
		row := make([]string, len(header))
		row[slices.Index(header, "model")] = "(classifier runs without a request)"
		row[slices.Index(header, "cost_usd")], row[len(row)-1] = exactUSD(0), exactUSD(runs.UnlistedCostNano)
		_ = cw.Write(row)
	}
	if truncated {
		_ = cw.Write([]string{fmt.Sprintf(
			"# TRUNCATED: %d of %d matching requests exported (5000-row cap) — narrow the time range or filters to export the rest",
			len(events), total)})
	}
}

// --- Dashboards --------------------------------------------------------------

func (s *Server) handlePersonalDashboard(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	start, end, label := rangeBounds(r)
	// Scoping by UserID already excludes service-token traffic (those events
	// carry no user id); PrincipalUsers states the intent explicitly so the
	// exclusion survives any future change to how the scope is built.
	scope := store.UsageScope{UserID: user.ID, Start: start, End: end, Principal: store.PrincipalUsers}

	ctx := r.Context()
	var (
		totals                    store.Totals
		byModel, byModality, byTk []store.Breakdown
		series                    []store.TimePoint
		recent                    []*store.UsageEvent
	)
	bucket, buckets := seriesShape(label, start, end)
	// Independent reads over the same range: run together so the page waits
	// for the slowest one, not their sum.
	err := parallel(
		func() (err error) { totals, err = s.Store.AggregateUsage(ctx, scope); return },
		// Model breakdowns are catalog-filtered by the store: names recorded
		// from requests with invalid model identifiers are logged there,
		// never graphed.
		func() (err error) {
			byModel, err = s.Store.BreakdownUsage(ctx, scope, "model", store.BreakdownMetricCost)
			return
		},
		func() (err error) {
			byModality, err = s.Store.BreakdownUsage(ctx, scope, "modality", store.BreakdownMetricCost)
			return
		},
		func() (err error) {
			byTk, err = s.Store.BreakdownUsage(ctx, scope, "token", store.BreakdownMetricCost)
			return
		},
		func() (err error) { series, err = s.Store.UsageSeries(ctx, scope, bucket, buckets); return },
		func() (err error) {
			recent, _, err = s.Store.ListRequests(ctx, store.RequestFilter{UserID: user.ID, Limit: 5, SkipTotal: true})
			return
		},
	)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	byToken := byTk
	if err := s.countChargedRuns(ctx, &totals, store.RequestFilter{UserID: user.ID, Start: start, End: end, Principal: store.PrincipalUsers}); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"range": label, "start": start, "end": end,
		"totals": totals, "per_model": byModel, "per_modality": byModality,
		"per_token": byToken, "series": series, "recent_requests": recent,
	})
}

// countChargedRuns leaves only the classifier runs people pay for in a
// dashboard's count.
func (s *Server) countChargedRuns(ctx context.Context, totals *store.Totals, f store.RequestFilter) error {
	if totals.ClassifierRuns == 0 {
		return nil
	}
	probes, err := s.Store.PlanProbes(ctx, f)
	totals.ClassifierRuns = max(0, totals.ClassifierRuns-probes)
	return err
}

// seriesShape is the chart's bucket width and count for a range. Together
// they cover the range the totals use.
func seriesShape(label string, start, end time.Time) (time.Duration, int) {
	switch label {
	case "custom":
		return customSeriesShape(start, end)
	case "week":
		return time.Hour * 4, 42
	case "month":
		return time.Hour * 24, 30
	case "quarter":
		return time.Hour * 24, 90
	default:
		return time.Minute * 30, 48
	}
}

// customSeriesShape covers [start, end] with the bucket width of the named
// range nearest in length, wider when that would take more than 366 buckets.
func customSeriesShape(start, end time.Time) (time.Duration, int) {
	length := end.Sub(start)
	if length <= 24*time.Hour {
		return 30 * time.Minute, max(1, int((length+30*time.Minute-1)/(30*time.Minute)))
	}
	bucket := 24 * time.Hour
	if length <= 7*24*time.Hour {
		bucket = 4 * time.Hour
	}
	// Buckets of whole hours end on the hour after end (UsageSeries).
	if hour := end.Truncate(time.Hour); !hour.Equal(end) {
		length = hour.Add(time.Hour).Sub(start)
	}
	for length > 366*bucket {
		bucket *= 2
	}
	return bucket, int((length + bucket - 1) / bucket)
}

func (s *Server) handleQuotaDashboard(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	_, teamIDs, err := s.principalContext(r.Context(), user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	statuses, err := s.Quota.Status(r.Context(), user.ID, teamIDs)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(statuses))
	for _, st := range statuses {
		// Local-only mode: USD quotas are inert (never enforced, accrue zero),
		// so the user-facing quota view omits them — a dormant dollar limit is
		// a cost surface, not information. Admin/lead management lists keep
		// showing them so the rules can still be deleted.
		if s.Config.LocalOnly && store.IsCostMetric(st.Quota.Metric) {
			continue
		}
		out = append(out, quotaStatusPayload(st))
	}
	WriteJSON(w, http.StatusOK, map[string]any{"quotas": out})
}

func quotaStatusPayload(st *quota.Status) map[string]any {
	payload := map[string]any{
		"id": st.Quota.ID, "metric": st.Quota.Metric, "metric_label": quota.MetricLabel(st.Quota.Metric),
		"window": st.Quota.Window, "window_label": quota.WindowLabel(st.Quota.Window),
		"subject_type": st.Quota.SubjectType, "subject_name": st.Quota.SubjectName,
		"model_name": st.Quota.ModelName, "breach_behavior": st.Quota.BreachBehavior,
		"limit_value": st.Limit, "current_value": st.Current,
		"percent": st.Percent, "at_risk": st.AtRisk, "breached": st.Breached, "reset_at": st.ResetAt,
		"alert_thresholds":        quota.EffectiveWarningThresholds(st.Quota),
		"alert_thresholds_custom": len(st.Quota.AlertThresholds) > 0,
	}
	payload["limit_display"] = quotaLimitForDisplay(st.Quota.Metric, st.Limit)
	payload["current_display"] = quotaLimitForDisplay(st.Quota.Metric, st.Current)
	if kind, _, ok := store.MediaMetric(st.Quota.Metric); ok {
		payload["media_kind"] = kind
	}
	switch {
	case store.IsCostMetric(st.Quota.Metric):
		payload["unit"] = "usd"
	case store.IsTimeMetric(st.Quota.Metric):
		// limit_value / current_value stay in seconds; *_display in minutes.
		payload["unit"] = "minutes"
	default:
		payload["limit_display"] = st.Limit
		payload["current_display"] = st.Current
		payload["unit"] = "count"
	}
	return payload
}

func (s *Server) handleTeamDashboard(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	teamID := r.URL.Query().Get("team_id")
	teams, err := s.Store.TeamsForUser(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if teamID == "" {
		if len(teams) == 0 {
			WriteJSON(w, http.StatusOK, map[string]any{"team": nil, "teams": teams})
			return
		}
		teamID = teams[0].ID
	}
	isMember := false
	for _, t := range teams {
		if t.ID == teamID {
			isMember = true
		}
	}
	if !isMember && !user.IsAdmin() {
		WriteError(w, r, ErrForbidden("You are not a member of this team."))
		return
	}
	team, err := s.Store.TeamByID(r.Context(), teamID)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That team"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	members, err := s.Store.TeamMemberIDs(r.Context(), teamID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	start, end, label := rangeBounds(r)
	// Team accounting follows the call's stored attribution, not today's roster.
	scope := store.UsageScope{TeamIDs: []string{teamID}, Start: start, End: end, Principal: store.PrincipalUsers}
	totals, err := s.Store.AggregateUsage(r.Context(), scope)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	byModel, err := s.Store.BreakdownUsage(r.Context(), scope, "model", store.BreakdownMetricCost)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// Every member with usage: the page shows anyone missing as inactive.
	perMember, err := s.Store.BreakdownUsageAll(r.Context(), scope, "user", store.BreakdownMetricCost)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// The team's usage over the selected range, bucketed like the personal
	// dashboard, so the team page can show a trend instead of totals alone.
	bucket, buckets := seriesShape(label, start, end)
	series, err := s.Store.UsageSeries(r.Context(), scope, bucket, buckets)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// Members see contribution shares; only the lead (or an admin) sees who is who.
	teamRole, _ := s.Store.TeamRole(r.Context(), teamID, user.ID)
	canSeeMembers := user.IsAdmin() || teamRole == "leader" || teamRole == "moderator"
	if !canSeeMembers {
		for i := range perMember {
			if perMember[i].Key != user.ID {
				perMember[i].Label = "Team member"
			}
			perMember[i].Key = ""
		}
	}
	if err := s.countChargedRuns(r.Context(), &totals, store.RequestFilter{TeamIDs: scope.TeamIDs, Start: start, End: end, Principal: scope.Principal}); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"team": team, "teams": teams, "range": label, "totals": totals,
		"per_model": byModel, "per_member": perMember, "series": series,
		"can_see_member_detail": canSeeMembers, "member_count": len(members),
	})
}

func (s *Server) handleGlobalDashboard(w http.ResponseWriter, r *http.Request) {
	flags, err := s.Store.FeatureFlags(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	now := time.Now().UTC()
	scope := store.UsageScope{Start: now.AddDate(0, 0, -30), End: now}

	topModels, err := s.Store.BreakdownUsage(r.Context(), scope, "model", store.BreakdownMetricCost)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	totals, err := s.Store.AggregateUsage(r.Context(), scope)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	activeUsers, err := s.Store.ActiveUserCount(r.Context(), now.Add(-15*time.Minute))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	series, err := s.Store.UsageSeries(r.Context(), store.UsageScope{Start: now.Add(-2 * time.Hour), End: now}, time.Minute*5, 24)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	newModels, err := s.Store.ListModels(r.Context(), store.ModelFilter{Status: store.ModelEnabled, Live: true, Sort: "discovered"})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if len(newModels) > 5 {
		newModels = newModels[:5]
	}
	payload := map[string]any{
		"top_models": topModels, "totals_30d": totals, "active_users_15m": activeUsers,
		"series": series, "new_models": newModels, "leaderboards_enabled": flags["leaderboards_enabled"],
	}
	// Recent jobs drive the ambient layer's shooting stars: one star per real
	// completed request, sized by that request's output tokens. Only the two
	// fields the animation needs are returned — no model, user, or token
	// identity — so the decorative layer never becomes an information leak on
	// a shared screen. The window matches the series above.
	recent, _, err := s.Store.ListRequests(r.Context(), store.RequestFilter{
		Start: now.Add(-2 * time.Hour), End: now, Limit: 60, SkipTotal: true,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	jobs := make([]map[string]any, 0, len(recent))
	for _, ev := range recent {
		jobs = append(jobs, map[string]any{
			"at":         ev.CreatedAt,
			"tokens_out": ev.TokensOut,
			"error":      store.IsErrorStatus(ev.HTTPStatus),
		})
	}
	payload["recent_jobs"] = jobs
	// Leaderboards are opt-in; when the flag is off the data is not returned at
	// all rather than hidden client-side.
	if flags["leaderboards_enabled"] {
		// The top-users leaderboard ranks by output-token volume, not spend.
		users, err := s.Store.BreakdownUsage(r.Context(), scope, "user", store.BreakdownMetricTokensOut)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if len(users) > 5 {
			users = users[:5]
		}
		payload["top_users"] = users
		payload["top_teams"] = s.teamLeaderboard(r, scope)
	}
	WriteJSON(w, http.StatusOK, payload)
}

// teamLeaderboard is the five teams with the most output, by the team
// recorded on each request (as on the Overview and the Team page). A team
// that is not listed is shown only to its members and administrators.
func (s *Server) teamLeaderboard(r *http.Request, scope store.UsageScope) []store.Breakdown {
	user := UserFrom(r.Context())
	show := func(t *store.Team) bool { return t.Listed }
	if user != nil && user.IsAdmin() {
		show = nil
	} else if user != nil {
		mine := map[string]bool{}
		teams, err := s.Store.TeamsForUser(r.Context(), user.ID)
		if err != nil {
			return nil
		}
		for _, t := range teams {
			mine[t.ID] = true
		}
		show = func(t *store.Team) bool { return t.Listed || mine[t.ID] }
	}
	out, err := s.topTeams(r.Context(), scope, 5, show)
	if err != nil {
		return nil
	}
	return out
}

func (s *Server) handleTokenUsage(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	tokenID := chi.URLParam(r, "id")
	token, err := s.Store.TokenByID(r.Context(), tokenID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && token.Kind != "") {
		// Gateway-owned credentials (Janus Chat attribution) are not user
		// tokens: they cannot be viewed, revoked or reported on here.
		WriteError(w, r, ErrNotFoundf("That token"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if token.UserID != user.ID && !user.IsAdmin() {
		WriteError(w, r, ErrForbidden("That token belongs to another user."))
		return
	}
	start, end, label := rangeBounds(r)
	// Scope everything to this token: totals must cover every event in the
	// range (not just the recent page), and per_model must not include the
	// user's other tokens.
	scope := store.UsageScope{TokenID: tokenID, Start: start, End: end}
	events, _, err := s.Store.ListRequests(r.Context(), store.RequestFilter{TokenID: tokenID, Start: start, End: end, Limit: 25, SkipTotal: true})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	totals, err := s.Store.AggregateUsage(r.Context(), scope)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	byModel, err := s.Store.BreakdownUsage(r.Context(), scope, "model", store.BreakdownMetricCost)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"token": token, "range": label, "totals": totals, "per_model": byModel, "recent_requests": events,
	})
}

// --- Notifications -----------------------------------------------------------

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	unreadOnly := r.URL.Query().Get("unread") == "true"
	limit := queryInt(r, "limit", 50)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := max(0, queryInt(r, "offset", 0))
	items, unread, err := s.Store.ListNotifications(r.Context(), user.ID, unreadOnly, limit, offset)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	next, _, err := s.Store.ListNotifications(r.Context(), user.ID, unreadOnly, 1, offset+limit)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"notifications": items, "unread_count": unread, "has_more": len(next) > 0, "offset": offset, "limit": limit})
}

func (s *Server) handleMarkNotificationsRead(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	var body struct {
		ID string `json:"id"`
	}
	if r.ContentLength > 0 {
		if err := decodeJSON(r, &body); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if err := s.Store.MarkNotificationsRead(r.Context(), user.ID, body.ID); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// --- Docs feedback -----------------------------------------------------------

const (
	docsFeedbackPerAddressPerMin = 6
	docsFeedbackTotalPerMin      = 120
	maxDocsPageLen               = 200
)

// validDocsPage reports whether page looks like a documentation path: short,
// and made of path characters only.
func validDocsPage(page string) bool {
	if page == "" || len(page) > maxDocsPageLen {
		return false
	}
	for i := 0; i < len(page); i++ {
		c := page[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '/', c == '-', c == '_', c == '.', c == '#':
		default:
			return false
		}
	}
	return true
}

func (s *Server) handleDocsFeedback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Page    string `json:"page"`
		Helpful bool   `json:"helpful"`
		Note    string `json:"note"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBody) // anonymous, like the sign-in forms
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	// The documentation is readable before sign-in, so this is the one
	// write an anonymous caller can make. It is bounded three ways: how
	// often one address may post, how often anyone may, and how much one
	// post may store.
	now := time.Now()
	if ok, _ := s.RateLimits.Allow("docs-feedback:"+s.clientIP(r), docsFeedbackPerAddressPerMin, now); !ok {
		WriteError(w, r, newError(http.StatusTooManyRequests, "rate_limited", "rate_limit_error", "Too much feedback from this address. Try again in a minute."))
		return
	}
	if ok, _ := s.RateLimits.Allow("docs-feedback:all", docsFeedbackTotalPerMin, now); !ok {
		WriteError(w, r, newError(http.StatusTooManyRequests, "rate_limited", "rate_limit_error", "Feedback is busy right now. Try again in a minute."))
		return
	}
	body.Page = strings.TrimSpace(body.Page)
	if !validDocsPage(body.Page) {
		WriteError(w, r, ErrInvalidRequest("A page identifier is required: a documentation path of at most 200 characters.").WithParam("page"))
		return
	}
	body.Note = truncate(body.Note, 1000)
	// Feedback is deliberately anonymous: no user id is recorded.
	if err := s.Store.AddDocsFeedback(r.Context(), body.Page, body.Helpful, body.Note); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusAccepted, map[string]any{"recorded": true})
}

// --- Help --------------------------------------------------------------------

// handleHelpTopic returns contextual help with code snippets pre-filled with the
// caller's endpoint and selected token.
func (s *Server) handleHelpTopic(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	topic := chi.URLParam(r, "topic")

	tokenLabel := "$JANUS_API_KEY"
	tokens, err := s.Store.ListTokens(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	activeTokens := []*store.Token{}
	for _, t := range tokens {
		if !t.Revoked() {
			activeTokens = append(activeTokens, t)
		}
	}
	if len(activeTokens) > 0 {
		// Token values are never recoverable, so snippets show the prefix and
		// tell the caller to paste the value they saved.
		tokenLabel = activeTokens[0].Prefix + "…"
	}
	model := "gpt-4o-mini"
	if models, err := s.grantedModels(r, user); err == nil && len(models) > 0 {
		// Pre-fill snippets with the catalog (public) name — the routing name
		// downstream callers should use — not the native upstream identifier.
		model = models[0].PublicName()
	}
	content, ok := helpTopic(topic, s.Config.PublicURL, tokenLabel, model)
	if !ok {
		WriteError(w, r, ErrNotFoundf("That help topic"))
		return
	}
	content["has_active_token"] = len(activeTokens) > 0
	content["topics"] = helpTopics()
	WriteJSON(w, http.StatusOK, content)
}

// modalityCatalog exposes the canonical modality enum to the UI filters.
func modalityCatalog() []map[string]string {
	out := make([]map[string]string, 0, len(adapter.AllModalities))
	for _, m := range adapter.AllModalities {
		out = append(out, map[string]string{"value": m, "label": usage.ModalityLabel(m)})
	}
	return out
}

// exactUSD writes a nano-USD amount as an exact decimal dollar string for
// exports: every recorded digit (up to nine decimals), at least six so the
// column keeps its usual shape. "%.6f" rounded per-request costs under a
// micro-dollar ($0.0000042 became 0.000004); an export carries the raw
// amount, never a rounded one.
func exactUSD(nano int64) string {
	sign := ""
	u := uint64(nano)
	if nano < 0 {
		sign = "-"
		u = uint64(-(nano + 1)) + 1 // safe for math.MinInt64
	}
	frac := fmt.Sprintf("%09d", u%uint64(usage.NanoPerUSD))
	for len(frac) > 6 && frac[len(frac)-1] == '0' {
		frac = frac[:len(frac)-1]
	}
	return sign + strconv.FormatUint(u/uint64(usage.NanoPerUSD), 10) + "." + frac
}
