package store

import (
	"context"
	"testing"
	"time"
)

// TestCubeSpanSplitsDenseHours walks the dev incident's day (1.18M events,
// three dense hours) newest-first the way BackfillReportCube does with a
// 24-hour step: every transaction stays within cubeChunkRows unless it is a
// single hour, and the walk still covers every hour exactly once.
func TestCubeSpanSplitsDenseHours(t *testing.T) {
	const budget = 200_000
	day := make([]int64, 24) // oldest first, like cubeHourCounts
	for i := range day {
		day[i] = 90
	}
	day[2], day[5], day[9] = 154_659, 196_199, 826_581
	covered, txs := 0, 0
	for end := len(day); end > 0; {
		walk := []int64{}
		for i := end - 1; i >= 0; i-- {
			walk = append(walk, day[i])
		}
		k := cubeSpan(walk, budget)
		if k < 1 || k > end {
			t.Fatalf("span %d at end %d", k, end)
		}
		var sum int64
		for _, c := range walk[:k] {
			sum += c
		}
		if k > 1 && sum > budget {
			t.Fatalf("chunk of %d hours ending at %d holds %d events > %d", k, end, sum, budget)
		}
		if end-1 == 9 && k != 1 {
			t.Fatalf("dense hour 09 not rolled alone: %d hours", k)
		}
		covered += k
		end -= k
		txs++
	}
	if covered != 24 || txs < 4 {
		t.Fatalf("covered %d hours in %d transactions", covered, txs)
	}
	if got := cubeSpan([]int64{0, 0, 0, 0}, budget); got != 4 {
		t.Fatalf("empty hours span %d, want all 4", got)
	}
	if got := cubeSpan([]int64{budget + 1, 1}, budget); got != 1 {
		t.Fatalf("over-budget first hour span %d, want 1", got)
	}
	if got := cubeSpan(nil, budget); got != 1 {
		t.Fatalf("no counts span %d, want 1", got)
	}
}

func cubeRawCount(t *testing.T, s *Store, from, to time.Time) int64 {
	t.Helper()
	var n int64
	if err := s.queryRow(context.Background(), `SELECT COUNT(*) FROM usage_event WHERE created_at >= ? AND created_at < ?`, FormatTime(from), FormatTime(to)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cubeRequestSum(t *testing.T, s *Store) int64 {
	t.Helper()
	var n int64
	if err := s.queryRow(context.Background(), `SELECT COALESCE(SUM(request_count), 0) FROM report_cube_hourly`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestReportCubeChunksByRows: with a small row budget, backfill and the
// forward roll split their hour steps by raw event count (a dense hour goes
// alone) and the finished cube is still exact.
func TestReportCubeChunksByRows(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	old := cubeChunkRows
	// The budget scales with the seed (smaller under -race) so 30 hours of
	// traffic always needs several steps.
	cubeChunkRows = int64(cubeSeedN(600) / 10)
	t.Cleanup(func() { cubeChunkRows = old })
	seedCubeEvents(t, s, cubeNow, 30*time.Hour, cubeSeedN(600), 41)
	// A dense hour, denser than the budget on its own.
	seedCubeEvents(t, s, cubeNow.Add(-12*time.Hour), 50*time.Minute, cubeSeedN(600)/4, 43)
	if done, err := s.RollReportCube(ctx, cubeNow); err != nil || !done {
		t.Fatalf("init: %v %v", done, err)
	}
	c, _ := s.ReportCubeCoverage(ctx)
	steps := 0
	for !c.BackfillDone {
		before := c.From
		if _, err := s.BackfillReportCube(ctx, 24); err != nil {
			t.Fatal(err)
		}
		c, _ = s.ReportCubeCoverage(ctx)
		hours := int(before.Sub(c.From) / time.Hour)
		if hours < 1 {
			t.Fatalf("no progress below %s", before)
		}
		if n := cubeRawCount(t, s, c.From, before); hours > 1 && n > cubeChunkRows {
			t.Fatalf("backfill step of %d hours folded %d events > %d", hours, n, cubeChunkRows)
		}
		if steps++; steps > 200 {
			t.Fatal("backfill never finished")
		}
	}
	if steps < 3 {
		t.Fatalf("24-hour steps over %d+ events were not split: %d steps", cubeSeedN(600), steps)
	}
	// Forward roll: new traffic past the watermark is also chunked by rows.
	seedCubeEvents(t, s, cubeNow.Add(5*time.Hour), 5*time.Hour, cubeSeedN(600)/2, 47)
	later := cubeNow.Add(8 * time.Hour)
	for i := 0; ; i++ {
		before := c.To
		done, err := s.RollReportCube(ctx, later)
		if err != nil {
			t.Fatal(err)
		}
		c, _ = s.ReportCubeCoverage(ctx)
		if hours := int(c.To.Sub(before) / time.Hour); hours > 1 && cubeRawCount(t, s, before, c.To) > cubeChunkRows {
			t.Fatalf("forward step of %d hours over budget", hours)
		}
		if done {
			break
		}
		if i > 100 {
			t.Fatal("roller never finished")
		}
	}
	if m, err := s.ReconcileReportCube(ctx, time.Time{}, later, false); err != nil || len(m) != 0 {
		t.Fatalf("reconcile after chunked roll: %v %+v", err, m)
	}
	if got, want := cubeRequestSum(t, s), cubeRawCount(t, s, c.From, c.To); got != want || want == 0 {
		t.Fatalf("cube holds %d requests, raw log %d", got, want)
	}
}

// TestReportCubeRollBoundsMemory: every roll runs with cubeSessionLimits as
// transaction-local settings (PostgreSQL), and the pooled connections get
// their own settings back afterwards.
func TestReportCubeRollBoundsMemory(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	seedCubeEvents(t, s, cubeNow, 6*time.Hour, cubeSeedN(200), 53)
	var calls int
	var seen []map[string]string
	cubeRollHook = func(ctx context.Context, tx *Store) {
		calls++
		if tx.dialect != DialectPostgres {
			return
		}
		got := map[string]string{}
		for _, kv := range cubeSessionLimits {
			var v string
			if err := tx.queryRow(ctx, `SELECT current_setting(?)`, kv[0]).Scan(&v); err != nil {
				t.Error(err)
			}
			got[kv[0]] = v
		}
		seen = append(seen, got)
	}
	t.Cleanup(func() { cubeRollHook = nil })
	before := map[string]string{}
	if s.dialect == DialectPostgres {
		for _, kv := range cubeSessionLimits {
			var v string
			if err := s.queryRow(ctx, `SELECT current_setting(?)`, kv[0]).Scan(&v); err != nil {
				t.Fatal(err)
			}
			before[kv[0]] = v
		}
	}
	cubeRollAll(t, s, cubeNow, 24)
	if _, err := s.ReconcileReportCube(ctx, time.Time{}, cubeNow, true); err != nil {
		t.Fatal(err)
	}
	if calls == 0 {
		t.Fatal("roll hook never ran")
	}
	if s.dialect != DialectPostgres {
		return
	}
	want := map[string]string{"jit": "off", "max_parallel_workers_per_gather": "0", "work_mem": "16MB", "hash_mem_multiplier": "1"}
	for i, got := range seen {
		for k, v := range want {
			if got[k] != v {
				t.Errorf("roll %d: %s = %q inside the cube transaction, want %q", i, k, got[k], v)
			}
		}
	}
	// SET LOCAL semantics: concurrent reads on several pooled connections
	// all see the server's settings again.
	for i := 0; i < 8; i++ {
		for k, v := range before {
			var got string
			if err := s.queryRow(ctx, `SELECT current_setting(?)`, k).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != v {
				t.Fatalf("%s leaked out of the cube transaction: %q, was %q", k, got, v)
			}
		}
	}
}
