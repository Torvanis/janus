package store

import (
	"context"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// runChunked plans, executes (in a shuffled order, some chunks twice) and
// merges a run as the queue worker would.
func runChunked(t *testing.T, s *Store, d reporting.Definition, scope reporting.Scope, now time.Time, opt ReportPlanOptions, rng *rand.Rand) (*reporting.Result, ReportRunPlan, error) {
	t.Helper()
	ctx := context.Background()
	plan, err := s.PlanReportRun(ctx, d, scope, now, opt)
	if err != nil {
		return nil, plan, err
	}
	partials := make([]json.RawMessage, len(plan.Chunks))
	order := rng.Perm(len(plan.Chunks))
	for _, i := range order {
		c := plan.Chunks[i]
		if c.Seq != i {
			t.Fatalf("chunk %d has seq %d", i, c.Seq)
		}
		p, _, err := s.ExecuteReportChunk(ctx, d, scope, c)
		if err != nil {
			return nil, plan, err
		}
		if rng.Intn(4) == 0 {
			// A retried chunk returns the same partial.
			again, _, err := s.ExecuteReportChunk(ctx, d, scope, c)
			if err != nil {
				t.Fatal(err)
			}
			if string(again) != string(p) {
				t.Fatalf("chunk %d is not idempotent", i)
			}
		}
		partials[i] = p
	}
	r, err := s.MergeReportChunks(ctx, d, scope, partials)
	return r, plan, err
}

func reportExactJSON(t *testing.T, r *reporting.Result) string {
	t.Helper()
	c := *r
	c.GeneratedAt = time.Time{}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestReportChunkedEquivalence: a chunked run returns exactly what one
// QueryReport call at the plan time returns (GeneratedAt aside), for a
// representative subset of the equivalence definitions (compare, groupings,
// team/group filters, calendar zones, every section family, exact
// precision, warnings), with the cube fully backfilled and partially
// backfilled (raw heads and tails).
func TestReportChunkedEquivalence(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			domain := reportEquivalenceDomain(t, s)
			defs := reportEquivalenceDefinitions(domain)
			scopes := []reporting.Scope{{Admin: true}, {UserID: "alice"}, {TeamIDs: []string{"team-1"}}, {UserID: "bob", HideCosts: true}}
			now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
			windows := []time.Duration{5 * 24 * time.Hour, 7 * 24 * time.Hour, 31 * time.Hour}
			rng := rand.New(rand.NewSource(7))
			for _, mode := range []struct {
				name     string
				wm, low  time.Time
				minMixed int
			}{
				{"full", time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{}, 0},
				{"partial", time.Date(2026, 2, 20, 7, 30, 0, 0, time.UTC), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC), 1},
			} {
				reportCubeBuild(t, s, mode.wm, mode.low)
				checked, chunks, mixed, rawEngine, compare, warned := 0, 0, 0, 0, 0, 0
				for i, d := range defs {
					if d.Period != "custom" {
						continue
					}
					pick := i%9 == 0 || (len(d.Sections) > 0 && i%2 == 0) || d.Precision == reporting.PrecisionExact
					if !pick {
						continue
					}
					scope := scopes[(i/5)%len(scopes)]
					opt := ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: []int{6, 12, 25}[i%3], MaxWindow: windows[(i/3)%len(windows)]}
					began := time.Now()
					want, wantErr := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
					got, plan, gotErr := runChunked(t, s, d, scope, now, opt, rng)
					if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && wantErr.Error() != gotErr.Error()) {
						t.Fatalf("%s def %d: error mismatch: query=%v chunked=%v\n%+v", mode.name, i, wantErr, gotErr, d)
					}
					if wantErr != nil {
						continue
					}
					if a, b := reportExactJSON(t, want), reportExactJSON(t, got); a != b {
						ca, cb := reportDiffContext(a, b)
						t.Fatalf("%s def %d scope %+v (%d chunks): results differ\nquery:   …%s…\nchunked: …%s…\n%+v", mode.name, i, scope, len(plan.Chunks), ca, cb, d)
					}
					// And the public QueryReport (its own clock).
					pub, err := s.QueryReport(ctx, d, scope)
					if err != nil {
						t.Fatal(err)
					}
					pub.DataCutoff = got.DataCutoff
					if a, b := reportExactJSON(t, pub), reportExactJSON(t, got); a != b {
						t.Fatalf("%s def %d: QueryReport differs", mode.name, i)
					}
					checked++
					if testing.Verbose() {
						t.Logf("def %d: %d chunks, %v", i, len(plan.Chunks), time.Since(began).Round(time.Millisecond))
					}
					chunks += len(plan.Chunks)
					if plan.Engine == reportEngineRaw {
						rawEngine++
					}
					if d.Compare {
						compare++
					}
					if len(got.Warnings) > 0 {
						warned++
					}
					for _, p := range got.Plan.Periods {
						if p.CubeHours > 0 && p.RawRows > 0 {
							mixed++
							break
						}
					}
				}
				// Groups caps: the Other row is built from the merged
				// answers' aggregates, so a chunked run caps exactly as
				// QueryReport does (main and "*", team and day groupings).
				topChecked, topOther := 0, 0
				for j, d := range reportChunkedTopNDefinitions() {
					scope := scopes[j%2] // admin and alice: both have several groups
					opt := ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: []int{6, 12, 25}[j%3], MaxWindow: windows[j%len(windows)]}
					want, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
					if err != nil {
						t.Fatalf("%s top_n def %d: %v", mode.name, j, err)
					}
					got, plan, err := runChunked(t, s, d, scope, now, opt, rng)
					if err != nil {
						t.Fatalf("%s top_n def %d: chunked: %v", mode.name, j, err)
					}
					if a, b := reportExactJSON(t, want), reportExactJSON(t, got); a != b {
						ca, cb := reportDiffContext(a, b)
						t.Fatalf("%s top_n def %d (%d chunks): results differ\nquery:   …%s…\nchunked: …%s…\n%+v", mode.name, j, len(plan.Chunks), ca, cb, d)
					}
					if plan.Engine == reportEnginePlanner && len(plan.Chunks) < 2 {
						t.Fatalf("%s top_n def %d: %d chunks", mode.name, j, len(plan.Chunks))
					}
					others := 0
					for _, tb := range got.Tables() {
						for _, row := range tb.Rows {
							if row.Other {
								others++
							}
						}
					}
					if others == 0 {
						t.Fatalf("%s top_n def %d: no Other row\n%+v", mode.name, j, d)
					}
					topChecked++
					topOther += others
				}
				t.Logf("%s/%s: %d top_n runs, %d Other rows", name, mode.name, topChecked, topOther)
				// Per-row comparison: the baseline period's grouped
				// answers merge across its chunks exactly like the current
				// period's (every baseline kind, calendar shifts, Other).
				cmpChecked, cmpRows := 0, 0
				for j, d := range reportRowCompareDefinitions() {
					scope := scopes[j%len(scopes)]
					opt := ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: []int{6, 12, 25}[j%3], MaxWindow: windows[j%len(windows)]}
					want, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
					if err != nil {
						t.Fatalf("%s compare def %d: %v", mode.name, j, err)
					}
					got, plan, err := runChunked(t, s, d, scope, now, opt, rng)
					if err != nil {
						t.Fatalf("%s compare def %d: chunked: %v", mode.name, j, err)
					}
					if a, b := reportExactJSON(t, want), reportExactJSON(t, got); a != b {
						ca, cb := reportDiffContext(a, b)
						t.Fatalf("%s compare def %d (%d chunks): results differ\nquery:   …%s…\nchunked: …%s…\n%+v", mode.name, j, len(plan.Chunks), ca, cb, d)
					}
					previous := 0
					for _, c := range plan.Chunks {
						if ReportChunkPeriod(c.Period) == "previous" {
							previous++
						}
					}
					if plan.Engine == reportEnginePlanner && previous < 2 {
						t.Fatalf("%s compare def %d: %d baseline chunks", mode.name, j, previous)
					}
					for _, tb := range got.Tables() {
						for _, row := range tb.Rows {
							if row.Values[d.Metrics[0]+reporting.SuffixPrevious] != nil {
								cmpRows++
							}
						}
					}
					cmpChecked++
				}
				t.Logf("%s/%s: %d compared runs, %d rows with baseline values", name, mode.name, cmpChecked, cmpRows)
				if cmpRows < 100 {
					t.Fatalf("comparison coverage too thin")
				}
				t.Logf("%s/%s: %d runs, %d chunks, %d mixed cube+raw, %d raw engine, %d compare, %d with warnings", name, mode.name, checked, chunks, mixed, rawEngine, compare, warned)
				if checked < 20 || chunks < checked*4 || mixed < mode.minMixed || rawEngine == 0 || compare == 0 || warned == 0 {
					t.Fatalf("coverage too thin")
				}
			}
		})
	}
}

// Answers larger than the per-chunk limit are dropped from the partial and
// asked once over the whole period at merge; the result is unchanged.
func TestReportChunkedOverflowFallback(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	s := newTestStore(t)
	ctx := context.Background()
	seedReportEquivalence(t, s)
	reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
	d := reportDefinition()
	d.Period, d.Start, d.End, d.Timezone, d.Compare = "custom", "2026-01-10T05:30:00Z", "2026-02-14T17:00:00Z", "Asia/Kolkata", true
	d.Dimensions = []string{"user", "day"}
	d.Metrics = []string{"requests", "active_users", "cost_usd", "latency_p95_ms"}
	d.Sections = []string{"executive", "usage", "adoption", "quotas"}
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	want, err := s.queryReportAt(ctx, d, reporting.Scope{Admin: true}, reportRunOpts{now: now})
	if err != nil {
		t.Fatal(err)
	}
	old := reportChunkAnswerLimit
	t.Cleanup(func() { reportChunkAnswerLimit = old })
	reportChunkAnswerLimit = 3
	plan, err := s.PlanReportRun(ctx, d, reporting.Scope{Admin: true}, now, ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 100, MaxWindow: 5 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	partials := []json.RawMessage{}
	overflow := 0
	for _, c := range plan.Chunks {
		p, _, err := s.ExecuteReportChunk(ctx, d, reporting.Scope{Admin: true}, c)
		if err != nil {
			t.Fatal(err)
		}
		overflow += strings.Count(string(p), `"overflow":true`)
		partials = append(partials, p)
	}
	if overflow == 0 {
		t.Fatal("no answer overflowed")
	}
	got, err := s.MergeReportChunks(ctx, d, reporting.Scope{Admin: true}, partials)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := reportExactJSON(t, want), reportExactJSON(t, got); a != b {
		ca, cb := reportDiffContext(a, b)
		t.Fatalf("differs\nquery:   …%s…\nchunked: …%s…", ca, cb)
	}
}

// The plan freezes the clock and the cube coverage: chunks executed after
// the cube advanced still merge into the plan-time answer, and a chunk
// planned by another executor is refused.
func TestReportChunkedFrozenPlan(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	s := newTestStore(t)
	ctx := context.Background()
	seedReportEquivalence(t, s)
	reportCubeBuild(t, s, time.Date(2026, 2, 20, 7, 30, 0, 0, time.UTC), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC))
	d := reportDefinition()
	d.Period, d.Start, d.End, d.Timezone, d.Compare = "custom", "2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z", "UTC", true
	scope := reporting.Scope{Admin: true}
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	want, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.PlanReportRun(ctx, d, scope, now, ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxWindow: 48 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Engine != reportEnginePlanner || len(plan.Chunks) < 10 || plan.EstimatedSeconds <= 0 || !plan.DataAsOf.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("plan %+v", plan)
	}
	var partials []json.RawMessage
	for i, c := range plan.Chunks {
		if i == len(plan.Chunks)/2 {
			// The roller catches up mid-run.
			reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
		}
		p, _, err := s.ExecuteReportChunk(ctx, d, scope, c)
		if err != nil {
			t.Fatal(err)
		}
		partials = append(partials, p)
	}
	got, err := s.MergeReportChunks(ctx, d, scope, partials)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := reportExactJSON(t, want), reportExactJSON(t, got); a != b {
		ca, cb := reportDiffContext(a, b)
		t.Fatalf("differs\nquery:   …%s…\nchunked: …%s…", ca, cb)
	}
	if _, _, err := s.ExecuteReportChunk(ctx, d, scope, ReportChunk{Period: "current", Start: plan.Chunks[0].Start, End: plan.Chunks[0].End}); err == nil {
		t.Fatal("foreign chunk accepted")
	}
}
func TestReportChunkRetryAfterTableRewrite(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			// Partially backfilled: chunks mix cube hours and raw edges.
			reportCubeBuild(t, s, time.Date(2026, 2, 20, 7, 30, 0, 0, time.UTC), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC))
			now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
			scope := reporting.Scope{Admin: true}
			type run struct {
				d        reporting.Definition
				plan     ReportRunPlan
				partials []json.RawMessage
				want     string
			}
			var runs []run
			for j, d := range reportEquivalenceDefinitions(reportEquivalenceDomain(t, s)) {
				if len(runs) == 8 {
					break
				}
				plan, err := s.PlanReportRun(ctx, d, scope, now, ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 12, MaxWindow: 5 * 24 * time.Hour})
				if err != nil {
					// The equivalence matrix includes definitions that are refused on purpose.
					continue
				}
				if plan.Engine != reportEnginePlanner {
					continue
				}
				r := run{d: d, plan: plan}
				for _, c := range plan.Chunks {
					if n := ReportChunkPeriod(c.Period); n != "current" && n != "previous" && n != "all" {
						t.Fatalf("def %d: chunk period %q", j, n)
					}
					p, _, err := s.ExecuteReportChunk(ctx, d, scope, c)
					if err != nil {
						t.Fatalf("def %d: %v", j, err)
					}
					r.partials = append(r.partials, p)
				}
				got, err := s.MergeReportChunks(ctx, d, scope, r.partials)
				if err != nil {
					t.Fatal(err)
				}
				r.want = reportExactJSON(t, got)
				runs = append(runs, r)
			}
			if len(runs) < 3 {
				t.Fatalf("%d planner runs", len(runs))
			}
			// Same rows, reverse physical order.
			for _, tb := range []string{"usage_event", "report_cube_hourly"} {
				for _, q := range []string{
					`CREATE TABLE chunk_rewrite AS SELECT * FROM ` + tb,
					`DELETE FROM ` + tb,
					`INSERT INTO ` + tb + ` SELECT * FROM chunk_rewrite ORDER BY 1 DESC`,
					`DROP TABLE chunk_rewrite`,
				} {
					if err := s.exec(ctx, q); err != nil {
						t.Fatalf("%s: %v", q, err)
					}
				}
				if s.dialect == DialectPostgres {
					if err := s.exec(ctx, `ANALYZE `+tb); err != nil {
						t.Fatal(err)
					}
				}
			}
			chunks := 0
			for j, r := range runs {
				var again []json.RawMessage
				for i, c := range r.plan.Chunks {
					p, _, err := s.ExecuteReportChunk(ctx, r.d, scope, c)
					if err != nil {
						t.Fatal(err)
					}
					if string(p) != string(r.partials[i]) {
						t.Fatalf("def %d chunk %d is not idempotent", j, i)
					}
					again = append(again, p)
					chunks++
				}
				got, err := s.MergeReportChunks(ctx, r.d, scope, again)
				if err != nil {
					t.Fatal(err)
				}
				if reportExactJSON(t, got) != r.want {
					t.Fatalf("def %d: merged result changed", j)
				}
			}
			t.Logf("%s: %d runs, %d chunks re-executed after the rewrite", name, len(runs), chunks)
		})
	}
}

// reportChunkedTopNDefinitions are groups-capped definitions for the chunked
// equivalence matrix: main and "*" caps, team (overlapping) and day
// (calendar) groupings, distinct users and percentiles in the Other row,
// compare, current group mode and exact precision.
func reportChunkedTopNDefinitions() []reporting.Definition {
	metrics := []string{"requests", "cost_usd", "tokens_in", "active_users", "success_rate", "latency_p95_ms"}
	base := func(start, end, tz string) reporting.Definition {
		return reporting.Definition{Version: 1, Scope: "organization", Period: "custom", Start: start, End: end, Timezone: tz, GroupMode: "historical", Metrics: metrics}
	}
	out := []reporting.Definition{}
	d := base("2026-01-10T05:30:00Z", "2026-02-14T17:00:00Z", "Asia/Kolkata")
	d.Dimensions, d.TopN, d.TopNMetric, d.Compare = []string{"team"}, map[string]int{reporting.MainTable: 1}, "active_users", true
	out = append(out, d)
	d = base("2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z", "America/New_York")
	d.Dimensions, d.TopN, d.TopNMetric, d.GroupMode = []string{"day"}, map[string]int{reporting.MainTable: 4}, "cost_usd", "current"
	d.Sections = []string{"executive"}
	out = append(out, d)
	d = base("2026-01-10T05:30:00Z", "2026-03-14T17:00:00Z", "UTC")
	d.Dimensions, d.TopN, d.TopNMetric, d.Compare = []string{"team", "day"}, map[string]int{"*": 3}, "requests", true
	d.Sections = []string{"executive", "usage", "adoption"}
	out = append(out, d)
	d = base("2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z", "UTC")
	d.Dimensions, d.TopN, d.Sections = []string{"model"}, map[string]int{"*": 1, reporting.MainTable: 2, "executive_users": 1}, []string{"executive", "usage"}
	out = append(out, d)
	d = base("2026-02-03T05:30:00Z", "2026-02-09T17:00:00Z", "UTC")
	d.Dimensions, d.TopN, d.Precision = []string{"user", "day"}, map[string]int{"*": 2}, reporting.PrecisionExact
	out = append(out, d)
	return out
}
