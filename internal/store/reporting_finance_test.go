package store

import (
	"context"
	"encoding/json"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// reportFinanceJSON is the result without engine metadata (plan, data as
// of, generation time): what must be identical across engines.
func reportFinanceJSON(t *testing.T, r *reporting.Result) string {
	t.Helper()
	c := *r
	c.GeneratedAt, c.DataCutoff, c.DataAsOf, c.Plan = time.Time{}, time.Time{}, nil, nil
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func reportFinanceDefinitions() []reporting.Definition {
	base := func(template string) reporting.Definition {
		for _, d := range reporting.GetCatalog().Templates {
			if d.Template == template {
				d.Scope = "organization"
				return d
			}
		}
		panic(template)
	}
	out := []reporting.Definition{}
	// Forecast: month to date (named and frozen), a DST zone, a short
	// trend, a filter (budgets unavailable), a quarter and a closed month.
	f := base("forecast")
	out = append(out, f)
	frozen := f
	frozen.Period, frozen.SourcePeriod, frozen.Start, frozen.End = "custom", "this_month", "2026-03-01T00:00:00Z", "2026-03-15T10:00:00Z"
	out = append(out, frozen)
	ny := f
	ny.Timezone = "America/New_York"
	ny.Finance = &reporting.FinanceOptions{TrendDays: 3, AtRiskPercent: 80}
	out = append(out, ny)
	filtered := f
	filtered.Filters = map[string][]string{"modality": {"chat"}}
	out = append(out, filtered)
	quarter := f
	quarter.Period = "this_quarter"
	quarter.Sections = []string{"forecast", "chargeback"}
	out = append(out, quarter)
	closed := f
	closed.Period = "previous_month"
	out = append(out, closed)
	// Chargeback: every allocation, line items on and off, the
	// unallocated bucket shown and hidden, a DST zone.
	for i, alloc := range []string{"cost_center", "project", "team"} {
		for j, line := range []string{"model", "none", "user"} {
			c := base("chargeback")
			c.Dimensions = []string{alloc}
			c.Finance = &reporting.FinanceOptions{AllocateBy: alloc, LineItems: line, HideUnallocated: (i+j)%2 == 1, BillTo: "Finance", Note: "Pay within 30 days."}
			if j == 2 {
				c.Timezone = "America/New_York"
			}
			out = append(out, c)
		}
	}
	return out
}

func seedReportFinance(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for _, b := range []ReportBudget{
		{Name: "Org March", OwnerUserID: "admin", Scope: "organization", AmountNano: 900e9, Start: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{Name: "Team one March", OwnerUserID: "admin", Scope: "team", SubjectID: "team-1", AmountNano: 5e7, Start: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{Name: "Alice March", OwnerUserID: "admin", Scope: "user", SubjectID: "alice", AmountNano: 5000e9, Start: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{Name: "Started early", OwnerUserID: "admin", Scope: "organization", AmountNano: 10e9, Start: time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)},
	} {
		b := b
		if err := s.SaveReportBudget(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []Quota{
		{SubjectType: "team", SubjectID: "team-2", Metric: MetricCostUSD, Limit: 2e9, Window: WindowMonthly, BreachBehavior: "block"},
		{SubjectType: "user", SubjectID: "alice", Metric: MetricCostUSD, Limit: 1e9, Window: WindowDaily, BreachBehavior: "block"},
		{SubjectType: "user", SubjectID: "bob", Metric: MetricCostUSD, Limit: 1e9, Window: WindowRolling7, BreachBehavior: "block"},
		{SubjectType: "user", SubjectID: "bob", Metric: "requests", Limit: 10, Window: WindowMonthly, BreachBehavior: "block"},
	} {
		q := q
		if err := s.CreateQuota(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
}

// TestReportFinanceEngines: the finance sections are identical from the raw
// engine (no cube), the planner (cube fully and partially backfilled) and
// the chunked executor, for every scope, including cost-hidden.
func TestReportFinanceEngines(t *testing.T) {
	if raceEnabled {
		t.Skip("pure query comparison; the SQLite engine is ~35x slower under -race")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			seedReportFinance(t, s)
			now := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)
			defs := reportFinanceDefinitions()
			scopes := []reporting.Scope{{Admin: true}, {UserID: "alice"}, {TeamIDs: []string{"team-1"}}, {UserID: "bob", HideCosts: true}}
			want := map[string]string{}
			key := func(i, j int) string { return itoa(i) + "/" + itoa(j) }
			rng := rand.New(rand.NewSource(3))
			engines := map[string]int{}
			for _, mode := range []struct {
				name    string
				wm, low time.Time
			}{
				{"raw", time.Time{}, time.Time{}},
				{"full", time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{}},
				{"partial", time.Date(2026, 3, 10, 7, 30, 0, 0, time.UTC), time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)},
			} {
				if mode.wm.IsZero() {
					reportCubeReset(t, s)
				} else {
					reportCubeBuild(t, s, mode.wm, mode.low)
				}
				for i, d := range defs {
					for j, scope := range scopes {
						got, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
						if err != nil {
							t.Fatalf("%s def %d scope %d: %v", mode.name, i, j, err)
						}
						engines[got.Plan.Engine]++
						text := reportFinanceJSON(t, got)
						if mode.name == "raw" {
							if got.Plan.Engine != reportEngineRaw {
								t.Fatalf("expected the raw engine, got %s", got.Plan.Engine)
							}
							want[key(i, j)] = text
							checkReportFinance(t, d, scope, got)
							continue
						}
						if a := want[key(i, j)]; a != text {
							ca, cb := reportDiffContext(a, text)
							t.Fatalf("%s def %d scope %+v: planner differs from raw\nraw:     …%s…\nplanner: …%s…", mode.name, i, scope, ca, cb)
						}
						if (i+j)%3 != 0 {
							continue
						}
						opt := ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 8, MaxWindow: 3 * 24 * time.Hour}
						chunked, _, err := runChunked(t, s, d, scope, now, opt, rng)
						if err != nil {
							t.Fatalf("%s def %d: chunked: %v", mode.name, i, err)
						}
						if a, b := want[key(i, j)], reportFinanceJSON(t, chunked); a != b {
							ca, cb := reportDiffContext(a, b)
							t.Fatalf("%s def %d scope %+v: chunked differs from raw\nraw:     …%s…\nchunked: …%s…", mode.name, i, scope, ca, cb)
						}
						engines["chunked"]++
					}
				}
			}
			t.Logf("%s: runs by engine %v", name, engines)
			if engines[reportEnginePlanner] == 0 || engines["chunked"] == 0 {
				t.Fatalf("coverage too thin: %v", engines)
			}
		})
	}
}

func reportFinanceSection(r *reporting.Result, id string) *reporting.Section {
	for i := range r.Sections {
		if r.Sections[i].ID == id {
			return &r.Sections[i]
		}
	}
	return nil
}

func reportFinanceNear(a, b float64) bool { return math.Abs(a-b) < 1e-6*math.Max(1, math.Abs(b)) }

// checkReportFinance checks the finance sections' arithmetic on the raw
// engine's result.
func checkReportFinance(t *testing.T, d reporting.Definition, scope reporting.Scope, r *reporting.Result) {
	t.Helper()
	if scope.HideCosts {
		for _, s := range r.Sections {
			if reporting.IsFinanceSection(s.ID) {
				t.Fatalf("finance section %s shown with costs hidden", s.ID)
			}
		}
		if !strings.Contains(strings.Join(r.Warnings, "|"), reporting.FinanceHiddenNote) {
			t.Fatalf("missing finance note: %v", r.Warnings)
		}
		if d.Finance != nil && (r.Definition.Finance.Note != "" || r.Definition.Finance.BillTo != "") {
			t.Fatal("finance free text kept with costs hidden")
		}
		return
	}
	families := strings.Join(d.Sections, " ")
	if strings.Contains(families, "forecast") {
		f := reportFinanceSection(r, reporting.SectionForecast)
		budgets := reportFinanceSection(r, reporting.SectionForecastBudgets)
		daily := reportFinanceSection(r, reporting.SectionForecastDaily)
		if f == nil || budgets == nil || daily == nil {
			t.Fatalf("forecast sections missing: %+v", r.Sections)
		}
		v := f.Rows[0].Values
		if v["spent_usd"] == nil {
			t.Fatal("forecast spend missing")
		}
		// Daily spend adds up to the spend so far.
		if n := len(daily.Rows); n > 0 {
			if last := daily.Rows[n-1].Values["cumulative_usd"]; last == nil || !reportFinanceNear(*last, *v["spent_usd"]) {
				t.Fatalf("daily running total %v != spent %v", last, *v["spent_usd"])
			}
		}
		open := d.Period == "this_month" || d.SourcePeriod == "this_month" || d.Period == "this_quarter"
		if open {
			lo, hi := v["projected_low_usd"], v["projected_high_usd"]
			if lo == nil || hi == nil || *lo > *hi || *lo < *v["spent_usd"] {
				t.Fatalf("projection range %v..%v vs spent %v", lo, hi, *v["spent_usd"])
			}
			if *v["remaining_days"] <= 0 {
				t.Fatal("an open period has days left")
			}
		} else if v["projected_high_usd"] != nil && !reportFinanceNear(*v["projected_high_usd"], *v["spent_usd"]) {
			t.Fatalf("a closed period projects %v, spent %v", *v["projected_high_usd"], *v["spent_usd"])
		}
		statuses := map[string]int{}
		for _, row := range budgets.Rows {
			statuses[row.Dimensions["status"]]++
			if row.Dimensions["status"] == "At risk" || row.Dimensions["status"] == "Over budget" {
				if row.Values["at_risk"] == nil || *row.Values["at_risk"] != 1 {
					t.Fatalf("flag missing: %+v", row)
				}
			}
		}
		if scope.Admin && len(d.Filters) == 0 && d.Period == "this_month" && d.Timezone == "UTC" {
			// Org (900 USD), team-1 (1 USD), alice (5000 USD), the early
			// budget (unavailable: starts before the period), team-2
			// monthly and alice's daily limit; bob's rolling limit and
			// request quota are not forecast.
			if len(budgets.Rows) != 6 || statuses["Unavailable"] != 1 || statuses["Over budget"]+statuses["At risk"] == 0 || statuses["On track"] == 0 {
				t.Fatalf("budget statuses %v (%d rows)", statuses, len(budgets.Rows))
			}
			if budgets.Rows[0].Dimensions["status"] != "Over budget" {
				t.Fatalf("at-risk rows sort first: %+v", budgets.Rows[0].Dimensions)
			}
		}
		if len(d.Filters) > 0 && statuses["Unavailable"] != len(budgets.Rows) {
			t.Fatalf("filtered budgets compared: %v", statuses)
		}
		if scope.UserID == "alice" {
			for _, row := range budgets.Rows {
				if !strings.HasPrefix(row.Dimensions["applies_to"], "Person") {
					t.Fatalf("alice sees %s", row.Dimensions["applies_to"])
				}
			}
		}
	}
	if strings.Contains(families, "chargeback") {
		c := reportFinanceSection(r, reporting.SectionChargeback)
		sum := reportFinanceSection(r, reporting.SectionChargebackSummary)
		if c == nil || sum == nil {
			t.Fatal("chargeback sections missing")
		}
		alloc, line := reporting.ChargebackAllocateBy(d), reporting.ChargebackLineItems(d)
		hide := d.Finance != nil && d.Finance.HideUnallocated
		items, subtotal, grand := 0., 0., 0.
		group := ""
		var unallocated float64
		for i, row := range c.Rows {
			cost := row.Values["cost_usd"]
			if cost == nil {
				t.Fatalf("row %d has no cost", i)
			}
			switch row.Dimensions["line_type"] {
			case reporting.LineItem:
				if line == "" || row.Dimensions[line] == "" {
					t.Fatalf("line item without %s", line)
				}
				if row.Dimensions[alloc] != group && items != 0 {
					t.Fatal("line items cross a subtotal")
				}
				group = row.Dimensions[alloc]
				items += *cost
			case reporting.LineSubtotal:
				if line != "" && !reportFinanceNear(items, *cost) {
					t.Fatalf("subtotal %v != items %v", *cost, items)
				}
				items, group = 0, ""
				subtotal += *cost
			case reporting.LineUnallocated:
				if hide {
					t.Fatal("unallocated shown though hidden")
				}
				unallocated = *cost
			case reporting.LineTotal:
				if i != len(c.Rows)-1 {
					t.Fatal("total is not last")
				}
				grand = *cost
			}
		}
		s := sum.Rows[0].Values
		if alloc != "team" && !reportFinanceNear(subtotal+unallocated, grand) {
			t.Fatalf("subtotals %v + unallocated %v != total %v", subtotal, unallocated, grand)
		}
		if !hide && !reportFinanceNear(grand, *s["total_cost_usd"]) {
			t.Fatalf("total %v != summary %v", grand, *s["total_cost_usd"])
		}
		if hide && !reportFinanceNear(grand+*s["unallocated_cost_usd"], *s["total_cost_usd"]) {
			t.Fatalf("hidden unallocated: %v + %v != %v", grand, *s["unallocated_cost_usd"], *s["total_cost_usd"])
		}
	}
}

func TestReportFinanceProjection(t *testing.T) {
	ten := 10.0
	p := reportProject(&ten, 10, 30, reportNumber(6), 3)
	// Average 1/day -> 30; recent 2/day -> 10 + 2*20 = 50.
	if *p.linear != 30 || *p.trend != 50 || *p.low != 30 || *p.high != 50 || *p.rate != 1 || *p.recentRate != 2 {
		t.Fatalf("%+v", p)
	}
	if p := reportProject(&ten, .5, 30, nil, 0); p.linear != nil {
		t.Fatal("projected from half a day")
	}
	if p := reportProject(&ten, 30, 30, reportNumber(6), 3); *p.low != 10 || *p.high != 10 {
		t.Fatal("a closed period projects its spend")
	}
	if p := reportProject(nil, 10, 30, nil, 0); p.high != nil {
		t.Fatal("unknown spend projected")
	}
}
