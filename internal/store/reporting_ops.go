package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Report operations (P1-6/P1-7): definition revisions, run revision stamps,
// the worker that holds a run, retention settings and purge, deleted-user
// definitions, terminal-run events for metrics and the admin operations
// snapshot.

var reportOpsMigration = migration{name: "0100_report_ops_retention", stmt: []string{
	// Every create, update and restore of a saved definition. revision
	// matches report_definition.revision at the time of the write.
	`CREATE TABLE IF NOT EXISTS report_definition_revision (
		report_id TEXT NOT NULL,
		revision INTEGER NOT NULL,
		definition_json TEXT NOT NULL,
		shared INTEGER NOT NULL DEFAULT 0,
		author_user_id TEXT NOT NULL DEFAULT '',
		restored_from INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		PRIMARY KEY (report_id, revision)
	)`,
	// Existing definitions start their history at their current revision.
	`INSERT INTO report_definition_revision(report_id,revision,definition_json,shared,author_user_id,created_at)
		SELECT id,revision,definition_json,shared,owner_user_id,updated_at FROM report_definition`,
	// The saved revision a run was started from (NULL = unknown).
	`ALTER TABLE report_run ADD COLUMN report_revision INTEGER`,
	// The replica that last claimed the run.
	`ALTER TABLE report_run ADD COLUMN worker_id TEXT NOT NULL DEFAULT ''`,
	// Failures by cause over the last day, and result-TTL purges.
	`CREATE INDEX IF NOT EXISTS idx_report_run_completed ON report_run(status,completed_at)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_report_run_completed`,
	`DROP TABLE IF EXISTS report_definition_revision`,
}}

// reportRunOpsColumns are the 0100 run columns (after the progress columns).
const reportRunOpsColumns = `report_revision,worker_id`

// --- terminal-run events (metrics) -------------------------------------------

// ReportRunEvent is one run reaching a terminal state: complete, failed or
// cancelled. Cause is the failure cause (empty when complete).
type ReportRunEvent struct {
	RunID  string
	Status string
	Cause  string
	Lane   string
}

var reportRunObserver atomic.Pointer[func(ReportRunEvent)]

// SetReportRunObserver installs fn to receive every terminal run transition
// this process commits (nil removes it). Each transition is committed by
// exactly one replica, so a counter fed by it never double counts across
// replicas. fn must not block.
func SetReportRunObserver(fn func(ReportRunEvent)) {
	if fn == nil {
		reportRunObserver.Store(nil)
		return
	}
	reportRunObserver.Store(&fn)
}

func (s *Store) notifyReportRun(ctx context.Context, ev ReportRunEvent) {
	fn := reportRunObserver.Load()
	if fn == nil || ev.Status == "" {
		return
	}
	onCommit(ctx, func() { (*fn)(ev) })
}

func reportLane(scheduleID string) string {
	if scheduleID != "" {
		return "schedule"
	}
	return "interactive"
}

// --- revisions ---------------------------------------------------------------

// ReportDefinitionRevision is one saved version of a definition.
type ReportDefinitionRevision struct {
	ReportID     string               `json:"report_id"`
	Revision     int                  `json:"revision"`
	Definition   reporting.Definition `json:"definition"`
	Shared       bool                 `json:"shared"`
	AuthorUserID string               `json:"author_user_id"`
	AuthorName   string               `json:"author_name"`
	// RestoredFrom is the revision this one restored (null otherwise).
	RestoredFrom *int      `json:"restored_from"`
	CreatedAt    time.Time `json:"created_at"`
	// Current marks the definition's live revision.
	Current bool `json:"current"`
}

func (s *Store) insertReportRevision(ctx context.Context, reportID string, revision int, definitionJSON string, shared bool, authorID string, restoredFrom int, at time.Time) error {
	return s.exec(ctx, `INSERT INTO report_definition_revision(report_id,revision,definition_json,shared,author_user_id,restored_from,created_at) VALUES (?,?,?,?,?,?,?)`,
		reportID, revision, definitionJSON, boolInt(shared), authorID, restoredFrom, FormatTime(at))
}

const reportRevisionSelect = `SELECT r.report_id,r.revision,r.definition_json,r.shared,r.author_user_id,COALESCE(u.name,''),COALESCE(u.email,''),r.restored_from,r.created_at,COALESCE(d.revision,0)
	FROM report_definition_revision r LEFT JOIN app_user u ON u.id=r.author_user_id LEFT JOIN report_definition d ON d.id=r.report_id`

func scanReportRevision(scan func(...any) error) (*ReportDefinitionRevision, error) {
	v := new(ReportDefinitionRevision)
	var b, name, email, created string
	var shared, restored, current int
	if err := scan(&v.ReportID, &v.Revision, &b, &shared, &v.AuthorUserID, &name, &email, &restored, &created, &current); err != nil {
		return nil, reportError(err)
	}
	if json.Unmarshal([]byte(b), &v.Definition) != nil {
		return nil, errReportStorage
	}
	v.Shared = shared != 0
	v.AuthorName = name
	if v.AuthorName == "" {
		v.AuthorName = email
	}
	if restored > 0 {
		r := restored
		v.RestoredFrom = &r
	}
	v.CreatedAt = ParseTime(created)
	v.Current = current == v.Revision
	return v, nil
}

// ListReportDefinitionRevisions returns a definition's versions, newest
// first. ErrNotFound when the definition does not exist.
func (s *Store) ListReportDefinitionRevisions(ctx context.Context, reportID string) ([]ReportDefinitionRevision, error) {
	if _, err := s.ReportDefinitionByID(ctx, reportID); err != nil {
		return nil, err
	}
	rows, err := s.query(ctx, reportRevisionSelect+` WHERE r.report_id=? ORDER BY r.revision DESC LIMIT 500`, reportID)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportDefinitionRevision{}
	for rows.Next() {
		v, err := scanReportRevision(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, reportError(rows.Err())
}

// ReportDefinitionRevisionByNumber returns one version of a definition.
func (s *Store) ReportDefinitionRevisionByNumber(ctx context.Context, reportID string, revision int) (*ReportDefinitionRevision, error) {
	return scanReportRevision(s.queryRow(ctx, reportRevisionSelect+` WHERE r.report_id=? AND r.revision=?`, reportID, revision).Scan)
}

// RestoreReportDefinitionRevision makes revision n the live definition again
// by writing a NEW revision equal to n (history is never rewritten). Sharing
// stays as it is now: restoring a version restores its settings, not who can
// see it. expectedCurrent > 0 guards against a concurrent edit
// (ErrReportConflict).
func (s *Store) RestoreReportDefinitionRevision(ctx context.Context, reportID string, n, expectedCurrent int, authorID string) (*ReportDefinition, error) {
	var out *ReportDefinition
	err := s.writeTx(ctx, func(tx *Store) error {
		cur, err := tx.ReportDefinitionByID(ctx, reportID)
		if err != nil {
			return err
		}
		if expectedCurrent > 0 && cur.Revision != expectedCurrent {
			return ErrReportConflict
		}
		var b string
		if err := tx.queryRow(ctx, `SELECT definition_json FROM report_definition_revision WHERE report_id=? AND revision=?`, reportID, n).Scan(&b); err != nil {
			return err
		}
		var d reporting.Definition
		if json.Unmarshal([]byte(b), &d) != nil || reporting.Validate(d) != nil {
			return errReportInvalid
		}
		now := time.Now().UTC()
		var revision int
		if err := tx.queryRow(ctx, `UPDATE report_definition SET definition_json=?,revision=revision+1,updated_at=? WHERE id=? AND revision=? RETURNING revision`, b, FormatTime(now), reportID, cur.Revision).Scan(&revision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrReportConflict
			}
			return err
		}
		if err := tx.insertReportRevision(ctx, reportID, revision, b, cur.Shared, authorID, n, now); err != nil {
			return err
		}
		out, err = tx.ReportDefinitionByID(ctx, reportID)
		return err
	})
	if err != nil {
		return nil, reportError(err)
	}
	return out, nil
}

// stampReportRunRevision records which saved revision a run was started
// from, when the run's definition (before its period was frozen) equals the
// saved definition. An edited or ad-hoc run keeps NULL (unknown).
func (s *Store) stampReportRunRevision(ctx context.Context, runID, reportID string, d reporting.Definition) error {
	if reportID == "" {
		return nil
	}
	var saved string
	var revision int
	err := s.queryRow(ctx, `SELECT definition_json,revision FROM report_definition WHERE id=?`, reportID).Scan(&saved, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var sd reporting.Definition
	if json.Unmarshal([]byte(saved), &sd) != nil {
		return nil
	}
	a, err1 := json.Marshal(sd)
	b, err2 := json.Marshal(d)
	if err1 != nil || err2 != nil || string(a) != string(b) {
		return nil
	}
	return s.exec(ctx, `UPDATE report_run SET report_revision=? WHERE id=?`, revision, runID)
}

// --- audit -------------------------------------------------------------------

// auditReportScheduleFire records a schedule queueing its run
// (report.schedule.fire), in the enqueue transaction.
func (s *Store) auditReportScheduleFire(ctx context.Context, sch ReportSchedule, run *ReportRun) error {
	nv := map[string]any{"report_id": sch.ReportID, "owner_user_id": sch.OwnerUserID}
	if run != nil {
		nv["run_id"] = run.ID
	}
	b, _ := json.Marshal(nv)
	return s.AppendAudit(ctx, &AuditEntry{ActorLabel: "report scheduler", Action: "report.schedule.fire", ResourceType: "report_schedule", ResourceID: sch.ID, NewValue: string(b)})
}

// --- retention ---------------------------------------------------------------

// SettingReportRetention stores ReportRetentionSettings.
const SettingReportRetention = "report_retention"

// Deleted-user definition handling (ReportRetentionSettings.DeletedUserReports).
const (
	ReportDeletedUserTransfer = "transfer"
	ReportDeletedUserDelete   = "delete"
)

// Retention defaults and bounds.
const (
	DefaultReportResultDays = 30
	DefaultReportRunDays    = 180
	maxReportRetentionDays  = 3650
)

// ReportRetentionSettings are the report retention and audit settings.
type ReportRetentionSettings struct {
	// ResultDays: a finished run's result is cleared this long after it
	// finished (status and failure cause stay).
	ResultDays int `json:"result_days"`
	// RunDays: finished run rows (and their parts) are deleted this long
	// after they were requested. Never shorter than ResultDays.
	RunDays int `json:"run_days"`
	// DeletedUserReports: when a deleted person's content is purged, their
	// saved reports are moved to an administrator ("transfer", schedules
	// paused) or deleted ("delete").
	DeletedUserReports string `json:"deleted_user_reports"`
	// TransferToUserID receives transferred reports; empty = the
	// longest-standing active administrator.
	TransferToUserID string `json:"transfer_to_user_id"`
	// AuditAllViews records report.view for every opened run, not only when
	// someone opens another person's run.
	AuditAllViews bool `json:"audit_all_views"`
}

// DefaultReportRetention is the retention in force until an admin changes it.
func DefaultReportRetention() ReportRetentionSettings {
	return ReportRetentionSettings{ResultDays: DefaultReportResultDays, RunDays: DefaultReportRunDays, DeletedUserReports: ReportDeletedUserTransfer}
}

func (v ReportRetentionSettings) withDefaults() ReportRetentionSettings {
	d := DefaultReportRetention()
	if v.ResultDays <= 0 {
		v.ResultDays = d.ResultDays
	}
	if v.RunDays <= 0 {
		v.RunDays = d.RunDays
	}
	if v.RunDays < v.ResultDays {
		v.RunDays = v.ResultDays
	}
	if v.DeletedUserReports != ReportDeletedUserDelete {
		v.DeletedUserReports = ReportDeletedUserTransfer
	}
	return v
}

// Validate checks an admin's change. Messages have no trailing period.
func (v ReportRetentionSettings) Validate() error {
	switch {
	case v.ResultDays < 1 || v.ResultDays > maxReportRetentionDays:
		return &ValidationError{Message: fmt.Sprintf("Keep results for 1 to %d days", maxReportRetentionDays)}
	case v.RunDays < 1 || v.RunDays > maxReportRetentionDays:
		return &ValidationError{Message: fmt.Sprintf("Keep run history for 1 to %d days", maxReportRetentionDays)}
	case v.RunDays < v.ResultDays:
		return &ValidationError{Message: "Run history must be kept at least as long as results"}
	case v.DeletedUserReports != ReportDeletedUserTransfer && v.DeletedUserReports != ReportDeletedUserDelete:
		return &ValidationError{Message: "Choose transfer or delete for a deleted person's reports"}
	}
	return nil
}

// ReportRetention returns the stored settings with defaults filled in.
func (s *Store) ReportRetention(ctx context.Context) (ReportRetentionSettings, error) {
	var v ReportRetentionSettings
	if _, err := s.readJSONSetting(ctx, SettingReportRetention, &v); err != nil {
		return DefaultReportRetention(), err
	}
	return v.withDefaults(), nil
}

// SetReportRetention validates and stores the settings. A transfer target
// must be an active administrator.
func (s *Store) SetReportRetention(ctx context.Context, v ReportRetentionSettings) error {
	if err := v.Validate(); err != nil {
		return err
	}
	if v.TransferToUserID != "" {
		u, err := s.UserByID(ctx, v.TransferToUserID)
		if err != nil || !u.IsActive || u.Role != RoleAdmin {
			return &ValidationError{Message: "Reports can only move to an active administrator"}
		}
	}
	return s.writeJSONSetting(ctx, SettingReportRetention, v)
}

func (s *Store) reportRetentionOrDefault(ctx context.Context) ReportRetentionSettings {
	v, err := s.ReportRetention(ctx)
	if err != nil {
		return DefaultReportRetention()
	}
	return v
}

// reportResultTTL is how long a newly finished result is kept.
func (s *Store) reportResultTTL(ctx context.Context) time.Duration {
	return time.Duration(s.reportRetentionOrDefault(ctx).ResultDays) * 24 * time.Hour
}

// reportRunPurgeBatch bounds one purge pass (the pass runs every minute).
const reportRunPurgeBatch = 1000

// purgeOldReportRuns deletes finished runs requested more than runDays ago,
// with their parts (report_run_chunk). Queued and running runs are never
// deleted.
//
// Result pages and export rows go in the same transaction. A run whose
// export file is still stored waits for the export purge to remove the file
// first, so a deleted run never leaves an orphaned object behind.
func (s *Store) purgeOldReportRuns(ctx context.Context, now time.Time, runDays int) (int, error) {
	if runDays <= 0 {
		runDays = DefaultReportRunDays
	}
	cutoff := FormatTime(now.Add(-time.Duration(runDays) * 24 * time.Hour))
	deleted := 0
	err := s.writeTx(ctx, func(tx *Store) error {
		ids := []string{}
		rows, err := tx.query(ctx, `SELECT id FROM report_run r WHERE created_at<? AND status NOT IN ('queued','running') AND NOT EXISTS (SELECT 1 FROM report_export e WHERE e.run_id=r.id AND e.storage_key<>'') ORDER BY created_at LIMIT ?`, cutoff, reportRunPurgeBatch)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(ids) == 0 {
			return err
		}
		in := placeholders(len(ids))
		for _, t := range []string{"report_run_chunk", "report_run_section", "report_export", "report_delivery", "report_share"} {
			if err := tx.exec(ctx, `DELETE FROM `+t+` WHERE run_id IN (`+in+`)`, toArgs(ids)...); err != nil {
				return err
			}
		}
		if err := tx.exec(ctx, `DELETE FROM report_run WHERE id IN (`+in+`) AND status NOT IN ('queued','running')`, toArgs(ids)...); err != nil {
			return err
		}
		deleted = len(ids)
		return nil
	})
	return deleted, err
}

// applyDeletedUserReports moves or deletes a deleted person's saved reports,
// per ReportRetentionSettings.DeletedUserReports. It runs inside
// PurgeUserContent (the end of the delete hold), so a restored account keeps
// its reports. Transferred schedules are paused: a schedule must not start
// running under a different person's access without review. With no active
// administrator to receive them the reports stay where they are.
func (s *Store) applyDeletedUserReports(ctx context.Context, userID string) error {
	// A person's saved result views go with the person.
	if err := s.exec(ctx, `DELETE FROM report_view_pref WHERE user_id=?`, userID); err != nil {
		return err
	}
	ret := s.reportRetentionOrDefault(ctx)
	if ret.DeletedUserReports == ReportDeletedUserDelete {
		for _, q := range []string{
			`DELETE FROM report_view_pref WHERE report_id IN (SELECT id FROM report_definition WHERE owner_user_id=?)`,
			`DELETE FROM report_schedule WHERE report_id IN (SELECT id FROM report_definition WHERE owner_user_id=?)`,
			`DELETE FROM report_schedule WHERE owner_user_id=?`,
			`DELETE FROM report_definition_revision WHERE report_id IN (SELECT id FROM report_definition WHERE owner_user_id=?)`,
			`DELETE FROM report_definition WHERE owner_user_id=?`,
		} {
			if err := s.exec(ctx, q, userID); err != nil {
				return err
			}
		}
		return nil
	}
	target := ""
	if ret.TransferToUserID != "" && ret.TransferToUserID != userID {
		var ok int
		err := s.queryRow(ctx, `SELECT COUNT(*) FROM app_user WHERE id=? AND role=? AND is_active=1`, ret.TransferToUserID, RoleAdmin).Scan(&ok)
		if err != nil {
			return err
		}
		if ok > 0 {
			target = ret.TransferToUserID
		}
	}
	if target == "" {
		err := s.queryRow(ctx, `SELECT id FROM app_user WHERE role=? AND is_active=1 AND id<>? ORDER BY created_at,id LIMIT 1`, RoleAdmin, userID).Scan(&target)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM report_definition WHERE owner_user_id=?`, userID).Scan(&n); err != nil {
		return err
	}
	now := FormatTime(time.Now().UTC())
	if err := s.exec(ctx, `UPDATE report_schedule SET owner_user_id=?,enabled=0,updated_at=? WHERE owner_user_id=?`, target, now, userID); err != nil {
		return err
	}
	if err := s.exec(ctx, `UPDATE report_definition SET owner_user_id=?,updated_at=? WHERE owner_user_id=?`, target, now, userID); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	return s.CreateNotification(ctx, &Notification{UserID: target, Severity: "info", Title: "Saved reports moved to you",
		Body: strconv.Itoa(n) + " saved report(s) from a deleted account are now yours. Their schedules are paused; review them in /reports."})
}

// --- admin operations snapshot ----------------------------------------------

// ReportStaleAfter is how long a running run may go without an update before
// the operations page flags it.
const ReportStaleAfter = 60 * time.Second

// ReportOpsQueued is one waiting run.
type ReportOpsQueued struct {
	RunID          string    `json:"run_id"`
	ReportName     string    `json:"report_name"`
	OwnerUserID    string    `json:"owner_user_id"`
	OwnerName      string    `json:"owner_name"`
	Lane           string    `json:"lane"`
	Position       *int      `json:"position"`
	QueuedAt       time.Time `json:"queued_at"`
	WaitingSeconds int64     `json:"waiting_seconds"`
	// Resuming: a worker stopped mid-run and the run waits to continue.
	Resuming bool `json:"resuming"`
}

// ReportOpsRunning is one running run.
type ReportOpsRunning struct {
	RunID               string         `json:"run_id"`
	ReportName          string         `json:"report_name"`
	OwnerUserID         string         `json:"owner_user_id"`
	OwnerName           string         `json:"owner_name"`
	Lane                string         `json:"lane"`
	Phase               string         `json:"phase"`
	Progress            ReportProgress `json:"progress"`
	StartedAt           *time.Time     `json:"started_at"`
	RunningSeconds      int64          `json:"running_seconds"`
	Worker              string         `json:"worker"`
	HeartbeatAt         *time.Time     `json:"heartbeat_at"`
	HeartbeatAgeSeconds *int64         `json:"heartbeat_age_seconds"`
	Attempts            int            `json:"attempts"`
	// Stale: no update for more than ReportStaleAfter; Blocker says why the
	// run is not moving and what happens next.
	Stale   bool   `json:"stale"`
	Blocker string `json:"blocker"`
}

// ReportOpsFailure is one failure cause over the window.
type ReportOpsFailure struct {
	Cause           string    `json:"cause"`
	Count           int       `json:"count"`
	LatestRunID     string    `json:"latest_run_id"`
	LatestMessage   string    `json:"latest_message"`
	LatestAt        time.Time `json:"latest_at"`
	LatestRetryable bool      `json:"latest_retryable"`
	// LatestOwnerName names who requested the latest failed run.
	LatestOwnerName string `json:"latest_owner_name"`
}

// ReportOpsSummaries is the hourly-summary (cube) freshness.
type ReportOpsSummaries struct {
	Initialized bool       `json:"initialized"`
	CompleteTo  *time.Time `json:"complete_to"`
	// LagSeconds is how far the newest complete hour trails now (null
	// until the summaries started).
	LagSeconds   *int64 `json:"lag_seconds"`
	BackfillDone bool   `json:"backfill_done"`
	HoursDone    int64  `json:"hours_done"`
	HoursTotal   int64  `json:"hours_total"`
	// Stale: the newest complete hour is more than two hours old.
	Stale bool `json:"stale"`
	// Cardinality-guard and late-request counters (flattened).
	ReportCubeHealth
}

// ReportOpsSlots compares running runs with JANUS_REPORT_MAX_CONCURRENT.
type ReportOpsSlots struct {
	Max           int `json:"max"`
	ScheduleSlots int `json:"schedule_slots"`
	Running       int `json:"running"`
}

// ReportOpsSnapshot is the admin "Report operations" view.
type ReportOpsSnapshot struct {
	GeneratedAt   time.Time               `json:"generated_at"`
	Slots         ReportOpsSlots          `json:"slots"`
	QueueByLane   map[string]int          `json:"queue_by_lane"`
	Queue         []ReportOpsQueued       `json:"queue"`
	QueueBlocker  string                  `json:"queue_blocker"`
	Running       []ReportOpsRunning      `json:"running"`
	FailureWindow string                  `json:"failure_window"`
	FailuresTotal int                     `json:"failures_total"`
	Failures      []ReportOpsFailure      `json:"failures"`
	Summaries     ReportOpsSummaries      `json:"summaries"`
	Retention     ReportRetentionSettings `json:"retention"`
}

// reportOpsListLimit bounds the queue and running lists.
const reportOpsListLimit = 200

func (s *Store) reportOwnerNames(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	uniq := []string{}
	for _, id := range ids {
		if _, ok := out[id]; !ok && id != "" {
			out[id] = ""
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return out, nil
	}
	rows, err := s.query(ctx, `SELECT id,name,email FROM app_user WHERE id IN (`+placeholders(len(uniq))+`)`, toArgs(uniq)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, email string
		if err := rows.Scan(&id, &name, &email); err != nil {
			return nil, err
		}
		if name == "" {
			name = email
		}
		out[id] = name
	}
	return out, rows.Err()
}

func (s *Store) reportRunsWhere(ctx context.Context, where string, args ...any) ([]ReportRun, error) {
	rows, err := s.query(ctx, `SELECT `+reportRunListColumns+`,lease_until FROM report_run WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportRun{}
	for rows.Next() {
		var lease string
		r, err := scanReportRun(func(dest ...any) error { return rows.Scan(append(dest, &lease)...) })
		if err != nil {
			return nil, err
		}
		r.leaseUntil = ParseTime(lease)
		out = append(out, *r)
	}
	return out, rows.Err()
}

func reportAge(now time.Time, t *time.Time) *int64 {
	if t == nil {
		return nil
	}
	v := int64(now.Sub(*t) / time.Second)
	if v < 0 {
		v = 0
	}
	return &v
}

// reportStaleBlocker explains a running run that stopped moving.
func reportStaleBlocker(r ReportRun, now time.Time, age int64) string {
	worker := r.WorkerID
	if worker == "" {
		worker = "its worker"
	}
	if !r.leaseUntil.IsZero() && !r.leaseUntil.After(now) {
		if r.Attempts >= 3 {
			return fmt.Sprintf("No update from %s for %d s. This was the third try, so the run will be marked as failed.", worker, age)
		}
		return fmt.Sprintf("No update from %s for %d s. The run waits for a free worker to pick it up again from its last finished part.", worker, age)
	}
	wait := int64(r.leaseUntil.Sub(now) / time.Second)
	return fmt.Sprintf("No update from %s for %d s. If that worker stopped, another worker takes the run over in about %d s.", worker, age, wait)
}

// ReportOperations builds the admin operations snapshot.
func (s *Store) ReportOperations(ctx context.Context, now time.Time) (*ReportOpsSnapshot, error) {
	now = now.UTC()
	nowS := FormatTime(now)
	maxConcurrent, scheduleSlots := ReportClaimOptions{}.slots()
	snap := &ReportOpsSnapshot{GeneratedAt: now, QueueByLane: map[string]int{"interactive": 0, "schedule": 0}, Queue: []ReportOpsQueued{}, Running: []ReportOpsRunning{}, Failures: []ReportOpsFailure{}, FailureWindow: "24h"}
	snap.Slots = ReportOpsSlots{Max: maxConcurrent, ScheduleSlots: scheduleSlots}
	depth, err := s.ReportQueueDepth(ctx)
	if err != nil {
		return nil, reportError(err)
	}
	for k, v := range depth {
		snap.QueueByLane[k] = v
	}
	queued, err := s.reportRunsWhere(ctx, `(status='queued' OR (status='running' AND lease_until<=? AND attempts<3)) AND expires_at>? ORDER BY created_at,id LIMIT ?`, nowS, nowS, reportOpsListLimit)
	if err != nil {
		return nil, reportError(err)
	}
	running, err := s.reportRunsWhere(ctx, `status='running' ORDER BY started_at,id LIMIT ?`, reportOpsListLimit)
	if err != nil {
		return nil, reportError(err)
	}
	waiting := []ReportRun{}
	for _, r := range queued {
		if r.Status == "queued" {
			waiting = append(waiting, r)
		}
	}
	if err := s.FillReportQueuePositions(ctx, waiting); err != nil {
		return nil, err
	}
	ids := []string{}
	for _, r := range queued {
		ids = append(ids, r.OwnerUserID)
	}
	for _, r := range running {
		ids = append(ids, r.OwnerUserID)
	}
	names, err := s.reportOwnerNames(ctx, ids)
	if err != nil {
		return nil, reportError(err)
	}
	for _, r := range waiting {
		snap.Queue = append(snap.Queue, ReportOpsQueued{RunID: r.ID, ReportName: r.Definition.Name, OwnerUserID: r.OwnerUserID, OwnerName: names[r.OwnerUserID], Lane: r.Lane,
			Position: r.QueuePosition, QueuedAt: r.CreatedAt, WaitingSeconds: *reportAge(now, &r.CreatedAt)})
	}
	sort.SliceStable(snap.Queue, func(i, j int) bool {
		a, b := snap.Queue[i], snap.Queue[j]
		if a.Lane != b.Lane {
			return a.Lane == "interactive"
		}
		if a.Position != nil && b.Position != nil {
			return *a.Position < *b.Position
		}
		return a.Position != nil
	})
	live := 0
	for _, r := range running {
		item := ReportOpsRunning{RunID: r.ID, ReportName: r.Definition.Name, OwnerUserID: r.OwnerUserID, OwnerName: names[r.OwnerUserID], Lane: r.Lane, Phase: r.Phase,
			Progress: r.Progress, StartedAt: r.StartedAt, Worker: r.WorkerID, HeartbeatAt: r.HeartbeatAt, Attempts: r.Attempts}
		if age := reportAge(now, r.StartedAt); age != nil {
			item.RunningSeconds = *age
		}
		last := r.HeartbeatAt
		if last == nil {
			last = r.StartedAt
		}
		item.HeartbeatAgeSeconds = reportAge(now, last)
		if r.leaseUntil.After(now) {
			live++
		}
		if item.HeartbeatAgeSeconds != nil && time.Duration(*item.HeartbeatAgeSeconds)*time.Second > ReportStaleAfter {
			item.Stale = true
			item.Blocker = reportStaleBlocker(r, now, *item.HeartbeatAgeSeconds)
		}
		snap.Running = append(snap.Running, item)
	}
	for _, r := range queued {
		if r.Status == "running" { // lease lapsed: waits to resume
			snap.Queue = append(snap.Queue, ReportOpsQueued{RunID: r.ID, ReportName: r.Definition.Name, OwnerUserID: r.OwnerUserID, OwnerName: names[r.OwnerUserID], Lane: r.Lane,
				QueuedAt: r.CreatedAt, WaitingSeconds: *reportAge(now, &r.CreatedAt), Resuming: true})
		}
	}
	snap.Slots.Running = live
	if len(snap.Queue) > 0 && live >= maxConcurrent {
		snap.QueueBlocker = fmt.Sprintf("All %d report slots are in use (JANUS_REPORT_MAX_CONCURRENT). Waiting reports start as running ones finish.", maxConcurrent)
	}
	if err := s.reportOpsFailures(ctx, snap, now.Add(-24*time.Hour)); err != nil {
		return nil, reportError(err)
	}
	cov, err := s.ReportCubeCoverage(ctx)
	if err == nil {
		snap.Summaries = ReportOpsSummaries{Initialized: cov.Initialized, BackfillDone: cov.BackfillDone, HoursDone: cov.HoursDone, HoursTotal: cov.HoursTotal}
		if cov.Initialized {
			to := cov.To
			snap.Summaries.CompleteTo = &to
			snap.Summaries.LagSeconds = reportAge(now, &to)
			snap.Summaries.Stale = now.Sub(to) > 2*time.Hour
		}
		if h, err := s.ReportCubeHealth(ctx, now); err == nil {
			snap.Summaries.ReportCubeHealth = h
		}
	}
	snap.Retention = s.reportRetentionOrDefault(ctx)
	return snap, nil
}

func (s *Store) reportOpsFailures(ctx context.Context, snap *ReportOpsSnapshot, since time.Time) error {
	rows, err := s.query(ctx, `SELECT error_code,COUNT(*) FROM report_run WHERE status='failed' AND completed_at>=? GROUP BY error_code`, FormatTime(since))
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for rows.Next() {
		var code string
		var n int
		if err := rows.Scan(&code, &n); err != nil {
			rows.Close()
			return err
		}
		if code == "" {
			code = ReportCauseInternal
		}
		counts[code] += n
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	owners := []string{}
	for code, n := range counts {
		snap.FailuresTotal += n
		var id, msg, at, owner string
		err := s.queryRow(ctx, `SELECT id,error,completed_at,owner_user_id FROM report_run WHERE status='failed' AND completed_at>=? AND (error_code=? OR (?='internal' AND error_code='')) ORDER BY completed_at DESC,id DESC LIMIT 1`, FormatTime(since), code, code).Scan(&id, &msg, &at, &owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		snap.Failures = append(snap.Failures, ReportOpsFailure{Cause: code, Count: n, LatestRunID: id, LatestMessage: msg, LatestAt: ParseTime(at),
			LatestRetryable: reportRunRetryable("failed", code), LatestOwnerName: owner})
		owners = append(owners, owner)
	}
	names, err := s.reportOwnerNames(ctx, owners)
	if err != nil {
		return err
	}
	for i := range snap.Failures {
		snap.Failures[i].LatestOwnerName = names[snap.Failures[i].LatestOwnerName]
	}
	sort.Slice(snap.Failures, func(i, j int) bool {
		if snap.Failures[i].Count != snap.Failures[j].Count {
			return snap.Failures[i].Count > snap.Failures[j].Count
		}
		return snap.Failures[i].Cause < snap.Failures[j].Cause
	})
	return nil
}

// ReportQueueDepth counts queued runs per lane (interactive, schedule). It
// is one indexed COUNT and cheap enough for a 15 s gauge refresh.
func (s *Store) ReportQueueDepth(ctx context.Context) (map[string]int, error) {
	out := map[string]int{"interactive": 0, "schedule": 0}
	rows, err := s.query(ctx, `SELECT CASE WHEN schedule_id<>'' THEN 'schedule' ELSE 'interactive' END,COUNT(*) FROM report_run WHERE status='queued' GROUP BY CASE WHEN schedule_id<>'' THEN 'schedule' ELSE 'interactive' END`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var lane string
		var n int
		if err := rows.Scan(&lane, &n); err != nil {
			return nil, err
		}
		out[lane] = n
	}
	return out, rows.Err()
}
