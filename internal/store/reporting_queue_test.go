package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// newReportQueueReplicas returns two stores on one database: two simulated
// replicas on Postgres (JANUS_ROLLUP_TEST_DATABASE_URL), or the single
// SQLite store twice (SQLite installs run one process).
func newReportQueueReplicas(t *testing.T) (*Store, *Store) {
	t.Helper()
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		s := newTestStore(t)
		return s, s
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "queue_" + strings.ReplaceAll(strings.ToLower(NewID()), "-", "")[:16]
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
	a, err := Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

func queueOwner(t *testing.T, s *Store, name string) string {
	t.Helper()
	u, _, err := s.UpsertUserFromIdentity(context.Background(), "queue-"+name+"-"+NewID(), name+NewID()+"@example.com", name, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func queueDef() reporting.Definition { return reporting.GetCatalog().Templates[0] }

func enqueueN(t *testing.T, s *Store, owner string, n int) []string {
	t.Helper()
	ids := []string{}
	for i := 0; i < n; i++ {
		r, err := s.EnqueueReport(context.Background(), owner, "", queueDef())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		time.Sleep(time.Millisecond) // distinct created_at
	}
	return ids
}

func finishRun(t *testing.T, s *Store, r *ReportRun) {
	t.Helper()
	if err := s.FinishReportRun(context.Background(), r.ID, r.LeaseToken, &reporting.Result{Version: 1}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestReportQueueSkipLockedNoDoubleClaim(t *testing.T) {
	a, b := newReportQueueReplicas(t)
	ctx := context.Background()
	want := map[string]bool{}
	for i := 0; i < 5; i++ {
		for _, id := range enqueueN(t, a, queueOwner(t, a, fmt.Sprint("o", i)), 6) {
			want[id] = true
		}
	}
	opts := ReportClaimOptions{Lease: time.Minute, MaxConcurrent: 64}
	var mu sync.Mutex
	got := map[string]int{}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 16; g++ {
		s := a
		if g%2 == 1 {
			s = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				r, err := s.ClaimReportRunWith(ctx, opts)
				if errors.Is(err, ErrNotFound) {
					return
				}
				if err != nil {
					errs <- err
					return
				}
				mu.Lock()
				got[r.ID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("claimed %d distinct runs, want %d", len(got), len(want))
	}
	for id, n := range got {
		if n != 1 || !want[id] {
			t.Fatalf("run %s claimed %d times", id, n)
		}
	}
}

func TestReportQueueGlobalCapAcrossReplicas(t *testing.T) {
	a, b := newReportQueueReplicas(t)
	ctx := context.Background()
	enqueueN(t, a, queueOwner(t, a, "x"), 4)
	enqueueN(t, a, queueOwner(t, a, "y"), 4)
	opts := ReportClaimOptions{Lease: time.Minute, MaxConcurrent: 2}
	claims := make(chan *ReportRun, 10)
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		s := a
		if g%2 == 1 {
			s = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := s.ClaimReportRunWith(ctx, opts); err == nil {
				claims <- r
			} else if !errors.Is(err, ErrNotFound) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(claims)
	running := []*ReportRun{}
	for r := range claims {
		running = append(running, r)
	}
	if len(running) != 2 {
		t.Fatalf("cap 2 across replicas, %d claimed", len(running))
	}
	if _, err := b.ClaimReportRunWith(ctx, opts); !errors.Is(err, ErrNotFound) {
		t.Fatalf("third claim while full: %v", err)
	}
	// Finishing one frees its slot for the other replica.
	finishRun(t, a, running[0])
	r, err := b.ClaimReportRunWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	// A lapsed lease frees the slot too (the run itself is reclaimable).
	if err := a.exec(ctx, `UPDATE report_run SET lease_until=? WHERE id=?`, FormatTime(time.Now().Add(-time.Second)), r.ID); err != nil {
		t.Fatal(err)
	}
	again, err := a.ClaimReportRunWith(ctx, opts)
	if err != nil || again.ID != r.ID || again.Attempts != 2 {
		t.Fatalf("lapsed run not resumed first: %+v %v", again, err)
	}
	var n int
	if err := a.queryRow(ctx, `SELECT COUNT(*) FROM report_run WHERE status='running' AND lease_until>?`, FormatTime(time.Now())).Scan(&n); err != nil || n != 2 {
		t.Fatalf("live running=%d %v", n, err)
	}
}

func TestReportQueueFairAcrossOwners(t *testing.T) {
	s, _ := newReportQueueReplicas(t)
	ctx := context.Background()
	ownerA, ownerB := queueOwner(t, s, "a"), queueOwner(t, s, "b")
	aRuns := enqueueN(t, s, ownerA, 10)
	bRuns := enqueueN(t, s, ownerB, 1)

	// Queue positions follow the claim order: A's oldest, then B.
	runs := []ReportRun{{ID: aRuns[0], Status: "queued"}, {ID: aRuns[1], Status: "queued"}, {ID: bRuns[0], Status: "queued"}}
	if err := s.FillReportQueuePositions(ctx, runs); err != nil {
		t.Fatal(err)
	}
	if *runs[0].QueuePosition != 1 || *runs[2].QueuePosition != 2 || *runs[1].QueuePosition != 3 {
		t.Fatalf("positions a0=%d a1=%d b=%d", *runs[0].QueuePosition, *runs[1].QueuePosition, *runs[2].QueuePosition)
	}

	one := ReportClaimOptions{Lease: time.Minute, MaxConcurrent: 1}
	first, err := s.ClaimReportRunWith(ctx, one)
	if err != nil || first.ID != aRuns[0] {
		t.Fatalf("first %+v %v", first, err)
	}
	finishRun(t, s, first)
	// One slot, A just served: B starts before A's second run.
	second, err := s.ClaimReportRunWith(ctx, one)
	if err != nil || second.OwnerUserID != ownerB {
		t.Fatalf("second claim went to %s, want owner B: %v", second.OwnerUserID, err)
	}
	finishRun(t, s, second)
	third, err := s.ClaimReportRunWith(ctx, one)
	if err != nil || third.ID != aRuns[1] {
		t.Fatalf("third %+v %v", third, err)
	}
}

func TestReportQueueFairWithParallelSlots(t *testing.T) {
	s, _ := newReportQueueReplicas(t)
	ctx := context.Background()
	ownerA, ownerB := queueOwner(t, s, "a"), queueOwner(t, s, "b")
	enqueueN(t, s, ownerA, 10)
	enqueueN(t, s, ownerB, 1)
	two := ReportClaimOptions{Lease: time.Minute, MaxConcurrent: 2}
	first, _ := s.ClaimReportRunWith(ctx, two)
	second, err := s.ClaimReportRunWith(ctx, two)
	if err != nil || first.OwnerUserID != ownerA || second.OwnerUserID != ownerB {
		t.Fatalf("owner with no running run goes next: %v", err)
	}
}

func enqueueScheduled(t *testing.T, s *Store, owner string, n int) []string {
	t.Helper()
	ids := []string{}
	for i := 0; i < n; i++ {
		r, err := s.enqueueReportAt(context.Background(), owner, "", queueDef(), time.Now().UTC(), "sched-"+NewID(), "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		time.Sleep(time.Millisecond)
	}
	return ids
}

func TestReportQueueScheduleLane(t *testing.T) {
	s, _ := newReportQueueReplicas(t)
	ctx := context.Background()
	owner := queueOwner(t, s, "sched")
	enqueueScheduled(t, s, owner, 4)
	opts := ReportClaimOptions{Lease: time.Minute, MaxConcurrent: 3, ScheduleSlots: 1}

	// Only schedules queued: they never take more than their one slot.
	r1, err := s.ClaimReportRunWith(ctx, opts)
	if err != nil || r1.Lane != "schedule" {
		t.Fatalf("schedule claim %+v %v", r1, err)
	}
	if _, err := s.ClaimReportRunWith(ctx, opts); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second schedule started in an interactive slot: %v", err)
	}
	// Interactive runs still start in the remaining slots.
	enqueueN(t, s, queueOwner(t, s, "human"), 3)
	i1, err1 := s.ClaimReportRunWith(ctx, opts)
	i2, err2 := s.ClaimReportRunWith(ctx, opts)
	if err1 != nil || err2 != nil || i1.Lane != "interactive" || i2.Lane != "interactive" {
		t.Fatalf("interactive starved: %v %v", err1, err2)
	}
	// The schedule slot prefers schedules when it frees up.
	finishRun(t, s, r1)
	r2, err := s.ClaimReportRunWith(ctx, opts)
	if err != nil || r2.Lane != "schedule" {
		t.Fatalf("schedule lane %+v %v", r2, err)
	}

	// One slot: interactive first, a schedule only when nothing else waits.
	s2, _ := newReportQueueReplicas(t)
	o2 := queueOwner(t, s2, "one")
	enqueueScheduled(t, s2, o2, 1)
	enqueueN(t, s2, o2, 1)
	single := ReportClaimOptions{Lease: time.Minute, MaxConcurrent: 1, ScheduleSlots: 1}
	c1, err := s2.ClaimReportRunWith(ctx, single)
	if err != nil || c1.Lane != "interactive" {
		t.Fatalf("single slot must prefer interactive: %+v %v", c1, err)
	}
	finishRun(t, s2, c1)
	c2, err := s2.ClaimReportRunWith(ctx, single)
	if err != nil || c2.Lane != "schedule" {
		t.Fatalf("schedule never ran on a single slot: %+v %v", c2, err)
	}
}

func TestReportChunkCheckpointIdempotent(t *testing.T) {
	s, _ := newReportQueueReplicas(t)
	ctx := context.Background()
	enqueueN(t, s, queueOwner(t, s, "chunk"), 1)
	run, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Hour)
	chunks := []ReportChunk{}
	for i := 0; i < 4; i++ {
		chunks = append(chunks, ReportChunk{Seq: i, Period: "current", Start: now.Add(time.Duration(i) * time.Hour), End: now.Add(time.Duration(i+1) * time.Hour), EstimatedRows: 250})
	}
	if err := s.SaveReportRunPlan(ctx, run.ID, run.LeaseToken, time.Minute, chunks, ReportPlanInfo{EstimatedSeconds: 8}); err != nil {
		t.Fatal(err)
	}
	// Saving the plan again (a resumed worker) changes nothing.
	if err := s.SaveReportRunPlan(ctx, run.ID, run.LeaseToken, time.Minute, chunks, ReportPlanInfo{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartReportChunk(ctx, run.ID, "stale", 0, time.Minute); !errors.Is(err, ErrReportConflict) {
		t.Fatalf("stale lease started a chunk: %v", err)
	}
	if n, err := s.StartReportChunk(ctx, run.ID, run.LeaseToken, 0, time.Minute); err != nil || n != 1 {
		t.Fatalf("start %d %v", n, err)
	}
	applied, err := s.CompleteReportChunk(ctx, run.ID, run.LeaseToken, 0, json.RawMessage(`{"n":1}`), 240, 100*time.Millisecond, time.Minute)
	if err != nil || !applied {
		t.Fatalf("complete %v %v", applied, err)
	}
	applied, err = s.CompleteReportChunk(ctx, run.ID, run.LeaseToken, 0, json.RawMessage(`{"n":2}`), 240, 100*time.Millisecond, time.Minute)
	if err != nil || applied {
		t.Fatalf("second completion counted: %v %v", applied, err)
	}
	if _, err := s.StartReportChunk(ctx, run.ID, run.LeaseToken, 0, time.Minute); !errors.Is(err, ErrReportConflict) {
		t.Fatalf("done chunk restarted: %v", err)
	}
	got, err := s.ReportRunByID(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != ReportPhaseScanning || got.Progress.Done != 250 || got.Progress.Total != 1000 || got.Progress.Percent != 25 || got.Progress.ChunksDone != 1 || got.Progress.ChunksTotal != 4 || got.RowsScanned != 240 || got.Progress.Unit != "rows" {
		t.Fatalf("progress %+v rows=%d phase=%s", got.Progress, got.RowsScanned, got.Phase)
	}
	stored, err := s.ReportRunChunks(ctx, run.ID)
	if err != nil || len(stored) != 4 || string(stored[0].Partial) != `{"n":1}` || stored[0].Status != ReportChunkDone || stored[1].Status != ReportChunkPending {
		t.Fatalf("chunks %+v %v", stored, err)
	}
	// A lost worker's running chunk is pending again after the reclaim.
	if _, err := s.StartReportChunk(ctx, run.ID, run.LeaseToken, 1, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `UPDATE report_run SET lease_until=? WHERE id=?`, FormatTime(time.Now().Add(-time.Second)), run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteReportChunk(ctx, run.ID, run.LeaseToken, 1, json.RawMessage(`{}`), 1, time.Millisecond, time.Minute); !errors.Is(err, ErrReportConflict) {
		t.Fatalf("expired lease checkpointed: %v", err)
	}
	again, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil || again.ID != run.ID {
		t.Fatalf("reclaim %v", err)
	}
	stored, _ = s.ReportRunChunks(ctx, run.ID)
	if stored[0].Status != ReportChunkDone || stored[1].Status != ReportChunkPending || stored[1].Attempts != 1 {
		t.Fatalf("checkpoint after reclaim %+v", stored[:2])
	}
	// Finishing clears the checkpoints.
	finishRun(t, s, again)
	if stored, _ = s.ReportRunChunks(ctx, run.ID); len(stored) != 0 {
		t.Fatalf("chunks left after finish: %d", len(stored))
	}
}

func TestReportETAModel(t *testing.T) {
	now := time.Now().UTC()
	base := func() ReportRun {
		started := now.Add(-10 * time.Second)
		return ReportRun{Status: "running", StartedAt: &started, claimedAt: started, progressAt: now,
			Progress: ReportProgress{Done: 400, Total: 1000, ChunksDone: 4, ChunksTotal: 10, Unit: "rows"}, ratePerSec: 100}
	}
	r := base()
	r.Progress.ChunksDone = 1
	if r.decorateProgress(now); r.ETASeconds != nil {
		t.Fatalf("eta with one chunk: %d", *r.ETASeconds)
	}
	r = base()
	young := now.Add(-2 * time.Second)
	r.StartedAt = &young
	if r.decorateProgress(now); r.ETASeconds != nil {
		t.Fatal("eta under 3 s")
	}
	r = base()
	if r.decorateProgress(now); r.ETASeconds == nil || *r.ETASeconds != 6 || r.Progress.Percent != 40 {
		t.Fatalf("eta %v percent %d", r.ETASeconds, r.Progress.Percent)
	}
	// Capped at twice the pre-flight estimate.
	r = base()
	r.ratePerSec = 0.001
	r.estimateSeconds = 20
	if r.decorateProgress(now); r.ETASeconds == nil || *r.ETASeconds != 40 {
		t.Fatalf("estimate cap %v", r.ETASeconds)
	}
	// Without an estimate, capped at the time left before the run timeout.
	r = base()
	r.ratePerSec = 1e-9
	if r.decorateProgress(now); r.ETASeconds == nil || float64(*r.ETASeconds) > ReportRunTimeout.Seconds() {
		t.Fatalf("timeout cap %v", r.ETASeconds)
	}
	// The current chunk overran the estimate: never negative.
	r = base()
	r.progressAt = now.Add(-time.Hour)
	if r.decorateProgress(now); r.ETASeconds == nil || *r.ETASeconds < 0 {
		t.Fatalf("negative eta %v", r.ETASeconds)
	}
	// All chunks done (merging): 0; percent stays below 100 until published.
	r = base()
	r.Progress.Done = 1000
	if r.decorateProgress(now); r.ETASeconds == nil || *r.ETASeconds != 0 || r.Progress.Percent != 99 {
		t.Fatalf("merging eta %v percent %d", r.ETASeconds, r.Progress.Percent)
	}
	r = base()
	r.Status = "queued"
	if r.decorateProgress(now); r.ETASeconds != nil {
		t.Fatal("queued run has an eta")
	}
	r = base()
	r.Status = "complete"
	if r.decorateProgress(now); r.Progress.Percent != 100 || r.Progress.Done != r.Progress.Total || r.ETASeconds != nil {
		t.Fatalf("complete %+v", r.Progress)
	}
	for _, c := range []struct {
		in   float64
		want int
	}{{0.2, 1}, {7.2, 8}, {41, 40}, {94, 90}, {601, 600}, {3599, 3600}} {
		if got := reportETARound(c.in); got != c.want {
			t.Fatalf("round(%v)=%d want %d", c.in, got, c.want)
		}
	}
}

func TestReportProgressJSON(t *testing.T) {
	s, _ := newReportQueueReplicas(t)
	ctx := context.Background()
	ids := enqueueN(t, s, queueOwner(t, s, "json"), 2)
	run, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(run)
	for _, want := range []string{`"phase":"planning"`, `"progress":{"done":0,"total":0,"percent":0,"unit":"rows","chunks_done":0,"chunks_total":0}`, `"eta_seconds":null`, `"rows_scanned":0`, `"data_as_of":null`, `"lane":"interactive"`, `"eta_start_seconds":null`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("running run JSON lacks %s: %s", want, b)
		}
	}
	queued, _ := s.ReportRunByID(ctx, ids[1])
	runs := []ReportRun{*queued}
	if err := s.FillReportQueuePositions(ctx, runs); err != nil || runs[0].QueuePosition == nil || *runs[0].QueuePosition != 1 {
		t.Fatalf("queue position %v", err)
	}
	// eta_start_seconds needs three completed runs to time.
	if runs[0].ETAStartSeconds != nil {
		t.Fatal("eta_start without samples")
	}
	for i := 0; i < 3; i++ {
		// Three completed runs that took 40 s each.
		if err := s.exec(ctx, `INSERT INTO report_run(id,report_id,owner_user_id,status,definition_json,created_at,expires_at,claimed_at,completed_at) VALUES (?,'',?,'complete','{}',?,?,?,?)`,
			NewID(), queued.OwnerUserID, FormatTime(time.Now().Add(-time.Hour)), FormatTime(time.Now().Add(time.Hour)), FormatTime(time.Now().Add(-40*time.Second)), FormatTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	saved := ReportMaxConcurrent
	ReportMaxConcurrent = 1
	t.Cleanup(func() { ReportMaxConcurrent = saved })
	if err := s.FillReportQueuePositions(ctx, runs); err != nil || runs[0].ETAStartSeconds == nil || *runs[0].ETAStartSeconds != 20 {
		t.Fatalf("eta_start %v %v", runs[0].ETAStartSeconds, err)
	}
}

func TestPlanReportChunksSizedByRollup(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	d.Period = "last_7_days"
	d.Filters = map[string][]string{}
	d.Compare = false
	start, end, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		t.Fatal(err)
	}
	// Runs are frozen at enqueue: absolute window.
	d.SourcePeriod, d.Period = d.Period, "custom"
	d.Start, d.End = start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)
	busy := floorHour(start).Add(30 * time.Hour)
	seedReportRollup(t, s, owner, map[time.Time]int64{
		busy: 900, busy.Add(time.Hour): 900, busy.Add(2 * time.Hour): 300, busy.Add(48 * time.Hour): 50,
	})
	chunks, err := s.PlanReportChunks(ctx, owner, d, 1000, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for i, c := range chunks {
		if c.Seq != i || !c.End.After(c.Start) || c.End.Sub(c.Start) > 24*time.Hour {
			t.Fatalf("chunk %d: %+v", i, c)
		}
		if i == 0 && !c.Start.Equal(start) || i > 0 && !c.Start.Equal(chunks[i-1].End) {
			t.Fatalf("gap before chunk %d", i)
		}
		if c.EstimatedRows > 1000 {
			t.Fatalf("chunk %d over target: %d", i, c.EstimatedRows)
		}
		total += c.EstimatedRows
	}
	if !chunks[len(chunks)-1].End.Equal(end) || total != 2150 {
		t.Fatalf("coverage end=%v total=%d", chunks[len(chunks)-1].End, total)
	}
	// The busy hours force smaller windows than a quiet day.
	if len(chunks) < 9 {
		t.Fatalf("only %d chunks for 7 days with busy hours", len(chunks))
	}
	d.Compare = true
	withPrev, err := s.PlanReportChunks(ctx, owner, d, 1000, 24*time.Hour)
	if err != nil || withPrev[0].Period != "previous" || withPrev[len(withPrev)-1].Period != "current" {
		t.Fatalf("compare plan %v", err)
	}
}
