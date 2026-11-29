package jobs

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

// Report run telemetry (P1-6): Prometheus metrics and OTel spans for the
// worker lifecycle. The worker calls these hooks at its lifecycle points
// (claim, phase changes, chunks, retries, finish); everything here is a no-op
// when ReportWorker.Metrics and ReportWorker.Trace are nil.
//
// What is counted where:
//   - janus_report_runs_total{status,cause}: store.SetReportRunObserver, fed
//     by the replica that commits the terminal transition (worker finish or
//     fail, an HTTP cancel, a lost-worker failure in a claim), so a run is
//     counted once however many replicas run. InstallReportRunMetrics wires
//     it.
//   - janus_report_run_duration_seconds{phase}, janus_report_queue_wait_seconds,
//     janus_report_rows_scanned_total{source}, janus_report_chunk_retries_total:
//     the worker that executes the run, per claim.
//   - janus_report_queue_depth{lane} and janus_report_cube_watermark_lag_seconds:
//     StartReportGauges, every 15 s from each replica that runs report
//     workers. The values are cluster-wide database reads, so every such
//     replica reports the same number: aggregate with max(), never sum().

// InstallReportRunMetrics counts terminal run transitions committed by this
// process in m.ReportRunsTotal. Call once at startup (nil m removes it).
func InstallReportRunMetrics(m *telemetry.Metrics) {
	if m == nil {
		store.SetReportRunObserver(nil)
		return
	}
	store.SetReportRunObserver(func(ev store.ReportRunEvent) {
		m.ReportRunsTotal.WithLabelValues(ev.Status, ev.Cause).Inc()
	})
}

// reportRunTelemetry follows one claim of one run.
type reportRunTelemetry struct {
	w          *ReportWorker
	runID      string
	trace      *telemetry.TraceContext
	start      time.Time
	mu         sync.Mutex
	phase      string
	phaseStart time.Time
	outcome    string
	cause      string
	attrs      []telemetry.Attr
}

var reportTelemetryNone = &reportRunTelemetry{}

func (w *ReportWorker) workerID() string {
	w.idOnce.Do(func() {
		if w.ID == "" {
			w.ID = NewInstanceID()
		}
	})
	return w.ID
}

// startRunTelemetry begins a claim: queue wait (first start only), the run's
// root span and the planning phase.
func (w *ReportWorker) startRunTelemetry(run *store.ReportRun) *reportRunTelemetry {
	if w.Metrics == nil && w.Trace == nil {
		return reportTelemetryNone
	}
	now := time.Now()
	t := &reportRunTelemetry{w: w, runID: run.ID, trace: w.Trace.StartTrace(), start: now, phase: store.ReportPhasePlanning, phaseStart: now, outcome: "error",
		attrs: []telemetry.Attr{telemetry.String("janus.report.run_id", run.ID), telemetry.String("janus.report.lane", run.Lane),
			telemetry.String("janus.report.attempt", strconv.Itoa(run.Attempts)), telemetry.String("janus.report.worker", w.workerID())}}
	if w.Metrics != nil && run.Attempts == 1 && run.RequeueCount == 0 {
		w.Metrics.ReportQueueWait.Observe(now.Sub(run.CreatedAt).Seconds())
	}
	w.runTel.Store(run.ID, t)
	return t
}

// telemetryFor returns the claim's telemetry (a no-op when not tracked).
func (w *ReportWorker) telemetryFor(runID string) *reportRunTelemetry {
	if v, ok := w.runTel.Load(runID); ok {
		return v.(*reportRunTelemetry)
	}
	return reportTelemetryNone
}

func (t *reportRunTelemetry) closePhase(now time.Time) {
	if t.phase == "" {
		return
	}
	if t.w.Metrics != nil {
		t.w.Metrics.ReportRunDuration.WithLabelValues(t.phase).Observe(now.Sub(t.phaseStart).Seconds())
	}
	t.trace.Child("report."+t.phase, telemetry.SpanKindInternal, t.phaseStart, now, t.attrs[0])
}

// setPhase records the end of the current phase and starts the next one.
func (t *reportRunTelemetry) setPhase(phase string) {
	if t == reportTelemetryNone {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if phase == t.phase {
		return
	}
	now := time.Now()
	t.closePhase(now)
	t.phase, t.phaseStart = phase, now
}

// chunk records one part's execution span.
func (t *reportRunTelemetry) chunk(c store.ReportChunk, started time.Time, err error) {
	if t == reportTelemetryNone || t.trace == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	t.trace.Child("report.chunk", telemetry.SpanKindInternal, started, time.Now(), t.attrs[0],
		telemetry.String("janus.report.chunk", strconv.Itoa(c.Seq)), telemetry.String("janus.report.period", c.Period),
		telemetry.String("janus.report.chunk_result", result))
}

// chunkRetry counts one retried part.
func (t *reportRunTelemetry) chunkRetry() {
	if t == reportTelemetryNone || t.w.Metrics == nil {
		return
	}
	t.w.Metrics.ReportChunkRetries.Inc()
}

// finished records a published result (rows by source) or a failed publish.
func (t *reportRunTelemetry) finished(result *reporting.Result, err error) {
	if t == reportTelemetryNone {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.outcome = "stopped"
		return
	}
	t.outcome = "complete"
	if t.w.Metrics == nil || result == nil {
		return
	}
	cube, raw := reportRowsBySource(result)
	if cube > 0 {
		t.w.Metrics.ReportRowsScanned.WithLabelValues("cube").Add(float64(cube))
	}
	if raw > 0 {
		t.w.Metrics.ReportRowsScanned.WithLabelValues("raw").Add(float64(raw))
	}
}

// reportRowsBySource reads the planner's plan: cube rows and raw requests.
// A result without a plan (the legacy engine) read raw rows only.
func reportRowsBySource(result *reporting.Result) (cube, raw int64) {
	if result.Plan == nil {
		return 0, result.SourceRows
	}
	for _, p := range result.Plan.Periods {
		cube += p.CubeRows
		raw += p.RawRows
	}
	return cube, raw
}

// setOutcome records how the claim ended (failed, stopped, requeued).
func (t *reportRunTelemetry) setOutcome(outcome, cause string) {
	if t == reportTelemetryNone {
		return
	}
	t.mu.Lock()
	t.outcome, t.cause = outcome, cause
	t.mu.Unlock()
}

// end closes the last phase, the total and the root span.
func (t *reportRunTelemetry) end() {
	if t == reportTelemetryNone {
		return
	}
	t.w.runTel.Delete(t.runID)
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	t.closePhase(now)
	t.phase = ""
	if t.w.Metrics != nil {
		t.w.Metrics.ReportRunDuration.WithLabelValues("total").Observe(now.Sub(t.start).Seconds())
	}
	attrs := append(append([]telemetry.Attr(nil), t.attrs...), telemetry.String("janus.report.outcome", t.outcome))
	if t.cause != "" {
		attrs = append(attrs, telemetry.String("janus.report.cause", t.cause))
	}
	t.trace.EndInternal("report.run", t.start, t.outcome == "failed" || t.outcome == "error", attrs...)
}

// ReportGaugeEvery is how often StartReportGauges refreshes.
const ReportGaugeEvery = 15 * time.Second

// StartReportGauges refreshes janus_report_queue_depth{lane} and
// janus_report_cube_watermark_lag_seconds from the database every `every`.
// Start it only on replicas that run report workers; every such replica
// publishes the same cluster-wide values (aggregate with max()).
func StartReportGauges(ctx context.Context, wg *sync.WaitGroup, s *store.Store, m *telemetry.Metrics, every time.Duration, logger *slog.Logger) {
	if m == nil || s == nil {
		return
	}
	if every <= 0 {
		every = ReportGaugeEvery
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			if err := RefreshReportGauges(ctx, s, m, time.Now()); err != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "refresh report gauges", "error", err.Error())
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// RefreshReportGauges reads the queue depth, hourly-summary lag and guard
// counters once.
func RefreshReportGauges(ctx context.Context, s *store.Store, m *telemetry.Metrics, now time.Time) error {
	depth, err := s.ReportQueueDepth(ctx)
	if err != nil {
		return err
	}
	for lane, n := range depth {
		m.ReportQueueDepth.WithLabelValues(lane).Set(float64(n))
	}
	cov, err := s.ReportCubeCoverage(ctx)
	if err != nil {
		return err
	}
	if cov.Initialized {
		m.ReportCubeLag.Set(now.Sub(cov.To).Seconds())
	} else {
		m.ReportCubeLag.Set(-1)
	}
	h, err := s.ReportCubeHealth(ctx, now)
	if err != nil {
		return err
	}
	m.ReportCubeCappedHours.Set(float64(h.CappedHours))
	m.ReportCubeLateRepairs.Set(float64(h.LateRepairs))
	return nil
}
