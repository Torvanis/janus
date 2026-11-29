package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

// ReportWorker executes SQL-persisted jobs. Every replica may run one; claim
// and finalization are fenced in the store by a lease token, and the
// cluster-wide cap (MaxConcurrent) is enforced by slot rows in the claim
// transaction (see store.ClaimReportRunWith).
//
// A claimed run holds a lease of Lease and the worker extends it every
// Heartbeat (and at every chunk boundary) while it works, so a run may take
// up to RunTimeout while a crashed worker's run is picked up again within
// Lease and resumes from its last checkpointed chunk. On shutdown the worker
// hands its run back to the queue at once (ReleaseReportRun); finished chunks
// are kept.
type ReportWorker struct {
	Store      *store.Store
	LocalOnly  bool
	Logger     *slog.Logger
	Every      time.Duration
	RunTimeout time.Duration
	// Heartbeat is how often the lease is extended (default 15 s).
	Heartbeat time.Duration
	// Lease is how long a claim stays valid without a heartbeat (default 2 min).
	Lease time.Duration
	// ExpireEvery bounds how often this replica runs the retention pass
	// (default 1 min).
	ExpireEvery time.Duration
	// Workers is how many runs this process executes at once
	// (JANUS_REPORT_WORKERS). 0 means this process never runs reports: Start
	// starts nothing and RunOnce claims nothing.
	Workers int
	// MaxConcurrent caps running runs across every replica
	// (JANUS_REPORT_MAX_CONCURRENT); 0 uses store.ReportMaxConcurrent.
	MaxConcurrent int
	// ScheduleSlots is how many of those slots prefer scheduled runs
	// (JANUS_REPORT_SCHEDULE_SLOTS); 0 uses store.ReportScheduleSlots.
	ScheduleSlots int
	// CancelPoll is how often a running run's cancel flag is read (default
	// 500 ms); the flag is also read at every chunk boundary.
	CancelPoll time.Duration
	// ChunkRetries is how often one claim retries a failing chunk (default 2).
	ChunkRetries int
	// Executor plans and runs the work; nil uses QueryReportExecutor.
	Executor ReportExecutor
	// Query runs the report for the default executor; nil uses
	// Store.QueryReport (tests substitute it).
	Query func(context.Context, reporting.Definition, reporting.Scope) (*reporting.Result, error)
	// Metrics and Trace receive run telemetry (report_telemetry.go); nil
	// disables it. ID names this replica on claimed runs (default
	// NewInstanceID()).
	Metrics *telemetry.Metrics
	Trace   *telemetry.OTLP
	ID      string

	mu         sync.Mutex
	lastExpire time.Time
	idOnce     sync.Once
	runTel     sync.Map // run ID -> *reportRunTelemetry
}

// Default report worker settings.
const (
	DefaultReportRunTimeout  = 10 * time.Minute
	DefaultReportHeartbeat   = 15 * time.Second
	DefaultReportLease       = 2 * time.Minute
	DefaultReportExpireEvery = time.Minute
	DefaultReportCancelPoll  = 500 * time.Millisecond
	DefaultReportChunkRetry  = 2
	// reportChunkMaxAttempts bounds one chunk's attempts across claims.
	reportChunkMaxAttempts = 5
)

func NewReportWorker(s *store.Store, localOnly bool, logger *slog.Logger) *ReportWorker {
	if logger == nil {
		logger = slog.Default()
	}
	return &ReportWorker{Store: s, LocalOnly: localOnly, Logger: logger, Every: 2 * time.Second, RunTimeout: DefaultReportRunTimeout,
		Heartbeat: DefaultReportHeartbeat, Lease: DefaultReportLease, ExpireEvery: DefaultReportExpireEvery, Workers: 1}
}

func (w *ReportWorker) settings() (timeout, heartbeat, lease time.Duration) {
	timeout, heartbeat, lease = w.RunTimeout, w.Heartbeat, w.Lease
	if timeout <= 0 {
		timeout = DefaultReportRunTimeout
	}
	if heartbeat <= 0 {
		heartbeat = DefaultReportHeartbeat
	}
	if lease <= 0 {
		lease = DefaultReportLease
	}
	// A lease must survive a few missed heartbeats.
	if lease < 4*heartbeat {
		lease = 4 * heartbeat
	}
	return timeout, heartbeat, lease
}

// expireDue reports whether this replica should run the retention pass now.
func (w *ReportWorker) expireDue(now time.Time) bool {
	every := w.ExpireEvery
	if every <= 0 {
		every = DefaultReportExpireEvery
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.lastExpire.IsZero() && now.Sub(w.lastExpire) < every {
		return false
	}
	w.lastExpire = now
	return true
}

func (w *ReportWorker) executor() ReportExecutor {
	if w.Executor != nil {
		return w.Executor
	}
	return QueryReportExecutor{Store: w.Store, Query: w.Query}
}

// PermanentChunkError marks an executor error that an identical retry of the
// chunk cannot fix (the run fails at once instead of retrying the chunk).
type PermanentChunkError struct{ Err error }

func (e PermanentChunkError) Error() string { return e.Err.Error() }
func (e PermanentChunkError) Unwrap() error { return e.Err }

// chunkRetryable reports whether a failed chunk is worth another attempt:
// transient (internal) errors only — never cancellation, timeouts, too-large
// or access errors.
func chunkRetryable(err error, runCtx context.Context) bool {
	var permanent PermanentChunkError
	if runCtx.Err() != nil || errors.As(err, &permanent) {
		return false
	}
	return store.ClassifyReportError(err, false).Code == store.ReportCauseInternal
}

// RunOnce processes at most one run, with scheduling and expiry independently
// persisted before claiming. A crash after completion cannot duplicate delivery.
func (w *ReportWorker) RunOnce(ctx context.Context) (bool, error) {
	if w.Workers <= 0 {
		return false, nil
	}
	if err := w.Store.EnsureReportQuotaHistory(ctx); err != nil {
		return false, err
	}
	if _, err := w.Store.EnqueueDueReports(ctx, time.Now().UTC()); err != nil {
		return false, err
	}
	if now := time.Now().UTC(); w.expireDue(now) {
		if err := w.Store.ExpireReportRuns(ctx, now); err != nil {
			return false, err
		}
	}
	timeout, heartbeat, lease := w.settings()
	run, err := w.Store.ClaimReportRunWith(ctx, store.ReportClaimOptions{Lease: lease, MaxConcurrent: w.MaxConcurrent, ScheduleSlots: w.ScheduleSlots, Worker: w.workerID()})
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, w.execute(ctx, run, timeout, heartbeat, lease)
}

// errRunStopped means the run left the running state under this lease
// (canceled, expired, taken over) while the worker was between chunks.
var errRunStopped = errors.New("report run stopped")

func (w *ReportWorker) execute(ctx context.Context, run *store.ReportRun, timeout, heartbeat, lease time.Duration) error {
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tel := w.startRunTelemetry(run)
	defer tel.end()
	// Cancellation is a DB state, not an in-memory signal tied to one replica.
	// The monitor reads it every CancelPoll and cancels the run's context; the
	// chunk loop also reads it at every chunk boundary, and the final CAS
	// rejects a canceled run even when the query finishes first. The monitor
	// also extends the lease every heartbeat.
	poll := w.CancelPoll
	if poll <= 0 {
		poll = DefaultReportCancelPoll
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		pollT := time.NewTicker(poll)
		defer pollT.Stop()
		beat := time.NewTicker(heartbeat)
		defer beat.Stop()
		for {
			select {
			case <-queryCtx.Done():
				return
			case <-beat.C:
				e := w.Store.HeartbeatReportRun(queryCtx, run.ID, run.LeaseToken, lease)
				if errors.Is(e, store.ErrReportConflict) {
					cancel()
					return
				}
				if e != nil && queryCtx.Err() == nil {
					w.Logger.Warn("report heartbeat failed", "run_id", run.ID, "error", e)
				}
			case <-pollT.C:
				status, token, e := w.Store.ReportRunState(queryCtx, run.ID)
				if e == nil && (status != "running" || token != run.LeaseToken) {
					cancel()
					return
				}
			}
		}
	}()
	stop := func() {
		cancel()
		<-done
	}
	if reporting.Validate(run.Definition) != nil {
		stop()
		return w.fail(ctx, run, store.ReportFailure{Code: store.ReportCauseInvalidDefinition})
	}
	scopeErr := false
	scope, queryErr := w.Store.ResolveReportScope(queryCtx, run.OwnerUserID, run.Definition)
	if queryErr != nil {
		scopeErr = queryCtx.Err() == nil
	} else {
		scope.HideCosts = w.LocalOnly
		var result *reporting.Result
		result, queryErr = w.runChunks(queryCtx, run, scope, lease)
		if queryErr == nil {
			_ = w.Store.SetReportRunPhase(queryCtx, run.ID, run.LeaseToken, store.ReportPhaseSaving, lease)
			tel.setPhase(store.ReportPhaseSaving)
			// Keep heartbeating while the result is saved: writing a large
			// paged result (or waiting for a busy database) can outlast what
			// is left of the lease, and the save only commits on a live lease.
			finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer finishCancel()
			err := w.Store.FinishReportRun(finishCtx, run.ID, run.LeaseToken, result, "")
			stop()
			tel.finished(result, err)
			if errors.Is(err, store.ErrReportConflict) {
				return nil
			}
			return err
		}
	}
	stop()
	if errors.Is(queryErr, errRunStopped) || errors.Is(queryErr, store.ErrReportConflict) {
		// Canceled or taken over: whoever changed the run owns its state.
		tel.setOutcome("stopped", "")
		return nil
	}
	if ctx.Err() != nil {
		// Shutdown: hand the run back so another replica resumes it now
		// instead of after the lease lapses. The attempt is not consumed and
		// finished chunks are kept.
		tel.setOutcome("requeued", "")
		releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer releaseCancel()
		if e := w.Store.ReleaseReportRun(releaseCtx, run.ID, run.LeaseToken); e != nil && !errors.Is(e, store.ErrReportConflict) {
			w.Logger.Warn("report run not handed back; it restarts when its lease lapses", "run_id", run.ID, "error", e)
		} else if e == nil {
			w.Logger.Info("report run handed back to the queue for shutdown", "run_id", run.ID)
		}
		return ctx.Err()
	}
	f := store.ClassifyReportError(queryErr, scopeErr)
	if errors.Is(queryErr, context.DeadlineExceeded) || (queryCtx.Err() == context.DeadlineExceeded && !scopeErr) {
		f = store.ClassifyReportError(context.DeadlineExceeded, false)
	}
	if f.Code == store.ReportCauseTooLarge {
		lookupCtx, lookupCancel := context.WithTimeout(ctx, 30*time.Second)
		f = w.Store.TooLargeFailureFor(lookupCtx, run.OwnerUserID, run.Definition, f)
		lookupCancel()
	}
	w.Logger.Error("report generation failed", "run_id", run.ID, "error", queryErr, "cause", f.Code)
	return w.fail(ctx, run, f)
}

// runChunks plans the run (once; a resumed run reuses its stored plan),
// executes every unfinished chunk with a checkpoint after each, and merges.
func (w *ReportWorker) runChunks(ctx context.Context, run *store.ReportRun, scope reporting.Scope, lease time.Duration) (*reporting.Result, error) {
	exec := w.executor()
	chunks, err := w.Store.ReportRunChunks(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if len(chunks) == 0 {
		plan, err := exec.Plan(ctx, run, scope)
		if err != nil {
			return nil, err
		}
		if len(plan.Chunks) == 0 {
			return nil, PermanentChunkError{errors.New("report plan has no chunks")}
		}
		for i := range plan.Chunks {
			if plan.Chunks[i].Seq != i {
				return nil, PermanentChunkError{errors.New("report plan chunks must be numbered 0..n-1")}
			}
		}
		if err := w.Store.SaveReportRunPlan(ctx, run.ID, run.LeaseToken, lease, plan.Chunks, store.ReportPlanInfo{EstimatedSeconds: plan.EstimatedSeconds, DataAsOf: plan.DataAsOf}); err != nil {
			return nil, err
		}
		if chunks, err = w.Store.ReportRunChunks(ctx, run.ID); err != nil {
			return nil, err
		}
	} else if err := w.Store.SetReportRunPhase(ctx, run.ID, run.LeaseToken, store.ReportPhaseScanning, lease); err != nil {
		return nil, err
	}
	tel := w.telemetryFor(run.ID)
	tel.setPhase(store.ReportPhaseScanning)
	retries := w.ChunkRetries
	if retries <= 0 {
		retries = DefaultReportChunkRetry
	}
	for i := range chunks {
		c := &chunks[i]
		if c.Status == store.ReportChunkDone {
			continue
		}
		for try := 0; ; try++ {
			// Chunk boundary: stop at once when the run was canceled.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if status, token, err := w.Store.ReportRunState(ctx, run.ID); err != nil {
				return nil, err
			} else if status != "running" || token != run.LeaseToken {
				return nil, errRunStopped
			}
			attempts, err := w.Store.StartReportChunk(ctx, run.ID, run.LeaseToken, c.Seq, lease)
			if err != nil {
				return nil, err
			}
			if attempts > reportChunkMaxAttempts {
				return nil, PermanentChunkError{errors.New("report chunk failed too many times")}
			}
			started := time.Now()
			res, err := exec.Execute(ctx, run, scope, *c)
			if err == nil && !json.Valid(res.Partial) {
				err = PermanentChunkError{errors.New("report chunk returned an invalid partial")}
			}
			tel.chunk(*c, started, err)
			if err == nil {
				if _, err := w.Store.CompleteReportChunk(ctx, run.ID, run.LeaseToken, c.Seq, res.Partial, res.RowsScanned, time.Since(started), lease); err != nil {
					return nil, err
				}
				break
			}
			if try >= retries || !chunkRetryable(err, ctx) {
				return nil, err
			}
			w.Logger.Warn("report chunk failed; retrying", "run_id", run.ID, "chunk", c.Seq, "attempt", attempts, "error", err)
			tel.chunkRetry()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(try+1) * 200 * time.Millisecond):
			}
		}
	}
	if err := w.Store.SetReportRunPhase(ctx, run.ID, run.LeaseToken, store.ReportPhaseMerging, lease); err != nil {
		return nil, err
	}
	tel.setPhase(store.ReportPhaseMerging)
	chunks, err = w.Store.ReportRunChunks(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	partials := make([]json.RawMessage, 0, len(chunks))
	for _, c := range chunks {
		if c.Status != store.ReportChunkDone {
			return nil, errors.New("report chunk missing at merge")
		}
		partials = append(partials, c.Partial)
	}
	return exec.Merge(ctx, run, scope, partials)
}

func (w *ReportWorker) fail(ctx context.Context, run *store.ReportRun, f store.ReportFailure) error {
	w.telemetryFor(run.ID).setOutcome("failed", f.Code)
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer finishCancel()
	err := w.Store.FailReportRun(finishCtx, run.ID, run.LeaseToken, f)
	if errors.Is(err, store.ErrReportConflict) {
		return nil
	}
	return err
}

// Start runs Workers claim loops. With Workers 0 it starts nothing: this
// process never runs reports (another Deployment does).
func (w *ReportWorker) Start(ctx context.Context, wg *sync.WaitGroup) {
	if w.Workers <= 0 {
		w.Logger.Info("report worker disabled on this process (JANUS_REPORT_WORKERS=0)")
		return
	}
	for i := 0; i < w.Workers; i++ {
		w.startLoop(ctx, wg)
	}
}

func (w *ReportWorker) startLoop(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		every := w.Every
		if every <= 0 {
			every = 2 * time.Second
		}
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			worked, err := w.RunOnce(ctx)
			if err != nil && ctx.Err() == nil {
				w.Logger.Error("report worker", "error", err)
			}
			// Drain a queue without delaying each run; failure waits rather than spins.
			if worked && err == nil {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
