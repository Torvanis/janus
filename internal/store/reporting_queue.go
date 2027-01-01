package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Report queue v2: fair claim across owners, a capped lane for scheduled
// runs, a cluster-wide concurrency cap enforced with slot rows, chunked
// execution with checkpoints, and the progress/ETA model.
//
// Claim (Postgres). Every replica's worker goroutines claim concurrently; no
// global lock is taken. A claim transaction:
//
//  1. locks one free row of report_run_slot (slot < MaxConcurrent) with
//     FOR UPDATE SKIP LOCKED. A slot is free when the run it last held is no
//     longer running under a live lease. Because each running run holds a
//     slot row, at most MaxConcurrent runs execute cluster-wide, however many
//     replicas and goroutines poll.
//  2. re-checks the slot in a fresh statement (READ COMMITTED gives it a new
//     snapshot while the row lock keeps other claimers out).
//  3. picks one run with FOR UPDATE OF r SKIP LOCKED, in fair order (below),
//     and marks it running in that slot.
//
// Claim (SQLite). SQLite installs run one process with a single database
// connection, so every transaction is serialized and the same statements
// run without FOR UPDATE/SKIP LOCKED. JANUS_REPORT_WORKERS may still be > 1:
// the goroutines claim one after another and the slot cap applies the same.
//
// Fair order. Runs whose lease lapsed (a replica died mid-run) resume first:
// their chunks are checkpointed. Then the owner with the fewest running runs,
// then the owner who was served least recently (MAX(claimed_at), so owners
// take turns), then the oldest run. Owner A with 10 queued runs and owner B
// with one: B starts before A's second run.
//
// Schedule lane. Slots [0, ScheduleSlots) prefer scheduled runs and fall back
// to interactive ones; higher slots serve interactive runs only. ScheduleSlots
// is clamped to MaxConcurrent-1, so interactive runs always keep at least one
// slot. With one slot (or ScheduleSlots=0), slot 0 prefers interactive runs
// and runs a scheduled run only when no interactive run is waiting.

var reportQueueMigration = migration{name: "0098_report_queue_v2", stmt: []string{
	`ALTER TABLE report_run ADD COLUMN progress_done BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE report_run ADD COLUMN progress_total BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE report_run ADD COLUMN progress_unit TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN rows_scanned BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE report_run ADD COLUMN chunks_done INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE report_run ADD COLUMN chunks_total INTEGER NOT NULL DEFAULT 0`,
	// Smoothed throughput in progress units per second (EMA, alpha 0.3).
	`ALTER TABLE report_run ADD COLUMN rate_per_sec DOUBLE PRECISION NOT NULL DEFAULT 0`,
	// When the last chunk finished (the ETA counts time since then).
	`ALTER TABLE report_run ADD COLUMN progress_at TEXT NOT NULL DEFAULT ''`,
	// Pre-flight duration estimate from the executor's plan; 0 = unknown.
	`ALTER TABLE report_run ADD COLUMN estimate_seconds DOUBLE PRECISION NOT NULL DEFAULT 0`,
	`ALTER TABLE report_run ADD COLUMN data_as_of TEXT NOT NULL DEFAULT ''`,
	// Time of the latest claim (fair order: least recently served owner).
	`ALTER TABLE report_run ADD COLUMN claimed_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_run ADD COLUMN run_slot INTEGER NOT NULL DEFAULT -1`,
	`CREATE INDEX IF NOT EXISTS idx_report_run_claimed ON report_run(claimed_at) WHERE claimed_at<>''`,
	`CREATE TABLE IF NOT EXISTS report_run_slot (slot INTEGER PRIMARY KEY, run_id TEXT NOT NULL DEFAULT '', claimed_at TEXT NOT NULL DEFAULT '')`,
	`CREATE TABLE IF NOT EXISTS report_run_chunk (
		run_id TEXT NOT NULL,
		seq INTEGER NOT NULL,
		period TEXT NOT NULL DEFAULT '',
		window_start TEXT NOT NULL,
		window_end TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		est_rows BIGINT NOT NULL DEFAULT 0,
		weight BIGINT NOT NULL DEFAULT 1,
		rows_scanned BIGINT NOT NULL DEFAULT 0,
		result_partial TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 0,
		lease_token TEXT NOT NULL DEFAULT '',
		started_at TEXT NOT NULL DEFAULT '',
		completed_at TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (run_id, seq)
	)`,
}, down: []string{
	`DROP TABLE IF EXISTS report_run_chunk`,
	`DROP TABLE IF EXISTS report_run_slot`,
	`DROP INDEX IF EXISTS idx_report_run_claimed`,
}}

// Run phases of queue v2 (ReportRun.Phase). ReportPhaseRunning and
// ReportPhaseFinishing remain for runs started before 0098.
const (
	ReportPhasePlanning = "planning"
	ReportPhaseScanning = "scanning"
	ReportPhaseMerging  = "merging"
	ReportPhaseSaving   = "saving"
)

// Chunk statuses.
const (
	ReportChunkPending = "pending"
	ReportChunkRunning = "running"
	ReportChunkDone    = "done"
)

// Queue defaults; set from configuration at startup.
var (
	// ReportMaxConcurrent (JANUS_REPORT_MAX_CONCURRENT) is the most runs
	// executing at once across every replica.
	ReportMaxConcurrent = 2
	// ReportScheduleSlots (JANUS_REPORT_SCHEDULE_SLOTS) is how many of those
	// slots prefer scheduled runs.
	ReportScheduleSlots = 1
)

// ReportClaimOptions tune one claim. Zero values use the package defaults.
type ReportClaimOptions struct {
	Lease         time.Duration
	MaxConcurrent int
	// ScheduleSlots < 0 means 0 (no slot prefers schedules).
	ScheduleSlots int
	// Worker names the claiming replica (shown on the admin operations page).
	Worker string
}

func (o ReportClaimOptions) slots() (maxConcurrent, scheduleSlots int) {
	maxConcurrent = o.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = ReportMaxConcurrent
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	scheduleSlots = o.ScheduleSlots
	if scheduleSlots == 0 {
		scheduleSlots = ReportScheduleSlots
	}
	if scheduleSlots < 0 {
		scheduleSlots = 0
	}
	if scheduleSlots > maxConcurrent-1 {
		scheduleSlots = maxConcurrent - 1
	}
	return maxConcurrent, scheduleSlots
}

// ReportProgress is the work-unit progress of a run. Unit is "rows" when the
// plan carried row estimates (Done/Total are estimated source rows of the
// finished/all chunks) and "chunks" otherwise.
type ReportProgress struct {
	Done        int64  `json:"done"`
	Total       int64  `json:"total"`
	Percent     int    `json:"percent"`
	Unit        string `json:"unit"`
	ChunksDone  int    `json:"chunks_done"`
	ChunksTotal int    `json:"chunks_total"`
}

// ReportChunk is one work unit of a run: a time window of one period.
type ReportChunk struct {
	RunID string `json:"run_id"`
	Seq   int    `json:"seq"`
	// Period names the window's period ("current", "previous" or "all").
	Period        string          `json:"period"`
	Start         time.Time       `json:"start"`
	End           time.Time       `json:"end"`
	Status        string          `json:"status"`
	EstimatedRows int64           `json:"estimated_rows"`
	RowsScanned   int64           `json:"rows_scanned"`
	Partial       json.RawMessage `json:"partial,omitempty"`
	Attempts      int             `json:"attempts"`
}

// ReportPlanInfo is run-level information from the executor's plan.
type ReportPlanInfo struct {
	// EstimatedSeconds is the pre-flight duration estimate (0 = unknown); the
	// ETA is never shown above twice this.
	EstimatedSeconds float64
	DataAsOf         *time.Time
}

// reportSlotsEnsured remembers, per database, how many slot rows exist.
var reportSlotsEnsured sync.Map // *sql.DB -> int

func (s *Store) ensureReportSlots(ctx context.Context, n int) error {
	if v, ok := reportSlotsEnsured.Load(s.db); ok && v.(int) >= n {
		return nil
	}
	for i := 0; i < n; i++ {
		if err := s.exec(ctx, `INSERT INTO report_run_slot(slot,run_id,claimed_at) VALUES (?,'','') ON CONFLICT(slot) DO NOTHING`, i); err != nil {
			return err
		}
	}
	reportSlotsEnsured.Store(s.db, n)
	return nil
}

// skipLocked returns the row-locking clause on Postgres and nothing on
// SQLite, whose transactions are already serialized.
func (s *Store) skipLocked(of string) string {
	if s.dialect != DialectPostgres {
		return ""
	}
	return " FOR UPDATE OF " + of + " SKIP LOCKED"
}

// ClaimReportRun claims the next run with the default queue settings.
func (s *Store) ClaimReportRun(ctx context.Context, lease time.Duration) (*ReportRun, error) {
	return s.ClaimReportRunWith(ctx, ReportClaimOptions{Lease: lease})
}

// ClaimReportRunWith claims the next run in fair order when a cluster slot is
// free. ErrNotFound means nothing is claimable now (queue empty, every slot
// busy, or the free slot's lane has nothing waiting).
func (s *Store) ClaimReportRunWith(ctx context.Context, o ReportClaimOptions) (*ReportRun, error) {
	if o.Lease <= 0 {
		return nil, errReportInvalid
	}
	maxConcurrent, scheduleSlots := o.slots()
	if err := s.ensureReportSlots(ctx, maxConcurrent); err != nil {
		return nil, reportError(err)
	}
	var out *ReportRun
	err := s.writeTx(ctx, func(tx *Store) error {
		now := time.Now().UTC()
		nowS := FormatTime(now)
		if err := tx.failExhaustedReportRuns(ctx, now); err != nil {
			return err
		}
		// 1. A free slot.
		var slot int
		err := tx.queryRow(ctx, `SELECT s.slot FROM report_run_slot s WHERE s.slot<? AND NOT EXISTS (SELECT 1 FROM report_run r WHERE r.id=s.run_id AND r.status='running' AND r.lease_until>?) ORDER BY s.slot LIMIT 1`+tx.skipLocked("s"), maxConcurrent, nowS).Scan(&slot)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// 2. Re-check under the row lock with a fresh snapshot.
		var busy int
		if err := tx.queryRow(ctx, `SELECT COUNT(*) FROM report_run_slot s JOIN report_run r ON r.id=s.run_id WHERE s.slot=? AND r.status='running' AND r.lease_until>?`, slot, nowS).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return nil
		}
		// 3. The next run for this slot's lane, in fair order.
		lane, laneOrder := "", ""
		switch {
		case slot < scheduleSlots:
			laneOrder = "CASE WHEN r.schedule_id<>'' THEN 0 ELSE 1 END,"
		case slot == 0:
			laneOrder = "CASE WHEN r.schedule_id<>'' THEN 1 ELSE 0 END,"
		default:
			lane = " AND r.schedule_id=''"
		}
		var id string
		err = tx.queryRow(ctx, `WITH owners AS (
			SELECT owner_user_id,
				SUM(CASE WHEN status='running' AND lease_until>? THEN 1 ELSE 0 END) AS running_n,
				MAX(claimed_at) AS last_claim
			FROM report_run WHERE status IN ('queued','running') OR claimed_at>=?
			GROUP BY owner_user_id)
		SELECT r.id FROM report_run r LEFT JOIN owners o ON o.owner_user_id=r.owner_user_id
		WHERE (r.status='queued' OR (r.status='running' AND r.lease_until<=? AND r.attempts<3)) AND r.expires_at>?`+lane+`
		ORDER BY `+laneOrder+` CASE WHEN r.status='running' THEN 0 ELSE 1 END, COALESCE(o.running_n,0), COALESCE(o.last_claim,''), r.created_at, r.id
		LIMIT 1`+tx.skipLocked("r"), nowS, FormatTime(now.Add(-24*time.Hour)), nowS, nowS).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		token := NewID() + NewID()
		var claimedID string
		// started_at keeps the first start across lease-expiry reclaims, so the
		// elapsed time a client shows never jumps back.
		err = tx.queryRow(ctx, `UPDATE report_run SET status='running',phase=?,lease_token=?,lease_until=?,heartbeat_at=?,claimed_at=?,run_slot=?,worker_id=?,attempts=attempts+1,started_at=CASE WHEN started_at='' THEN ? ELSE started_at END WHERE id=? AND (status='queued' OR (status='running' AND lease_until<=? AND attempts<3)) AND expires_at>? RETURNING id`,
			ReportPhasePlanning, token, FormatTime(now.Add(o.Lease)), nowS, nowS, slot, o.Worker, nowS, id, nowS, nowS).Scan(&claimedID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.exec(ctx, `UPDATE report_run_slot SET run_id=?,claimed_at=? WHERE slot=?`, id, nowS, slot); err != nil {
			return err
		}
		// A chunk left running by a lost worker is pending again.
		if err := tx.exec(ctx, `UPDATE report_run_chunk SET status=?,lease_token='' WHERE run_id=? AND status=?`, ReportChunkPending, id, ReportChunkRunning); err != nil {
			return err
		}
		out, err = tx.ReportRunByID(ctx, id)
		return err
	})
	if err != nil {
		return nil, reportError(err)
	}
	if out == nil {
		return nil, ErrNotFound
	}
	return out, nil
}

// failExhaustedReportRuns fails runs whose lease lapsed on their third
// attempt (the worker was lost three times).
func (s *Store) failExhaustedReportRuns(ctx context.Context, now time.Time) error {
	rows, err := s.query(ctx, `SELECT r.id,r.owner_user_id,r.schedule_id FROM report_run r WHERE r.status='running' AND r.lease_until<=? AND r.attempts>=3`+s.skipLocked("r"), FormatTime(now))
	if err != nil {
		return err
	}
	type exhausted struct{ id, owner, schedule string }
	dead := []exhausted{}
	for rows.Next() {
		var x exhausted
		if err := rows.Scan(&x.id, &x.owner, &x.schedule); err != nil {
			rows.Close()
			return err
		}
		dead = append(dead, x)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, x := range dead {
		var failedID string
		lost := reportFailure(ReportCauseWorkerLost, "")
		err := s.queryRow(ctx, `UPDATE report_run SET status='failed',phase=?,error=?,error_code=?,suggested_fix=?,completed_at=?,lease_token='',lease_until='' WHERE id=? AND status='running' AND lease_until<=? AND attempts>=3 RETURNING id`, ReportPhaseDone, lost.Message, lost.Code, lost.Fix, FormatTime(now), x.id, FormatTime(now)).Scan(&failedID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := s.deleteReportChunks(ctx, x.id); err != nil {
			return err
		}
		if err := s.reportRunNotification(ctx, x.owner, x.id, "failed"); err != nil {
			return err
		}
		// Inside the claim transaction: counted at once (a rollback after
		// this point is rare and only over-counts one failure).
		s.notifyReportRun(ctx, ReportRunEvent{RunID: x.id, Status: "failed", Cause: ReportCauseWorkerLost, Lane: reportLane(x.schedule)})
	}
	return nil
}

func (s *Store) deleteReportChunks(ctx context.Context, runID string) error {
	return s.exec(ctx, `DELETE FROM report_run_chunk WHERE run_id=?`, runID)
}

// ReportRunState is the cheap cancel/lease probe the worker polls.
func (s *Store) ReportRunState(ctx context.Context, id string) (status, leaseToken string, err error) {
	err = s.queryRow(ctx, `SELECT status,lease_token FROM report_run WHERE id=?`, id).Scan(&status, &leaseToken)
	return status, leaseToken, reportError(err)
}

// fenceReportRun renews the lease of a run held under leaseToken, inside tx.
func (s *Store) fenceReportRun(ctx context.Context, id, leaseToken string, lease time.Duration, now time.Time, set string, args ...any) error {
	if leaseToken == "" || lease <= 0 {
		return ErrReportConflict
	}
	q := `UPDATE report_run SET lease_until=?,heartbeat_at=?`
	all := []any{FormatTime(now.Add(lease)), FormatTime(now)}
	if set != "" {
		q += "," + set
		all = append(all, args...)
	}
	q += ` WHERE id=? AND status='running' AND lease_token=? AND lease_until>? RETURNING id`
	all = append(all, id, leaseToken, FormatTime(now))
	var got string
	err := s.queryRow(ctx, q, all...).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReportConflict
	}
	return err
}

// SaveReportRunPlan stores a run's chunk plan (idempotent per seq) and moves
// the run to scanning. Progress is weighed by estimated rows; when the plan
// carries no row estimate, every chunk weighs one ("chunks").
func (s *Store) SaveReportRunPlan(ctx context.Context, id, leaseToken string, lease time.Duration, chunks []ReportChunk, info ReportPlanInfo) error {
	if len(chunks) == 0 {
		return errReportInvalid
	}
	var total int64
	for _, c := range chunks {
		if c.EstimatedRows < 0 || c.End.Before(c.Start) {
			return errReportInvalid
		}
		total += c.EstimatedRows
	}
	unit := "rows"
	if total <= 0 {
		unit = "chunks"
	}
	return reportError(s.writeTx(ctx, func(tx *Store) error {
		now := time.Now().UTC()
		asOf := ""
		if info.DataAsOf != nil && !info.DataAsOf.IsZero() {
			asOf = FormatTime(*info.DataAsOf)
		}
		est := info.EstimatedSeconds
		if math.IsNaN(est) || math.IsInf(est, 0) || est < 0 {
			est = 0
		}
		weightTotal := int64(0)
		for _, c := range chunks {
			w := c.EstimatedRows
			if unit == "chunks" {
				w = 1
			}
			weightTotal += w
		}
		if err := tx.fenceReportRun(ctx, id, leaseToken, lease, now, `phase=?,progress_total=?,progress_unit=?,chunks_total=?,estimate_seconds=?,data_as_of=CASE WHEN ?<>'' THEN ? ELSE data_as_of END,progress_at=?`,
			ReportPhaseScanning, weightTotal, unit, len(chunks), est, asOf, asOf, FormatTime(now)); err != nil {
			return err
		}
		for _, c := range chunks {
			w := c.EstimatedRows
			if unit == "chunks" {
				w = 1
			}
			if err := tx.exec(ctx, `INSERT INTO report_run_chunk(run_id,seq,period,window_start,window_end,status,est_rows,weight) VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(run_id,seq) DO NOTHING`,
				id, c.Seq, c.Period, FormatTime(c.Start), FormatTime(c.End), ReportChunkPending, c.EstimatedRows, w); err != nil {
				return err
			}
		}
		return nil
	}))
}

// ReportRunChunks returns a run's chunks in order, with stored partials.
func (s *Store) ReportRunChunks(ctx context.Context, runID string) ([]ReportChunk, error) {
	rows, err := s.query(ctx, `SELECT run_id,seq,period,window_start,window_end,status,est_rows,rows_scanned,result_partial,attempts FROM report_run_chunk WHERE run_id=? ORDER BY seq`, runID)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportChunk{}
	for rows.Next() {
		var c ReportChunk
		var st, en, partial string
		if err := rows.Scan(&c.RunID, &c.Seq, &c.Period, &st, &en, &c.Status, &c.EstimatedRows, &c.RowsScanned, &partial, &c.Attempts); err != nil {
			return nil, reportError(err)
		}
		c.Start, c.End = ParseTime(st), ParseTime(en)
		if partial != "" {
			c.Partial = json.RawMessage(partial)
		}
		out = append(out, c)
	}
	return out, reportError(rows.Err())
}

// StartReportChunk marks a chunk running under the run's lease and returns
// its attempt number (counted across claims).
func (s *Store) StartReportChunk(ctx context.Context, runID, leaseToken string, seq int, lease time.Duration) (int, error) {
	var attempts int
	err := s.writeTx(ctx, func(tx *Store) error {
		now := time.Now().UTC()
		if err := tx.fenceReportRun(ctx, runID, leaseToken, lease, now, ""); err != nil {
			return err
		}
		err := tx.queryRow(ctx, `UPDATE report_run_chunk SET status=?,attempts=attempts+1,lease_token=?,started_at=? WHERE run_id=? AND seq=? AND status<>? RETURNING attempts`,
			ReportChunkRunning, leaseToken, FormatTime(now), runID, seq, ReportChunkDone).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReportConflict
		}
		return err
	})
	return attempts, reportError(err)
}

// reportRateAlpha is the smoothing factor of the throughput EMA.
const reportRateAlpha = 0.3

// CompleteReportChunk checkpoints a chunk's partial result and advances the
// run's progress, in one transaction fenced by the run's lease. Completing a
// chunk twice (a retry racing a stale worker) is a no-op: applied is false and
// progress is not counted again.
func (s *Store) CompleteReportChunk(ctx context.Context, runID, leaseToken string, seq int, partial json.RawMessage, rowsScanned int64, took time.Duration, lease time.Duration) (applied bool, err error) {
	if !json.Valid(partial) {
		return false, errReportInvalid
	}
	if rowsScanned < 0 {
		rowsScanned = 0
	}
	err = s.writeTx(ctx, func(tx *Store) error {
		now := time.Now().UTC()
		var rate float64
		if err := tx.queryRow(ctx, `SELECT rate_per_sec FROM report_run WHERE id=? AND status='running' AND lease_token=? AND lease_until>?`, runID, leaseToken, FormatTime(now)).Scan(&rate); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrReportConflict
			}
			return err
		}
		var weight int64
		err := tx.queryRow(ctx, `UPDATE report_run_chunk SET status=?,result_partial=?,rows_scanned=?,completed_at=?,lease_token='' WHERE run_id=? AND seq=? AND status<>? RETURNING weight`,
			ReportChunkDone, string(partial), rowsScanned, FormatTime(now), runID, seq, ReportChunkDone).Scan(&weight)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.fenceReportRun(ctx, runID, leaseToken, lease, now, "")
		}
		if err != nil {
			return err
		}
		applied = true
		secs := took.Seconds()
		if secs < 0.001 {
			secs = 0.001
		}
		inst := float64(weight) / secs
		if rate <= 0 {
			rate = inst
		} else {
			rate = reportRateAlpha*inst + (1-reportRateAlpha)*rate
		}
		if math.IsNaN(rate) || math.IsInf(rate, 0) {
			rate = 0
		}
		return tx.fenceReportRun(ctx, runID, leaseToken, lease, now, `progress_done=progress_done+?,rows_scanned=rows_scanned+?,chunks_done=chunks_done+1,rate_per_sec=?,progress_at=?`,
			weight, rowsScanned, rate, FormatTime(now))
	})
	return applied, reportError(err)
}

// reportETARound rounds an ETA the way it is shown ("about 40 s").
func reportETARound(sec float64) int {
	switch {
	case sec <= 1:
		return 1
	case sec < 10:
		return int(math.Ceil(sec))
	case sec < 60:
		return int(math.Round(sec/5) * 5)
	case sec < 600:
		return int(math.Round(sec/10) * 10)
	default:
		return int(math.Round(sec/60) * 60)
	}
}

// reportETA computes eta_seconds for a running run, or nil while estimating:
// until two chunks are done and the run has been running for 3 s. It is the
// remaining work over the smoothed rate, less the time already spent on the
// current chunk, capped at twice the pre-flight estimate (when known) and at
// the time left before the run timeout. It is never negative.
func (r *ReportRun) reportETA(now time.Time) *int {
	if r.Status != "running" {
		return nil
	}
	remaining := r.Progress.Total - r.Progress.Done
	if r.Progress.Total > 0 && remaining <= 0 {
		zero := 0
		return &zero
	}
	if r.Progress.ChunksDone < 2 || r.StartedAt == nil || now.Sub(*r.StartedAt) < 3*time.Second || r.ratePerSec <= 0 {
		return nil
	}
	eta := float64(remaining) / r.ratePerSec
	if !r.progressAt.IsZero() && now.After(r.progressAt) {
		eta -= now.Sub(r.progressAt).Seconds()
	}
	if r.estimateSeconds > 0 && eta > 2*r.estimateSeconds {
		eta = 2 * r.estimateSeconds
	}
	if !r.claimedAt.IsZero() && ReportRunTimeout > 0 {
		if left := ReportRunTimeout.Seconds() - now.Sub(r.claimedAt).Seconds(); eta > left {
			eta = left
		}
	}
	if math.IsNaN(eta) || math.IsInf(eta, 0) {
		return nil
	}
	v := reportETARound(eta)
	return &v
}

// decorateProgress fills Progress.Percent and the ETA.
func (r *ReportRun) decorateProgress(now time.Time) {
	p := &r.Progress
	if p.Unit == "" {
		p.Unit = "rows"
	}
	switch {
	case r.Status == "complete":
		if p.Total == 0 {
			p.Total, p.Done = 1, 1
			if p.ChunksTotal == 0 {
				p.Unit = "chunks"
			}
		}
		p.Done = p.Total
		p.ChunksDone = p.ChunksTotal
		p.Percent = 100
	case p.Total > 0:
		done := p.Done
		if done > p.Total {
			done = p.Total
		}
		if done < 0 {
			done = 0
		}
		p.Percent = int(done * 100 / p.Total)
		// 100 % only once the result is published.
		if p.Percent >= 100 && r.Status == "running" {
			p.Percent = 99
		}
	}
	r.ETASeconds = r.reportETA(now)
}

type reportQueued struct {
	id, owner, created, lastClaim string
	schedule                      bool
	resume                        bool
	running                       int
}

// reportFairOrder orders queued runs the way ClaimReportRunWith claims them
// within one lane, simulating owners taking turns.
func reportFairOrder(runs []reportQueued) []string {
	type ownerQ struct {
		running   int
		served    int // simulated turn of the latest claim (0 = not yet)
		lastClaim string
		runs      []reportQueued
	}
	less := func(a, b *ownerQ) bool {
		if a.running != b.running {
			return a.running < b.running
		}
		if a.served != b.served {
			return a.served < b.served
		}
		if a.lastClaim != b.lastClaim {
			return a.lastClaim < b.lastClaim
		}
		if a.runs[0].created != b.runs[0].created {
			return a.runs[0].created < b.runs[0].created
		}
		return a.runs[0].id < b.runs[0].id
	}
	owners := map[string]*ownerQ{}
	keys := []string{}
	out := []string{}
	for _, r := range runs {
		if r.resume {
			out = append(out, r.id)
			continue
		}
		o := owners[r.owner]
		if o == nil {
			o = &ownerQ{running: r.running, lastClaim: r.lastClaim}
			owners[r.owner] = o
			keys = append(keys, r.owner)
		}
		o.runs = append(o.runs, r)
	}
	for _, o := range owners {
		sort.Slice(o.runs, func(i, j int) bool {
			if o.runs[i].created != o.runs[j].created {
				return o.runs[i].created < o.runs[j].created
			}
			return o.runs[i].id < o.runs[j].id
		})
	}
	for turn := 1; ; turn++ {
		var best *ownerQ
		for _, k := range keys {
			if o := owners[k]; len(o.runs) > 0 && (best == nil || less(o, best)) {
				best = o
			}
		}
		if best == nil {
			return out
		}
		out = append(out, best.runs[0].id)
		best.runs = best.runs[1:]
		best.served = turn
	}
}

// reportRecentRunSeconds is the mean claim-to-completion time of recent
// completed runs, or 0 with fewer than three samples.
func (s *Store) reportRecentRunSeconds(ctx context.Context) (float64, error) {
	rows, err := s.query(ctx, `SELECT claimed_at,completed_at FROM report_run WHERE status='complete' AND claimed_at<>'' ORDER BY created_at DESC LIMIT 20`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	sum, n := 0.0, 0
	for rows.Next() {
		var c, d string
		if err := rows.Scan(&c, &d); err != nil {
			return 0, err
		}
		ct, dt := ParseTime(c), ParseTime(d)
		if ct.IsZero() || dt.IsZero() || dt.Before(ct) {
			continue
		}
		sum += dt.Sub(ct).Seconds()
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if n < 3 {
		return 0, nil
	}
	return sum / float64(n), nil
}

// FillReportQueuePositions sets QueuePosition (1 = next to start) and, when
// recent runs give a duration sample, ETAStartSeconds on every queued run in
// runs. Positions follow the claim's fair order within the run's lane
// (interactive or schedule). Two small queries over the active runs.
func (s *Store) FillReportQueuePositions(ctx context.Context, runs []ReportRun) error {
	hasQueued := false
	for i := range runs {
		runs[i].QueuePosition = nil
		runs[i].ETAStartSeconds = nil
		if runs[i].Status == "queued" {
			hasQueued = true
		}
	}
	if !hasQueued {
		return nil
	}
	now := time.Now().UTC()
	nowS := FormatTime(now)
	type ownerStat struct {
		running   int
		lastClaim string
	}
	stats := map[string]ownerStat{}
	rows, err := s.query(ctx, `SELECT owner_user_id,SUM(CASE WHEN status='running' AND lease_until>? THEN 1 ELSE 0 END),MAX(claimed_at) FROM report_run WHERE status IN ('queued','running') OR claimed_at>=? GROUP BY owner_user_id`, nowS, FormatTime(now.Add(-24*time.Hour)))
	if err != nil {
		return reportError(err)
	}
	liveRunning := 0
	for rows.Next() {
		var owner string
		var st ownerStat
		var last sql.NullString
		if err := rows.Scan(&owner, &st.running, &last); err != nil {
			rows.Close()
			return reportError(err)
		}
		st.lastClaim = last.String
		liveRunning += st.running
		stats[owner] = st
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return reportError(err)
	}
	rows, err = s.query(ctx, `SELECT id,owner_user_id,created_at,schedule_id,status FROM report_run WHERE (status='queued' OR (status='running' AND lease_until<=? AND attempts<3)) AND expires_at>?`, nowS, nowS)
	if err != nil {
		return reportError(err)
	}
	lanes := map[bool][]reportQueued{}
	for rows.Next() {
		var q reportQueued
		var sched, status string
		if err := rows.Scan(&q.id, &q.owner, &q.created, &sched, &status); err != nil {
			rows.Close()
			return reportError(err)
		}
		q.schedule = sched != ""
		q.resume = status == "running"
		st := stats[q.owner]
		q.running, q.lastClaim = st.running, st.lastClaim
		lanes[q.schedule] = append(lanes[q.schedule], q)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return reportError(err)
	}
	pos := map[string]int{}
	lane := map[string]bool{}
	for sched, list := range lanes {
		for i, id := range reportFairOrder(list) {
			pos[id] = i + 1
			lane[id] = sched
		}
	}
	avg, err := s.reportRecentRunSeconds(ctx)
	if err != nil {
		return reportError(err)
	}
	maxConcurrent, scheduleSlots := ReportClaimOptions{}.slots()
	for i := range runs {
		p, ok := pos[runs[i].ID]
		if !ok || runs[i].Status != "queued" {
			continue
		}
		v := p
		runs[i].QueuePosition = &v
		if avg <= 0 {
			continue
		}
		capacity := maxConcurrent
		if lane[runs[i].ID] {
			capacity = max(scheduleSlots, 1)
		}
		waves := float64((p - 1) / capacity)
		if liveRunning >= maxConcurrent {
			waves += 0.5 // every slot busy: on average half a run still to go
		}
		eta := 0
		if sec := waves * avg; sec >= 1 {
			eta = reportETARound(sec)
		}
		runs[i].ETAStartSeconds = &eta
	}
	return nil
}

// PlanReportChunks splits a frozen run's period (and the previous period when
// it compares) into time-window chunks sized by the hourly rollup's request
// counts: a window grows hour by hour until it would exceed targetRows or
// reaches maxWindow (default 24 h). Each chunk's EstimatedRows is the sum of
// the rollup hours it touches. When the run filters on a dimension the rollup
// does not carry, windows are maxWindow long with no row estimate. Chunk-capable
// executors (the query planner) use it for their Plan.
func (s *Store) PlanReportChunks(ctx context.Context, ownerID string, d reporting.Definition, targetRows int64, maxWindow time.Duration) ([]ReportChunk, error) {
	if maxWindow <= 0 {
		maxWindow = 24 * time.Hour
	}
	if maxWindow < time.Hour {
		maxWindow = time.Hour
	}
	if targetRows <= 0 {
		targetRows = int64(reportMaxRows) / 4
	}
	start, end, err := reporting.ResolvePeriod(d, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	scope, err := s.ResolveReportScope(ctx, ownerID, d)
	if err != nil {
		return nil, err
	}
	u, known := reportEstimateScope(scope, d)
	type period struct {
		name       string
		start, end time.Time
	}
	periods := []period{{"current", start, end}}
	if d.Compare {
		ps, pe := reportPrevious(d, start, end)
		periods = append([]period{{"previous", ps, pe}}, periods...)
	}
	out := []ReportChunk{}
	for _, p := range periods {
		if !p.end.After(p.start) {
			continue
		}
		hours := map[string]int64{}
		if known {
			if hours, err = s.reportHourCounts(ctx, u, p.start, p.end); err != nil {
				return nil, err
			}
		}
		wStart := p.start
		var wRows int64
		for h := floorHour(p.start); h.Before(p.end); h = h.Add(time.Hour) {
			n := hours[FormatTime(h)[:13]]
			hEnd := h.Add(time.Hour)
			if hEnd.After(p.end) {
				hEnd = p.end
			}
			// Close the window before this hour when it would overflow.
			if h.After(wStart) && (wRows+n > targetRows || hEnd.Sub(wStart) > maxWindow) {
				out = append(out, ReportChunk{Seq: len(out), Period: p.name, Start: wStart, End: h, EstimatedRows: wRows})
				wStart, wRows = h, 0
			}
			wRows += n
		}
		out = append(out, ReportChunk{Seq: len(out), Period: p.name, Start: wStart, End: p.end, EstimatedRows: wRows})
	}
	if len(out) == 0 {
		out = append(out, ReportChunk{Seq: 0, Period: "current", Start: start, End: end})
	}
	return out, nil
}

// reportHourCounts counts requests per UTC hour ("2006-01-02T15") in
// [start,end), from the rollup for whole hours and raw events elsewhere.
func (s *Store) reportHourCounts(ctx context.Context, u UsageScope, start, end time.Time) (map[string]int64, error) {
	u.Start = start
	u.End = end.Add(-time.Nanosecond)
	src, args, err := s.usageSource(ctx, u, false)
	if err != nil {
		return nil, err
	}
	rows, err := s.query(ctx, `SELECT substr(t,1,13) AS h,COALESCE(SUM(request_count+run_count),0) FROM `+src+` GROUP BY substr(t,1,13)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var h string
		var n int64
		if err := rows.Scan(&h, &n); err != nil {
			return nil, err
		}
		out[h] += n
	}
	return out, rows.Err()
}
