package store

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Tests for report_cube_guard.go: the cardinality guard, the late-event
// sweep and the bounded report reads. SQLite always; PostgreSQL with
// JANUS_ROLLUP_TEST_DATABASE_URL (newRollupStore).

// setCubeCaps shrinks the guard caps for one test.
func setCubeCaps(t *testing.T, caps map[string]int) {
	t.Helper()
	old := cubeDimCaps
	cubeDimCaps = caps
	t.Cleanup(func() { cubeDimCaps = old })
}

func cubeOverflowList(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.query(context.Background(), `SELECT bucket, dim FROM report_cube_overflow ORDER BY bucket, dim`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var b, d string
		if err := rows.Scan(&b, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, FormatTime(ParseTime(b))+" "+d)
	}
	return out
}

// TestReportCubeCardinalityGuard: one hour with many distinct endpoints and
// client apps is bucketed in the cube and recorded; every total, filter and
// planner report over it still equals the raw answer.
func TestReportCubeCardinalityGuard(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	setCubeCaps(t, map[string]int{"endpoint_path": 5, "client_app": 5})
	events := seedCubeEvents(t, s, cubeNow, 24*time.Hour, cubeSeedN(600), 21)
	burstHour := floorHour(cubeNow.Add(-5 * time.Hour))
	var burst []*UsageEvent
	for i := 0; i < 40; i++ {
		burst = append(burst, &UsageEvent{
			CreatedAt: burstHour.Add(time.Duration(i) * time.Minute), UserID: fmt.Sprintf("u%d", i%3+1),
			ModelID: "mid-1", ModelName: "m-one", Modality: "chat", HTTPStatus: 200,
			EndpointPath: fmt.Sprintf("/v1/files/f-%d", i%20), ClientApp: fmt.Sprintf("app-%d", i%12),
			TokensIn: int64(10 + i), TokensOut: 3, CostNano: int64(1000 * i), LatencyMs: 20 + i, CostStatus: "priced",
		})
	}
	if err := s.InsertUsageEvents(ctx, burst, false); err != nil {
		t.Fatal(err)
	}
	events = append(events, burst...)
	cubeRollAll(t, s, cubeNow, 6)

	bh := FormatTime(burstHour)
	if got, want := strings.Join(cubeOverflowList(t, s), ";"), bh+" client_app;"+bh+" endpoint_path"; got != want {
		t.Fatalf("overflow = %q, want %q", got, want)
	}
	// The gateway's own four apps are kept: reports tell runs by them.
	var leaked, other int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM report_cube_hourly WHERE bucket = ? AND (endpoint_path <> ? OR (client_app <> ? AND NOT (`+runSQL("client_app")+`)))`, bh, cubeOtherValue, cubeOtherValue).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM report_cube_hourly WHERE bucket <> ? AND (endpoint_path = ? OR client_app = ?)`, bh, cubeOtherValue, cubeOtherValue).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 || other != 0 {
		t.Fatalf("capped hour kept %d raw values; %d uncapped rows bucketed", leaked, other)
	}
	// Re-rolling is idempotent and keeps the record.
	before := cubeSnapshot(t, s)
	if err := s.cubeTx(ctx, func(s *Store) error {
		_, err := s.rollCubeHours(ctx, burstHour.Add(-time.Hour), burstHour.Add(2*time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if after := cubeSnapshot(t, s); fmt.Sprint(after) != fmt.Sprint(before) || len(cubeOverflowList(t, s)) != 2 {
		t.Fatal("re-roll of a capped hour changed the cube")
	}

	// Totals: cube totals equal the raw oracle for every filter, including
	// filters on the capped dimensions (served raw in the capped hour).
	filters := append(append([]CubeFilter{}, cubeFilters...),
		CubeFilter{Dims: map[string][]string{"endpoint": {"/v1/files/f-3", "/v1/embeddings"}}},
		CubeFilter{Dims: map[string][]string{"client_app": {"app-7", reportUnknown}}},
		CubeFilter{Dims: map[string][]string{"endpoint": {cubeOtherValue}}},
	)
	window := [2]time.Time{cubeNow.Add(-20 * time.Hour), cubeNow}
	for fi, f := range filters {
		got, err := s.ReportCubeTotals(ctx, f, window[0], window[1])
		if err != nil {
			t.Fatal(err)
		}
		checkCubeTotals(t, fmt.Sprintf("guard filter %d", fi), got, cubeOracleFor(events, f, window[0], window[1]))
	}
	if raceEnabled {
		return
	}

	// Planner reports equal the legacy raw engine; the capped hour is read
	// raw only when the report groups or filters by a capped dimension.
	base := reporting.Definition{Version: 1, Scope: "organization", Period: "custom", Timezone: "UTC", GroupMode: "historical",
		Start: window[0].Format(time.RFC3339), End: window[1].Format(time.RFC3339),
		Metrics: []string{"requests", "cost_usd", "tokens_in", "errors", "active_users", "latency_p95_ms"}}
	cases := []struct {
		name    string
		mut     func(d *reporting.Definition)
		guarded bool
	}{
		{"by endpoint", func(d *reporting.Definition) { d.Dimensions = []string{"endpoint"} }, true},
		{"by client app and day", func(d *reporting.Definition) { d.Dimensions = []string{"client_app", "day"} }, true},
		{"filter endpoint", func(d *reporting.Definition) {
			d.Dimensions = []string{"model"}
			d.Filters = map[string][]string{"endpoint": {"/v1/files/f-3", "/v1/chat/completions"}}
		}, true},
		{"integrations section", func(d *reporting.Definition) { d.Sections = []string{"integrations"} }, true},
		{"by model", func(d *reporting.Definition) { d.Dimensions = []string{"model"} }, false},
	}
	for _, c := range cases {
		d := base
		c.mut(&d)
		want, err := s.queryReportLegacy(ctx, d, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		if got.Plan == nil || got.Plan.Engine != reportEnginePlanner {
			t.Fatalf("%s: engine %+v", c.name, got.Plan)
		}
		reportAlignPercentiles(t, c.name, want, got)
		if a, b := reportEquivalenceJSON(t, want), reportEquivalenceJSON(t, got); a != b {
			ca, cb := reportDiffContext(a, b)
			t.Fatalf("%s: results differ\nlegacy:  …%s…\nplanner: …%s…", c.name, ca, cb)
		}
		if strings.Contains(reportEquivalenceJSON(t, got), cubeOtherValue) {
			t.Fatalf("%s: placeholder leaked into the result", c.name)
		}
		pl, err := s.newReportPlanner(ctx, d, reporting.Scope{Admin: true}, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		p := pl.split(window[0], window[1])
		inCube := false
		for _, r := range p.cube {
			inCube = inCube || (!burstHour.Before(r.from) && burstHour.Before(r.to))
		}
		if inCube == c.guarded {
			t.Fatalf("%s: capped hour in cube part = %v", c.name, inCube)
		}
	}

	// Safety net: a grouping the definition does not list still reads the
	// capped hour raw.
	d := base
	d.Dimensions = []string{"model"}
	pl, err := s.newReportPlanner(ctx, d, reporting.Scope{Admin: true}, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	parts, st, err := pl.query(ctx, planQuery{p: pl.split(window[0], window[1]), cols: []string{"endpoint_path"}, need: needAll})
	if err != nil {
		t.Fatal(err)
	}
	gotBy, wantBy := map[string]int64{}, map[string]int64{}
	for _, pt := range parts {
		gotBy[pt.vals[0]] += pt.agg.n + pt.agg.runs
	}
	for _, e := range events {
		if !e.CreatedAt.Before(window[0]) && e.CreatedAt.Before(window[1]) {
			wantBy[e.EndpointPath]++
		}
	}
	if fmt.Sprint(gotBy) != fmt.Sprint(wantBy) || st.cubeRows == 0 || st.rawRows == 0 {
		t.Fatalf("unlisted grouping by endpoint: got %v (stats %+v), want %v", gotBy, st, wantBy)
	}

	// Options never offer the placeholder.
	sets := map[string]*reportOptionSet{"endpoint": {ids: map[string]bool{}}}
	reportOptionsAddCube(sets["endpoint"], "endpoint", []string{cubeOtherValue})
	if len(sets["endpoint"].ids) != 0 {
		t.Fatal("placeholder offered as an option")
	}
}

// TestReportCubeGuardEquivalence reruns the equivalence fixture with caps
// low enough that about half its hours bucket endpoint and client app: the
// planner (and the chunked executor) must still match the raw engine.
func TestReportCubeGuardEquivalence(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			// Cap each guarded column at its median hourly distinct count.
			caps := map[string]int{}
			for _, col := range cubeGuardedCols {
				rows, err := s.query(ctx, `SELECT COUNT(DISTINCT `+col+`) FROM usage_event GROUP BY `+rollupHourExpr)
				if err != nil {
					t.Fatal(err)
				}
				var ns []int
				for rows.Next() {
					var n int
					if err := rows.Scan(&n); err != nil {
						t.Fatal(err)
					}
					ns = append(ns, n)
				}
				_ = rows.Close()
				sort.Ints(ns)
				caps[col] = ns[len(ns)/2]
			}
			setCubeCaps(t, caps)
			reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
			over := cubeOverflowList(t, s)
			for _, col := range cubeGuardedCols {
				if !strings.Contains(strings.Join(over, ";"), col) {
					t.Fatalf("caps %v capped no %s hour", caps, col)
				}
			}
			domain := reportEquivalenceDomain(t, s)
			defs := reportEquivalenceDefinitions(domain)
			scopes := []reporting.Scope{{Admin: true}, {UserID: "alice"}, {TeamIDs: []string{"team-1"}}}
			rng := rand.New(rand.NewSource(5))
			checked, mixed, chunked := 0, 0, 0
			for i, d := range defs {
				touches := len(reportGuardCols(d)) > 0
				if !touches && i%7 != 0 {
					continue
				}
				scope := scopes[i%len(scopes)]
				label := fmt.Sprintf("def %d", i)
				want, wantErr := s.queryReportLegacy(ctx, d, scope)
				got, gotErr := s.QueryReport(ctx, d, scope)
				if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && wantErr.Error() != gotErr.Error()) {
					t.Fatalf("%s: error mismatch: legacy=%v planner=%v\n%+v", label, wantErr, gotErr, d)
				}
				if wantErr != nil {
					continue
				}
				reportAlignPercentiles(t, label, want, got)
				if a, b := reportEquivalenceJSON(t, want), reportEquivalenceJSON(t, got); a != b {
					ca, cb := reportDiffContext(a, b)
					t.Fatalf("%s: results differ (engine %s)\nlegacy:  …%s…\nplanner: …%s…\ndef: %+v", label, got.Plan.Engine, ca, cb, d)
				}
				checked++
				if touches && got.Plan.Engine == reportEnginePlanner {
					for _, p := range got.Plan.Periods {
						if p.CubeHours > 0 && p.RawRows > 0 {
							mixed++
							break
						}
					}
				}
				if touches && d.Period == "custom" && chunked < 6 {
					now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
					one, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
					if err != nil {
						t.Fatal(err)
					}
					many, _, err := runChunked(t, s, d, scope, now, ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 12, MaxWindow: 5 * 24 * time.Hour}, rng)
					if err != nil {
						t.Fatal(err)
					}
					if a, b := reportExactJSON(t, one), reportExactJSON(t, many); a != b {
						ca, cb := reportDiffContext(a, b)
						t.Fatalf("%s: chunked differs\nquery:   …%s…\nchunked: …%s…", label, ca, cb)
					}
					chunked++
				}
			}
			t.Logf("%s: caps %v, %d capped hour records, %d results checked, %d guarded planner results mixing cube and raw, %d chunked", name, caps, len(over), checked, mixed, chunked)
			if checked < 20 || mixed == 0 || chunked == 0 {
				t.Fatalf("coverage too thin: checked=%d mixed=%d chunked=%d", checked, mixed, chunked)
			}
		})
	}
}

// TestReportCubeLateSweep: events committed below the reconcile window are
// found and repaired by the bounded sweep, which resumes across calls and
// reports its counters.
func TestReportCubeLateSweep(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	events := seedCubeEvents(t, s, cubeNow, 72*time.Hour, cubeSeedN(900), 31)
	cubeRollAll(t, s, cubeNow, 12)
	if sw, err := s.SweepLateReportCube(ctx, cubeNow); err != nil || sw.Mismatched != 0 || sw.Checked == 0 {
		t.Fatalf("clean sweep: %+v %v", sw, err)
	}
	// Two late events below the 6 h reconcile window, in different hours
	// of the first 24 h slice.
	late := []*UsageEvent{
		{CreatedAt: cubeNow.Add(-20 * time.Hour), UserID: "late1", ModelID: "mid-1", ModelName: "m-one", Modality: "chat", HTTPStatus: 200, TokensIn: 77, CostNano: 5000, CostStatus: "priced"},
		{CreatedAt: cubeNow.Add(-23 * time.Hour), UserID: "late2", ModelID: "mid-2", ModelName: "m-two", Modality: "chat", HTTPStatus: 500, TokensIn: 11, CostNano: 7000, CostStatus: "priced"},
	}
	if err := s.InsertUsageEvents(ctx, late, false); err != nil {
		t.Fatal(err)
	}
	events = append(events, late...)
	window := [2]time.Time{cubeNow.Add(-48 * time.Hour), cubeNow.Add(-8 * time.Hour)}
	if got, _ := s.ReportCubeTotals(ctx, CubeFilter{}, window[0], window[1]); got.Requests == cubeOracleFor(events, CubeFilter{}, window[0], window[1]).t.Requests {
		t.Fatal("late events should be invisible to the cube before the sweep")
	}
	if n, err := s.ReconcileRecentReportCube(ctx); err != nil || n != 0 {
		t.Fatalf("recent reconcile rebuilt %d (outside its window): %v", n, err)
	}
	// Restart the pass at the top; repair budget of one hour per call.
	oldRows := cubeChunkRows
	cubeChunkRows = 1
	t.Cleanup(func() { cubeChunkRows = oldRows })
	if err := s.setCubeStateValue(ctx, "late_cursor", ""); err != nil {
		t.Fatal(err)
	}
	repaired, calls := 0, 0
	var sweeps []ReportCubeSweep
	for {
		sw, err := s.SweepLateReportCube(ctx, cubeNow)
		if err != nil {
			t.Fatal(err)
		}
		sweeps = append(sweeps, sw)
		if sw.Checked > cubeLateSweepHours || sw.Repaired > 1 {
			t.Fatalf("sweep exceeded its bounds: %+v", sw)
		}
		repaired += sw.Repaired
		if calls++; sw.PassDone || calls > 50 {
			break
		}
	}
	if repaired != 2 {
		t.Fatalf("repaired %d hours, want 2: %+v", repaired, sweeps)
	}
	// The slice holding both hours repaired one and resumed for the other.
	split := false
	for _, sw := range sweeps {
		split = split || (sw.Mismatched == 2 && sw.Repaired == 1)
	}
	if !split {
		t.Fatalf("repair budget not applied: %+v", sweeps)
	}
	for fi, f := range cubeFilters {
		got, err := s.ReportCubeTotals(ctx, f, window[0], window[1])
		if err != nil {
			t.Fatal(err)
		}
		checkCubeTotals(t, fmt.Sprintf("after sweep filter %d", fi), got, cubeOracleFor(events, f, window[0], window[1]))
	}
	if m, err := s.ReconcileReportCube(ctx, time.Time{}, cubeNow, false); err != nil || len(m) != 0 {
		t.Fatalf("cube still differs: %v %+v", err, m)
	}
	h, err := s.ReportCubeHealth(ctx, cubeNow)
	if err != nil || h.LateRepairs != 2 || h.LateRepairedAt == nil || h.LateCheckedAt == nil || h.LateLookbackHours != 168 {
		t.Fatalf("health %+v %v", h, err)
	}
	snap, err := s.ReportOperations(ctx, cubeNow)
	if err != nil || snap.Summaries.LateRepairs != 2 || snap.Summaries.LateCheckedAt == nil {
		t.Fatalf("ops snapshot %+v %v", snap.Summaries, err)
	}
	// A second full pass finds nothing.
	for i := 0; i < 50; i++ {
		sw, err := s.SweepLateReportCube(ctx, cubeNow)
		if err != nil || sw.Mismatched != 0 {
			t.Fatalf("second pass: %+v %v", sw, err)
		}
		if sw.PassDone {
			return
		}
	}
	t.Fatal("second pass never finished")
}

// TestReportReadLimits: PostgreSQL report reads run with JIT off, no
// parallel workers and a bounded work_mem, and leave the pooled connection's
// defaults alone.
func TestReportReadLimits(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	if s.dialect != DialectPostgres {
		// SQLite: the helpers are plain reads.
		var n int
		if err := s.reportScanRow(ctx, `SELECT 1`, nil, &n); err != nil || n != 1 {
			t.Fatalf("sqlite read: %d %v", n, err)
		}
		return
	}
	read := func(get func(q string, dest ...any) error) string {
		var jit, par, mem string
		if err := get(`SELECT current_setting('jit'), current_setting('max_parallel_workers_per_gather'), current_setting('work_mem')`, &jit, &par, &mem); err != nil {
			t.Fatal(err)
		}
		return jit + "/" + par + "/" + mem
	}
	if got := read(func(q string, dest ...any) error { return s.reportScanRow(ctx, q, nil, dest...) }); got != "off/0/64MB" {
		t.Fatalf("reportScanRow settings %s", got)
	}
	if got := read(func(q string, dest ...any) error {
		return s.reportReadTx(ctx, func(s *Store) error { return s.queryRow(ctx, q).Scan(dest...) })
	}); got != "off/0/64MB" {
		t.Fatalf("reportReadTx settings %s", got)
	}
	if got := read(func(q string, dest ...any) error {
		rows, done, err := s.reportRead(ctx, q)
		if err != nil {
			return err
		}
		defer done()
		rows.Next()
		return rows.Scan(dest...)
	}); got != "off/0/64MB" {
		t.Fatalf("planner read settings %s", got)
	}
	if got := read(func(q string, dest ...any) error { return s.queryRow(ctx, q).Scan(dest...) }); strings.HasPrefix(got, "off/0/64MB") {
		t.Fatalf("settings leaked to the pool: %s", got)
	}
}
