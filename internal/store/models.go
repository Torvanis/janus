package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/capability"
)

const modelColumns = `m.id, m.upstream_id, m.name, m.display_name, m.status, m.modalities, m.rate_in_nanousd, m.rate_out_nanousd, m.rate_cached_nanousd, m.rate_cache_write_5m_nanousd, m.rate_cache_write_1h_nanousd, m.context_window, m.rate_effective_from, m.discovered_at, m.classifier_role, m.metadata_json, m.capabilities_json`

func scanModel(scan func(...any) error) (*Model, error) {
	var m Model
	var modalities, effective, discovered, metadata, capabilities string
	var upstreamEnabled int
	if err := scan(&m.ID, &m.UpstreamID, &m.Name, &m.DisplayName, &m.Status, &modalities, &m.RateInNano, &m.RateOutNano, &m.RateCachedNano, &m.RateCacheWrite5mNano, &m.RateCacheWrite1hNano, &m.ContextWindow, &effective, &discovered, &m.ClassifierRole, &metadata, &capabilities, &m.UpstreamName, &m.AdapterType, &upstreamEnabled); err != nil {
		return nil, err
	}
	if err := m.readMetadata(metadata); err != nil {
		return nil, err
	}
	if err := m.readCapabilities(capabilities); err != nil {
		return nil, err
	}
	m.UpstreamEnabled = upstreamEnabled != 0
	m.Modalities = splitCSV(modalities)
	m.RateEffectiveFrom = ParseTime(effective)
	m.DiscoveredAt = ParseTime(discovered)
	return &m, nil
}

func splitCSV(v string) []string {
	out := []string{}
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

const modelJoin = ` FROM model m JOIN upstream u ON u.id = m.upstream_id `
const modelSelect = `SELECT ` + modelColumns + `, u.name, u.adapter_type, u.enabled` + modelJoin

// ModelFilter narrows an admin model listing.
type ModelFilter struct {
	UpstreamID string
	Status     string
	Search     string
	Sort       string
	// Servable excludes models carrying a classifier_role: guard
	// classifiers are never offered to callers, resolvable by name on the
	// proxy, or grantable. Admin listings leave this false so the model
	// stays visible for configuration.
	Servable bool
	// ClassifierOnly lists only guard classifiers (the admin "which models
	// can back a check" picker).
	ClassifierOnly bool
	// Live keeps only models on an enabled upstream (see Model.Live). User
	// facing lists set it; admin listings leave it false so a model on a
	// disabled upstream stays visible with its status.
	Live bool
}

// ListModels returns curated models across upstreams.
func (s *Store) ListModels(ctx context.Context, f ModelFilter) ([]*Model, error) {
	where := []string{"u.deleted_at = ''"}
	args := []any{}
	if f.UpstreamID != "" {
		where = append(where, "m.upstream_id = ?")
		args = append(args, f.UpstreamID)
	}
	if f.Status != "" {
		where = append(where, "m.status = ?")
		args = append(args, f.Status)
	}
	if f.Servable {
		where = append(where, "m.classifier_role = ''")
	}
	if f.ClassifierOnly {
		where = append(where, "m.classifier_role <> ''")
	}
	if f.Live {
		where = append(where, "u.enabled = 1")
	}
	if f.Search != "" {
		where = append(where, "(LOWER(m.name) LIKE ? OR LOWER(m.display_name) LIKE ?)")
		needle := "%" + strings.ToLower(f.Search) + "%"
		args = append(args, needle, needle)
	}
	order := "u.name ASC, m.name ASC"
	switch f.Sort {
	case "name":
		order = "m.name ASC"
	case "cost":
		order = "m.rate_in_nanousd DESC"
	case "discovered":
		order = "m.discovered_at DESC"
	}
	rows, err := s.query(ctx, modelSelect+` WHERE `+strings.Join(where, " AND ")+` ORDER BY `+order, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*Model{}
	for rows.Next() {
		m, err := scanModel(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan model: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	// One grouped count for the whole list, not one query per model: the
	// user catalog and /v1/models read this on every call.
	counts, err := s.modelGrantCounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range out {
		m.GrantCount = counts[m.ID]
	}
	return out, nil
}

// modelGrantCounts returns the number of grants per model id.
func (s *Store) modelGrantCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.query(ctx, `SELECT model_id, COUNT(*) FROM model_grant GROUP BY model_id`)
	if err != nil {
		return nil, fmt.Errorf("count grants: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("scan grant count: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ModelByID loads one model with its upstream context.
func (s *Store) ModelByID(ctx context.Context, id string) (*Model, error) {
	m, err := scanModel(s.queryRow(ctx, modelSelect+` WHERE m.id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load model: %w", err)
	}
	return m, nil
}

// ResolvedModel is the outcome of resolving a caller-supplied model string.
// It always carries the real Model that will actually serve the request; when
// the caller addressed a managed alias, Managed is non-nil and describes the
// indirection so the proxy can meter and audit it correctly.
type ResolvedModel struct {
	Model   *Model
	Managed *ManagedModel
	// Fallback is the alias's configured fallback when it exists and is
	// enabled — loaded alongside the target so the proxy can switch to it on
	// a runtime trigger without a second lookup. nil when the alias has no
	// usable fallback.
	Fallback *Model
	// FellBack reports that Model IS the fallback: the target was
	// unavailable for the reason in FallbackReason (a FallbackTrigger*
	// value) and the fallback was substituted. PrimaryModel is the bypassed
	// target when it still exists.
	FellBack       bool
	FallbackReason string
	PrimaryModel   *Model
	// Alternatives are the other enabled models the requested name also
	// addresses (the same model name served by more than one upstream), in
	// preference order. Empty for managed aliases, which resolve in exactly
	// one hop, and for names only one upstream serves.
	Alternatives []*Model
}

// WithFallback returns a copy of the resolution switched to its fallback for
// the given trigger. Callers must have checked Fallback != nil.
func (r ResolvedModel) WithFallback(trigger string) ResolvedModel {
	out := r
	out.PrimaryModel = r.Model
	out.Model = r.Fallback
	out.FellBack = true
	out.FallbackReason = trigger
	return out
}

// ViaManagedModel reports whether the caller reached the model through an alias.
func (r ResolvedModel) ViaManagedModel() bool { return r.Managed != nil }

// RequestedName is the name the caller actually sent: the alias when one was
// used, otherwise the model's own public name.
func (r ResolvedModel) RequestedName() string {
	if r.Managed != nil {
		return r.Managed.Name
	}
	if r.Model != nil {
		return r.Model.PublicName()
	}
	return ""
}

// ErrManagedModelBroken reports that a caller addressed a managed alias whose
// underlying model is missing or not enabled. It is distinct from ErrNotFound
// because the two need different operator-facing messages: "no such model"
// versus "this alias is misconfigured, tell your administrator".
var ErrManagedModelBroken = errors.New("managed model target is unavailable")

// ErrManagedModelFallbackExhausted reports that a managed alias's target is
// unavailable AND the fallback the admin configured for exactly that case
// cannot take over either (missing or disabled). It is its own error so the
// caller — and the admin reading the request log — can tell "no safety net was
// configured" from "the safety net is broken too".
var ErrManagedModelFallbackExhausted = errors.New("managed model target and fallback are both unavailable")

// ResolveModelForRequest resolves a caller-supplied model name to the model
// that will serve the request.
//
// Managed aliases are tried FIRST. An admin who creates the alias
// "current-best" intends every request for that name to go through the
// indirection; letting a same-named real model shadow it would silently defeat
// the feature. Name uniqueness is enforced on write (assertManagedNameAvailable),
// so in practice the two namespaces do not overlap — this ordering just makes
// the intent explicit and safe if a real model is later discovered with a
// colliding name.
//
// A disabled alias does not resolve at all (it behaves as though it does not
// exist). An enabled alias whose target has gone missing or been disabled
// resolves to ErrManagedModelBroken so the caller gets an accurate message
// rather than a misleading "model not found".
func (s *Store) ResolveModelForRequest(ctx context.Context, name string) (ResolvedModel, error) {
	managed, err := s.ManagedModelByName(ctx, name)
	switch {
	case err == nil && managed.Status == ManagedModelEnabled && managed.Kind == ManagedKindRouter:
		return s.resolveRouterForRequest(ctx, managed)
	case err == nil && managed.Status == ManagedModelEnabled:
		return s.resolveManagedForRequest(ctx, managed)
	case err == nil:
		// The alias exists but is disabled: fall through so a real model of
		// the same name can still answer, and otherwise report not-found.
	case errors.Is(err, ErrNotFound):
		// No alias by that name; fall through to the real catalog.
	default:
		return ResolvedModel{}, err
	}

	candidates, err := s.ModelsByName(ctx, name)
	if err != nil {
		return ResolvedModel{}, err
	}
	return ResolvedModel{Model: candidates[0], Alternatives: candidates[1:]}, nil
}

// resolveRouterForRequest resolves a router to the model its default serves
// right now. The default is resolved exactly as a request naming it would
// be (an alias's fallback and a pool's other members included) instead of
// from the snapshot the router row took when it was saved; the proxy's
// routing step then picks the route that really serves.
func (s *Store) resolveRouterForRequest(ctx context.Context, router *ManagedModel) (ResolvedModel, error) {
	resolved := ResolvedModel{Managed: router}
	if router.Broken {
		return resolved, ErrManagedModelBroken
	}
	defaultID := router.TargetModelID
	if _, cfg, err := s.RouterConfigFor(ctx, router.ID); err == nil && cfg.Default.ModelID != "" {
		defaultID = cfg.Default.ModelID
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return ResolvedModel{}, err
	}
	alias, err := (&managedReads{s: s}).routerDefaultAlias(ctx, defaultID)
	if err != nil && !errors.Is(err, errRouterDefaultIsRouter) {
		return ResolvedModel{}, err
	}
	if err != nil || (alias != nil && alias.Status != ManagedModelEnabled) {
		return resolved, ErrManagedModelBroken
	}
	if alias != nil {
		inner, err := s.resolveManagedForRequest(ctx, alias)
		if err != nil || inner.Model == nil {
			return resolved, ErrManagedModelBroken
		}
		resolved.Model = inner.Model
		return resolved, nil
	}
	target, err := s.ModelByID(ctx, defaultID)
	if err != nil || target.Status != ModelEnabled {
		return resolved, ErrManagedModelBroken
	}
	resolved.Model = target
	return resolved, nil
}

// resolveManagedForRequest resolves an enabled alias or pool to the model
// that serves it (its target, a servable pool member, or its fallback).
func (s *Store) resolveManagedForRequest(ctx context.Context, managed *ManagedModel) (ResolvedModel, error) {
	resolved := ResolvedModel{Managed: managed}
	if managed.FallbackModelID != "" && !managed.FallbackBroken {
		if fb, err := s.ModelByID(ctx, managed.FallbackModelID); err == nil && fb.Status == ModelEnabled {
			resolved.Fallback = fb
		}
	}
	target, err := s.ModelByID(ctx, managed.TargetModelID)
	if err == nil && target.Status != ModelEnabled && !managed.Broken {
		// A pool whose primary is out but whose other members serve:
		// hand the proxy any servable member; the balancer picks the
		// real one per request.
		for _, pm := range managed.Pool.Members {
			if pm.Servable() {
				if alt, altErr := s.ModelByID(ctx, pm.ModelID); altErr == nil {
					target = alt
					break
				}
			}
		}
	}
	if managed.Broken || err != nil {
		// The target is gone or disabled: a configuration-level
		// unavailability, deterministic for every caller. Serve the
		// fallback if one is configured for this failure mode; otherwise
		// the alias is broken — and if a fallback WAS configured but is
		// itself unusable, say so distinctly.
		if err == nil {
			resolved.PrimaryModel = target
		}
		if resolved.Fallback != nil && managed.HasFallbackTrigger(FallbackTriggerTargetUnavailable) {
			resolved.Model = resolved.Fallback
			resolved.FellBack = true
			resolved.FallbackReason = FallbackTriggerTargetUnavailable
			return resolved, nil
		}
		if managed.FallbackModelID != "" && managed.HasFallbackTrigger(FallbackTriggerTargetUnavailable) {
			return resolved, ErrManagedModelFallbackExhausted
		}
		return resolved, ErrManagedModelBroken
	}
	resolved.Model = target
	return resolved, nil
}

// ModelByUpstreamAndName loads one model by its owning upstream and native
// name — the natural key discovery works in, where a bare name may repeat
// across upstreams. Status is not filtered: discovery updates pending and
// disabled rows too.
func (s *Store) ModelByUpstreamAndName(ctx context.Context, upstreamID, name string) (*Model, error) {
	models, err := s.ListModels(ctx, ModelFilter{})
	if err != nil {
		return nil, err
	}
	for _, m := range models {
		if m.UpstreamID == upstreamID && m.Name == name {
			return m, nil
		}
	}
	return nil, ErrNotFound
}

// maxRoutableNameLength bounds an admin-set display name. Native model names
// from upstreams are not bounded by this — only names an admin types.
const maxRoutableNameLength = 200

// ModelByName resolves a caller-supplied model name against enabled models.
// Display names win over native names (a rename is the caller-facing alias),
// and within each tier the name is matched exactly first, then as
// "upstream/model" so operators can disambiguate collisions. Native names keep
// resolving after a rename, so existing client configurations never break.
//
// Matching is case-insensitive throughout. New display names are stored
// lowercase, but native upstream names are whatever the provider reports, and
// names saved before that rule existed may carry capitals or spaces — those
// keep resolving here rather than breaking live traffic on upgrade. The
// "upstream/model" tier was always case-insensitive, so this also removes an
// inconsistency where the qualified form matched but the bare form did not.
//
// Managed-model aliases are NOT resolved here — see ResolveModelForRequest,
// which layers alias resolution on top of this function.
func (s *Store) ModelByName(ctx context.Context, name string) (*Model, error) {
	candidates, err := s.ModelsByName(ctx, name)
	if err != nil {
		return nil, err
	}
	return candidates[0], nil
}

// ModelsByName returns every enabled, servable model a caller-supplied name
// addresses, best candidate first. Several upstreams may legitimately serve a
// model under the same name (the same vLLM model on two nodes, or an old and a
// new endpoint for one deployment); each is its own catalog entry with its own
// rate card and grants. The name tiers are tried in the same order as before —
// display name, upstream/display name, native name, upstream/native name —
// and the first tier with any match supplies all of its matches. Within a
// tier, the most recently discovered copy comes first: an upstream that has
// gone away stops being rediscovered, so its copy drifts to the back while
// the live one stays current. The proxy then picks the first candidate the
// caller is actually granted (see Server.chooseGrantedCandidate).
// ErrNotFound when nothing matches.
func (s *Store) ModelsByName(ctx context.Context, name string) ([]*Model, error) {
	read := func() ([]*Model, error) {
		return s.ListModels(ctx, ModelFilter{Status: ModelEnabled, Servable: true})
	}
	if kept, ok := ctx.Value(enabledModelsKey{}).(*enabledModels); ok {
		load := read
		read = func() ([]*Model, error) { return kept.get(s.ModelRevision(), load) }
	}
	models, err := read()
	if err != nil {
		return nil, err
	}
	return matchModelName(models, name)
}

type enabledModelsKey struct{}

// enabledModels is the list as of one model revision. What is resolved from
// it ends in a cache under the current revision, so after a change it must
// not answer from before it.
type enabledModels struct {
	mu       sync.Mutex
	list     []*Model
	revision uint64
}

func (k *enabledModels) get(revision uint64, load func() ([]*Model, error)) ([]*Model, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.list != nil && k.revision == revision {
		return k.list, nil
	}
	list, err := load()
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []*Model{}
	}
	k.list, k.revision = list, revision
	return list, nil
}

// WithEnabledModels lets one request that looks up many names read the list
// of enabled models once.
func WithEnabledModels(ctx context.Context) context.Context {
	return context.WithValue(ctx, enabledModelsKey{}, &enabledModels{})
}

// ModelsNamedAnyStatus is ModelsByName over every model of a live upstream
// whatever its status (disabled and pending ones too), for settings that
// name a model and must reach it even while it is turned off.
func (s *Store) ModelsNamedAnyStatus(ctx context.Context, name string) ([]*Model, error) {
	models, err := s.ListModels(ctx, ModelFilter{Servable: true})
	if err != nil {
		return nil, err
	}
	return matchModelName(models, name)
}

// matchModelName applies the caller-name tiers to a candidate list.
func matchModelName(models []*Model, name string) ([]*Model, error) {
	tiers := []func(m *Model) bool{
		func(m *Model) bool { return m.DisplayName != "" && strings.EqualFold(m.DisplayName, name) },
		func(m *Model) bool {
			return m.DisplayName != "" && strings.EqualFold(m.UpstreamName+"/"+m.DisplayName, name)
		},
		func(m *Model) bool { return strings.EqualFold(m.Name, name) },
		func(m *Model) bool { return strings.EqualFold(m.UpstreamName+"/"+m.Name, name) },
	}
	for _, matches := range tiers {
		var out []*Model
		for _, m := range models {
			if matches(m) {
				out = append(out, m)
			}
		}
		if len(out) > 0 {
			sort.SliceStable(out, func(i, j int) bool { return out[i].DiscoveredAt.After(out[j].DiscoveredAt) })
			return out, nil
		}
	}
	return nil, ErrNotFound
}

// SetModelDisplayName sets or clears the caller-facing alias of a model. An
// empty (or whitespace-only) displayName clears the alias so the native name
// is presented again.
//
// The value is normalized and validated by NormalizeRoutableName — the same
// rule managed-model aliases use, because callers address both through the
// request body's "model" field. Names are lowercased, and spaces are refused:
// routing matches exactly, so a name with a space could be saved but never
// called, and a capitalised name only resolved if the caller reproduced the
// capitalisation byte for byte.
//
// A non-empty value must not collide with any OTHER enabled model's native
// name or display name — the exact-match comparison ModelByName uses — nor
// with any managed-model name. Either collision returns a *ValidationError on
// field "display_name" so the API layer can reject the write as a 400.
// Disabled, stale, and pending models do not participate in routing and
// therefore do not block a rename. Returns ErrNotFound when the model id does
// not exist.
func (s *Store) SetModelDisplayName(ctx context.Context, id, displayName string) error {
	displayName = strings.TrimSpace(displayName)
	if _, err := s.ModelByID(ctx, id); err != nil {
		return err
	}
	if displayName != "" {
		normalized, err := NormalizeRoutableName(displayName, "display_name", maxRoutableNameLength)
		if err != nil {
			return err
		}
		displayName = normalized
		enabled, err := s.ListModels(ctx, ModelFilter{Status: ModelEnabled})
		if err != nil {
			return err
		}
		for _, m := range enabled {
			if m.ID == id {
				continue
			}
			if strings.EqualFold(m.Name, displayName) || (m.DisplayName != "" && strings.EqualFold(m.DisplayName, displayName)) {
				return &ValidationError{
					Field:   "display_name",
					Message: fmt.Sprintf("display name %q is already in use by enabled model %q on upstream %q", displayName, m.Name, m.UpstreamName),
				}
			}
		}
		// The managed-model namespace is shared with model names: an alias
		// named "current-best" and a model renamed to "current-best" would
		// make ResolveModelForRequest ambiguous. Block the rename rather than
		// letting the alias silently win at request time.
		managed, err := s.ManagedModelNames(ctx)
		if err != nil {
			return err
		}
		if _, taken := managed[strings.ToLower(displayName)]; taken {
			return &ValidationError{
				Field:   "display_name",
				Message: fmt.Sprintf("display name %q is already in use by a managed model", displayName),
			}
		}
	}
	return s.exec(ctx, `UPDATE model SET display_name = ? WHERE id = ?`, displayName, id)
}

// UpsertDiscoveredModel records a model reported by an upstream. Existing rows
// keep their curation status; brand new models land as pending_approval. A
// stale row that is listed again resumes the state it had before it was
// marked stale (pending_approval when that is unknown): models back aliases,
// pools, routers, grants and guards, and a listing gap must not quietly
// switch them off.
func (s *Store) UpsertDiscoveredModel(ctx context.Context, upstreamID, name string, modalities []string) (created bool, err error) {
	var id, status, role, before, caps string
	err = s.queryRow(ctx, `SELECT id, status, classifier_role, status_before_stale, capabilities_json FROM model WHERE upstream_id = ? AND name = ?`, upstreamID, name).Scan(&id, &status, &role, &before, &caps)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		now := FormatTime(nowUTC())
		return true, s.exec(ctx,
			`INSERT INTO model (id, upstream_id, name, status, modalities, rate_in_nanousd, rate_out_nanousd, rate_cached_nanousd, rate_effective_from, discovered_at, created_at)
			 VALUES (?,?,?,?,?,0,0,0,'',?,?)`,
			NewID(), upstreamID, name, ModelPending, strings.Join(modalities, ","), now, now)
	case err != nil:
		return false, fmt.Errorf("lookup discovered model: %w", err)
	default:
		next := status
		if status == ModelStale {
			// Every model resumes the state it had before it went stale:
			// a listing gap must not throw away an admin's approval.
			next = ModelPending
			switch before {
			case ModelEnabled, ModelDisabled, ModelPending:
				next = before
			}
		}
		// The kind of model is a guess from its name (or what the list
		// row says). An administrator who stated the model's media output
		// on its capability record has decided; a poll never undoes that.
		if st, err := capability.Parse(caps); err == nil {
			if kind := st.AdminMediaModality(); kind != "" {
				modalities = []string{kind}
			} else if len(modalities) == 1 && modalities[0] == adapter.ModalityRealtime && st.AdminTextOnly() {
				// The name reads like a voice model, but the administrator
				// says it answers in text.
				modalities = []string{adapter.ModalityChat}
			}
		}
		return false, s.exec(ctx, `UPDATE model SET discovered_at = ?, modalities = ?, status = ?, status_before_stale = '' WHERE id = ?`,
			FormatTime(nowUTC()), strings.Join(modalities, ","), next, id)
	}
}

// MarkStaleModels flags models that an upstream stopped reporting. Rows are
// never deleted: an admin decides what to do with them.
func (s *Store) MarkStaleModels(ctx context.Context, upstreamID string, seen []string) (int, error) {
	return s.MarkStaleModelsKeeping(ctx, upstreamID, seen, nil)
}

// MarkStaleModelsKeeping is MarkStaleModels that leaves rows with one of the
// keepRoles classifier roles untouched: discovery could not list that kind
// of model this run, so their absence says nothing.
func (s *Store) MarkStaleModelsKeeping(ctx context.Context, upstreamID string, seen, keepRoles []string) (int, error) {
	n, _, err := s.MarkStaleModelsReport(ctx, upstreamID, seen, keepRoles)
	return n, err
}

// MarkStaleModelsReport is MarkStaleModelsKeeping that also returns the
// names of the enabled models it marked stale, so discovery can tell an
// administrator that models in use stopped being listed.
func (s *Store) MarkStaleModelsReport(ctx context.Context, upstreamID string, seen, keepRoles []string) (int, []string, error) {
	where := ` WHERE upstream_id = ? AND status <> ?`
	whereArgs := []any{upstreamID, ModelStale}
	if len(seen) > 0 {
		where += ` AND name NOT IN (` + placeholders(len(seen)) + `)`
		whereArgs = append(whereArgs, toArgs(seen)...)
	}
	if len(keepRoles) > 0 {
		where += ` AND classifier_role NOT IN (` + placeholders(len(keepRoles)) + `)`
		whereArgs = append(whereArgs, toArgs(keepRoles)...)
	}
	var enabled []string
	var n int64
	// writeTx, not modelTx: discovery runs this every cycle and an unchanged
	// catalog must not flush the revision-tagged proxy caches.
	err := s.writeTx(ctx, func(tx *Store) error {
		rows, err := tx.query(ctx, `SELECT name FROM model`+where+` AND status = ? ORDER BY name`, append(append([]any{}, whereArgs...), ModelEnabled)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			enabled = append(enabled, name)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		_ = rows.Close()
		runner := tx.runner(ctx)
		res, err := runner.ExecContext(ctx, tx.rebind(`UPDATE model SET status_before_stale = status, status = ?`+where), append([]any{ModelStale}, whereArgs...)...)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("mark stale models: %w", err)
	}
	if n > 0 && s.modelRevision != nil {
		s.modelRevision.Add(1)
	}
	return int(n), enabled, nil
}

// SetModelStatus curates a model.
func (s *Store) SetModelStatus(ctx context.Context, id, status string) error {
	return s.exec(ctx, `UPDATE model SET status = ? WHERE id = ?`, status, id)
}

// SetModelContextWindow records the model's context window size in tokens.
// Zero is a valid write — it clears the value back to "unknown". Negative
// token counts are rejected as a *ValidationError on field "context_window"
// so the API layer maps them to a 400 instead of a generic 500. Returns
// ErrNotFound when the model id does not exist.
func (s *Store) SetModelContextWindow(ctx context.Context, id string, tokens int64) error {
	return s.PatchModel(ctx, id, ModelPatch{Overrides: map[string]*int64{"context_window": &tokens}})
}

// SetModelRates appends a new rate-card version carrying all five billing
// dimensions and points the model at it. Historical usage keeps the rate that
// was effective when it was recorded. Every dimension must be >= 0; zero is a
// valid, explicitly saved price. Both writes happen in one transaction so the
// model row and the version history can never disagree.
func (s *Store) SetModelRates(ctx context.Context, id string, rc RateCard) error {
	for _, v := range []int64{rc.RateInNano, rc.RateOutNano, rc.RateCachedNano, rc.RateCacheWrite5mNano, rc.RateCacheWrite1hNano} {
		if v < 0 {
			return ErrNegativeRate
		}
	}
	return s.PatchModel(ctx, id, ModelPatch{EffectiveFrom: rc.EffectiveFrom, Overrides: map[string]*int64{
		"rate_in_nanousd": &rc.RateInNano, "rate_out_nanousd": &rc.RateOutNano, "rate_cached_nanousd": &rc.RateCachedNano, "rate_cache_write_5m_nanousd": &rc.RateCacheWrite5mNano, "rate_cache_write_1h_nanousd": &rc.RateCacheWrite1hNano,
	}})
}

// RateCardHistory lists the model's saved prices, newest first, at most
// limit of them: one per change, each with the lines in force with it.
func (s *Store) RateCardHistory(ctx context.Context, modelID string, limit int) ([]RateCard, error) {
	rows, err := s.query(ctx, `SELECT rate_in_nanousd, rate_out_nanousd, rate_cached_nanousd, rate_cache_write_5m_nanousd, rate_cache_write_1h_nanousd, lines_json, effective_from FROM rate_card_version
		 WHERE model_id = ? ORDER BY effective_from DESC, created_at DESC LIMIT ?`, modelID, limit)
	if err != nil {
		return nil, fmt.Errorf("list rate card history: %w", err)
	}
	defer rows.Close()
	out := []RateCard{}
	for rows.Next() {
		var rc RateCard
		var lines, effective string
		if err := rows.Scan(&rc.RateInNano, &rc.RateOutNano, &rc.RateCachedNano, &rc.RateCacheWrite5mNano, &rc.RateCacheWrite1hNano, &lines, &effective); err != nil {
			return nil, fmt.Errorf("read rate card history: %w", err)
		}
		if lines != "" && lines != "{}" {
			if err := json.Unmarshal([]byte(lines), &rc.Lines); err != nil {
				return nil, fmt.Errorf("read rate card lines: %w", err)
			}
		}
		rc.EffectiveFrom = ParseTime(effective)
		out = append(out, rc)
	}
	return out, rows.Err()
}

// RateCardAt resolves the full rate card in force at a given instant, falling
// back to the model's current rates when no historical version covers the
// timestamp. Versions written before migration 0011 read their cache-write
// rates as 0 — exactly what was billed at the time.
func (s *Store) RateCardAt(ctx context.Context, modelID string, at time.Time) (*RateCard, error) {
	var rc RateCard
	var effective string
	row := s.queryRow(ctx,
		`SELECT rate_in_nanousd, rate_out_nanousd, rate_cached_nanousd, rate_cache_write_5m_nanousd, rate_cache_write_1h_nanousd, lines_json, effective_from FROM rate_card_version
		 WHERE model_id = ? AND effective_from <= ? ORDER BY effective_from DESC LIMIT 1`,
		modelID, FormatTime(at))
	var lines string
	err := row.Scan(&rc.RateInNano, &rc.RateOutNano, &rc.RateCachedNano, &rc.RateCacheWrite5mNano, &rc.RateCacheWrite1hNano, &lines, &effective)
	if errors.Is(err, sql.ErrNoRows) {
		m, mErr := s.ModelByID(ctx, modelID)
		if mErr != nil {
			return nil, mErr
		}
		return &RateCard{
			EffectiveFrom:        m.RateEffectiveFrom,
			RateInNano:           m.RateInNano,
			RateOutNano:          m.RateOutNano,
			RateCachedNano:       m.RateCachedNano,
			RateCacheWrite5mNano: m.RateCacheWrite5mNano,
			RateCacheWrite1hNano: m.RateCacheWrite1hNano,
			Lines:                m.PriceLines(),
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load rate card: %w", err)
	}
	if lines != "" && lines != "{}" {
		if err := json.Unmarshal([]byte(lines), &rc.Lines); err != nil {
			return nil, fmt.Errorf("read rate card lines: %w", err)
		}
	}
	rc.EffectiveFrom = ParseTime(effective)
	return &rc, nil
}

// ModelHealthStats rolls up usage events recorded since `since`, keyed by
// model_id, for the model catalog's health badges.
//
// Only requests that reached — or tried to reach — the upstream count. A
// request the gateway refused on policy grounds (quota, blocking rule, grant,
// rate limit: error_code "policy.*") says nothing about whether the model is
// working, so it is excluded from both numerator and denominator. An error is
// an upstream-attributable failure: any 5xx (which includes the 503 Janus
// records when the provider is unreachable) or an "upstream.*" error code
// (the provider rate-limiting the gateway). A request the caller stopped
// (499) says nothing about the model either and is left out the same way.
// Models with no qualifying traffic are simply absent from the map.
func (s *Store) ModelHealthStats(ctx context.Context, since time.Time) (map[string]ModelHealthStats, error) {
	rows, err := s.query(ctx, `SELECT `+ranModelID+`, COUNT(*),
		COALESCE(SUM(CASE WHEN http_status >= 500 OR error_code LIKE 'upstream.%' THEN 1 ELSE 0 END), 0)
		FROM usage_event
		WHERE created_at >= ? AND model_id <> '' AND error_code NOT LIKE 'policy.%' AND http_status <> 499
		GROUP BY `+ranModelID, FormatTime(since))
	if err != nil {
		return nil, fmt.Errorf("model health stats: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]ModelHealthStats{}
	for rows.Next() {
		var id string
		var h ModelHealthStats
		if err := rows.Scan(&id, &h.Requests, &h.Errors); err != nil {
			return nil, fmt.Errorf("scan model health stats: %w", err)
		}
		out[id] = h
	}
	return out, rows.Err()
}

// CountModelsByStatus reports how many models sit in each curation state.
func (s *Store) CountModelsByStatus(ctx context.Context) (map[string]int, error) {
	rows, err := s.query(ctx, `SELECT m.status, COUNT(*) FROM model m JOIN upstream u ON u.id = m.upstream_id WHERE u.deleted_at = '' GROUP BY m.status`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan model status: %w", err)
		}
		out[status] = n
	}
	return out, rows.Err()
}
