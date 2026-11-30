package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

var ErrReportConflict = errors.New("report changed or operation no longer available")
var errReportStorage = errors.New("report storage operation failed")
var errReportInvalid = errors.New("invalid report definition or result")

var reportingJobsMigration = migration{name: "0034_reporting_jobs", stmt: []string{
	`CREATE TABLE IF NOT EXISTS report_definition (id TEXT PRIMARY KEY,owner_user_id TEXT NOT NULL,definition_json TEXT NOT NULL,shared INTEGER NOT NULL,revision INTEGER NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS report_run (id TEXT PRIMARY KEY,report_id TEXT NOT NULL,owner_user_id TEXT NOT NULL,status TEXT NOT NULL,definition_json TEXT NOT NULL,result_json TEXT NOT NULL DEFAULT '',error TEXT NOT NULL DEFAULT '',lease_token TEXT NOT NULL DEFAULT '',lease_until TEXT NOT NULL DEFAULT '',attempts INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL,started_at TEXT NOT NULL DEFAULT '',completed_at TEXT NOT NULL DEFAULT '',expires_at TEXT NOT NULL,schedule_id TEXT NOT NULL DEFAULT '',run_key TEXT UNIQUE)`,
	`CREATE INDEX IF NOT EXISTS idx_report_run_claim ON report_run(status,created_at)`,
	`CREATE TABLE IF NOT EXISTS report_worker_lock (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`,
	`INSERT INTO report_worker_lock(id,version) VALUES (1,0) ON CONFLICT(id) DO NOTHING`,
	`CREATE TABLE IF NOT EXISTS report_schedule (id TEXT PRIMARY KEY,report_id TEXT NOT NULL,owner_user_id TEXT NOT NULL,frequency TEXT NOT NULL,timezone TEXT NOT NULL,at_time TEXT NOT NULL,weekday INTEGER NOT NULL,monthday INTEGER NOT NULL,enabled INTEGER NOT NULL,next_run_at TEXT NOT NULL,created_at TEXT NOT NULL,updated_at TEXT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_report_schedule_due ON report_schedule(enabled,next_run_at)`,
}}

type ReportDefinition struct {
	ID          string               `json:"id"`
	OwnerUserID string               `json:"owner_user_id"`
	Definition  reporting.Definition `json:"definition"`
	Shared      bool                 `json:"shared"`
	Revision    int                  `json:"revision"`
	CreatedAt   time.Time            `json:"created_at"`
	UpdatedAt   time.Time            `json:"updated_at"`
}

// ReportRun is one execution of a frozen report definition.
//
// Optional lifecycle timestamps are JSON null until set: a queued run has
// started_at null, a run that has not finished has completed_at null. They are
// never the Go zero time ("0001-01-01T00:00:00Z"), which clients used to
// mistake for a real start time.
type ReportRun struct {
	ID          string `json:"id"`
	ReportID    string `json:"report_id"`
	OwnerUserID string `json:"owner_user_id"`
	Status      string `json:"status"`
	// Phase is queued, planning, scanning, merging, saving or done.
	Phase string `json:"phase"`
	// Lane is "interactive" or "schedule" (scheduled runs have a capped lane).
	Lane string `json:"lane"`
	// QueuePosition is the 1-based position in the run's lane, in the fair
	// claim order (1 = next to start). Null unless the run is queued and the
	// caller asked for it.
	QueuePosition *int `json:"queue_position"`
	// ETAStartSeconds estimates when a queued run starts, from the runs
	// ahead and recent run durations; null when unknown.
	ETAStartSeconds *int `json:"eta_start_seconds"`
	// Progress counts work units: estimated source rows of finished chunks
	// over all chunks (unit "rows"), or chunks when the plan has no row
	// estimate. Percent reaches 100 only when the result is published.
	Progress ReportProgress `json:"progress"`
	// ETASeconds is the remaining time of a running run; null while the
	// server is still estimating (fewer than two chunks done or under 3 s
	// running) and for runs that are not running. Never negative.
	ETASeconds *int `json:"eta_seconds"`
	// RowsScanned counts source rows the executor read so far.
	RowsScanned int64 `json:"rows_scanned"`
	// DataAsOf is the newest data the result covers, when the executor knows.
	DataAsOf        *time.Time `json:"data_as_of"`
	ratePerSec      float64
	estimateSeconds float64
	progressAt      time.Time
	claimedAt       time.Time
	leaseUntil      time.Time
	// Error is a plain-language message; ErrorCode the typed cause
	// (ReportCause*); SuggestedFix the action that is likely to help
	// (ReportFix*). All three are empty unless the run failed or was canceled.
	Error        string               `json:"error"`
	ErrorCode    string               `json:"error_code"`
	SuggestedFix string               `json:"suggested_fix"`
	Retryable    bool                 `json:"retryable"`
	LeaseToken   string               `json:"-"`
	Definition   reporting.Definition `json:"definition"`
	Result       *reporting.Result    `json:"result,omitempty"`
	CreatedAt    time.Time            `json:"created_at"`
	StartedAt    *time.Time           `json:"started_at"`
	CompletedAt  *time.Time           `json:"completed_at"`
	HeartbeatAt  *time.Time           `json:"heartbeat_at"`
	// ResultPurgedAt is when retention cleared the stored result. A failed or
	// canceled run keeps its status and cause after the purge.
	ResultPurgedAt *time.Time `json:"result_purged_at"`
	ExpiresAt      time.Time  `json:"expires_at"`
	Attempts       int        `json:"attempts"`
	// RequeueCount counts graceful hand-backs (a replica shut down mid-run and
	// returned the run to the queue). They do not consume attempts.
	RequeueCount int    `json:"requeue_count"`
	ScheduleID   string `json:"schedule_id"`
	// ReportRevision is the saved definition's revision the run was started
	// from; null when unknown (ad-hoc or edited before running, or older runs).
	ReportRevision *int `json:"report_revision"`
	// WorkerID names the replica that last claimed the run (admin view only).
	WorkerID string `json:"-"`
	// Drill is the drill-down path of a derived run; nil otherwise.
	Drill *ReportDrill `json:"drill,omitempty"`
}

func reportError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return ErrNotFound
	}
	var pe *ReportParameterError
	if errors.Is(err, ErrReportConflict) || errors.Is(err, errReportInvalid) || errors.Is(err, ErrReportScopeDenied) || errors.As(err, &pe) {
		return err
	}
	return errReportStorage
}
func (s *Store) SaveReportDefinition(ctx context.Context, v *ReportDefinition) error {
	if v == nil {
		return errReportInvalid
	}
	return s.SaveReportDefinitionBy(ctx, v, v.OwnerUserID)
}

// SaveReportDefinitionBy creates or updates a definition and records the new
// revision (report_definition_revision) with authorID, in one transaction.
func (s *Store) SaveReportDefinitionBy(ctx context.Context, v *ReportDefinition, authorID string) error {
	if v == nil || v.OwnerUserID == "" || reporting.Validate(v.Definition) != nil {
		return errReportInvalid
	}
	b, err := json.Marshal(v.Definition)
	if err != nil {
		return errReportInvalid
	}
	now := time.Now().UTC()
	if v.ID == "" {
		id := NewID()
		err = s.writeTx(ctx, func(tx *Store) error {
			if err := tx.exec(ctx, `INSERT INTO report_definition(id,owner_user_id,definition_json,shared,revision,created_at,updated_at) VALUES (?,?,?,?,1,?,?)`, id, v.OwnerUserID, string(b), boolInt(v.Shared), FormatTime(now), FormatTime(now)); err != nil {
				return err
			}
			return tx.insertReportRevision(ctx, id, 1, string(b), v.Shared, authorID, 0, now)
		})
		if err == nil {
			v.ID = id
			v.Revision = 1
			v.CreatedAt = now
			v.UpdatedAt = now
		}
		return reportError(err)
	}
	var revision int
	err = s.writeTx(ctx, func(tx *Store) error {
		if err := tx.queryRow(ctx, `UPDATE report_definition SET definition_json=?,shared=?,revision=revision+1,updated_at=? WHERE id=? AND owner_user_id=? AND revision=? RETURNING revision`, string(b), boolInt(v.Shared), FormatTime(now), v.ID, v.OwnerUserID, v.Revision).Scan(&revision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrReportConflict
			}
			return err
		}
		return tx.insertReportRevision(ctx, v.ID, revision, string(b), v.Shared, authorID, 0, now)
	})
	if err == nil {
		v.Revision = revision
		v.UpdatedAt = now
	}
	return reportError(err)
}

const reportDefinitionColumns = `id,owner_user_id,definition_json,shared,revision,created_at,updated_at`

func scanReportDefinition(scan func(...any) error) (*ReportDefinition, error) {
	v := new(ReportDefinition)
	var b, c, u string
	var shared int
	err := scan(&v.ID, &v.OwnerUserID, &b, &shared, &v.Revision, &c, &u)
	if err != nil {
		return nil, reportError(err)
	}
	if json.Unmarshal([]byte(b), &v.Definition) != nil {
		return nil, errReportStorage
	}
	v.Shared = shared != 0
	v.CreatedAt = ParseTime(c)
	v.UpdatedAt = ParseTime(u)
	return v, nil
}
func (s *Store) ReportDefinitionByID(ctx context.Context, id string) (*ReportDefinition, error) {
	return scanReportDefinition(s.queryRow(ctx, `SELECT `+reportDefinitionColumns+` FROM report_definition WHERE id=?`, id).Scan)
}
func (s *Store) ListReportDefinitions(ctx context.Context) ([]ReportDefinition, error) {
	rows, err := s.query(ctx, `SELECT `+reportDefinitionColumns+` FROM report_definition ORDER BY created_at,id`)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportDefinition{}
	for rows.Next() {
		v, e := scanReportDefinition(rows.Scan)
		if e != nil {
			return nil, e
		}
		out = append(out, *v)
	}
	return out, reportError(rows.Err())
}
func (s *Store) DeleteReportDefinition(ctx context.Context, id string) error {
	return reportError(s.writeTx(ctx, func(tx *Store) error {
		if err := tx.lockReportWorker(ctx); err != nil {
			return err
		}
		if err := tx.exec(ctx, `DELETE FROM report_schedule WHERE report_id=?`, id); err != nil {
			return err
		}
		if err := tx.exec(ctx, `DELETE FROM report_view_pref WHERE report_id=?`, id); err != nil {
			return err
		}
		if err := tx.exec(ctx, `DELETE FROM report_definition_revision WHERE report_id=?`, id); err != nil {
			return err
		}
		return tx.exec(ctx, `DELETE FROM report_definition WHERE id=?`, id)
	}))
}
func (s *Store) lockReportWorker(ctx context.Context) error {
	return s.exec(ctx, `UPDATE report_worker_lock SET version=version WHERE id=1`)
}

func (s *Store) EnqueueReport(ctx context.Context, ownerID, reportID string, d reporting.Definition) (*ReportRun, error) {
	return s.EnqueueReportLimited(ctx, ownerID, reportID, d, 0)
}

// EnqueueReportLimited enqueues a run unless the owner already has maxActive
// queued or running runs (maxActive <= 0 disables the limit). The count and
// the insert happen in one transaction under a per-owner lock, so concurrent
// requests can never admit more than maxActive runs. Returns
// ErrReportActiveLimit when the limit is reached.
func (s *Store) EnqueueReportLimited(ctx context.Context, ownerID, reportID string, d reporting.Definition, maxActive int) (*ReportRun, error) {
	return s.enqueueReportLimited(ctx, ownerID, reportID, d, maxActive, nil)
}

// enqueueReportLimited is EnqueueReportLimited; after, when set, runs in the
// same transaction once the run row exists.
func (s *Store) enqueueReportLimited(ctx context.Context, ownerID, reportID string, d reporting.Definition, maxActive int, after func(tx *Store, run *ReportRun) error) (*ReportRun, error) {
	var out *ReportRun
	err := s.writeTx(ctx, func(tx *Store) error {
		if maxActive > 0 {
			if err := tx.lockReportOwner(ctx, ownerID); err != nil {
				return err
			}
			var active int
			if err := tx.queryRow(ctx, `SELECT COUNT(*) FROM report_run WHERE owner_user_id=? AND status IN ('queued','running') AND expires_at>?`, ownerID, FormatTime(time.Now().UTC())).Scan(&active); err != nil {
				return err
			}
			if active >= maxActive {
				return ErrReportActiveLimit
			}
		}
		var err error
		out, err = tx.enqueueReportAt(ctx, ownerID, reportID, d, time.Now().UTC(), "", "")
		if err != nil || after == nil {
			return err
		}
		return after(tx, out)
	})
	if errors.Is(err, ErrReportActiveLimit) {
		return nil, err
	}
	return out, reportError(err)
}
func (s *Store) enqueueReportAt(ctx context.Context, ownerID, reportID string, d reporting.Definition, at time.Time, scheduleID, key string) (*ReportRun, error) {
	if ownerID == "" {
		return nil, errReportInvalid
	}
	asSaved := d
	if _, err := s.ResolveReportScope(ctx, ownerID, d); err != nil {
		return nil, errReportInvalid
	}
	start, end, err := reporting.ResolvePeriod(d, at)
	if err != nil {
		return nil, errReportInvalid
	}
	if d.SourcePeriod == "" || d.Period != "custom" {
		d.SourcePeriod = d.Period
	}
	d.Period = "custom"
	d.Start = start.Format(time.RFC3339Nano)
	d.End = end.Format(time.RFC3339Nano)
	b, err := json.Marshal(d)
	if err != nil {
		return nil, errReportInvalid
	}
	r := &ReportRun{ID: NewID(), ReportID: reportID, OwnerUserID: ownerID, Definition: d, Status: "queued", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(30 * 24 * time.Hour), ScheduleID: scheduleID}
	var runKey any
	if key != "" {
		runKey = key
	}
	err = s.exec(ctx, `INSERT INTO report_run(id,report_id,owner_user_id,status,phase,definition_json,created_at,expires_at,schedule_id,run_key) VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_key) DO NOTHING`, r.ID, r.ReportID, r.OwnerUserID, r.Status, ReportPhaseQueued, string(b), FormatTime(r.CreatedAt), FormatTime(r.ExpiresAt), scheduleID, runKey)
	if err != nil {
		return nil, err
	}
	if err := s.stampReportRunRevision(ctx, r.ID, reportID, asSaved); err != nil {
		return nil, err
	}
	return s.ReportRunByID(ctx, r.ID)
}

const reportRunColumns = `id,report_id,owner_user_id,status,definition_json,result_json,error,lease_token,attempts,created_at,started_at,completed_at,expires_at,schedule_id,error_code,suggested_fix,heartbeat_at,result_purged_at,phase,requeue_count,` + reportRunProgressColumns + `,` + reportRunOpsColumns + `,` + reportRunDrillColumns

// reportRunProgressColumns are the queue v2 progress columns (0098).
const reportRunProgressColumns = `progress_done,progress_total,progress_unit,rows_scanned,chunks_done,chunks_total,rate_per_sec,progress_at,estimate_seconds,data_as_of,claimed_at`

// reportRunListColumns is reportRunColumns without the result body or lease.
const reportRunListColumns = `id,report_id,owner_user_id,status,definition_json,'' AS result_json,error,'' AS lease_token,attempts,created_at,started_at,completed_at,expires_at,schedule_id,error_code,suggested_fix,heartbeat_at,result_purged_at,phase,requeue_count,` + reportRunProgressColumns + `,` + reportRunOpsColumns + `,` + reportRunDrillColumns

func optionalTime(v string) *time.Time {
	if v == "" {
		return nil
	}
	t := ParseTime(v)
	if t.IsZero() {
		return nil
	}
	return &t
}

func scanReportRun(scan func(...any) error) (*ReportRun, error) {
	r := new(ReportRun)
	var d, b, c, st, co, ex, hb, purged, phase, progressAt, asOf, claimed, parent, drill string
	var revision sql.NullInt64
	err := scan(&r.ID, &r.ReportID, &r.OwnerUserID, &r.Status, &d, &b, &r.Error, &r.LeaseToken, &r.Attempts, &c, &st, &co, &ex, &r.ScheduleID, &r.ErrorCode, &r.SuggestedFix, &hb, &purged, &phase, &r.RequeueCount,
		&r.Progress.Done, &r.Progress.Total, &r.Progress.Unit, &r.RowsScanned, &r.Progress.ChunksDone, &r.Progress.ChunksTotal, &r.ratePerSec, &progressAt, &r.estimateSeconds, &asOf, &claimed,
		&revision, &r.WorkerID, &parent, &drill)
	if err != nil {
		return nil, reportError(err)
	}
	if r.Drill, err = scanReportDrill(drill); err != nil {
		return nil, err
	}
	if revision.Valid {
		v := int(revision.Int64)
		r.ReportRevision = &v
	}
	if json.Unmarshal([]byte(d), &r.Definition) != nil {
		return nil, errReportStorage
	}
	if b != "" && r.Status == "complete" {
		if json.Unmarshal([]byte(b), &r.Result) != nil {
			return nil, errReportStorage
		}
	}
	r.CreatedAt = ParseTime(c)
	r.StartedAt = optionalTime(st)
	r.CompletedAt = optionalTime(co)
	r.HeartbeatAt = optionalTime(hb)
	r.ResultPurgedAt = optionalTime(purged)
	r.ExpiresAt = ParseTime(ex)
	r.Phase = phase
	r.progressAt = ParseTime(progressAt)
	r.claimedAt = ParseTime(claimed)
	r.DataAsOf = optionalTime(asOf)
	r.applyExpiry(time.Now())
	r.decorate()
	r.decorateProgress(time.Now().UTC())
	return r, nil
}

// applyExpiry applies retention at read time, before the expiry job has run:
// the result is gone, a run that never failed reads as expired, and a failed
// or canceled run keeps its status and cause.
func (r *ReportRun) applyExpiry(now time.Time) {
	if r.ExpiresAt.After(now) {
		return
	}
	r.Result = nil
	if r.Status != "failed" && r.Status != "cancelled" {
		r.Status = "expired"
	}
}

// decorate fills the derived fields (phase, retryable) from the stored state.
func (r *ReportRun) decorate() {
	switch r.Status {
	case "queued":
		r.Phase = ReportPhaseQueued
	case "running":
		switch r.Phase {
		case ReportPhasePlanning, ReportPhaseScanning, ReportPhaseMerging, ReportPhaseSaving:
		case ReportPhaseFinishing:
			r.Phase = ReportPhaseSaving // runs started before 0098
		default:
			r.Phase = ReportPhaseScanning
		}
	default:
		r.Phase = ReportPhaseDone
		r.QueuePosition = nil
	}
	if r.Status == "failed" && r.ErrorCode == "" {
		// Runs that failed before typed causes existed.
		r.ErrorCode = ReportCauseInternal
	}
	r.Retryable = reportRunRetryable(r.Status, r.ErrorCode)
	r.Lane = "interactive"
	if r.ScheduleID != "" {
		r.Lane = "schedule"
	}
}

func (s *Store) ReportRunByID(ctx context.Context, id string) (*ReportRun, error) {
	return scanReportRun(s.queryRow(ctx, `SELECT `+reportRunColumns+` FROM report_run WHERE id=?`, id).Scan)
}

// ListReportRuns returns every run, newest first, without result bodies.
// Request handlers use ListReportRunsPage instead.
func (s *Store) ListReportRuns(ctx context.Context) ([]ReportRun, error) {
	rows, err := s.query(ctx, `SELECT `+reportRunListColumns+` FROM report_run ORDER BY created_at DESC,id DESC`)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportRun{}
	for rows.Next() {
		r, e := scanReportRun(rows.Scan)
		if e != nil {
			return nil, e
		}
		out = append(out, *r)
	}
	return out, reportError(rows.Err())
}
func (s *Store) reportRunNotification(ctx context.Context, owner, id, status string) error {
	return s.CreateNotification(ctx, &Notification{UserID: owner, Severity: map[string]string{"complete": "info", "failed": "warning"}[status], Title: "Report " + status, Body: "View your report status: /reports?run=" + id})
}

// FinishReportRun publishes a result, or records a failure when runError is
// non-empty. runError is a cause code (ReportCause*); the legacy categories
// "query_timeout" and "query_failed" map to timeout and internal.
func (s *Store) FinishReportRun(ctx context.Context, id, leaseToken string, result *reporting.Result, runError string) error {
	if runError == "" {
		return s.finishReportRun(ctx, id, leaseToken, result, nil)
	}
	f := reportFailureForCode(runError)
	return s.finishReportRun(ctx, id, leaseToken, nil, &f)
}

// FailReportRun records a typed failure for a claimed run.
func (s *Store) FailReportRun(ctx context.Context, id, leaseToken string, f ReportFailure) error {
	if f.Code == "" {
		f = reportFailure(ReportCauseInternal, "")
	}
	if f.Message == "" || f.Fix == "" {
		std := reportFailure(f.Code, f.Fix)
		if f.Message == "" {
			f.Message = std.Message
		}
		f.Code, f.Fix = std.Code, std.Fix
	}
	return s.finishReportRun(ctx, id, leaseToken, nil, &f)
}

func (s *Store) finishReportRun(ctx context.Context, id, leaseToken string, result *reporting.Result, failure *ReportFailure) error {
	if leaseToken == "" {
		return ErrReportConflict
	}
	var event ReportRunEvent
	err := s.writeTx(ctx, func(tx *Store) error {
		r, err := tx.ReportRunByID(ctx, id)
		if err != nil {
			return err
		}
		status := "complete"
		var f ReportFailure
		encoded := ""
		if failure != nil {
			status = "failed"
			f = *failure
		} else if result == nil {
			return errReportInvalid
		}
		if _, err := tx.ResolveReportScope(ctx, r.OwnerUserID, r.Definition); err != nil {
			status = "failed"
			f = reportFailure(ReportCauseAccessChanged, "")
		}
		var pages []reportSectionPage
		if status == "complete" {
			// Results v2: summary on the run, large tables in pages.
			var summary reporting.Result
			summary, pages = splitReportResult(result)
			b, err := json.Marshal(summary)
			if err != nil {
				return errReportInvalid
			}
			encoded = string(b)
		}
		now := time.Now().UTC()
		resultTTL := tx.reportResultTTL(ctx)
		asOf := ""
		if status == "complete" && !result.DataCutoff.IsZero() {
			asOf = FormatTime(result.DataCutoff)
		}
		var updated string
		err = tx.queryRow(ctx, `UPDATE report_run SET status=?,phase=?,result_json=?,error=?,error_code=?,suggested_fix=?,completed_at=?,expires_at=?,lease_token='',lease_until='',data_as_of=CASE WHEN ?<>'' THEN ? ELSE data_as_of END WHERE id=? AND status='running' AND lease_token=? AND lease_until>? AND expires_at>? RETURNING id`, status, ReportPhaseDone, encoded, f.Message, f.Code, f.Fix, FormatTime(now), FormatTime(now.Add(resultTTL)), asOf, asOf, id, leaseToken, FormatTime(now), FormatTime(now)).Scan(&updated)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReportConflict
		}
		if err != nil {
			return err
		}
		if err := tx.deleteReportChunks(ctx, id); err != nil {
			return err
		}
		if err := tx.saveReportSections(ctx, id, pages); err != nil {
			return err
		}
		event = ReportRunEvent{RunID: id, Status: status, Cause: f.Code, Lane: r.Lane}
		// Scheduled runs: queue deliveries, or count a failure (0101).
		if err := tx.reportScheduleOnRunFinished(ctx, r, status, f); err != nil {
			return err
		}
		return tx.reportRunNotification(ctx, r.OwnerUserID, id, status)
	})
	if err == nil {
		s.notifyReportRun(ctx, event)
	}
	return reportError(err)
}
func (s *Store) CancelReportRun(ctx context.Context, id string) error {
	var updated, scheduleID string
	f := reportFailure(ReportCauseCanceled, "")
	err := s.writeTx(ctx, func(tx *Store) error {
		err := tx.queryRow(ctx, `UPDATE report_run SET status='cancelled',phase=?,error=?,error_code=?,suggested_fix=?,result_json='',lease_token='',lease_until='',completed_at=? WHERE id=? AND status IN ('queued','running') RETURNING id,schedule_id`, ReportPhaseDone, f.Message, f.Code, f.Fix, FormatTime(time.Now()), id).Scan(&updated, &scheduleID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReportConflict
		}
		if err != nil {
			return err
		}
		return tx.deleteReportChunks(ctx, id)
	})
	if errors.Is(err, ErrReportConflict) {
		return err
	}
	if err == nil {
		s.notifyReportRun(ctx, ReportRunEvent{RunID: id, Status: "cancelled", Cause: f.Code, Lane: reportLane(scheduleID)})
	}
	return reportError(err)
}

// ExpireReportRuns applies report retention (ReportRetentionSettings): it
// clears results past their expiry or past the result TTL, records the purge
// time and never overwrites a failed or canceled status (their cause stays
// visible). Completed, queued and running runs become expired. Each run is
// processed once: the partial index on unpurged rows keeps this cheap. Run
// rows older than the run TTL are then deleted (purgeOldReportRuns).
func (s *Store) ExpireReportRuns(ctx context.Context, now time.Time) error {
	ret := s.reportRetentionOrDefault(ctx)
	nowS := FormatTime(now)
	resultCutoff := FormatTime(now.Add(-time.Duration(ret.ResultDays) * 24 * time.Hour))
	if err := s.exec(ctx, `UPDATE report_run SET status=CASE WHEN status IN ('failed','cancelled') THEN status ELSE 'expired' END,phase=?,result_json='',lease_token='',lease_until='',result_purged_at=?,expires_at=CASE WHEN expires_at>? THEN ? ELSE expires_at END WHERE result_purged_at='' AND (expires_at<=? OR (completed_at<>'' AND completed_at<=? AND status NOT IN ('queued','running')))`, ReportPhaseDone, nowS, nowS, nowS, nowS, resultCutoff); err != nil {
		return reportError(err)
	}
	// Results v2 pages and saved exports follow the run's retention.
	if err := s.purgeReportSections(ctx, FormatTime(now)); err != nil {
		return reportError(err)
	}
	if err := s.ExpireReportExports(ctx, now); err != nil {
		return reportError(err)
	}
	// Checkpoints of runs that ended without the worker clearing them.
	if err := s.exec(ctx, `DELETE FROM report_run_chunk WHERE run_id IN (SELECT id FROM report_run WHERE status NOT IN ('queued','running'))`); err != nil {
		return reportError(err)
	}
	_, err := s.purgeOldReportRuns(ctx, now, ret.RunDays)
	return reportError(err)
}
