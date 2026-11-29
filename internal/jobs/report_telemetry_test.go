package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

func histogramCount(t *testing.T, m *telemetry.Metrics, name string, label string) uint64 {
	t.Helper()
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, metric := range f.GetMetric() {
			if label == "" || labelValue(metric) == label {
				return metric.GetHistogram().GetSampleCount()
			}
		}
	}
	return 0
}

func labelValue(m *dto.Metric) string {
	for _, l := range m.GetLabel() {
		return l.GetValue()
	}
	return ""
}

func TestReportMetricsOnCompleteFailCancel(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	m := telemetry.New("test", "test")
	w.Metrics = m
	InstallReportRunMetrics(m)
	t.Cleanup(func() { InstallReportRunMetrics(nil) })

	// Complete, with one transient part failure retried.
	if _, err := db.EnqueueReport(ctx, owner, "", d); err != nil {
		t.Fatal(err)
	}
	w.Executor = &chunkTestExecutor{n: 3, rows: 10, failOnce: map[int]bool{1: true}}
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	if got := testutil.ToFloat64(m.ReportRunsTotal.WithLabelValues("complete", "")); got != 1 {
		t.Fatalf("complete count %v", got)
	}
	if got := testutil.ToFloat64(m.ReportChunkRetries); got != 1 {
		t.Fatalf("chunk retries %v", got)
	}
	if got := testutil.ToFloat64(m.ReportRowsScanned.WithLabelValues("raw")); got != 30 {
		t.Fatalf("raw rows %v", got)
	}
	if got := histogramCount(t, m, "janus_report_queue_wait_seconds", ""); got != 1 {
		t.Fatalf("queue wait samples %d", got)
	}
	for _, phase := range []string{"planning", "scanning", "merging", "saving", "total"} {
		if got := histogramCount(t, m, "janus_report_run_duration_seconds", phase); got != 1 {
			t.Fatalf("phase %s samples %d", phase, got)
		}
	}

	// Failed: a permanent part error.
	if _, err := db.EnqueueReport(ctx, owner, "", d); err != nil {
		t.Fatal(err)
	}
	w.Executor = failingExecutor{}
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	if got := testutil.ToFloat64(m.ReportRunsTotal.WithLabelValues("failed", store.ReportCauseInternal)); got != 1 {
		t.Fatalf("failed count %v", got)
	}

	// Cancelled while queued (counted by whoever commits the cancel).
	q, _ := db.EnqueueReport(ctx, owner, "", d)
	if err := db.CancelReportRun(ctx, q.ID); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.ReportRunsTotal.WithLabelValues("cancelled", store.ReportCauseCanceled)); got != 1 {
		t.Fatalf("cancelled count %v", got)
	}
	if got := histogramCount(t, m, "janus_report_run_duration_seconds", "total"); got != 2 {
		t.Fatalf("total samples %d", got)
	}
	if _, ok := w.runTel.Load(q.ID); ok {
		t.Fatal("telemetry leaked")
	}
}

type failingExecutor struct{}

func (failingExecutor) Plan(ctx context.Context, run *store.ReportRun, s reporting.Scope) (ReportPlan, error) {
	return (&chunkTestExecutor{n: 1, rows: 1}).Plan(ctx, run, s)
}
func (failingExecutor) Execute(context.Context, *store.ReportRun, reporting.Scope, store.ReportChunk) (ReportChunkResult, error) {
	return ReportChunkResult{}, PermanentChunkError{errors.New("broken")}
}
func (failingExecutor) Merge(context.Context, *store.ReportRun, reporting.Scope, []json.RawMessage) (*reporting.Result, error) {
	return nil, errors.New("unused")
}

func TestReportGaugesQueueDepthAndLag(t *testing.T) {
	db, _, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	m := telemetry.New("test", "test")
	if got := testutil.ToFloat64(m.ReportCubeLag); got != -1 {
		t.Fatalf("initial lag %v", got)
	}
	for i := 0; i < 2; i++ {
		if _, err := db.EnqueueReport(ctx, owner, "", d); err != nil {
			t.Fatal(err)
		}
	}
	if err := RefreshReportGauges(ctx, db, m, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.ReportQueueDepth.WithLabelValues("interactive")); got != 2 {
		t.Fatalf("interactive depth %v", got)
	}
	if got := testutil.ToFloat64(m.ReportQueueDepth.WithLabelValues("schedule")); got != 0 {
		t.Fatalf("schedule depth %v", got)
	}
	if _, err := db.RollReportCube(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := RefreshReportGauges(ctx, db, m, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(m.ReportCubeLag); got < 0 || got > 3*3600 {
		t.Fatalf("lag after roll %v", got)
	}
}

func TestReportRowsBySource(t *testing.T) {
	cube, raw := reportRowsBySource(&reporting.Result{SourceRows: 7})
	if cube != 0 || raw != 7 {
		t.Fatalf("no plan: %d %d", cube, raw)
	}
	cube, raw = reportRowsBySource(&reporting.Result{SourceRows: 99, Plan: &reporting.QueryPlan{Periods: []reporting.PlanPeriod{{CubeRows: 10, RawRows: 3}, {CubeRows: 5, RawRows: 1}}}})
	if cube != 15 || raw != 4 {
		t.Fatalf("plan: %d %d", cube, raw)
	}
}

// Without metrics or tracing the hooks are no-ops and track nothing.
func TestReportTelemetryDisabledIsNoop(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, _ := db.EnqueueReport(ctx, owner, "", d)
	w.Executor = &chunkTestExecutor{n: 2, rows: 1}
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" || got.WorkerID == "" || got.WorkerID != w.ID {
		t.Fatalf("run %+v worker %q", got.Status, got.WorkerID)
	}
	if _, ok := w.runTel.Load(run.ID); ok {
		t.Fatal("tracked without telemetry")
	}
}
