package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// ReportExecutor runs one report as a list of work units (chunks). The worker
// owns the queue, leases, checkpoints, retries, progress and cancellation; the
// executor only knows how to split, compute and combine.
//
//   - Plan returns the chunks (time windows, each with an estimated row count
//     used for progress and the ETA) and optional run-level information. It
//     runs once per run: a resumed run reuses the stored plan.
//   - Execute computes one chunk and returns an opaque JSON partial. It must be
//     a pure function of (definition, scope, chunk): a chunk may run more than
//     once (retry, lost worker) and only the first completion is kept. It must
//     return promptly when ctx is canceled (cancel, timeout, shutdown).
//   - Merge combines every chunk's partial, in seq order, into the result.
//
// The run's definition is frozen at enqueue (Period "custom" with absolute
// Start/End). scope.HideCosts is already set for local-only installs.
//
// PlannerReportExecutor (the default in main) runs a report as time-window
// chunks through the query planner; QueryReportExecutor runs it as one
// QueryReport call (JANUS_REPORT_EXECUTOR=single).
type ReportExecutor interface {
	Plan(ctx context.Context, run *store.ReportRun, scope reporting.Scope) (ReportPlan, error)
	Execute(ctx context.Context, run *store.ReportRun, scope reporting.Scope, chunk store.ReportChunk) (ReportChunkResult, error)
	Merge(ctx context.Context, run *store.ReportRun, scope reporting.Scope, partials []json.RawMessage) (*reporting.Result, error)
}

// ReportPlan is an executor's plan for one run.
type ReportPlan struct {
	// Chunks must be non-empty, with Seq 0..n-1.
	Chunks []store.ReportChunk
	// EstimatedSeconds is the pre-flight duration estimate (0 = unknown).
	EstimatedSeconds float64
	// DataAsOf is the newest data the run will cover, when known up front.
	DataAsOf *time.Time
}

// ReportChunkResult is one chunk's output.
type ReportChunkResult struct {
	Partial     json.RawMessage
	RowsScanned int64
}

// QueryReportExecutor is the default executor: the whole run is one chunk
// that calls the report engine once (today's behaviour), so the partial is the
// complete result.
type QueryReportExecutor struct {
	Store *store.Store
	// Query runs the report; nil uses Store.QueryReport.
	Query func(context.Context, reporting.Definition, reporting.Scope) (*reporting.Result, error)
}

func (e QueryReportExecutor) Plan(ctx context.Context, run *store.ReportRun, _ reporting.Scope) (ReportPlan, error) {
	start, end, err := reporting.ResolvePeriod(run.Definition, run.CreatedAt)
	if err != nil {
		return ReportPlan{}, err
	}
	var rows int64
	if e.Store != nil {
		// The estimate only sizes progress; a failure leaves it unknown.
		if est, err := e.Store.EstimateReportRun(ctx, run.OwnerUserID, run.Definition, time.Now().UTC()); err == nil && est.Known {
			rows = est.TotalRequests
		}
	}
	return ReportPlan{Chunks: []store.ReportChunk{{Seq: 0, Period: "all", Start: start, End: end, EstimatedRows: rows}}}, nil
}

func (e QueryReportExecutor) Execute(ctx context.Context, run *store.ReportRun, scope reporting.Scope, c store.ReportChunk) (ReportChunkResult, error) {
	if store.IsPlannedReportChunk(c.Period) && e.Store != nil {
		// Planned by the planner executor before a rollback: finish it
		// the way it was planned.
		return PlannerReportExecutor{Store: e.Store}.Execute(ctx, run, scope, c)
	}
	query := e.Query
	if query == nil {
		query = e.Store.QueryReport
	}
	result, err := query(ctx, run.Definition, scope)
	if err != nil {
		return ReportChunkResult{}, err
	}
	if result == nil {
		return ReportChunkResult{}, errors.New("report engine returned no result")
	}
	b, err := json.Marshal(result)
	if err != nil {
		// Non-finite numbers: the same query produces them again.
		return ReportChunkResult{}, PermanentChunkError{err}
	}
	return ReportChunkResult{Partial: b, RowsScanned: result.SourceRows}, nil
}

func (e QueryReportExecutor) Merge(ctx context.Context, run *store.ReportRun, scope reporting.Scope, partials []json.RawMessage) (*reporting.Result, error) {
	if len(partials) > 0 && store.IsPlannedReportPartial(partials[0]) && e.Store != nil {
		return PlannerReportExecutor{Store: e.Store}.Merge(ctx, run, scope, partials)
	}
	if len(partials) != 1 {
		return nil, errors.New("single-chunk executor expects one partial")
	}
	var result reporting.Result
	if err := json.Unmarshal(partials[0], &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// PlannerReportExecutor runs a report through the query planner as chunks:
// time windows of the current (and, with compare, previous) period, cut at
// whole hours and at the cube coverage edges and sized by calibrated
// estimated work (store.PlanReportRun). Each chunk's partial holds the
// planner's mergeable GROUP BY answers for its window; Merge combines them
// and runs QueryReport's own finalization, so the result is the one a single
// QueryReport call at plan time returns. The plan time and cube coverage are
// frozen into the chunks, so a run resumed by another replica after a crash
// answers exactly as planned. Exact-precision runs (raw engine) are one
// chunk.
type PlannerReportExecutor struct {
	Store *store.Store
	// Options tune chunk sizes; zero values use the defaults.
	Options store.ReportPlanOptions
	// Now returns the plan time; nil uses time.Now.
	Now func() time.Time
}

func (e PlannerReportExecutor) Plan(ctx context.Context, run *store.ReportRun, scope reporting.Scope) (ReportPlan, error) {
	now := time.Now().UTC()
	if e.Now != nil {
		now = e.Now().UTC()
	}
	p, err := e.Store.PlanReportRun(ctx, run.Definition, scope, now, e.Options)
	if err != nil {
		return ReportPlan{}, err
	}
	asOf := p.DataAsOf
	return ReportPlan{Chunks: p.Chunks, EstimatedSeconds: p.EstimatedSeconds, DataAsOf: &asOf}, nil
}

func (e PlannerReportExecutor) Execute(ctx context.Context, run *store.ReportRun, scope reporting.Scope, c store.ReportChunk) (ReportChunkResult, error) {
	if !store.IsPlannedReportChunk(c.Period) {
		// Planned by the single-chunk executor (before an upgrade).
		return QueryReportExecutor{Store: e.Store}.Execute(ctx, run, scope, c)
	}
	partial, rows, err := e.Store.ExecuteReportChunk(ctx, run.Definition, scope, c)
	if err != nil {
		return ReportChunkResult{}, err
	}
	return ReportChunkResult{Partial: partial, RowsScanned: rows}, nil
}

func (e PlannerReportExecutor) Merge(ctx context.Context, run *store.ReportRun, scope reporting.Scope, partials []json.RawMessage) (*reporting.Result, error) {
	if len(partials) > 0 && !store.IsPlannedReportPartial(partials[0]) {
		return QueryReportExecutor{Store: e.Store}.Merge(ctx, run, scope, partials)
	}
	return e.Store.MergeReportChunks(ctx, run.Definition, scope, partials)
}

// NewReportExecutor returns the executor JANUS_REPORT_EXECUTOR names:
// "planner" (default, chunked) or "single" (one QueryReport call; rollback).
func NewReportExecutor(name string, s *store.Store) (ReportExecutor, error) {
	switch name {
	case "", "planner":
		return PlannerReportExecutor{Store: s}, nil
	case "single":
		return QueryReportExecutor{Store: s}, nil
	}
	return nil, fmt.Errorf("unknown report executor %q (want planner or single)", name)
}
