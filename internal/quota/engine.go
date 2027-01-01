package quota

import (
	"context"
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
// cache. Rolling windows and all team counters are summed from the usage-event
// log, since team attribution can be explicitly reassigned and a ledger cannot
// follow that. Their sum is kept for counterTTL like the ledger's value, and
// what this replica records meanwhile is added to it. Another replica's
// traffic shows with the next sum. The next sum reads only the newest part of
// the window again (settledSum).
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
	logs  map[string]*logCounter
	// rereading lets one window at a time be read whole in the background.
	rereading sync.Mutex
	clock     func() time.Time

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

// counterTTL is how long a counter is reused before it is read again.
const counterTTL = 5 * time.Second

type cacheEntry struct {
	value       int64
	windowStart time.Time
	loadedAt    time.Time
}

// logCounter is the cached sum of a quota counted from the log. sum lets one
// caller read the log at a time; the others wait and reuse its answer.
type logCounter struct {
	sum   sync.Mutex
	entry *cacheEntry
	// settled is the older part of the sum.
	settled *settledSum
	// added is everything this replica recorded for the quota so far. The
	// part recorded while a sum ran is added to its result.
	added int64
}

// settledSum is the sum of a window's usage older than settleAfter. Adding up a
// busy team's month takes seconds, so it is read whole only now and then:
// what grows older is added, what leaves a rolling window is taken off, and
// the rest of the window is summed each time. Older usage does change, when a
// key moves to another team with its history, a lost voice call is recorded
// late, or old usage is deleted; the log's mark tells, and the window is read
// whole at once.
type settledSum struct {
	of         string    // the rule it was read for (ruleKey)
	start, cut time.Time // from the start of the window to cut
	value      int64
	mark       store.QuotaLogMark
	readAt     time.Time // when the window was read whole
}

const (
	// settleAfter is longer than usage takes to be written (as the store's
	// rollupGrace is, twice over).
	settleAfter = 10 * time.Minute
	// rereadEvery is how often a window in use is read whole all the same, in
	// the background: a safeguard against changes nobody marked, such as those
	// of a replica of the previous release.
	rereadEvery = 10 * time.Minute
	// rereadTimeout bounds such a read.
	rereadTimeout = 5 * time.Minute
)

// ruleKey names everything about a quota that decides what its sum counts.
func ruleKey(q *store.Quota) string {
	return strings.Join([]string{q.SubjectType, q.SubjectID, q.ModelID, q.Metric, q.Window}, "|")
}

// NewEngine builds a quota engine.
func NewEngine(s *store.Store) *Engine {
	return &Engine{store: s, cache: map[string]*cacheEntry{}, logs: map[string]*logCounter{}, clock: time.Now}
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
	return e.check(ctx, subject, modelID, func(*store.Quota) Delta { return pending }, "", also...)
}

// CheckRunning is CheckWithPending for work in progress on several requests
// at once (voice calls): pending says, for each rule, what is used but not
// recorded yet and counts toward it.
func (e *Engine) CheckRunning(ctx context.Context, subject Subject, modelID string, pending func(q *store.Quota) Delta, also ...string) (Decision, error) {
	return e.check(ctx, subject, modelID, pending, "", also...)
}

// CheckIgnoring is Check without the quotas on one metric. A Janus Chat
// sub-call skips request-count quotas: the user's message that started it
// was admitted (and counted) once.
func (e *Engine) CheckIgnoring(ctx context.Context, subject Subject, modelID, metric string, also ...string) (Decision, error) {
	return e.check(ctx, subject, modelID, func(*store.Quota) Delta { return Delta{} }, metric, also...)
}

func (e *Engine) check(ctx context.Context, subject Subject, modelID string, pending func(*store.Quota) Delta, ignore string, also ...string) (Decision, error) {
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
		if status.Current+pending(q).For(q.Metric) >= status.Limit {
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

// eventSourced reports a quota counted from the usage-event log rather than from the calendar ledger: rolling windows, team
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
		kind, measure, ok := store.MediaMetric(q.Metric)
		if !ok || kind != plan.Kind {
			continue
		}
		if measure == store.MediaMeasureCount && plan.Count == 0 {
			continue // speech read in parts makes no clip, so no limit on clips stops it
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

// LedgerAdds lists what usage of this size adds to the calendar counters of
// the quotas that apply. The caller sets it on the usage event
// (store.UsageEvent.Ledger), whose transaction writes it, and then calls
// Recorded. at is the event's own time: it decides the window, as it does
// when the counter is compared with the log.
//
// A quota counted from the log is told here, before the write: a sum read
// while the event is written may have it already, and adding it afterwards
// counted it twice. A sum that began earlier than the commit misses it until
// the next one (counterTTL).
func (e *Engine) LedgerAdds(ctx context.Context, subject Subject, modelID string, d Delta, at time.Time, also ...string) ([]store.LedgerAdd, error) {
	quotas, err := e.Applicable(ctx, subject, modelID, also...)
	if err != nil {
		return nil, err
	}
	var out []store.LedgerAdd
	for _, q := range quotas {
		amount := d.For(q.Metric)
		if amount == 0 {
			continue
		}
		if eventSourced(q) {
			e.addLogged(q, amount)
			out = append(out, store.LedgerAdd{QuotaID: q.ID, Counted: true})
			continue
		}
		start, _, err := WindowBounds(q.Window, at)
		if err != nil {
			return nil, err
		}
		out = append(out, store.LedgerAdd{QuotaID: q.ID, WindowStart: start, Amount: amount})
	}
	return out, nil
}

// Recorded takes in a usage event that has been written: it refreshes the
// cached counters from what the write returned (adds) and raises threshold
// alerts at 80%, 95%, and breach. A counter the event did not write to (its
// rule could not be read, or is newer) is brought in line with the log.
func (e *Engine) Recorded(ctx context.Context, subject Subject, modelID string, d Delta, adds []store.LedgerAdd, also ...string) error {
	return e.recorded(ctx, subject, modelID, d, adds, true, also...)
}

// recorded is Recorded; logged says that the usage has an event in the log.
func (e *Engine) recorded(ctx context.Context, subject Subject, modelID string, d Delta, adds []store.LedgerAdd, logged bool, also ...string) error {
	quotas, err := e.Applicable(ctx, subject, modelID, also...)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	written := make(map[string]store.LedgerAdd, len(adds))
	counted := map[string]bool{}
	for _, a := range adds {
		if a.Written {
			written[a.QuotaID] = a
		}
		counted[a.QuotaID] = a.Counted
	}
	for _, q := range quotas {
		if d.For(q.Metric) == 0 {
			continue
		}
		windowStart, resetAt, err := WindowBounds(q.Window, now)
		if err != nil {
			return err
		}
		var current int64
		if eventSourced(q) {
			// The event is in the log: a new sum has it, a kept one got it
			// before the write (LedgerAdds), or gets it here if the rule
			// was not known then.
			switch {
			case !logged:
				e.forgetLogged(q.ID)
			case !counted[q.ID]:
				e.addLogged(q, d.For(q.Metric))
			}
			current, err = e.logValue(ctx, q, windowStart, now)
		} else if a, ok := written[q.ID]; ok {
			if !a.WindowStart.Equal(windowStart) {
				continue // the event belongs to the window that just ended
			}
			current = a.Value
			e.remember(q.ID, current, windowStart, now)
		} else {
			current, err = e.rebuild(ctx, q, windowStart, now)
		}
		if err != nil {
			return err
		}
		e.raiseThresholds(ctx, q, current, windowStart, resetAt)
	}
	return nil
}

// Record adds usage that has no event of its own to the counters. A request
// goes through LedgerAdds, its usage event and Recorded instead: added apart
// from its event, usage can be counted twice by a rebuild in between.
func (e *Engine) Record(ctx context.Context, subject Subject, modelID string, d Delta, also ...string) error {
	adds, err := e.LedgerAdds(ctx, subject, modelID, d, time.Now().UTC(), also...)
	if err != nil {
		return err
	}
	for i := range adds {
		a := &adds[i]
		if a.Counted {
			continue
		}
		if a.Value, err = e.store.AddLedger(ctx, a.QuotaID, a.WindowStart, a.Amount); err != nil {
			return err
		}
		a.Written = true
	}
	return e.recorded(ctx, subject, modelID, d, adds, false, also...)
}

func (e *Engine) remember(quotaID string, value int64, windowStart, now time.Time) {
	e.mu.Lock()
	e.cache[quotaID] = &cacheEntry{value: value, windowStart: windowStart, loadedAt: now}
	e.mu.Unlock()
}

// rebuild corrects a calendar counter from the usage log and caches it.
func (e *Engine) rebuild(ctx context.Context, q *store.Quota, windowStart, now time.Time) (int64, error) {
	value, err := e.store.ReconcileLedger(ctx, q, windowStart)
	if err != nil {
		return 0, err
	}
	e.remember(q.ID, value, windowStart, now)
	return value, nil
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

// logValue is the value of a quota counted from the log, at most counterTTL
// old. Media quotas are always summed: their reservations are exact.
func (e *Engine) logValue(ctx context.Context, q *store.Quota, windowStart, now time.Time) (int64, error) {
	if store.IsMediaMetric(q.Metric) {
		return e.sumEvents(ctx, q, windowStart)
	}
	c := e.logCounter(q.ID)
	kept := func() (int64, bool) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if c.entry == nil || now.Sub(c.entry.loadedAt) >= counterTTL ||
			(!IsRolling(q.Window) && !c.entry.windowStart.Equal(windowStart)) {
			return 0, false
		}
		return c.entry.value, true
	}
	if v, ok := kept(); ok {
		return v, nil
	}
	c.sum.Lock()
	defer c.sum.Unlock()
	if v, ok := kept(); ok {
		return v, nil
	}
	// Its age counts from here, not from now: this request may have waited.
	read := e.clock().UTC()
	value, before, err := e.sumLog(ctx, q, c, windowStart, read)
	if err != nil {
		return 0, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	value += c.added - before
	if e.logs[q.ID] == c { // not forgotten meanwhile
		c.entry = &cacheEntry{value: value, windowStart: windowStart, loadedAt: read}
	}
	return value, nil
}

// sumLog adds up a quota's window, reading as little of the log as it can.
// before is c.added when the read that gave the sum began. The caller holds
// c.sum.
func (e *Engine) sumLog(ctx context.Context, q *store.Quota, c *logCounter, start, now time.Time) (sum, before int64, err error) {
	e.mu.Lock()
	kept, before := c.settled, c.added
	e.mu.Unlock()
	if kept != nil && IsRolling(q.Window) && start.Before(kept.start) {
		start = kept.start // a request that waited for another one's sum
	}
	if kept != nil && kept.of == ruleKey(q) && (start.Equal(kept.start) || (IsRolling(q.Window) && !start.After(kept.cut))) {
		next := *kept
		next.start = start
		if cut := now.Add(-settleAfter); cut.After(next.cut) {
			next.cut = cut
		}
		sums, mark, err := e.store.SumQuotaSpans(ctx, q, start,
			store.QuotaSpan{From: kept.start, To: next.start}, store.QuotaSpan{From: kept.cut, To: next.cut}, store.QuotaSpan{From: next.cut})
		if err != nil {
			return 0, 0, err
		}
		deleted := !mark.RetentionBefore.Equal(kept.mark.RetentionBefore) && mark.RetentionBefore.After(kept.start)
		if mark.Rewritten == kept.mark.Rewritten && !deleted {
			next.value += sums[1] - sums[0]
			e.mu.Lock()
			if c.settled == kept { // not read whole meanwhile
				c.settled = &next
			}
			e.mu.Unlock()
			if now.Sub(kept.readAt) >= rereadEvery {
				e.reread(q, c)
			}
			return next.value + sums[2], before, nil
		}
		// This second read has what was recorded during the first one.
		now = e.clock().UTC()
		e.mu.Lock()
		before = c.added
		e.mu.Unlock()
	}
	settled, recent, err := e.sumWhole(ctx, q, start, now)
	if err != nil {
		return 0, 0, err
	}
	e.mu.Lock()
	c.settled = settled
	e.mu.Unlock()
	return settled.value + recent, before, nil
}

// sumWhole reads all of a quota's window.
func (e *Engine) sumWhole(ctx context.Context, q *store.Quota, start, now time.Time) (*settledSum, int64, error) {
	cut := now.Add(-settleAfter)
	if cut.Before(start) {
		cut = start
	}
	sums, mark, err := e.store.SumQuotaSpans(ctx, q, start, store.QuotaSpan{From: start, To: cut}, store.QuotaSpan{From: cut})
	if err != nil {
		return nil, 0, err
	}
	return &settledSum{of: ruleKey(q), start: start, cut: cut, value: sums[0], mark: mark, readAt: now}, sums[1], nil
}

// reread reads a window whole while requests go on with what is kept.
func (e *Engine) reread(q *store.Quota, c *logCounter) {
	if !e.rereading.TryLock() {
		return // the next sum asks again
	}
	go func() {
		defer e.rereading.Unlock()
		// Not the request's context: it may carry a transaction.
		ctx, cancel := context.WithTimeout(context.Background(), rereadTimeout)
		defer cancel()
		now := e.clock().UTC()
		start, _, err := WindowBounds(q.Window, now)
		var settled *settledSum
		if err == nil {
			settled, _, err = e.sumWhole(ctx, q, start, now)
		}
		if err != nil {
			slog.WarnContext(ctx, "read a quota's window again", "error", err.Error(), "quota_id", q.ID)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if c.settled != nil && c.settled.of == settled.of && c.settled.readAt.Before(now) {
			c.settled = settled
		}
	}()
}

func (e *Engine) logCounter(quotaID string) *logCounter {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.logs[quotaID]
	if c == nil {
		c = &logCounter{}
		e.logs[quotaID] = c
	}
	return c
}

func (e *Engine) addLogged(q *store.Quota, amount int64) {
	if store.IsMediaMetric(q.Metric) {
		return
	}
	c := e.logCounter(q.ID)
	e.mu.Lock()
	defer e.mu.Unlock()
	c.added += amount
	if c.entry != nil {
		c.entry.value += amount
	}
}

func (e *Engine) forgetLogged(quotaID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.logs, quotaID)
}

// ForgetCounters drops every cached counter on this replica. Call after
// recorded usage moved to another team.
func (e *Engine) ForgetCounters() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cache = map[string]*cacheEntry{}
	e.logs = map[string]*logCounter{}
}

func (e *Engine) currentValue(ctx context.Context, q *store.Quota, windowStart, now time.Time) (int64, error) {
	if eventSourced(q) {
		return e.logValue(ctx, q, windowStart, now)
	}
	e.mu.Lock()
	entry, ok := e.cache[q.ID]
	e.mu.Unlock()
	if ok && entry.windowStart.Equal(windowStart) && now.Sub(entry.loadedAt) < counterTTL {
		return entry.value, nil
	}

	value, err := e.store.LedgerValue(ctx, q.ID, windowStart)
	if err != nil {
		return 0, err
	}
	if value == 0 {
		// Either a genuinely fresh window or a ledger that was lost. Rebuilding
		// from the immutable event log makes both cases correct.
		return e.rebuild(ctx, q, windowStart, now)
	}
	e.remember(q.ID, value, windowStart, now)
	return value, nil
}

// Reconcile corrects every calendar counter from the event log. It runs on a
// schedule and after a cache loss, and is the recovery path when the fast
// counter store is unavailable. Requests recorded meanwhile are neither lost
// nor counted twice (store.ReconcileLedger).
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
		if eventSourced(q) {
			continue // counted from the log on every evaluation
		}
		windowStart, _, err := WindowBounds(q.Window, now)
		if err != nil {
			return err
		}
		if _, err := e.store.ReconcileLedger(ctx, q, windowStart); err != nil {
			return err
		}
	}
	// Not the sums of the log: they are read again on their own (settledSum),
	// and forgetting them would make the next request of every team wait.
	e.mu.Lock()
	e.cache = map[string]*cacheEntry{}
	e.mu.Unlock()
	return nil
}
