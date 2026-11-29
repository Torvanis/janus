package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// queueStore opens SQLite, or a throwaway Postgres schema when
// JANUS_ROLLUP_TEST_DATABASE_URL points at a loopback database.
func queueStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		db, err := store.Open(context.Background(), "sqlite://"+filepath.Join(t.TempDir(), "janus.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "jobsq_" + strings.ReplaceAll(strings.ToLower(store.NewID()), "-", "")[:16]
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := store.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// chunkTestExecutor splits a run into n equal windows of `rows` estimated
// rows each; a chunk's partial is its row count and Merge sums them.
type chunkTestExecutor struct {
	n     int
	rows  int64
	delay time.Duration
	// failOnce fails a chunk's first execution with a transient error.
	failOnce map[int]bool
	// block makes every chunk wait for its context.
	block bool

	mu       sync.Mutex
	executed []int
	failed   map[int]bool
	started  chan int
}

func (e *chunkTestExecutor) Plan(_ context.Context, run *store.ReportRun, _ reporting.Scope) (ReportPlan, error) {
	start, end, err := reporting.ResolvePeriod(run.Definition, run.CreatedAt)
	if err != nil {
		return ReportPlan{}, err
	}
	step := end.Sub(start) / time.Duration(e.n)
	plan := ReportPlan{EstimatedSeconds: 30}
	for i := 0; i < e.n; i++ {
		cEnd := start.Add(time.Duration(i+1) * step)
		if i == e.n-1 {
			cEnd = end
		}
		plan.Chunks = append(plan.Chunks, store.ReportChunk{Seq: i, Period: "current", Start: start.Add(time.Duration(i) * step), End: cEnd, EstimatedRows: e.rows})
	}
	return plan, nil
}

func (e *chunkTestExecutor) Execute(ctx context.Context, _ *store.ReportRun, _ reporting.Scope, c store.ReportChunk) (ReportChunkResult, error) {
	e.mu.Lock()
	e.executed = append(e.executed, c.Seq)
	fail := e.failOnce[c.Seq] && !e.failed[c.Seq]
	if fail {
		if e.failed == nil {
			e.failed = map[int]bool{}
		}
		e.failed[c.Seq] = true
	}
	e.mu.Unlock()
	if e.started != nil {
		select {
		case e.started <- c.Seq:
		default:
		}
	}
	if fail {
		return ReportChunkResult{}, errors.New("read tcp: connection reset by peer")
	}
	if e.block {
		<-ctx.Done()
		return ReportChunkResult{}, ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ReportChunkResult{}, ctx.Err()
	case <-time.After(e.delay):
	}
	b, _ := json.Marshal(map[string]int64{"rows": e.rows})
	return ReportChunkResult{Partial: b, RowsScanned: e.rows}, nil
}

func (e *chunkTestExecutor) Merge(_ context.Context, run *store.ReportRun, _ reporting.Scope, partials []json.RawMessage) (*reporting.Result, error) {
	var sum float64
	for _, p := range partials {
		var v struct{ Rows int64 }
		if err := json.Unmarshal(p, &v); err != nil {
			return nil, err
		}
		sum += float64(v.Rows)
	}
	return &reporting.Result{Version: 1, Definition: run.Definition, SourceRows: int64(sum), Totals: map[string]*float64{"requests": &sum}, DataCutoff: time.Now().UTC().Truncate(time.Hour)}, nil
}

func (e *chunkTestExecutor) seqs() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]int(nil), e.executed...)
}

func queueWorkerFixture(t *testing.T) (*store.Store, *ReportWorker, string, reporting.Definition) {
	t.Helper()
	db := queueStore(t)
	user, _, err := db.UpsertUserFromIdentity(context.Background(), "queue-"+store.NewID(), store.NewID()+"@example.test", "Queue", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reporting.Definition{Version: 1, Name: "Usage", Template: "usage", Scope: "self", Period: "last_7_days", Timezone: "UTC", GroupMode: "historical", Dimensions: []string{"model"}, Metrics: []string{"requests"}}
	w := NewReportWorker(db, false, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	return db, w, user.ID, d
}

func TestReportWorkerChunkedRunMergesAllChunks(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	exec := &chunkTestExecutor{n: 12, rows: 100}
	w.Executor = exec
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" || got.Result == nil || *got.Result.Totals["requests"] != 1200 {
		t.Fatalf("merged result %+v", got)
	}
	if got.Progress.Percent != 100 || got.Progress.Done != 1200 || got.Progress.ChunksDone != 12 || got.RowsScanned != 1200 || got.Phase != store.ReportPhaseDone || got.DataAsOf == nil {
		t.Fatalf("final progress %+v rows=%d phase=%s as_of=%v", got.Progress, got.RowsScanned, got.Phase, got.DataAsOf)
	}
	if len(exec.seqs()) != 12 {
		t.Fatalf("executed %v", exec.seqs())
	}
}

func TestReportWorkerDefaultExecutorIsOneChunk(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	w.Query = func(_ context.Context, d reporting.Definition, _ reporting.Scope) (*reporting.Result, error) {
		calls++
		return &reporting.Result{Version: 1, Definition: d, SourceRows: 42, Warnings: []string{"kept"}}, nil
	}
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if calls != 1 || got.Status != "complete" || got.Result.Warnings[0] != "kept" || got.RowsScanned != 42 || got.Progress.ChunksTotal != 1 || got.Progress.Percent != 100 {
		t.Fatalf("default executor calls=%d %+v", calls, got)
	}
}

// A worker that dies mid-run (no hand-back, lease lapses) leaves its finished
// chunks checkpointed; the next claim resumes from the next chunk.
func TestReportWorkerResumesFromCheckpointAfterCrash(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	exec := &chunkTestExecutor{n: 8, rows: 50}
	// Long enough that the setup below never outlives it on a slow CI runner.
	lease := 2 * time.Second
	// The crashed worker: claimed, planned, finished chunks 0-2, died in 3.
	claimed, err := db.ClaimReportRun(ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := exec.Plan(ctx, claimed, reporting.Scope{})
	if err := db.SaveReportRunPlan(ctx, claimed.ID, claimed.LeaseToken, lease, plan.Chunks, store.ReportPlanInfo{}); err != nil {
		t.Fatal(err)
	}
	for seq := 0; seq < 3; seq++ {
		if _, err := db.StartReportChunk(ctx, claimed.ID, claimed.LeaseToken, seq, lease); err != nil {
			t.Fatal(err)
		}
		if _, err := db.CompleteReportChunk(ctx, claimed.ID, claimed.LeaseToken, seq, json.RawMessage(`{"rows":50}`), 50, 10*time.Millisecond, lease); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.StartReportChunk(ctx, claimed.ID, claimed.LeaseToken, 3, lease); err != nil {
		t.Fatal(err)
	}
	time.Sleep(lease + 100*time.Millisecond) // lease lapses
	w.Executor = exec
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	if got := fmt.Sprint(exec.seqs()); got != "[3 4 5 6 7]" {
		t.Fatalf("resumed chunks %s, want [3 4 5 6 7]", got)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" || *got.Result.Totals["requests"] != 400 || got.Attempts != 2 || got.RowsScanned != 400 {
		t.Fatalf("resumed result %+v", got)
	}
}

func TestReportWorkerRetriesChunkIdempotently(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	exec := &chunkTestExecutor{n: 5, rows: 10, failOnce: map[int]bool{2: true}}
	w.Executor = exec
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	if got := fmt.Sprint(exec.seqs()); got != "[0 1 2 2 3 4]" {
		t.Fatalf("executions %s", got)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" || *got.Result.Totals["requests"] != 50 || got.RowsScanned != 50 || got.Progress.Done != 50 || got.Attempts != 1 {
		t.Fatalf("retry double-counted: %+v", got)
	}
}

func TestReportWorkerProgressAndETA(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	exec := &chunkTestExecutor{n: 12, rows: 1000, delay: 400 * time.Millisecond}
	w.Executor = exec
	done := make(chan error, 1)
	go func() { _, err := w.RunOnce(ctx); done <- err }()
	sawNullEarly, sawETA := false, false
	lastPercent := -1
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if !sawNullEarly || !sawETA {
				t.Fatalf("eta lifecycle: null-early=%v eta=%v", sawNullEarly, sawETA)
			}
			got, _ := db.ReportRunByID(ctx, run.ID)
			if got.Status != "complete" || got.ETASeconds != nil || got.Progress.Percent != 100 {
				t.Fatalf("final %+v", got)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
		got, err := db.ReportRunByID(ctx, run.ID)
		if err != nil || got.Status != "running" {
			continue
		}
		if got.Progress.Percent < lastPercent || got.Progress.Percent > 99 {
			t.Fatalf("percent went %d -> %d", lastPercent, got.Progress.Percent)
		}
		lastPercent = got.Progress.Percent
		elapsed := time.Since(*got.StartedAt)
		if got.Progress.ChunksDone < 2 || elapsed < 3*time.Second {
			if got.ETASeconds != nil {
				t.Fatalf("eta %d while estimating (chunks=%d elapsed=%v)", *got.ETASeconds, got.Progress.ChunksDone, elapsed)
			}
			sawNullEarly = true
			continue
		}
		if got.ETASeconds == nil {
			t.Fatalf("no eta after %d chunks and %v", got.Progress.ChunksDone, elapsed)
		}
		sawETA = true
		// 12 chunks x 0.4 s: the remaining time is at most ~4 s.
		if *got.ETASeconds < 0 || *got.ETASeconds > 10 {
			t.Fatalf("eta %d s out of range (chunks done %d)", *got.ETASeconds, got.Progress.ChunksDone)
		}
	}
}

func TestReportWorkerCancelStopsWithinASecond(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	exec := &chunkTestExecutor{n: 4, rows: 10, block: true, started: make(chan int, 1)}
	w.Executor = exec
	done := make(chan error, 1)
	go func() { _, err := w.RunOnce(ctx); done <- err }()
	select {
	case <-exec.started:
	case <-time.After(10 * time.Second):
		t.Fatal("chunk never started")
	}
	t0 := time.Now()
	if err := db.CancelReportRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancel")
	}
	if took := time.Since(t0); took > 1200*time.Millisecond {
		t.Fatalf("cancel took %v", took)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "cancelled" || got.ErrorCode != store.ReportCauseCanceled {
		t.Fatalf("canceled run %+v", got)
	}
	if chunks, _ := db.ReportRunChunks(ctx, run.ID); len(chunks) != 0 {
		t.Fatalf("checkpoints kept after cancel: %d", len(chunks))
	}
}

func TestReportWorkerZeroWorkersNeverClaims(t *testing.T) {
	db, w, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	w.Workers = 0
	w.Executor = &chunkTestExecutor{n: 1, rows: 1}
	if worked, err := w.RunOnce(ctx); worked || err != nil {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	var wg sync.WaitGroup
	runCtx, cancel := context.WithCancel(ctx)
	w.Every = 10 * time.Millisecond
	w.Start(runCtx, &wg)
	time.Sleep(100 * time.Millisecond)
	cancel()
	wg.Wait()
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "queued" || got.Attempts != 0 {
		t.Fatalf("JANUS_REPORT_WORKERS=0 claimed: %+v", got)
	}
}

// Two replicas' workers with a cluster cap of one never run two reports.
func TestReportWorkersRespectGlobalCap(t *testing.T) {
	db, w1, owner, d := queueWorkerFixture(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := db.EnqueueReport(ctx, owner, "", d); err != nil {
			t.Fatal(err)
		}
	}
	w2 := NewReportWorker(db, false, w1.Logger)
	exec := &chunkTestExecutor{n: 1, rows: 1, block: true, started: make(chan int, 4)}
	for _, w := range []*ReportWorker{w1, w2} {
		w.MaxConcurrent, w.Executor, w.Workers = 1, exec, 2
	}
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	w1.Every, w2.Every = 20*time.Millisecond, 20*time.Millisecond
	w1.Start(runCtx, &wg)
	w2.Start(runCtx, &wg)
	time.Sleep(time.Second)
	n := 0
	runs, _ := db.ListReportRuns(ctx)
	for _, r := range runs {
		if r.Status == "running" {
			n++
		}
	}
	cancel()
	wg.Wait()
	if n != 1 || len(exec.seqs()) != 1 {
		t.Fatalf("running=%d executions=%d with a cap of 1 across 4 loops", n, len(exec.seqs()))
	}
}
