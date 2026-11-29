package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// reportCubeReset drops the cube so a test can build it with another
// coverage.
func reportCubeReset(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{`DELETE FROM report_cube_hourly`, `DELETE FROM report_cube_state`, `DELETE FROM report_cube_overflow`} {
		if err := s.exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
}

// reportCubeBuild initializes the cube with its watermark at now and
// backfills down to low (zero: all history).
func reportCubeBuild(t *testing.T, s *Store, now, low time.Time) {
	t.Helper()
	ctx := context.Background()
	reportCubeReset(t, s)
	if _, err := s.RollReportCube(ctx, now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100000; i++ {
		c, err := s.ReportCubeCoverage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if c.BackfillDone || (!low.IsZero() && !c.From.After(low)) {
			return
		}
		step := 24 * 7
		if !low.IsZero() && c.From.Add(-time.Duration(step)*time.Hour).Before(low) {
			step = int(c.From.Sub(low) / time.Hour)
		}
		if _, err := s.BackfillReportCube(ctx, step); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("backfill never finished")
}

// TestReportingPlannerEquivalence runs every equivalence definition through
// the legacy engine and through QueryReport with (b) the cube fully
// backfilled and (c) a partial backfill plus a raw tail after the watermark.
// Every non-percentile field must be byte-identical; percentiles must lie in
// the estimate's bounds (exact precision: identical).
func TestReportingPlannerEquivalence(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			domain := reportEquivalenceDomain(t, s)
			defs := reportEquivalenceDefinitions(domain)
			scopes := []reporting.Scope{{Admin: true}, {UserID: "alice"}, {UserID: "bob", HideCosts: true}, {TeamIDs: []string{"team-1"}}, {Admin: true, TeamIDs: []string{"team-2"}}, {TeamIDs: []string{"team-3", "team-2"}}, {TeamIDs: []string{"TEAM-1", ""}}}
			modes := []struct {
				name      string
				now, low  time.Time
				minPlan   int
				minMixed  int
				minChecks int
			}{
				// Watermark after the fixture: every fixture hour is in the cube.
				{"full", time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{}, 250, 0, 1000},
				// Watermark mid-February, backfilled only to 20 January:
				// January heads and February/March tails come from raw.
				{"partial", time.Date(2026, 2, 20, 7, 30, 0, 0, time.UTC), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC), 150, 100, 500},
			}
			for _, mode := range modes {
				reportCubeBuild(t, s, mode.now, mode.low)
				planned, mixed, raw, checks, exact := 0, 0, 0, 0, 0
				for i, d := range defs {
					for j, scope := range scopes {
						if (i+j)%3 != 0 && j != 0 {
							continue
						}
						want, wantErr := s.queryReportLegacy(ctx, d, scope)
						got, gotErr := s.QueryReport(ctx, d, scope)
						if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && wantErr.Error() != gotErr.Error()) {
							t.Fatalf("%s: definition %d scope %+v: error mismatch: legacy=%v planner=%v\n%+v", mode.name, i, scope, wantErr, gotErr, d)
						}
						if wantErr != nil {
							continue
						}
						if got.Plan == nil || got.DataAsOf == nil {
							t.Fatalf("%s: definition %d: missing plan/data_as_of", mode.name, i)
						}
						switch got.Plan.Engine {
						case reportEnginePlanner:
							planned++
							if got.Plan.Precision != reporting.PrecisionApproximate {
								t.Fatalf("planner precision %q", got.Plan.Precision)
							}
							for _, p := range got.Plan.Periods {
								if p.CubeHours > 0 && p.RawRows > 0 {
									mixed++
									break
								}
							}
						default:
							raw++
							if got.Plan.Precision != reporting.PrecisionExact || got.Plan.Fallback == "" {
								t.Fatalf("raw plan %+v", got.Plan)
							}
						}
						if d.Precision == reporting.PrecisionExact {
							exact++
							if got.Plan.Engine != reportEngineRaw {
								t.Fatalf("exact precision ran on %s", got.Plan.Engine)
							}
						}
						label := mode.name + " definition " + itoa(i)
						checks += reportAlignPercentiles(t, label, want, got)
						if a, b := reportEquivalenceJSON(t, want), reportEquivalenceJSON(t, got); a != b {
							ca, cb := reportDiffContext(a, b)
							t.Fatalf("%s scope %+v: results differ (engine %s)\nlegacy:  …%s…\nplanner: …%s…\ndef: %+v", label, scope, got.Plan.Engine, ca, cb, d)
						}
					}
				}
				t.Logf("%s/%s: %d planner results (%d mixing cube and raw), %d raw-engine results (%d exact precision), %d percentile checks", name, mode.name, planned, mixed, raw, exact, checks)
				if planned < mode.minPlan || mixed < mode.minMixed || checks < mode.minChecks || exact == 0 {
					t.Fatalf("%s: coverage too thin: planned=%d mixed=%d checks=%d exact=%d", mode.name, planned, mixed, checks, exact)
				}
			}
		})
	}
}

func itoa(i int) string {
	b := []byte{}
	if i == 0 {
		return "0"
	}
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// The raw row cap applies to the planner's raw parts only.
func TestReportingPlannerRawCap(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	s := newTestStore(t)
	ctx := context.Background()
	seedReportEquivalence(t, s)
	d := reportDefinition()
	d.Period, d.Start, d.End, d.Timezone = "custom", "2026-01-10T05:30:00Z", "2026-02-14T17:00:00Z", "UTC"
	d.Compare = false
	old := reportMaxRows
	t.Cleanup(func() { reportMaxRows = old })
	reportMaxRows = 100
	// No cube: the raw engine reads ~900 rows and refuses.
	if _, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true}); err == nil || !strings.Contains(err.Error(), "source rows") {
		t.Fatalf("raw engine over cap: %v", err)
	}
	// Full cube: only the two ragged edges are raw.
	reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
	r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.Plan.Engine != reportEnginePlanner || r.SourceRows <= 100 || r.Plan.Periods[0].RawRows > 100 {
		t.Fatalf("planner: rows %d plan %+v", r.SourceRows, r.Plan.Periods)
	}
	est, err := s.EstimateRawRows(ctx, d, reporting.Scope{Admin: true}, time.Now())
	if err != nil || est.Engine != reportEnginePlanner || est.CurrentRaw > 100 || est.CubeHours == 0 {
		t.Fatalf("estimate %+v %v", est, err)
	}
	// Partial backfill leaves ten January days raw: over the cap again,
	// with the typed error.
	reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 25, 0, 0, 0, 0, time.UTC))
	_, err = s.QueryReport(ctx, d, reporting.Scope{Admin: true})
	if err == nil || !strings.Contains(err.Error(), "source rows") || !errors.Is(err, ErrReportTooLarge) {
		t.Fatalf("raw head over cap: %v", err)
	}
	if f := ClassifyReportError(err, false); f.Code != ReportCauseTooLarge {
		t.Fatalf("classified %+v", f)
	}
	est, err = s.EstimateRawRows(ctx, d, reporting.Scope{Admin: true}, time.Now())
	if err != nil || est.CurrentRaw <= 100 {
		t.Fatalf("estimate %+v %v", est, err)
	}
}

func TestReportingPrecisionValidation(t *testing.T) {
	d := reportDefinition()
	d.Period, d.Start, d.End = "custom", "2026-01-01T00:00:00Z", "2026-01-09T00:00:00Z"
	d.Precision = reporting.PrecisionExact
	if err := reporting.Validate(d); err == nil || !strings.Contains(err.Error(), "at most 7 days") {
		t.Fatalf("8-day exact: %v", err)
	}
	d.End = "2026-01-08T00:00:00Z"
	if err := reporting.Validate(d); err != nil {
		t.Fatal(err)
	}
	d.Precision = "fuzzy"
	if err := reporting.Validate(d); err == nil {
		t.Fatal("bad precision accepted")
	}
	d.Precision, d.Period, d.Start, d.End = reporting.PrecisionExact, "last_30_days", "", ""
	if err := reporting.Validate(d); err == nil {
		t.Fatal("30-day exact accepted")
	}
}

// Two warnings first raised at the same instant are ordered by request id,
// which the cube does not hold: the planner restores it from the raw log.
func TestReportingPlannerWarningTies(t *testing.T) {
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			at := time.Date(2026, 2, 3, 10, 15, 0, 0, time.UTC)
			base := func(id string) *UsageEvent {
				return &UsageEvent{ID: id, CreatedAt: at, UserID: "alice", TeamIDs: "team-1", GroupIDs: []string{"g"}, ModelID: "m", ModelName: "m",
					HTTPStatus: 200, ModelFamily: "f", ModelProvider: "p", ModelHosting: "h", CostStatus: "priced"}
			}
			// Index order would list classification (2) before status 0 (4);
			// id order says status 0 first.
			z, a := base("z-event"), base("a-event")
			z.ModelFamily = ""
			a.HTTPStatus = 0
			if err := s.InsertUsageEvents(ctx, []*UsageEvent{z, a}, false); err != nil {
				t.Fatal(err)
			}
			d := reportDefinition()
			d.Period, d.Start, d.End, d.Timezone, d.Compare = "custom", "2026-02-01T00:00:00Z", "2026-02-10T00:00:00Z", "UTC", false
			want, err := s.queryReportLegacy(ctx, d, reporting.Scope{Admin: true})
			if err != nil {
				t.Fatal(err)
			}
			reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
			got, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
			if err != nil {
				t.Fatal(err)
			}
			if got.Plan.Engine != reportEnginePlanner || got.Plan.Periods[0].RawRows != 0 {
				t.Fatalf("not served from the cube: %+v", got.Plan.Periods)
			}
			if strings.Join(got.Warnings, "|") != strings.Join(want.Warnings, "|") {
				t.Fatalf("warnings\nlegacy  %q\nplanner %q", want.Warnings, got.Warnings)
			}
		})
	}
}

// TestReportPlannerScalePostgres times reports before (raw engine, row cap
// lifted) and after (planner over the cube). Opt-in:
// JANUS_ROLLUP_TEST_DATABASE_URL plus JANUS_CUBE_SCALE_ROWS (e.g. 1200000).
func TestReportPlannerScalePostgres(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("JANUS_CUBE_SCALE_ROWS"))
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") == "" || n == 0 {
		t.Skip("set JANUS_ROLLUP_TEST_DATABASE_URL and JANUS_CUBE_SCALE_ROWS")
	}
	s := reportScaleStore(t)
	ctx := context.Background()
	now := cubeNow
	var have int64
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event`).Scan(&have)
	if have == 0 {
		seedCubeScale(t, s, n, now)
		start := time.Now()
		cubeRollAll(t, s, now, 24)
		_ = s.exec(ctx, `ANALYZE report_cube_hourly`)
		t.Logf("cube built in %v", time.Since(start).Round(time.Millisecond))
	}
	if os.Getenv("JANUS_PLAN_TRACE") != "" {
		reportPlannerTrace = func(q string, d time.Duration) {
			t.Logf("  %8v %.140s", d.Round(time.Millisecond), q)
		}
		t.Cleanup(func() { reportPlannerTrace = nil })
	}
	from, to := now.Add(-45*24*time.Hour).Add(17*time.Minute), now.Add(-15*24*time.Hour)
	week := now.Add(-10 * 24 * time.Hour).Truncate(time.Hour)
	base := func() reporting.Definition {
		return reporting.Definition{Version: 1, Template: "usage", Scope: "organization", Period: "custom",
			Start: from.Format(time.RFC3339), End: to.Format(time.RFC3339), Timezone: "UTC", GroupMode: "historical",
			Dimensions: []string{"model"}, Metrics: []string{"requests", "tokens_in", "cost_usd", "errors", "active_users", "latency_p95_ms"}}
	}
	cases := []struct {
		name string
		def  func() reporting.Definition
	}{
		{"30d unfiltered", base},
		{"30d compare", func() reporting.Definition { d := base(); d.Compare = true; return d }},
		{"30d team filter", func() reporting.Definition {
			d := base()
			d.Filters = map[string][]string{"team": {"team-3"}}
			return d
		}},
		{"30d day x model", func() reporting.Definition { d := base(); d.Dimensions = []string{"day", "model"}; return d }},
		{"30d day x model Asia/Kolkata", func() reporting.Definition {
			d := base()
			d.Dimensions, d.Timezone = []string{"day", "model"}, "Asia/Kolkata"
			return d
		}},
		{"7d exact", func() reporting.Definition {
			d := base()
			d.Start, d.End, d.Precision = week.Format(time.RFC3339), week.Add(7*24*time.Hour).Format(time.RFC3339), reporting.PrecisionExact
			return d
		}},
		{"7d approximate", func() reporting.Definition {
			d := base()
			d.Start, d.End = week.Format(time.RFC3339), week.Add(7*24*time.Hour).Format(time.RFC3339)
			return d
		}},
	}
	old := reportMaxRows
	t.Cleanup(func() { reportMaxRows = old })
	scope := reporting.Scope{Admin: true}
	for _, c := range cases {
		d := c.def()
		reportMaxRows = 5000000
		start := time.Now()
		var before *reporting.Result
		var err error
		var legacy time.Duration
		if os.Getenv("JANUS_PLAN_SKIP_LEGACY") == "" {
			if before, err = s.queryReportLegacy(ctx, d, scope); err != nil {
				t.Fatal(err)
			}
			legacy = time.Since(start)
		}
		reportMaxRows = old
		var after *reporting.Result
		var best time.Duration
		for i := 0; i < 3; i++ {
			start = time.Now()
			if after, err = s.QueryReport(ctx, d, scope); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if el := time.Since(start); i == 0 || el < best {
				best = el
			}
		}
		if before == nil {
			p := after.Plan.Periods[0]
			t.Logf("%-30s %8d requests: after (%s) %8v [cube %d h / %d rows, raw %d / %d rows]", c.name, after.SourceRows, after.Plan.Engine, best.Round(time.Millisecond), p.CubeHours, p.CubeRows, p.RawRanges, p.RawRows)
			continue
		}
		if after.SourceRows != before.SourceRows {
			t.Fatalf("%s: rows %d vs %d", c.name, after.SourceRows, before.SourceRows)
		}
		reportAlignPercentiles(t, c.name, before, after)
		if a, b := reportEquivalenceJSON(t, before), reportEquivalenceJSON(t, after); a != b {
			ca, cb := reportDiffContext(a, b)
			t.Fatalf("%s differs\nlegacy:  …%s…\nplanner: …%s…", c.name, ca, cb)
		}
		p := after.Plan.Periods[0]
		t.Logf("%-30s %8d requests: before (raw engine) %8v  after (%s, %s) %8v  [cube %d h / %d rows, raw %d ranges / %d rows]",
			c.name, after.SourceRows, legacy.Round(time.Millisecond), after.Plan.Engine, after.Plan.Precision, best.Round(time.Millisecond),
			p.CubeHours, p.CubeRows, p.RawRanges, p.RawRows)
	}
}

// reportScaleStore is newRollupStore, or with JANUS_PLAN_SCALE_SCHEMA a
// kept schema (seeded once) for repeated timing runs.
func reportScaleStore(t *testing.T) *Store {
	t.Helper()
	schema := os.Getenv("JANUS_PLAN_SCALE_SCHEMA")
	if schema == "" {
		return newRollupStore(t)
	}
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	if _, err := admin.Exec(`CREATE SCHEMA IF NOT EXISTS ` + schema); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	s, err := Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
