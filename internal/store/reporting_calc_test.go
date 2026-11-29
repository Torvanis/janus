package store

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// TestReportCalculatedColumns: every engine (raw, planner) adds the
// calculated columns after aggregation, each value is the formula over the
// row's own (and the totals') values, division by zero is null, and a
// cost formula is withheld when costs are hidden. The engine matrices
// (TestReportRowCompareEngines, TestReportChunkedEquivalence) compare the
// same definitions across raw, planner and chunked runs byte for byte.
func TestReportCalculatedColumns(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) { reportCalculatedColumnsOn(t, s) })
	}
}

func reportCalculatedColumnsOn(t *testing.T, s *Store) {
	ctx := context.Background()
	seedReportEquivalence(t, s)
	d := reportRowCompareDefinitions()[0] // team, compared, calculated
	calcs := map[string]*reporting.CalcExpr{}
	for _, f := range d.Calculated {
		e, err := reporting.ParseCalc(f.Expression, nil)
		if err != nil {
			t.Fatal(err)
		}
		calcs[f.Key] = e
	}
	check := func(label string, r *reporting.Result) {
		t.Helper()
		cols := map[string]string{}
		for _, c := range r.Columns {
			cols[c.Key] = c.Unit
		}
		if cols["calc_cost_per_request"] != "USD" || cols["calc_error_pct"] != "percent" || cols["calc_ok"] != "ratio" || cols["calc_ok_change"] != "ratio" {
			t.Fatalf("%s: calculated columns %v", label, cols)
		}
		rows := 0
		for _, row := range r.Rows {
			for k, e := range calcs {
				want, got := e.Eval(row.Values), row.Values[k]
				if (want == nil) != (got == nil) || (want != nil && math.Abs(*want-*got) > 1e-12) {
					t.Fatalf("%s row %v %s: %v, want %v", label, row.Dimensions, k, got, want)
				}
				if got != nil {
					rows++
				}
			}
		}
		if rows == 0 {
			t.Fatalf("%s: no calculated values", label)
		}
		for k, e := range calcs {
			if want, got := e.Eval(r.Totals), r.Totals[k]; want == nil || got == nil || *want != *got {
				t.Fatalf("%s total %s: %v, want %v", label, k, got, want)
			}
			if want, got := e.Eval(r.PreviousTotals), r.PreviousTotals[k]; (want == nil) != (got == nil) || (want != nil && *want != *got) {
				t.Fatalf("%s previous total %s: %v, want %v", label, k, got, want)
			}
		}
	}
	reportCubeReset(t, s)
	raw, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if raw.Plan.Engine != reportEngineRaw {
		t.Fatalf("engine %s", raw.Plan.Engine)
	}
	check("raw", raw)
	reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
	planned, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if planned.Plan.Engine != reportEnginePlanner {
		t.Fatalf("engine %s", planned.Plan.Engine)
	}
	check("planner", planned)
	// Division by zero: a group with no requests has no cost per request.
	zero := d
	zero.Calculated = []reporting.CalculatedField{{Key: "calc_z", Label: "Zero", Expression: "requests / (errors - errors)", Unit: "number"}}
	z, err := s.QueryReport(ctx, zero, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range z.Rows {
		if v, ok := row.Values["calc_z"]; !ok || v != nil {
			t.Fatalf("division by zero: %v", v)
		}
	}
	// Hidden costs: the cost formula is withheld, the others stay.
	hidden, err := s.QueryReport(ctx, d, reporting.Scope{UserID: "bob", HideCosts: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range hidden.Columns {
		if c.Key == "calc_cost_per_request" {
			t.Fatal("cost formula shown with costs hidden")
		}
	}
	if _, ok := hidden.Totals["calc_error_pct"]; !ok {
		t.Fatal("non-cost formula withheld with costs hidden")
	}
}
