package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// plannerFixture seeds ~70 days of varied requests, builds the hourly cube
// and returns an administrator and an organization report definition over
// 33 days with compare, calendar groupings in a :30 zone and sections.
// Under -race it seeds 5 days and reports 3 (with a raw tail).
func plannerFixture(t *testing.T) (*store.Store, *ReportWorker, string, reporting.Definition) {
	t.Helper()
	db := queueStore(t)
	ctx := context.Background()
	admin, _, err := db.UpsertUserFromIdentity(ctx, "planner-"+store.NewID(), store.NewID()+"@example.test", "Planner", true, false)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(3))
	base, span, count := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 70*24*time.Hour, 2400
	start, end := "2026-02-03T05:30:00Z", "2026-03-08T00:00:00Z"
	if raceEnabled {
		base, span, count = time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC), 5*24*time.Hour, 150
		start, end = "2026-03-02T05:30:00Z", "2026-03-05T12:00:00Z"
	}
	users := []string{admin.ID, "u-2", "u-3", "u-4", ""}
	models := []string{"m-a", "m-b", "m-c"}
	var events []*store.UsageEvent
	for i := 0; i < count; i++ {
		at := base.Add(time.Duration(rng.Int63n(int64(span)))).Truncate(time.Second)
		u := users[rng.Intn(len(users))]
		status := []int{200, 200, 200, 429, 500, 0}[rng.Intn(6)]
		e := &store.UsageEvent{ID: fmt.Sprintf("ev-%05d", i), CreatedAt: at, UserID: u, TeamIDs: []string{"team-1", "team-1,team-2", ""}[rng.Intn(3)],
			ModelID: models[rng.Intn(len(models))], ModelName: "name", HTTPStatus: status, TokensIn: int64(rng.Intn(5000)), TokensOut: int64(rng.Intn(900)),
			CostNano: int64(rng.Intn(3000000)), LatencyMs: rng.Intn(4000), TTFBMs: rng.Intn(900),
			ModelFamily: []string{"f", ""}[rng.Intn(2)], ModelProvider: "p", ModelHosting: "h", CostStatus: []string{"priced", "priced", "unpriced", "known_free"}[rng.Intn(4)]}
		if rng.Intn(9) == 0 {
			e.GroupIDs = []string{"g-1", "g-2"}
		}
		events = append(events, e)
	}
	if err := db.InsertUsageEvents(ctx, events, false); err != nil {
		t.Fatal(err)
	}
	// Cube up to 5 March 07:00: the end of the period stays raw (tail).
	if _, err := db.RollReportCube(ctx, time.Date(2026, 3, 5, 7, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		done, err := db.BackfillReportCube(ctx, 24*7)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	d := reporting.Definition{Version: 1, Name: "Org", Template: "usage", Scope: "organization", Period: "custom",
		Start: start, End: end, Timezone: "Asia/Kolkata", GroupMode: "historical", Compare: true,
		Dimensions: []string{"model", "day"}, Metrics: []string{"requests", "cost_usd", "active_users", "errors", "latency_p95_ms", "tokens_in"},
		Sections: []string{"executive", "usage", "adoption", "quotas", "data_quality"}}
	w := NewReportWorker(db, false, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	return db, w, admin.ID, d
}

// resultJSON is a stored result without its clocks.
func resultJSON(t *testing.T, r *reporting.Result) string {
	t.Helper()
	c := *r
	c.GeneratedAt, c.DataCutoff = time.Time{}, time.Time{}
	// Row counts are stored-result metadata (results v2 sets them when it
	// saves a run); these fixtures are small enough to be stored whole.
	if c.Paged || (c.RowCount != 0 && c.RowCount != len(c.Rows)) {
		t.Fatalf("stored main table paged=%v row_count=%d rows=%d", c.Paged, c.RowCount, len(c.Rows))
	}
	c.RowCount = 0
	c.Sections = append([]reporting.Section(nil), r.Sections...)
	for i := range c.Sections {
		sec := &c.Sections[i]
		if sec.Paged || (sec.RowCount != 0 && sec.RowCount != len(sec.Rows)) {
			t.Fatalf("stored section %s paged=%v row_count=%d rows=%d", sec.ID, sec.Paged, sec.RowCount, len(sec.Rows))
		}
		sec.RowCount = 0
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// slowPlanner makes every chunk take at least delay (ETA tests) and plans
// with a matching duration estimate.
type slowPlanner struct {
	PlannerReportExecutor
	delay time.Duration
	pace  *chunkPace // optional
}

// chunkPace is the longest time from one chunk's start to the next one's: on
// a busy machine that is far more than the delay.
type chunkPace struct {
	mu      sync.Mutex
	last    time.Time
	longest time.Duration
}

func (p *chunkPace) begins() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.last.IsZero() {
		p.longest = max(p.longest, now.Sub(p.last))
	}
	p.last = now
}

func (p *chunkPace) slowest() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.longest
}

func (e slowPlanner) Plan(ctx context.Context, run *store.ReportRun, scope reporting.Scope) (ReportPlan, error) {
	p, err := e.PlannerReportExecutor.Plan(ctx, run, scope)
	p.EstimatedSeconds = float64(len(p.Chunks)) * e.delay.Seconds()
	return p, err
}

func (e slowPlanner) Execute(ctx context.Context, run *store.ReportRun, scope reporting.Scope, c store.ReportChunk) (ReportChunkResult, error) {
	if e.pace != nil {
		e.pace.begins()
	}
	select {
	case <-ctx.Done():
		return ReportChunkResult{}, ctx.Err()
	case <-time.After(e.delay):
	}
	return e.PlannerReportExecutor.Execute(ctx, run, scope, c)
}

// The planner executor's run equals QueryReport, with real progress.
func TestPlannerExecutorMatchesQueryReport(t *testing.T) {
	if raceEnabled {
		t.Skip("pure result comparison; SQLite is ~35x slower under -race (the non-race job runs it)")
	}
	db, w, owner, d := plannerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	want, err := db.QueryReport(ctx, run.Definition, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if want.Plan.Engine != "planner" || want.Plan.Periods[0].RawRows == 0 || want.Plan.Periods[0].CubeHours == 0 {
		t.Fatalf("fixture must mix cube and raw: %+v", want.Plan.Periods)
	}
	w.Executor = PlannerReportExecutor{Store: db, Options: store.ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 10}}
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" || got.Result == nil {
		t.Fatalf("run %+v", got)
	}
	if got.Progress.ChunksTotal < 8 || got.Progress.Percent != 100 || got.Progress.Unit != "rows" || got.RowsScanned == 0 || got.DataAsOf == nil {
		t.Fatalf("progress %+v rows=%d as_of=%v", got.Progress, got.RowsScanned, got.DataAsOf)
	}
	if a, b := resultJSON(t, want), resultJSON(t, got.Result); a != b {
		t.Fatalf("chunked run differs from QueryReport\nquery:   %.600s\nchunked: %.600s", a, b)
	}
}

// A worker that dies after k chunks leaves them checkpointed; the next
// claim (another executor value, as on another replica) finishes the run
// with the same result as an uninterrupted run.
func TestPlannerExecutorResumesAfterCrash(t *testing.T) {
	db, w, owner, d := plannerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	want, err := db.QueryReport(ctx, run.Definition, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	opts := store.ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 9}
	crashed := PlannerReportExecutor{Store: db, Options: opts}
	// One chunk may take well over a second on a slow CI runner (FIPS, -race);
	// a shorter lease lapses mid-test and the heartbeat is refused.
	lease := 3 * time.Second
	claimed, err := db.ClaimReportRun(ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := db.ResolveReportScope(ctx, owner, claimed.Definition)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := crashed.Plan(ctx, claimed, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Chunks) < 6 {
		t.Fatalf("plan has %d chunks", len(plan.Chunks))
	}
	if err := db.SaveReportRunPlan(ctx, claimed.ID, claimed.LeaseToken, lease, plan.Chunks, store.ReportPlanInfo{EstimatedSeconds: plan.EstimatedSeconds, DataAsOf: plan.DataAsOf}); err != nil {
		t.Fatal(err)
	}
	chunks, err := db.ReportRunChunks(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	k := len(chunks) / 2
	for _, c := range chunks[:k] {
		if err := db.HeartbeatReportRun(ctx, claimed.ID, claimed.LeaseToken, lease); err != nil {
			t.Fatal(err)
		}
		if _, err := db.StartReportChunk(ctx, claimed.ID, claimed.LeaseToken, c.Seq, lease); err != nil {
			t.Fatal(err)
		}
		res, err := crashed.Execute(ctx, claimed, scope, c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.CompleteReportChunk(ctx, claimed.ID, claimed.LeaseToken, c.Seq, res.Partial, res.RowsScanned, 10*time.Millisecond, lease); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.StartReportChunk(ctx, claimed.ID, claimed.LeaseToken, k, lease); err != nil {
		t.Fatal(err)
	}
	time.Sleep(lease + 100*time.Millisecond) // the lease lapses
	resumed := &countingExecutor{ReportExecutor: PlannerReportExecutor{Store: db, Options: store.ReportPlanOptions{MaxChunks: 2}}}
	w.Executor = resumed
	if worked, err := w.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	if resumed.plans != 0 || resumed.executed != len(chunks)-k {
		t.Fatalf("resume re-planned (%d) or ran %d chunks, want %d", resumed.plans, resumed.executed, len(chunks)-k)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" || got.Attempts != 2 || got.Progress.Percent != 100 {
		t.Fatalf("resumed run %+v", got)
	}
	if a, b := resultJSON(t, want), resultJSON(t, got.Result); a != b {
		t.Fatalf("resumed run differs\nquery:   %.600s\nresumed: %.600s", a, b)
	}
}

type countingExecutor struct {
	ReportExecutor
	plans, executed int
}

func (e *countingExecutor) Plan(ctx context.Context, run *store.ReportRun, scope reporting.Scope) (ReportPlan, error) {
	e.plans++
	return e.ReportExecutor.Plan(ctx, run, scope)
}

func (e *countingExecutor) Execute(ctx context.Context, run *store.ReportRun, scope reporting.Scope, c store.ReportChunk) (ReportChunkResult, error) {
	e.executed++
	return e.ReportExecutor.Execute(ctx, run, scope, c)
}

// Progress never goes back and reaches 100; the ETA is null until two
// chunks and 3 s, then tracks the remaining time.
func TestPlannerExecutorProgressAndETA(t *testing.T) {
	db, w, owner, d := plannerFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	delay, pace := 450*time.Millisecond, &chunkPace{}
	w.Executor = slowPlanner{PlannerReportExecutor: PlannerReportExecutor{Store: db, Options: store.ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 8, MaxWindow: 40 * 24 * time.Hour}}, delay: delay, pace: pace}
	done := make(chan error, 1)
	began := time.Now()
	go func() { _, err := w.RunOnce(ctx); done <- err }()
	sawNull, sawETA := false, false
	last := -1
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			got, _ := db.ReportRunByID(ctx, run.ID)
			if got.Status != "complete" || got.Progress.Percent != 100 || got.ETASeconds != nil || !sawNull || !sawETA {
				t.Fatalf("final %+v null-early=%v eta=%v", got, sawNull, sawETA)
			}
			t.Logf("%d chunks in %v", got.Progress.ChunksTotal, time.Since(began).Round(time.Millisecond))
			return
		case <-time.After(100 * time.Millisecond):
		}
		got, err := db.ReportRunByID(ctx, run.ID)
		if err != nil || got.Status != "running" || got.StartedAt == nil {
			continue
		}
		if got.Progress.Percent < last || got.Progress.Percent > 99 {
			t.Fatalf("percent %d -> %d", last, got.Progress.Percent)
		}
		last = got.Progress.Percent
		if got.Progress.ChunksDone < 2 || time.Since(*got.StartedAt) < 3*time.Second {
			if got.ETASeconds != nil {
				t.Fatalf("eta %d while estimating", *got.ETASeconds)
			}
			sawNull = true
			continue
		}
		if got.ETASeconds == nil {
			t.Fatalf("no eta after %d chunks", got.Progress.ChunksDone)
		}
		sawETA = true
		remaining := time.Duration(got.Progress.ChunksTotal-got.Progress.ChunksDone) * max(delay, pace.slowest())
		if eta := time.Duration(*got.ETASeconds) * time.Second; eta > 2*remaining+2*time.Second {
			t.Fatalf("eta %v for ~%v remaining (%d/%d chunks, %v in)", eta, remaining, got.Progress.ChunksDone, got.Progress.ChunksTotal, time.Since(began))
		}
	}
}

// JANUS_REPORT_EXECUTOR=single keeps one QueryReport call per run; a run
// planned by either executor finishes under the other (rollout/rollback).
func TestReportExecutorSelectionAndRollback(t *testing.T) {
	if raceEnabled {
		t.Skip("pure result comparison; SQLite is ~35x slower under -race (the non-race job runs it)")
	}
	db, w, owner, d := plannerFixture(t)
	ctx := context.Background()
	if _, err := NewReportExecutor("chunky", db); err == nil {
		t.Fatal("unknown executor accepted")
	}
	single, _ := NewReportExecutor("single", db)
	planner, _ := NewReportExecutor("", db)
	if _, ok := single.(QueryReportExecutor); !ok {
		t.Fatalf("single = %T", single)
	}
	if _, ok := planner.(PlannerReportExecutor); !ok {
		t.Fatalf("default = %T", planner)
	}
	for _, c := range []struct {
		name       string
		plan, rest ReportExecutor
	}{{"planned by planner, finished by single", PlannerReportExecutor{Store: db, Options: store.ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 4}}, single},
		{"planned by single, finished by planner", single, planner}} {
		run, err := db.EnqueueReport(ctx, owner, "", d)
		if err != nil {
			t.Fatal(err)
		}
		want, err := db.QueryReport(ctx, run.Definition, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		// Claim with a long lease: this test plans by hand with no heartbeat
		// (the worker plans under its heartbeat), and planning has taken over
		// 2 s on a slow CI runner (FIPS). The short lease below, written with
		// the plan, is what lapses to simulate the crash.
		claimed, err := db.ClaimReportRun(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		scope, _ := db.ResolveReportScope(ctx, owner, claimed.Definition)
		plan, err := c.plan.Plan(ctx, claimed, scope)
		if err != nil {
			t.Fatal(err)
		}
		lease := 500 * time.Millisecond
		if err := db.SaveReportRunPlan(ctx, claimed.ID, claimed.LeaseToken, lease, plan.Chunks, store.ReportPlanInfo{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(lease + 100*time.Millisecond)
		w.Executor = c.rest
		if worked, err := w.RunOnce(ctx); err != nil || !worked {
			t.Fatalf("%s: worked=%v err=%v", c.name, worked, err)
		}
		got, _ := db.ReportRunByID(ctx, run.ID)
		if got.Status != "complete" || resultJSON(t, got.Result) != resultJSON(t, want) {
			t.Fatalf("%s: %s %s %s", c.name, got.Status, got.ErrorCode, got.Error)
		}
	}
}
