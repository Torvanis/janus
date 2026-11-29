package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Report run lifecycle: typed failure causes, lease heartbeats and graceful
// hand-back, queue position, paged run lists and the pre-flight size check.

var reportRunLifecycleMigration = migration{name: "0095_report_run_lifecycle", stmt: []string{
	`ALTER TABLE report_run ADD COLUMN error_code TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN suggested_fix TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN heartbeat_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN result_purged_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN phase TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN requeue_count INTEGER NOT NULL DEFAULT 0`,
	// Runs the expiry job already purged: mark them so it never rescans them.
	`UPDATE report_run SET result_purged_at=expires_at WHERE status='expired' AND result_purged_at=''`,
	// Earlier failures carried only a generic message.
	`UPDATE report_run SET error_code='internal',suggested_fix='retry' WHERE status='failed' AND error_code=''`,
	`UPDATE report_run SET error_code='canceled' WHERE status='cancelled' AND error_code=''`,
	// The expiry job only visits rows whose result is not yet purged.
	`CREATE INDEX IF NOT EXISTS idx_report_run_expiry ON report_run(expires_at) WHERE result_purged_at=''`,
	// Run lists page by owner, newest first.
	`CREATE INDEX IF NOT EXISTS idx_report_run_owner ON report_run(owner_user_id,created_at,id)`,
	// Schedules show their latest run.
	`CREATE INDEX IF NOT EXISTS idx_report_run_schedule ON report_run(schedule_id,created_at) WHERE schedule_id<>''`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_report_run_schedule`,
	`DROP INDEX IF EXISTS idx_report_run_owner`,
	`DROP INDEX IF EXISTS idx_report_run_expiry`,
}}

// Run phases (ReportRun.Phase).
const (
	ReportPhaseQueued    = "queued"
	ReportPhaseRunning   = "running"
	ReportPhaseFinishing = "finishing"
	ReportPhaseDone      = "done"
)

// Failure causes (ReportRun.ErrorCode).
const (
	ReportCauseTooLarge          = "too_large"
	ReportCauseTimeout           = "timeout"
	ReportCauseAccessChanged     = "access_changed"
	ReportCauseWorkerLost        = "worker_lost"
	ReportCauseCanceled          = "canceled"
	ReportCauseInvalidDefinition = "invalid_definition"
	ReportCauseInternal          = "internal"
)

// Suggested fixes (ReportRun.SuggestedFix).
const (
	ReportFixTurnOffCompare = "turn_off_compare"
	ReportFixShortenPeriod  = "shorten_period"
	ReportFixNarrowFilters  = "narrow_filters"
	ReportFixFewerGroupings = "fewer_groupings"
	ReportFixRetry          = "retry"
	ReportFixReviewAccess   = "review_access"
	ReportFixEditReport     = "edit_report"
)

// ErrReportActiveLimit means the owner already has the maximum number of
// queued or running runs.
var ErrReportActiveLimit = errors.New("too many active reports")

// ErrReportTooLarge marks a query that exceeded the engine's row or group
// limits. The engine may wrap it; ClassifyReportError also recognizes the
// engine's plain messages.
var ErrReportTooLarge = errors.New("report too large")

// ReportRunTimeout is the per-run limit the worker applies; set from
// JANUS_REPORT_RUN_TIMEOUT at startup so messages name the real limit.
var ReportRunTimeout = 10 * time.Minute

// ReportFailure is a typed failure cause with a plain message.
type ReportFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Fix     string `json:"suggested_fix"`
}

// reportCauseDeterministic causes fail again on an identical retry.
func reportCauseDeterministic(code string) bool {
	switch code {
	case ReportCauseTooLarge, ReportCauseAccessChanged, ReportCauseInvalidDefinition:
		return true
	}
	return false
}

func reportRunRetryable(status, code string) bool {
	switch status {
	case "failed":
		return !reportCauseDeterministic(code)
	case "cancelled", "expired":
		return true
	}
	return false
}

func reportMinutes(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m <= 1 {
		return "1 minute"
	}
	return strconv.Itoa(m) + " minutes"
}

// reportFailure builds the standard message for a cause. fix overrides the
// default suggested fix where one cause has several remedies.
func reportFailure(code, fix string) ReportFailure {
	f := ReportFailure{Code: code, Fix: fix}
	switch code {
	case ReportCauseTooLarge:
		if f.Fix == "" {
			f.Fix = ReportFixShortenPeriod
		}
		switch f.Fix {
		case ReportFixTurnOffCompare:
			f.Message = "This report reads more requests than one run can handle, because the comparison period is too busy. Turn off comparison, or choose a shorter period."
		case ReportFixFewerGroupings:
			f.Message = "This report produces too many rows. Use fewer groupings or a shorter period."
		case ReportFixNarrowFilters:
			f.Message = "This report reads more requests than one run can handle. Narrow the filters or choose a shorter period."
		default:
			f.Message = "This report reads more requests than one run can handle. Choose a shorter period or narrow the filters."
		}
	case ReportCauseTimeout:
		f.Message = "The report took longer than the " + reportMinutes(ReportRunTimeout) + " limit and was stopped. Try again, or choose a shorter period."
		if f.Fix == "" {
			f.Fix = ReportFixRetry
		}
	case ReportCauseAccessChanged:
		f.Message = "Your access changed after this report was requested. Review the report scope before you run it again."
		f.Fix = ReportFixReviewAccess
	case ReportCauseWorkerLost:
		f.Message = "The server running this report stopped three times before it finished. Try again."
		f.Fix = ReportFixRetry
	case ReportCauseCanceled:
		f.Message = "The report was canceled."
		f.Fix = ReportFixRetry
	case ReportCauseInvalidDefinition:
		f.Message = "This report's settings are no longer valid. Edit the report and run it again."
		f.Fix = ReportFixEditReport
	default:
		f.Code = ReportCauseInternal
		f.Message = "The report failed because of a server error. Try again, or contact an administrator if it keeps failing."
		f.Fix = ReportFixRetry
	}
	return f
}

func reportFailureForCode(code string) ReportFailure {
	switch code {
	case "query_timeout":
		return reportFailure(ReportCauseTimeout, "")
	case ReportCauseTooLarge, ReportCauseTimeout, ReportCauseAccessChanged, ReportCauseWorkerLost, ReportCauseCanceled, ReportCauseInvalidDefinition:
		return reportFailure(code, "")
	}
	return reportFailure(ReportCauseInternal, "")
}

// ClassifyReportError maps an error from resolving scope or running the
// query to a typed cause. scopeErr marks errors from ResolveReportScope.
// Callers check reporting.Validate first to report invalid_definition.
func ClassifyReportError(err error, scopeErr bool) ReportFailure {
	switch {
	case err == nil:
		return reportFailure(ReportCauseInternal, "")
	case scopeErr:
		return reportFailure(ReportCauseAccessChanged, "")
	case errors.Is(err, context.DeadlineExceeded):
		return reportFailure(ReportCauseTimeout, "")
	case errors.Is(err, context.Canceled):
		return reportFailure(ReportCauseCanceled, "")
	case errors.Is(err, ErrReportTooLarge):
		return reportFailure(ReportCauseTooLarge, "")
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "too many report groups"), strings.Contains(msg, "grouping expands beyond"):
		return reportFailure(ReportCauseTooLarge, ReportFixFewerGroupings)
	case strings.Contains(msg, "source rows"), strings.Contains(msg, "too large"):
		return reportFailure(ReportCauseTooLarge, "")
	case strings.Contains(msg, "report scope denied"):
		return reportFailure(ReportCauseAccessChanged, "")
	case strings.Contains(msg, "statement timeout"), strings.Contains(msg, "57014"):
		return reportFailure(ReportCauseTimeout, "")
	}
	return reportFailure(ReportCauseInternal, "")
}

// lockReportOwner serializes enqueues of one owner for the transaction, so
// the active-run count and the insert are atomic. SQLite runs every
// transaction on its single connection, so the transaction is the lock.
func (s *Store) lockReportOwner(ctx context.Context, ownerID string) error {
	if s.dialect != DialectPostgres {
		return nil
	}
	return s.exec(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`, int32(0x6a727270), ownerID)
}

// HeartbeatReportRun extends a claimed run's lease. ErrReportConflict means
// the run is no longer held under this token (canceled, expired or taken
// over); the worker must stop.
func (s *Store) HeartbeatReportRun(ctx context.Context, id, leaseToken string, lease time.Duration) error {
	if leaseToken == "" || lease <= 0 {
		return ErrReportConflict
	}
	now := time.Now().UTC()
	var got string
	err := s.queryRow(ctx, `UPDATE report_run SET lease_until=?,heartbeat_at=? WHERE id=? AND status='running' AND lease_token=? AND lease_until>? RETURNING id`, FormatTime(now.Add(lease)), FormatTime(now), id, leaseToken, FormatTime(now)).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReportConflict
	}
	return reportError(err)
}

// SetReportRunPhase records progress of a claimed run (e.g. finishing) and
// renews its lease, so publishing a result gets a full lease.
func (s *Store) SetReportRunPhase(ctx context.Context, id, leaseToken, phase string, lease time.Duration) error {
	now := time.Now().UTC()
	var got string
	err := s.queryRow(ctx, `UPDATE report_run SET phase=?,heartbeat_at=?,lease_until=? WHERE id=? AND status='running' AND lease_token=? AND lease_until>? RETURNING id`, phase, FormatTime(now), FormatTime(now.Add(lease)), id, leaseToken, FormatTime(now)).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReportConflict
	}
	return reportError(err)
}

// ReleaseReportRun hands a claimed run back to the queue at once (graceful
// shutdown), so another replica can start it on its next poll instead of
// waiting for the lease to lapse. The claim's attempt is given back; the
// hand-back is counted in requeue_count instead.
func (s *Store) ReleaseReportRun(ctx context.Context, id, leaseToken string) error {
	if leaseToken == "" {
		return ErrReportConflict
	}
	var got string
	err := s.queryRow(ctx, `UPDATE report_run SET status='queued',phase=?,lease_token='',lease_until='',heartbeat_at='',started_at='',run_slot=-1,attempts=CASE WHEN attempts>0 THEN attempts-1 ELSE 0 END,requeue_count=requeue_count+1 WHERE id=? AND status='running' AND lease_token=? RETURNING id`, ReportPhaseQueued, id, leaseToken).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReportConflict
	}
	return reportError(err)
}

// ReportRunQuery selects a page of runs.
type ReportRunQuery struct {
	// OwnerUserID limits the page to one owner; empty lists every owner.
	OwnerUserID string
	// Statuses limits the page to these stored statuses (empty = all).
	Statuses []string
	Limit    int
	Cursor   string
}

const (
	ReportRunPageDefault = 50
	ReportRunPageMax     = 200
)

var ErrReportCursor = errors.New("invalid report run cursor")

func encodeReportCursor(r ReportRun) string {
	return base64.RawURLEncoding.EncodeToString([]byte(FormatTime(r.CreatedAt) + "|" + r.ID))
}

func decodeReportCursor(c string) (string, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", "", ErrReportCursor
	}
	at, id, ok := strings.Cut(string(b), "|")
	if !ok || at == "" || id == "" || ParseTime(at).IsZero() {
		return "", "", ErrReportCursor
	}
	return at, id, nil
}

// ListReportRunsPage returns runs newest first (created_at, id descending),
// without result bodies, plus the cursor of the next page ("" on the last).
func (s *Store) ListReportRunsPage(ctx context.Context, q ReportRunQuery) ([]ReportRun, string, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = ReportRunPageDefault
	}
	if limit > ReportRunPageMax {
		limit = ReportRunPageMax
	}
	where := []string{"1=1"}
	args := []any{}
	if q.OwnerUserID != "" {
		where = append(where, "owner_user_id=?")
		args = append(args, q.OwnerUserID)
	}
	if len(q.Statuses) > 0 {
		where = append(where, "status IN ("+placeholders(len(q.Statuses))+")")
		args = append(args, toArgs(q.Statuses)...)
	}
	if q.Cursor != "" {
		at, id, err := decodeReportCursor(q.Cursor)
		if err != nil {
			return nil, "", err
		}
		where = append(where, "(created_at<? OR (created_at=? AND id<?))")
		args = append(args, at, at, id)
	}
	args = append(args, limit+1)
	rows, err := s.query(ctx, `SELECT `+reportRunListColumns+` FROM report_run WHERE `+strings.Join(where, " AND ")+` ORDER BY created_at DESC,id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, "", reportError(err)
	}
	defer rows.Close()
	out := []ReportRun{}
	for rows.Next() {
		r, e := scanReportRun(rows.Scan)
		if e != nil {
			return nil, "", e
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", reportError(err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = encodeReportCursor(out[len(out)-1])
	}
	return out, next, nil
}

// ReportEstimate is the pre-flight size of a run. CurrentRequests and
// PreviousRequests count the raw requests the engine would read row by row
// per period — the planner's raw parts (ragged edges, hours not yet in the
// hourly cube), or the whole period for the raw engine (exact precision) —
// which the per-period Limit caps. Hours served by the cube do not count
// toward the limit. Counts stop just above Limit.
type ReportEstimate struct {
	// Known is false when no estimate could be made; the run is then not
	// refused up front.
	Known            bool   `json:"known"`
	CurrentRequests  int64  `json:"current_requests"`
	PreviousRequests *int64 `json:"previous_requests"`
	// Limit is the most raw requests one period of a run may read.
	Limit int64 `json:"limit"`
	// Engine is "planner" (hourly cube plus raw edges) or "raw".
	Engine string `json:"engine,omitempty"`
	// TotalRequests counts every matching request of the current period
	// (cube hours plus raw parts); PreviousTotalRequests the previous
	// period's with compare. When the run is refused they are the raw
	// counts only (a lower bound).
	TotalRequests         int64  `json:"total_requests"`
	PreviousTotalRequests *int64 `json:"previous_total_requests"`
	// EstimatedSeconds is the calibrated run time (null when refused or
	// unknown).
	EstimatedSeconds *float64 `json:"estimated_seconds"`
	// Chunks is how many resumable work units the run would be split into.
	Chunks int `json:"chunks,omitempty"`
}

// ReportTooLargeError refuses a run before it is queued.
type ReportTooLargeError struct {
	Failure  ReportFailure
	Estimate ReportEstimate
}

func (e *ReportTooLargeError) Error() string { return e.Failure.Message }
func (e *ReportTooLargeError) Unwrap() error { return ErrReportTooLarge }

// reportRowCap is the per-period source-row limit of the query engine.
func reportRowCap() int64 { return int64(reportMaxRows) }

// reportEstimateScope maps the run's scope and filters onto a usage scope.
// ok is false when a filter cannot be expressed on the rollup's dimensions.
func reportEstimateScope(scope reporting.Scope, d reporting.Definition) (UsageScope, bool) {
	u := UsageScope{UserID: scope.UserID, TeamIDs: append([]string(nil), scope.TeamIDs...)}
	for dim, values := range d.Filters {
		if len(values) == 0 {
			continue
		}
		for _, v := range values {
			if v == "" || v == reportUnknown {
				return u, false
			}
		}
		switch dim {
		case "user":
			u.UserIDs = append([]string(nil), values...)
		case "team":
			if len(u.TeamIDs) > 0 {
				return u, false // scope AND filter is not expressible
			}
			u.TeamIDs = append([]string(nil), values...)
		case "requested_model":
			if len(values) != 1 {
				return u, false
			}
			u.RequestedModelName = values[0]
		case "service_token":
			if len(values) != 1 {
				return u, false
			}
			u.ServiceTokenID = values[0]
		default:
			return u, false
		}
	}
	return u, true
}

// EstimateReportRun sizes a run as the worker would plan it now: the raw
// requests per period (EstimateRawRows, what the limit caps) and, when the
// run fits, every matching request, the chunk count and the calibrated
// duration (PlanReportRun). It applies the same scope as the worker.
func (s *Store) EstimateReportRun(ctx context.Context, ownerID string, d reporting.Definition, now time.Time) (ReportEstimate, error) {
	est := ReportEstimate{Limit: reportRowCap()}
	scope, err := s.ResolveReportScope(ctx, ownerID, d)
	if err != nil {
		return est, err
	}
	raw, err := s.EstimateRawRows(ctx, d, scope, now)
	if err != nil {
		return est, err
	}
	est.CurrentRequests = raw.CurrentRaw
	est.PreviousRequests = raw.PreviousRaw
	est.Known = true
	est.Engine = raw.Engine
	est.TotalRequests = raw.CurrentRaw
	if raw.PreviousRaw != nil {
		prev := *raw.PreviousRaw
		est.PreviousTotalRequests = &prev
	}
	if raw.CurrentRaw > est.Limit || (raw.PreviousRaw != nil && *raw.PreviousRaw > est.Limit) {
		return est, nil
	}
	plan, err := s.planReportRun(ctx, d, scope, now, ReportPlanOptions{}, &raw)
	if err != nil {
		// Sizing beyond the cap is best effort.
		return est, nil
	}
	est.TotalRequests = plan.CurrentRequests
	if d.Compare {
		prev := plan.PreviousRequests
		est.PreviousTotalRequests = &prev
	}
	seconds := math.Round(plan.EstimatedSeconds*10) / 10
	est.EstimatedSeconds = &seconds
	est.Chunks = len(plan.Chunks)
	return est, nil
}

func reportThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// PreflightReportRun refuses a run that would exceed the engine's per-period
// limit. It returns a *ReportTooLargeError (errors.Is ErrReportTooLarge)
// with the estimate and a suggested fix, or the estimate when the run may
// proceed. An estimate that cannot be made never refuses.
func (s *Store) PreflightReportRun(ctx context.Context, ownerID string, d reporting.Definition, now time.Time) (ReportEstimate, error) {
	est, err := s.EstimateReportRun(ctx, ownerID, d, now)
	if err != nil || !est.Known {
		return est, nil
	}
	limit := est.Limit
	switch {
	case est.CurrentRequests > limit:
		fix := ReportFixShortenPeriod
		if len(d.Filters) == 0 && d.Scope != "self" {
			fix = ReportFixNarrowFilters
		}
		f := reportFailure(ReportCauseTooLarge, fix)
		f.Message = "This report would read about " + reportThousands(est.CurrentRequests) + " requests one by one, more than the " + reportThousands(limit) + " one report can read per period. Choose a shorter period or narrow the filters."
		if d.Precision == reporting.PrecisionExact {
			f.Message = "This exact-precision report would read about " + reportThousands(est.CurrentRequests) + " requests one by one, more than the " + reportThousands(limit) + " one report can read per period. Choose approximate precision, a shorter period or narrower filters."
		}
		return est, &ReportTooLargeError{Failure: f, Estimate: est}
	case est.PreviousRequests != nil && *est.PreviousRequests > limit && s.reportPreviousReadsRows(d, est.Engine):
		f := reportFailure(ReportCauseTooLarge, ReportFixTurnOffCompare)
		what := "the previous period"
		switch d.CompareTo {
		case reporting.CompareToLastYear:
			what = "the same period last year"
		case reporting.CompareToCustom:
			what = "your comparison period"
		}
		f.Message = "Comparing with " + what + " means reading about " + reportThousands(*est.PreviousRequests) + " requests from that period, more than the " + reportThousands(limit) + " one report can read per period. Turn off comparison, or choose a shorter period."
		return est, &ReportTooLargeError{Failure: f, Estimate: est}
	}
	return est, nil
}

// reportPreviousReadsRows reports whether the comparison period's raw
// requests count against the per-period row limit. The query planner caps
// the raw parts (edges and hours not yet in the cube) of both periods, so
// they always count. The raw engine totals the comparison period with one
// SQL aggregate (reportPreviousTotals), which the limit does not apply to;
// only calendar-bucket filters (day, week, month) make it read the rows, so
// only then, or for per-row comparison (which reads the comparison period's
// rows to match them to the current ones), may a large comparison period
// refuse a raw-engine run.
func (s *Store) reportPreviousReadsRows(d reporting.Definition, engine string) bool {
	if engine == reportEnginePlanner || reportCompareGrouped(d) {
		return true
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return true
	}
	for dim, values := range d.Filters {
		if _, _, recheck := s.reportFilterClause(dim, values, d.GroupMode, loc); recheck {
			return true
		}
	}
	return false
}

// TooLargeFailureFor picks the fix for a run that failed as too large at run
// time: turn off comparison when the current period alone fits.
func (s *Store) TooLargeFailureFor(ctx context.Context, ownerID string, d reporting.Definition, base ReportFailure) ReportFailure {
	if base.Code != ReportCauseTooLarge || base.Fix == ReportFixFewerGroupings || !d.Compare {
		return base
	}
	est, err := s.EstimateReportRun(ctx, ownerID, d, time.Now().UTC())
	if err == nil && est.Known && est.CurrentRequests <= est.Limit {
		return reportFailure(ReportCauseTooLarge, ReportFixTurnOffCompare)
	}
	return base
}

// reportOptionsIndexMigration lets the builder's filter options and the
// pre-flight size check read one person's rollup rows by range instead of
// scanning the bucket index. usage_rollup is small, so the build is quick.
// (A GIN index on usage_event team lists was considered and left out: building
// it locks metering writes on large installs, and reports move to the cube.)
var reportOptionsIndexMigration = migration{name: "0096_report_options_index", stmt: []string{
	`CREATE INDEX IF NOT EXISTS idx_usage_rollup_user_bucket ON usage_rollup(user_id, bucket)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_usage_rollup_user_bucket`,
}}
