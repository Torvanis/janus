package quota

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Delta is the metered contribution of one request.
type Delta struct {
	TokensIn  int64
	TokensOut int64
	CostNano  int64
	Requests  int64
	// Media is what the request made, for the media quotas.
	Media Media
}

// Media is an amount of one media kind (store.MediaKind*): what a request
// plans to make (the reservation) or made (the record).
type Media struct {
	Kind    string
	Count   int64
	Seconds int64
	// CostNano is the kind's spend; for a plan, Janus's own price of the
	// planned quantity (0 when it cannot price it up front).
	CostNano int64
}

// For returns the media amount for a media quota metric of the same kind.
func (m Media) For(metric string) int64 {
	kind, measure, ok := store.MediaMetric(metric)
	if !ok || kind != m.Kind || m.Kind == "" {
		return 0
	}
	switch measure {
	case store.MediaMeasureCount:
		return m.Count
	case store.MediaMeasureTime:
		return m.Seconds
	default:
		return m.CostNano
	}
}

// For returns the delta value for a given quota metric.
func (d Delta) For(metric string) int64 {
	switch metric {
	case store.MetricTokensIn:
		return d.TokensIn
	case store.MetricTokensOut:
		return d.TokensOut
	case store.MetricCostUSD:
		return d.CostNano
	case store.MetricRequests:
		return d.Requests
	default:
		return d.Media.For(metric)
	}
}

// Status is the evaluated state of one quota for one subject.
type Status struct {
	Quota    *store.Quota `json:"quota"`
	Current  int64        `json:"current_value"`
	Limit    int64        `json:"limit_value"`
	ResetAt  time.Time    `json:"reset_at"`
	Percent  float64      `json:"percent"`
	AtRisk   bool         `json:"at_risk"`
	Breached bool         `json:"breached"`
}

// Decision is the outcome of the pre-flight quota check.
type Decision struct {
	Allowed  bool
	Breached *Status
	// HardKill means an in-flight stream must be cut the moment the limit is
	// crossed rather than being allowed to finish.
	HardKill bool
	// Asked is what a media request planned to use of the breached quota
	// (Reserve); 0 when the quota was already used up.
	Asked int64
}

// ThresholdEvent is emitted once per quota, window, and threshold crossing.
type ThresholdEvent struct {
	Quota     *store.Quota
	Threshold int
	Current   int64
	Limit     int64
	ResetAt   time.Time
}

// Notifier receives threshold crossings so the alerting layer can fan them out.
type Notifier func(ctx context.Context, ev ThresholdEvent)

// Engine evaluates and records quota consumption.
//
// User/service calendar counters use a durable ledger with an in-process
// cache. Rolling windows and all team counters read the usage-event log on
// every evaluation. Team event attribution can be explicitly reassigned, so a
// cached or historical ledger value cannot be authoritative for a team.
type Engine struct {
	store    *store.Store
	notifier Notifier
	// localOnly mirrors config.Config.LocalOnly: cost tracking is disabled,
	// so USD-metric quotas are inert — excluded from enforcement and accrual
	// (they would otherwise keep blocking traffic on consumption recorded
	// before the mode was enabled). Status listings still include them so
	// dashboards and admins can see and manage the dormant rules.
	localOnly bool

	mu    sync.Mutex
	cache map[string]*cacheEntry

	// Rule definitions are configuration, not consumption: they are cached
	// for ruleTTL like other hot-path config (JANUS_CONFIG_CACHE_TTL_SECONDS).
	// Counters are never cached by this. A replica that writes a rule calls
	// InvalidateRules; other replicas converge within ruleTTL.
	ruleTTL   time.Duration
	ruleMu    sync.Mutex
	ruleCache map[string]ruleCacheEntry
	ruleGen   uint64
}

// ruleStaleGrace is how long past ruleTTL a cached rule list may still be
// used when reloading it fails because the database is unreachable. It
// matches the gateway's stale grace for credentials and configuration
// (httpapi tokenStaleGrace).
const ruleStaleGrace = 30 * time.Second

type ruleCacheEntry struct {
	quotas   []*store.Quota
	loadedAt time.Time
	gen      uint64
}

// SetRuleCacheTTL sets how long quota rule lists are reused (0 disables).
// Call once at startup, before serving.
func (e *Engine) SetRuleCacheTTL(d time.Duration) { e.ruleTTL = d }

// InvalidateRules drops every cached rule list on this replica. Call after any
// quota create, update or delete.
func (e *Engine) InvalidateRules() {
	e.ruleMu.Lock()
	e.ruleCache = nil
	e.ruleGen++
	e.ruleMu.Unlock()
}

func (e *Engine) rulesFor(ctx context.Context, subject Subject) ([]*store.Quota, error) {
	load := func() ([]*store.Quota, error) {
		if subject.IsServiceToken() {
			return e.store.QuotasForServiceToken(ctx, subject.ServiceTokenID)
		}
		return e.store.QuotasForSubject(ctx, subject.UserID, subject.TeamIDs)
	}
	if e.ruleTTL <= 0 {
		return load()
	}
	key := subject.ServiceTokenID + "|" + subject.UserID + "|" + strings.Join(subject.TeamIDs, ",")
	e.ruleMu.Lock()
	entry, ok := e.ruleCache[key]
	gen := e.ruleGen
	e.ruleMu.Unlock()
	if ok && entry.gen == gen && time.Since(entry.loadedAt) < e.ruleTTL {
		return entry.quotas, nil
	}
	quotas, err := load()
	if err != nil {
		// While the database is unreachable (a primary failover), a rule
		// list loaded less than ruleStaleGrace past its TTL is still the
		// best answer: rules can't change while the database is down. This
		// only decides WHICH quotas apply; their counters are never served
		// stale, so a request whose quota can't be counted still fails
		// closed.
		if ok && entry.gen == gen && time.Since(entry.loadedAt) < e.ruleTTL+ruleStaleGrace && store.IsUnavailableError(err) {
			return entry.quotas, nil
		}
		return nil, err
	}
	e.ruleMu.Lock()
	// A load that raced an invalidation keeps its old generation and is
	// discarded on the next read rather than pinning a stale rule list.
	if e.ruleCache == nil {
		e.ruleCache = map[string]ruleCacheEntry{}
	}
	e.ruleCache[key] = ruleCacheEntry{quotas: quotas, loadedAt: time.Now(), gen: gen}
	e.ruleMu.Unlock()
	return quotas, nil
}

type cacheEntry struct {
	value       int64
	windowStart time.Time
	loadedAt    time.Time
}

// NewEngine builds a quota engine.
func NewEngine(s *store.Store) *Engine {
	return &Engine{store: s, cache: map[string]*cacheEntry{}}
}

// SetNotifier registers the threshold-crossing sink.
func (e *Engine) SetNotifier(n Notifier) { e.notifier = n }

// SetLocalOnly puts the engine in local-only mode (JANUS_LOCAL_ONLY): USD
// quotas stop being enforced or accrued. Call once at startup, before serving.
func (e *Engine) SetLocalOnly(v bool) { e.localOnly = v }

// Subject identifies the principal a quota evaluation applies to.
//
// It exists so the engine has ONE vocabulary for "who is asking", rather than
// a userID parameter that every service-token call site would have to fake.
// Exactly one of UserID / ServiceTokenID is set. A service token belongs to no
// team, so TeamIDs is always empty for one.
type Subject struct {
	UserID         string
	TeamIDs        []string
	ServiceTokenID string
}

// UserSubject builds the subject for a human principal.
func UserSubject(userID string, teamIDs []string) Subject {
	return Subject{UserID: userID, TeamIDs: teamIDs}
}

// ServiceTokenSubject builds the subject for an integration credential.
func ServiceTokenSubject(serviceTokenID string) Subject {
	return Subject{ServiceTokenID: serviceTokenID}
}

// IsServiceToken reports whether the subject is an integration credential.
func (s Subject) IsServiceToken() bool { return s.ServiceTokenID != "" }

// Applicable returns the quotas governing a subject (including team-inherited
// rules for users), narrowed to those that cover the requested model.
//
// also lists further ids the request answers to: the managed model (alias
// or auto-routing router) the caller addressed, so a rule scoped to the
// managed model applies alongside rules scoped to the model that serves.
func (e *Engine) Applicable(ctx context.Context, subject Subject, modelID string, also ...string) ([]*store.Quota, error) {
	quotas, err := e.rulesFor(ctx, subject)
	if err != nil {
		return nil, err
	}
	out := make([]*store.Quota, 0, len(quotas))
	for _, q := range quotas {
		if q.ModelID != "" && modelID != "" && q.ModelID != modelID && !containsID(also, q.ModelID) {
			continue
		}
		if e.localOnly && store.IsCostMetric(q.Metric) {
			// Local-only mode: cost accrues zero, and a USD quota breached
			// before the mode was enabled must not keep blocking traffic.
			continue
		}
		out = append(out, q)
	}
	return out, nil
}

// Check evaluates every applicable quota before the upstream is contacted.
// Multiple quotas compose with AND: the most restrictive one wins.
func (e *Engine) Check(ctx context.Context, subject Subject, modelID string, also ...string) (Decision, error) {
	return e.CheckWithPending(ctx, subject, modelID, Delta{}, also...)
}

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x != "" && x == id {
			return true
		}
	}
	return false
}

// CheckWithPending evaluates quotas like Check, but adds a not-yet-recorded
// in-flight delta on top of recorded consumption. Hard-kill mid-stream checks
// use it so a single stream's own consumption can breach its limit:
// usage is only recorded post-flight, so without the pending delta a lone
// large stream would never be cut by what it is itself consuming.
func (e *Engine) CheckWithPending(ctx context.Context, subject Subject, modelID string, pending Delta, also ...string) (Decision, error) {
	return e.check(ctx, subject, modelID, pending, "", also...)
}

// CheckIgnoring is Check without the quotas on one metric. A Janus Chat
// sub-call skips request-count quotas: the user's message that started it
// was admitted (and counted) once.
func (e *Engine) CheckIgnoring(ctx context.Context, subject Subject, modelID, metric string, also ...string) (Decision, error) {
	return e.check(ctx, subject, modelID, Delta{}, metric, also...)
}

func (e *Engine) check(ctx context.Context, subject Subject, modelID string, pending Delta, ignore string, also ...string) (Decision, error) {
	quotas, err := e.Applicable(ctx, subject, modelID, also...)
	if err != nil {
		return Decision{Allowed: true}, err
	}
	now := time.Now().UTC()
	for _, q := range quotas {
		if ignore != "" && q.Metric == ignore {
			continue
		}
		if store.IsMediaMetric(q.Metric) {
			// Media quotas are checked by Reserve, on media requests only:
			// a person who made today's images can still chat.
			continue
		}
		status, err := e.status(ctx, q, now)
		if err != nil {
			// A quota that cannot be evaluated must not silently permit spend.
			return Decision{Allowed: false}, err
		}
		if status.Current+pending.For(q.Metric) >= status.Limit {
			return Decision{Allowed: false, Breached: status, HardKill: q.BreachBehavior == store.BreachHardKill}, nil
		}
	}
	return Decision{Allowed: true}, nil
}

// HardKillActive reports whether any applicable quota demands that a stream be
// cut mid-flight once its limit is crossed.
func (e *Engine) HardKillActive(ctx context.Context, subject Subject, modelID string, also ...string) bool {
	quotas, err := e.Applicable(ctx, subject, modelID, also...)
	if err != nil {
		return false
	}
	for _, q := range quotas {
		if q.BreachBehavior == store.BreachHardKill && !store.IsMediaMetric(q.Metric) {
			return true
		}
	}
	return false
}

// eventSourced reports a quota counted from the usage-event log on every
// evaluation rather than from the calendar ledger: rolling windows, team
// quotas, and media quotas (whose holds must be weighed against exactly
// what is recorded).
func eventSourced(q *store.Quota) bool {
	return IsRolling(q.Window) || q.SubjectType == "team" || store.IsMediaMetric(q.Metric)
}

// Reserve checks a media request against the subject's media quotas for
// its kind before the upstream is called, and holds what it plans to make
// under ref until ttl passes. Either every quota fits and every hold is
// made, or nothing is held and the decision names the first quota the
// request did not fit (Asked = what it wanted of it). The holds are
// released with Release once the request's usage event is written, or when
// it made nothing. A quota that cannot be evaluated refuses (fail closed),
// like Check.
func (e *Engine) Reserve(ctx context.Context, subject Subject, modelID string, plan Media, ref string, ttl time.Duration, also ...string) (Decision, error) {
	if plan.Kind == "" {
		return Decision{Allowed: true}, nil
	}
	quotas, err := e.Applicable(ctx, subject, modelID, also...)
	if err != nil {
		return Decision{Allowed: false}, err
	}
	now := time.Now().UTC()
	var items []store.QuotaHoldItem
	resets := map[string]time.Time{}
	for _, q := range quotas {
		kind, _, ok := store.MediaMetric(q.Metric)
		if !ok || kind != plan.Kind {
			continue
		}
		start, resetAt, err := WindowBounds(q.Window, now)
		if err != nil {
			return Decision{Allowed: false}, err
		}
		resets[q.ID] = resetAt
		items = append(items, store.QuotaHoldItem{Quota: q, Amount: plan.For(q.Metric), WindowStart: start})
	}
	if len(items) == 0 {
		return Decision{Allowed: true}, nil
	}
	breach, err := e.store.ReserveQuotaHolds(ctx, ref, now.Add(ttl), items, func(tx *store.Store, it store.QuotaHoldItem) (int64, error) {
		return sumEventsIn(ctx, tx, it.Quota, it.WindowStart)
	})
	if err != nil {
		return Decision{Allowed: false}, err
	}
	if breach == nil {
		return Decision{Allowed: true}, nil
	}
	q := breach.Quota
	st := &Status{Quota: q, Current: breach.Used, Limit: q.Limit, ResetAt: resets[q.ID]}
	if q.Limit > 0 {
		st.Percent = float64(breach.Used) / float64(q.Limit) * 100
	}
	st.AtRisk = st.Percent >= 80
	st.Breached = breach.Used >= q.Limit
	return Decision{Allowed: false, Breached: st, Asked: breach.Amount}, nil
}

// Release drops the media quota holds made under ref.
func (e *Engine) Release(ctx context.Context, ref string) error {
	return e.store.ReleaseQuotaHolds(ctx, ref)
}

// Record applies a completed request's usage to every applicable quota and
// raises threshold alerts at 80%, 95%, and breach.
func (e *Engine) Record(ctx context.Context, subject Subject, modelID string, d Delta, also ...string) error {
	quotas, err := e.Applicable(ctx, subject, modelID, also...)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, q := range quotas {
		delta := d.For(q.Metric)
		if delta == 0 {
			continue
		}
		windowStart, resetAt, err := WindowBounds(q.Window, now)
		if err != nil {
			return err
		}
		var current int64
		if eventSourced(q) {
			// Rolling, team and media counters use events already persisted
			// before Record. Adding the delta again would double-count.
			current, err = e.sumEvents(ctx, q, windowStart)
			if err != nil {
				return err
			}
		} else {
			current, err = e.store.AddLedger(ctx, q.ID, windowStart, delta)
			if err != nil {
				return err
			}
			e.mu.Lock()
			e.cache[q.ID] = &cacheEntry{value: current, windowStart: windowStart, loadedAt: now}
			e.mu.Unlock()
		}
		e.raiseThresholds(ctx, q, current, windowStart, resetAt)
	}
	return nil
}

// DefaultAlertThresholds are the documented warning tiers used when a quota rule
// carries no per-rule configuration.
var DefaultAlertThresholds = []int{95, 80}

// EffectiveWarningThresholds returns the warning percentages in effect for a
// rule — the admin-configured list or the 80/95 defaults — ascending, and
// excluding the always-on 100% breach tier.
func EffectiveWarningThresholds(q *store.Quota) []int {
	ts := q.AlertThresholds
	if len(ts) == 0 {
		ts = DefaultAlertThresholds
	}
	out := make([]int, 0, len(ts))
	for _, t := range ts {
		if t >= 1 && t < 100 {
			out = append(out, t)
		}
	}
	sort.Ints(out)
	return out
}

// alertThresholds resolves the descending threshold ladder for one rule: the
// admin-configured percentages (or the 80/95 defaults), always topped by the
// 100% breach alert, which is documented and not configurable away.
func alertThresholds(q *store.Quota) []int {
	out := append(EffectiveWarningThresholds(q), 100)
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

// alertDedupStart returns the window_start value used to deduplicate threshold
// alerts. Calendar windows have a fixed start that naturally repeats for every
// request inside the window. Rolling windows slide continuously — their
// windowStart is unique on every call — so they are quantized to fixed buckets
// one window-width wide (aligned to the Unix epoch, deterministic across
// replicas): each threshold then alerts at most once per window width instead
// of on every metered request.
func alertDedupStart(window string, windowStart time.Time) time.Time {
	if !IsRolling(window) {
		return windowStart
	}
	width := 24 * time.Hour * time.Duration(RollingWindowDays(window))
	return windowStart.Truncate(width)
}

func (e *Engine) raiseThresholds(ctx context.Context, q *store.Quota, current int64, windowStart, resetAt time.Time) {
	if e.notifier == nil || q.Limit <= 0 {
		return
	}
	dedupStart := alertDedupStart(q.Window, windowStart)
	percent := float64(current) / float64(q.Limit) * 100
	for _, threshold := range alertThresholds(q) {
		if percent < float64(threshold) {
			continue
		}
		fresh, err := e.store.MarkThresholdNotified(ctx, q.ID, dedupStart, threshold)
		if err != nil {
			slog.ErrorContext(ctx, "record quota threshold state", "error", err.Error(), "quota_id", q.ID)
			return
		}
		if fresh {
			e.notifier(ctx, ThresholdEvent{Quota: q, Threshold: threshold, Current: current, Limit: q.Limit, ResetAt: resetAt})
		}
		return // only the highest crossed threshold alerts
	}
}

// Status evaluates all quotas applying to a user, for the quota dashboard.
func (e *Engine) Status(ctx context.Context, userID string, teamIDs []string) ([]*Status, error) {
	quotas, err := e.store.QuotasForSubject(ctx, userID, teamIDs)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]*Status, 0, len(quotas))
	for _, q := range quotas {
		s, err := e.status(ctx, q, now)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// StatusFor evaluates a single quota.
func (e *Engine) StatusFor(ctx context.Context, q *store.Quota) (*Status, error) {
	return e.status(ctx, q, time.Now().UTC())
}

func (e *Engine) status(ctx context.Context, q *store.Quota, now time.Time) (*Status, error) {
	windowStart, resetAt, err := WindowBounds(q.Window, now)
	if err != nil {
		return nil, err
	}
	current, err := e.currentValue(ctx, q, windowStart, now)
	if err != nil {
		return nil, err
	}
	s := &Status{Quota: q, Current: current, Limit: q.Limit, ResetAt: resetAt}
	if q.Limit > 0 {
		s.Percent = float64(current) / float64(q.Limit) * 100
	}
	s.AtRisk = s.Percent >= 80
	s.Breached = current >= q.Limit
	return s, nil
}

// sumEvents keeps team enforcement based on attributed events, never today's
// membership. Non-team quota accounting retains its existing semantics.
func (e *Engine) sumEvents(ctx context.Context, q *store.Quota, start time.Time) (int64, error) {
	return sumEventsIn(ctx, e.store, q, start)
}

// sumEventsIn sums a quota's metric through st (the engine's store, or a
// transaction's for a reservation).
func sumEventsIn(ctx context.Context, st *store.Store, q *store.Quota, start time.Time) (int64, error) {
	if q.SubjectType == "team" {
		return st.SumTeamMetricSince(ctx, q.SubjectID, q.ModelID, q.Metric, start)
	}
	return st.SumMetricSince(ctx, q.SubjectType, q.SubjectID, q.ModelID, q.Metric, start)
}

// currentValue bypasses ledgers and caches for teams: explicit history moves
// must affect both teams across replicas immediately, without reconciliation.
func (e *Engine) currentValue(ctx context.Context, q *store.Quota, windowStart, now time.Time) (int64, error) {
	if eventSourced(q) {
		return e.sumEvents(ctx, q, windowStart)
	}
	e.mu.Lock()
	entry, ok := e.cache[q.ID]
	e.mu.Unlock()
	if ok && entry.windowStart.Equal(windowStart) && now.Sub(entry.loadedAt) < 5*time.Second {
		return entry.value, nil
	}

	value, err := e.store.LedgerValue(ctx, q.ID, windowStart)
	if err != nil {
		return 0, err
	}
	if value == 0 {
		// Either a genuinely fresh window or a ledger that was lost. Rebuilding
		// from the immutable event log makes both cases correct.
		rebuilt, rebuildErr := e.sumEvents(ctx, q, windowStart)
		if rebuildErr != nil {
			return 0, rebuildErr
		}
		if rebuilt > 0 {
			if err := e.store.SetLedger(ctx, q.ID, windowStart, rebuilt); err != nil {
				return 0, err
			}
		}
		value = rebuilt
	}
	e.mu.Lock()
	e.cache[q.ID] = &cacheEntry{value: value, windowStart: windowStart, loadedAt: now}
	e.mu.Unlock()
	return value, nil
}

// Reconcile rewrites every calendar-window ledger row from the event log. It
// runs on a schedule and after a cache loss, and is the recovery path when the
// fast counter store is unavailable.
func (e *Engine) Reconcile(ctx context.Context) error {
	quotas, err := e.store.ListQuotas(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if _, err := e.store.PurgeExpiredQuotaHolds(ctx); err != nil {
		return err
	}
	for _, q := range quotas {
		if IsRolling(q.Window) || store.IsMediaMetric(q.Metric) {
			continue
		}
		windowStart, _, err := WindowBounds(q.Window, now)
		if err != nil {
			return err
		}
		value, err := e.sumEvents(ctx, q, windowStart)
		if err != nil {
			return err
		}
		if err := e.store.SetLedger(ctx, q.ID, windowStart, value); err != nil {
			return fmt.Errorf("reconcile quota %s: %w", q.ID, err)
		}
	}
	e.mu.Lock()
	e.cache = map[string]*cacheEntry{}
	e.mu.Unlock()
	return nil
}
