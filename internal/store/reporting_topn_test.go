package store

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// TestReportTopNOtherExact proves the groups cap on both engines (raw: no
// cube; planner: cube fully built) and both dialects: the kept rows are the
// N largest of the uncapped table, the Other row's additive metrics are the
// exact sums of the replaced rows, and its distinct users and rates equal a
// report filtered to exactly the replaced groups.
func TestReportTopNOtherExact(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			for _, engine := range []string{reportEngineRaw, reportEnginePlanner} {
				if engine == reportEngineRaw {
					reportCubeReset(t, s)
				} else {
					reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
				}
				for _, dim := range []string{"model", "team", "day"} {
					base := reporting.Definition{Version: 1, Scope: "organization", Period: "custom", Start: "2026-01-10T05:30:00Z", End: "2026-03-14T17:00:00Z", Timezone: "UTC", GroupMode: "historical",
						Dimensions: []string{dim}, Metrics: []string{"requests", "cost_usd", "tokens_in", "active_users", "success_rate", "latency_p95_ms"}, Sections: []string{"executive"}}
					full, err := s.QueryReport(ctx, base, reporting.Scope{Admin: true})
					if err != nil {
						t.Fatal(err)
					}
					if full.Plan.Engine != engine {
						t.Fatalf("%s/%s ran on %s", engine, dim, full.Plan.Engine)
					}
					for _, row := range full.Rows {
						if row.Other {
							t.Fatal("Other row without top_n")
						}
					}
					const n = 3
					capped := base
					capped.TopN = map[string]int{reporting.MainTable: n, "executive_users": 1}
					capped.TopNMetric = "requests"
					got, err := s.QueryReport(ctx, capped, reporting.Scope{Admin: true})
					if err != nil {
						t.Fatal(err)
					}
					if len(full.Rows) <= n {
						t.Fatalf("%s: fixture has only %d groups", dim, len(full.Rows))
					}
					if len(got.Rows) != n+1 || !got.Rows[n].Other || got.RowsTopN == nil || got.RowsTopN.Groups != len(full.Rows) || got.RowsTopN.OtherGroups != len(full.Rows)-n {
						t.Fatalf("%s/%s: capped rows %d info %+v", engine, dim, len(got.Rows), got.RowsTopN)
					}
					if !strings.Contains(strings.Join(got.Warnings, "\n"), "Showing the top 3 of") {
						t.Fatalf("Other produced silently: %v", got.Warnings)
					}
					top, rest := reportRankTop(full.Rows, n, "requests")
					for i, idx := range top {
						if reportDimKey(got.Rows[i], dim) != reportDimKey(full.Rows[idx], dim) || *got.Rows[i].Values["requests"] != *full.Rows[idx].Values["requests"] {
							t.Fatalf("%s/%s: top row %d differs", engine, dim, i)
						}
						if i > 0 && *got.Rows[i].Values["requests"] > *got.Rows[i-1].Values["requests"] {
							t.Fatal("top rows not descending")
						}
					}
					other := got.Rows[n]
					if other.Dimensions[dim] != reporting.OtherValue || other.Dimensions[dim+"_label"] != "" && other.Dimensions[dim+"_label"] != "Other" {
						t.Fatalf("other dims %+v", other.Dimensions)
					}
					var reqs, tokens float64
					var nano int64
					tail := []string{}
					for _, idx := range rest {
						r := full.Rows[idx]
						reqs += *r.Values["requests"]
						tokens += *r.Values["tokens_in"]
						nano += int64(math.Round(*r.Values["cost_usd"] * 1e9))
						tail = append(tail, r.Dimensions[dim])
					}
					if *other.Values["requests"] != reqs || *other.Values["tokens_in"] != tokens || int64(math.Round(*other.Values["cost_usd"]*1e9)) != nano {
						t.Fatalf("%s/%s: Other sums requests %v/%v tokens %v/%v cost %v/%v", engine, dim, *other.Values["requests"], reqs, *other.Values["tokens_in"], tokens, *other.Values["cost_usd"], float64(nano)/1e9)
					}
					// Non-overlapping dimension: Other equals a report over
					// exactly the replaced groups (distinct users, rates).
					if dim == "model" {
						f := base
						f.Dimensions = nil
						f.Sections = nil
						f.Filters = map[string][]string{dim: tail}
						want, err := s.QueryReport(ctx, f, reporting.Scope{Admin: true})
						if err != nil {
							t.Fatal(err)
						}
						for _, m := range []string{"requests", "active_users", "success_rate", "tokens_in"} {
							a, b := want.Totals[m], other.Values[m]
							if (a == nil) != (b == nil) || (a != nil && math.Abs(*a-*b) > 1e-12) {
								t.Fatalf("%s: Other %s = %v, filtered report %v", engine, m, b, a)
							}
						}
					}
					var users *reporting.Section
					for i := range got.Sections {
						if got.Sections[i].ID == "executive_users" {
							users = &got.Sections[i]
						}
					}
					if users == nil || users.TopN == nil || users.TopN.N != 1 || len(users.Rows) != 2 || !users.Rows[1].Other || !strings.Contains(strings.Join(users.Notes, " "), "Other") {
						t.Fatalf("section cap: %+v", users)
					}
				}
			}
		})
	}
}

func reportDimKey(r reporting.Row, dim string) string { return r.Dimensions[dim] }

func TestReportTopNValidation(t *testing.T) {
	d := reporting.GetCatalog().Templates[0]
	for _, bad := range []map[string]int{{"main": 0}, {"main": reporting.TopNMax + 1}, {"Main": 3}, {"a*": 3}, {"": 2}} {
		d.TopN = bad
		if reporting.Validate(d) == nil {
			t.Fatalf("accepted top_n %v", bad)
		}
	}
	d.TopN = map[string]int{"main": 5, "*": 10, "executive_users": 3}
	if err := reporting.Validate(d); err != nil {
		t.Fatal(err)
	}
	d.TopNMetric = "nope"
	if reporting.Validate(d) == nil {
		t.Fatal("accepted unknown top_n_metric")
	}
	if n, m := reporting.TopNFor(reporting.Definition{TopN: map[string]int{"*": 4}, TopNMetric: "cost_usd"}, "x", []string{"requests", "cost_usd"}); n != 4 || m != "cost_usd" {
		t.Fatal(n, m)
	}
	if n, m := reporting.TopNFor(reporting.Definition{TopN: map[string]int{"*": 4}, TopNMetric: "errors"}, "x", []string{"requests"}); n != 4 || m != "requests" {
		t.Fatal(n, m)
	}
}
