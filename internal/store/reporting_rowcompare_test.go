package store

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Baselines: previous period, the same local dates a year earlier (leap
// day, DST wall clocks) and custom intervals.
func TestReportBaselinePeriods(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	base := reporting.Definition{Version: 1, Scope: "self", Period: "custom", Timezone: "UTC", GroupMode: "historical", Metrics: []string{"requests"}, Compare: true}
	for _, c := range []struct {
		name               string
		mod                func(*reporting.Definition)
		start, end         string
		wantStart, wantEnd string
	}{
		{"previous period, explicit interval", nil, "2026-03-01T00:00:00Z", "2026-03-11T00:00:00Z", "2026-02-19T00:00:00Z", "2026-03-01T00:00:00Z"},
		{"explicit previous_period", func(d *reporting.Definition) { d.CompareTo = reporting.CompareToPrevious }, "2026-03-01T00:00:00Z", "2026-03-11T00:00:00Z", "2026-02-19T00:00:00Z", "2026-03-01T00:00:00Z"},
		// 29 February 2024 has no 2023 twin: it maps to 28 February.
		{"last year from a leap day", func(d *reporting.Definition) { d.CompareTo = reporting.CompareToLastYear }, "2024-02-29T00:00:00Z", "2024-03-02T00:00:00Z", "2023-02-28T00:00:00Z", "2023-03-02T00:00:00Z"},
		// February 2025 (28 days) against February 2024 (29 days): the
		// same calendar month, not the same length.
		{"last year into a leap February", func(d *reporting.Definition) { d.CompareTo = reporting.CompareToLastYear }, "2025-02-01T00:00:00Z", "2025-03-01T00:00:00Z", "2024-02-01T00:00:00Z", "2024-03-01T00:00:00Z"},
		// New York midnight: EST in January, EDT in July; the local wall
		// clock is kept across a year (different UTC offsets).
		{"last year keeps the local wall clock", func(d *reporting.Definition) {
			d.CompareTo, d.Timezone = reporting.CompareToLastYear, "America/New_York"
		}, "2026-03-09T04:00:00Z", "2026-03-16T04:00:00Z", "2025-03-09T05:00:00Z", "2025-03-16T04:00:00Z"},
		{"custom baseline", func(d *reporting.Definition) {
			d.CompareTo, d.CompareStart, d.CompareEnd = reporting.CompareToCustom, "2025-12-01T00:00:00Z", "2025-12-08T00:00:00Z"
		}, "2026-03-01T00:00:00Z", "2026-03-11T00:00:00Z", "2025-12-01T00:00:00Z", "2025-12-08T00:00:00Z"},
	} {
		d := base
		d.Start, d.End = c.start, c.end
		if c.mod != nil {
			c.mod(&d)
		}
		if err := reporting.Validate(d); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		s, e := reportPrevious(d, at(c.start), at(c.end))
		if !s.Equal(at(c.wantStart)) || !e.Equal(at(c.wantEnd)) {
			t.Fatalf("%s: baseline [%s, %s), want [%s, %s)", c.name, s.UTC().Format(time.RFC3339), e.UTC().Format(time.RFC3339), c.wantStart, c.wantEnd)
		}
	}
	// A wall clock that does not exist a year earlier (02:30 on the
	// spring-forward day) moves forward, never back into the day before.
	gap := reporting.YearEarlier(time.Date(2026, 3, 9, 2, 30, 0, 0, ny), ny) // 2025-03-09 02:30 does not exist in New York
	if l := gap.In(ny); l.Month() != time.March || l.Day() != 9 || l.Hour() != 3 || l.Minute() != 30 {
		t.Fatalf("DST gap: %v", l)
	}
	// Validation.
	for _, c := range []struct {
		name string
		mod  func(*reporting.Definition)
	}{
		{"unknown baseline", func(d *reporting.Definition) { d.CompareTo = "last_week" }},
		{"custom without bounds", func(d *reporting.Definition) { d.CompareTo = reporting.CompareToCustom }},
		{"custom inverted", func(d *reporting.Definition) {
			d.CompareTo, d.CompareStart, d.CompareEnd = reporting.CompareToCustom, "2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z"
		}},
		{"custom too long", func(d *reporting.Definition) {
			d.CompareTo, d.CompareStart, d.CompareEnd = reporting.CompareToCustom, "2024-01-01T00:00:00Z", "2025-06-01T00:00:00Z"
		}},
		{"custom without compare", func(d *reporting.Definition) {
			d.Compare, d.CompareTo, d.CompareStart, d.CompareEnd = false, reporting.CompareToCustom, "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
		}},
		{"bounds without custom", func(d *reporting.Definition) {
			d.CompareTo, d.CompareStart, d.CompareEnd = reporting.CompareToLastYear, "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
		}},
		{"negative highlight", func(d *reporting.Definition) { d.CompareHighlightPercent = -1 }},
		{"NaN highlight", func(d *reporting.Definition) { d.CompareHighlightPercent = math.NaN() }},
		{"huge highlight", func(d *reporting.Definition) { d.CompareHighlightPercent = 10001 }},
	} {
		d := base
		d.Start, d.End = "2026-03-01T00:00:00Z", "2026-03-02T00:00:00Z"
		c.mod(&d)
		if reporting.Validate(d) == nil {
			t.Fatalf("%s: accepted", c.name)
		}
	}
}

// Calendar labels shift from the baseline onto the current period.
func TestReportBaselineShiftLabels(t *testing.T) {
	utc := time.UTC
	d := reporting.Definition{CompareTo: reporting.CompareToLastYear}
	sh := newReportBaselineShift(d, time.Time{}, time.Time{}, utc)
	for in, want := range map[[2]string]string{
		{"day", "2024-02-29"}: "2025-02-28", {"day", "2025-03-01"}: "2026-03-01",
		{"week", "2025-03-03"}: "2026-03-02", {"month", "2025-02"}: "2026-02",
		{"day", "(unknown)"}: "(unknown)", {"team", "team-1"}: "team-1",
	} {
		if got := sh.label(in[0], in[1]); got != want {
			t.Fatalf("last year %v: %s, want %s", in, got, want)
		}
	}
	d = reporting.Definition{}
	sh = newReportBaselineShift(d, time.Date(2026, 3, 1, 0, 0, 0, 0, utc), time.Date(2026, 2, 1, 0, 0, 0, 0, utc), utc)
	for in, want := range map[[2]string]string{
		{"day", "2026-02-01"}: "2026-03-01", {"day", "2026-02-28"}: "2026-03-28",
		{"week", "2026-02-02"}: "2026-03-02", {"month", "2026-02"}: "2026-03",
	} {
		if got := sh.label(in[0], in[1]); got != want {
			t.Fatalf("previous %v: %s, want %s", in, got, want)
		}
	}
	if Monday := sh.label("week", "2026-01-26"); Monday != "2026-02-23" {
		t.Fatalf("week shift keeps Mondays: %s", Monday)
	}
}

// reportRowCompareDefinitions use every per-row comparison feature: each
// baseline kind, calendar groupings in zones with DST and :30 offsets,
// overlapping groupings, top_n Other rows, grouped sections, exact
// precision and a highlight threshold.
// reportTestCalculated are calculated columns over exact metrics (sums), so
// every engine must give identical values: money, a percent, a plain
// number and a ratio.
func reportTestCalculated() []reporting.CalculatedField {
	return []reporting.CalculatedField{
		{Key: "calc_cost_per_request", Label: "Cost per request", Expression: "cost_usd / requests", Unit: reporting.CalcUnitCurrency},
		{Key: "calc_error_pct", Label: "Error rate", Expression: "(errors / requests) * 100", Unit: reporting.CalcUnitPercent},
		{Key: "calc_tokens_per_request", Label: "Input tokens per request", Expression: "tokens_in / max(requests, 1)", Unit: reporting.CalcUnitNumber},
		{Key: "calc_ok", Label: "Requests without errors", Expression: "1 - errors / requests", Unit: reporting.CalcUnitRatio},
	}
}

func reportRowCompareDefinitions() []reporting.Definition {
	all := []string{"requests", "tokens_in", "cost_usd", "errors", "success_rate", "active_users", "latency_p95_ms", "cache_hit_rate"}
	base := func(start, end, tz string) reporting.Definition {
		return reporting.Definition{Version: 1, Scope: "organization", Period: "custom", Start: start, End: end, Timezone: tz, GroupMode: "historical", Metrics: all, Compare: true}
	}
	out := []reporting.Definition{}
	d := base("2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z", "UTC")
	d.Dimensions = []string{"team"}
	d.Calculated = reportTestCalculated()
	out = append(out, d)
	d = base("2026-03-01T05:00:00Z", "2026-03-20T04:00:00Z", "America/New_York")
	d.Dimensions, d.CompareHighlightPercent = []string{"day"}, 20
	out = append(out, d)
	d = base("2026-02-02T00:00:00Z", "2026-03-16T00:00:00Z", "Asia/Kolkata")
	d.Dimensions, d.CompareTo, d.CompareStart, d.CompareEnd = []string{"week", "model"}, reporting.CompareToCustom, "2025-12-08T00:00:00Z", "2026-01-19T00:00:00Z"
	d.Calculated = reportTestCalculated()[1:]
	out = append(out, d)
	d = base("2026-02-01T00:00:00Z", "2026-03-31T00:00:00Z", "UTC")
	d.Dimensions, d.CompareTo, d.CompareStart, d.CompareEnd = []string{"month", "upstream"}, reporting.CompareToCustom, "2025-12-01T00:00:00Z", "2026-01-31T00:00:00Z"
	out = append(out, d)
	d = base("2026-02-10T00:00:00Z", "2026-03-25T00:00:00Z", "UTC")
	d.Dimensions, d.TopN, d.TopNMetric = []string{"model"}, map[string]int{reporting.MainTable: 2, "*": 1}, "active_users"
	d.Sections = []string{"executive", "usage", "reliability"}
	d.Calculated = reportTestCalculated()
	out = append(out, d)
	d = base("2026-01-10T05:30:00Z", "2026-02-14T17:00:00Z", "UTC")
	d.Dimensions, d.GroupMode, d.CompareTo = []string{"group", "user"}, "current", reporting.CompareToLastYear
	out = append(out, d)
	d = base("2026-03-05T00:00:00Z", "2026-03-10T00:00:00Z", "America/New_York")
	d.Dimensions, d.Precision, d.Sections = []string{"day", "team"}, reporting.PrecisionExact, []string{"governance"}
	out = append(out, d)
	d = base("2026-02-15T00:00:00Z", "2026-03-15T00:00:00Z", "UTC")
	d.Dimensions, d.Filters = []string{"client_app"}, map[string][]string{"modality": {"chat", "(unknown)"}}
	d.Sections = []string{"integrations", "adoption", "quotas"}
	out = append(out, d)
	return out
}

// reportCompareJSON is the result without run-time stamps and estimate
// metadata; comparison fields are kept.
func reportCompareJSON(t *testing.T, r *reporting.Result) string {
	t.Helper()
	c := *r
	c.GeneratedAt, c.DataCutoff, c.DataAsOf, c.Plan, c.TotalsApprox, c.PreviousTotalsApprox = time.Time{}, time.Time{}, nil, nil, nil, nil
	strip := func(rows []reporting.Row) []reporting.Row {
		out := make([]reporting.Row, len(rows))
		for i, row := range rows {
			row.Approx = nil
			out[i] = row
		}
		return out
	}
	c.Rows = strip(c.Rows)
	c.Sections = append([]reporting.Section(nil), c.Sections...)
	for i := range c.Sections {
		c.Sections[i].Rows = strip(c.Sections[i].Rows)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// reportAlignCompare checks the planner's percentile-derived comparison
// values (baseline estimates inside their bounds) and copies the raw
// engine's exact values over, so the rest compares byte for byte.
func reportAlignCompare(t *testing.T, label string, want, got *reporting.Result) int {
	t.Helper()
	checks := 0
	align := func(where string, w, g reporting.Row) {
		for _, m := range reportPercentileMetrics {
			for _, k := range []string{m, m + reporting.SuffixPrevious, m + reporting.SuffixChange, m + reporting.SuffixChangeRatio} {
				gv, ok := g.Values[k]
				if !ok {
					continue
				}
				wv := w.Values[k]
				if (wv == nil) != (gv == nil) && k != m+reporting.SuffixChangeRatio {
					t.Fatalf("%s %s %s: exact %v estimate %v", label, where, k, wv, gv)
				}
				if a, marked := g.Approx[k]; marked && wv != nil && gv != nil && (*wv < a.Low-1e-9 || *wv > a.High+1e-9) {
					t.Fatalf("%s %s %s: exact %v outside [%v, %v]", label, where, k, *wv, a.Low, a.High)
				}
				g.Values[k] = wv
				checks++
			}
		}
	}
	rows := func(where string, w, g []reporting.Row) {
		if len(w) != len(g) {
			t.Fatalf("%s %s: %d rows, want %d", label, where, len(g), len(w))
		}
		for i := range g {
			align(where, w[i], g[i])
		}
	}
	reportAlignPercentiles(t, label, want, got)
	rows("main", want.Rows, got.Rows)
	for i := range got.Sections {
		rows("section "+got.Sections[i].ID, want.Sections[i].Rows, got.Sections[i].Rows)
	}
	return checks
}

// TestReportRowCompareEngines: per-row comparison values are identical on
// the raw engine and the planner (cube fully and partially backfilled),
// percentiles aside (estimates inside their bounds), and each baseline
// value equals the same group of a report over the baseline period itself.
func TestReportRowCompareEngines(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			defs := reportRowCompareDefinitions()
			scopes := []reporting.Scope{{Admin: true}, {UserID: "alice"}, {TeamIDs: []string{"team-1"}}, {UserID: "bob", HideCosts: true}}
			type key struct{ def, scope int }
			raw := map[key]*reporting.Result{}
			reportCubeReset(t, s)
			compared, withChange, others, unmatched := 0, 0, 0, 0
			for i, d := range defs {
				for j, scope := range scopes {
					r, err := s.QueryReport(ctx, d, scope)
					if err != nil {
						t.Fatalf("raw def %d: %v", i, err)
					}
					if r.Plan.Engine != reportEngineRaw {
						t.Fatalf("def %d ran on %s without a cube", i, r.Plan.Engine)
					}
					if r.Comparison == nil || r.Comparison.CompareTo != reportCompareTo(d) {
						t.Fatalf("def %d: comparison %+v", i, r.Comparison)
					}
					raw[key{i, j}] = r
					// Baseline values = the same groups of the baseline
					// period's own report (no top_n, no shift: plain
					// groupings, explicit-interval definitions only).
					if len(d.TopN) == 0 && !reportHasCalendar(d.Dimensions) && !scope.HideCosts {
						bd := d
						bd.Compare, bd.CompareTo, bd.CompareStart, bd.CompareEnd, bd.Sections = false, "", "", "", nil
						bd.Start, bd.End = r.Comparison.Start.UTC().Format(time.RFC3339), r.Comparison.End.UTC().Format(time.RFC3339)
						if bd.Precision == reporting.PrecisionExact && r.Comparison.End.Sub(r.Comparison.Start) > reporting.ExactMaxWindow {
							continue
						}
						b, err := s.QueryReport(ctx, bd, scope)
						if err != nil {
							t.Fatal(err)
						}
						prev := map[string]reporting.Row{}
						for _, row := range b.Rows {
							prev[reportGroupKey(d.Dimensions, row.Dimensions, nil)] = row
						}
						for _, row := range r.Rows {
							p, ok := prev[reportGroupKey(d.Dimensions, row.Dimensions, nil)]
							for _, m := range d.Metrics {
								got := row.Values[m+reporting.SuffixPrevious]
								switch {
								case !ok && got != nil && *got != 0 && m != "success_rate" && m != "cache_hit_rate":
									t.Fatalf("def %d %v %s: baseline %v for a group absent from the baseline", i, row.Dimensions, m, *got)
								case ok && (got == nil) != (p.Values[m] == nil):
									t.Fatalf("def %d %v %s: baseline %v, want %v", i, row.Dimensions, m, got, p.Values[m])
								case ok && got != nil && *got != *p.Values[m]:
									t.Fatalf("def %d %v %s: baseline %v, want %v", i, row.Dimensions, m, *got, *p.Values[m])
								}
							}
						}
						if len(b.Rows) > len(r.Rows) && !reportHasWarning(r, reporting.CompareUnmatchedNote) {
							t.Fatalf("def %d: baseline-only groups are not disclosed", i)
						}
					}
				}
			}
			for _, mode := range []struct {
				name    string
				wm, low time.Time
			}{
				{"full", time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{}},
				{"partial", time.Date(2026, 2, 20, 7, 30, 0, 0, time.UTC), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)},
			} {
				reportCubeBuild(t, s, mode.wm, mode.low)
				planned := 0
				for i, d := range defs {
					for j, scope := range scopes {
						got, err := s.QueryReport(ctx, d, scope)
						if err != nil {
							t.Fatalf("%s def %d: %v", mode.name, i, err)
						}
						want := raw[key{i, j}]
						if got.Plan.Engine == reportEnginePlanner {
							planned++
						}
						label := mode.name + " def " + itoa(i)
						reportAlignCompare(t, label, want, got)
						if a, b := reportCompareJSON(t, want), reportCompareJSON(t, got); a != b {
							ca, cb := reportDiffContext(a, b)
							t.Fatalf("%s scope %+v: results differ (engine %s)\nraw:     …%s…\nplanner: …%s…", label, scope, got.Plan.Engine, ca, cb)
						}
						compared++
						for _, tb := range got.Tables() {
							for _, row := range tb.Rows {
								if row.Other {
									others++
								}
								for _, m := range d.Metrics {
									if v := row.Values[m+reporting.SuffixChange]; v != nil && *v != 0 {
										withChange++
										break
									}
								}
							}
						}
						if reportHasWarning(got, reporting.CompareUnmatchedNote) {
							unmatched++
						}
					}
				}
				if planned < len(defs) {
					t.Fatalf("%s: only %d planner results", mode.name, planned)
				}
			}
			t.Logf("%s: %d engine comparisons, %d rows with a change, %d Other rows, %d results with baseline-only groups", name, compared, withChange, others, unmatched)
			if compared < 50 || withChange < 200 || others == 0 || unmatched == 0 {
				t.Fatalf("coverage too thin")
			}
		})
	}
}

func reportHasWarning(r *reporting.Result, w string) bool {
	for _, x := range r.Warnings {
		if x == w {
			return true
		}
	}
	for _, s := range r.Sections {
		for _, x := range s.Notes {
			if x == w {
				return true
			}
		}
	}
	return false
}

// Per-row values: change and relative change from the two values, the Other
// row's baseline covers every baseline group no kept row matches, and the
// highlight threshold drives the rule-based comparison section.
func TestReportRowCompareValues(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	s := newTestStore(t)
	ctx := context.Background()
	seedReportEquivalence(t, s)
	reportCubeBuild(t, s, time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Time{})
	d := reportRowCompareDefinitions()[4] // model, top 2 + Other, sections
	r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	var sum, prevTotal float64
	for _, row := range r.Rows {
		cur, prev, ch := row.Values["requests"], row.Values["requests_previous"], row.Values["requests_change"]
		if cur == nil || prev == nil || ch == nil || *ch != *cur-*prev {
			t.Fatalf("row %v: %v %v %v", row.Dimensions, cur, prev, ch)
		}
		if ratio := row.Values["requests_change_ratio"]; *prev > 0 && (ratio == nil || math.Abs(*ratio - *ch / *prev) > 1e-12) {
			t.Fatalf("row %v: ratio %v", row.Dimensions, ratio)
		}
		sum += *prev
	}
	prevTotal = *r.PreviousTotals["requests"]
	if sum != prevTotal {
		t.Fatalf("baseline rows sum to %v, baseline total %v (Other must hold every other baseline group)", sum, prevTotal)
	}
	if len(r.Rows) != 3 || !r.Rows[2].Other {
		t.Fatalf("rows %+v", r.Rows)
	}
	keys := map[string]bool{}
	for _, c := range r.Columns {
		keys[c.Key] = true
	}
	for _, m := range d.Metrics {
		for _, k := range []string{m + "_previous", m + "_change", m + "_change_ratio"} {
			if !keys[k] {
				t.Fatalf("column %s missing", k)
			}
		}
	}
	// Grouped sections carry the comparison; the summary (no groups) does not.
	for _, sec := range r.Sections {
		has := false
		for _, c := range sec.Columns {
			if _, suffix := reporting.CompareBase(c.Key); suffix != "" {
				has = true
			}
		}
		grouped := sec.ID == "executive_users" || sec.ID == "executive_models" || sec.ID == "usage" || sec.ID == "reliability" || sec.ID == "reliability_errors"
		if has != grouped {
			t.Fatalf("section %s: comparison columns %v", sec.ID, has)
		}
	}
	// Highlight threshold: a 1% threshold flags more totals than 10000%.
	flags := func(pct float64) int {
		dd := d
		dd.CompareHighlightPercent = pct
		r, err := s.QueryReport(ctx, dd, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		if r.Comparison.HighlightPercent != pct {
			t.Fatalf("highlight %v", r.Comparison.HighlightPercent)
		}
		n := 0
		for _, sec := range r.Sections {
			if sec.ID != "comparison" {
				continue
			}
			for k, v := range sec.Rows[0].Values {
				if len(k) > 8 && k[len(k)-8:] == "_outlier" && v != nil && *v == 1 {
					n++
				}
			}
		}
		return n
	}
	if low, high := flags(1), flags(10000); low <= high || high != 0 {
		t.Fatalf("highlight flags: 1%%=%d 10000%%=%d", low, high)
	}
	// Unreliable coverage (period ending in the future): baseline values
	// stay, changes are null.
	dd := d
	dd.Start, dd.End = "2026-03-01T00:00:00Z", time.Now().UTC().Add(48*time.Hour).Truncate(time.Second).Format(time.RFC3339)
	r, err = s.QueryReport(ctx, dd, reporting.Scope{Admin: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) == 0 || r.ComparisonReliable == nil || *r.ComparisonReliable {
		t.Fatalf("unreliable comparison: %d rows, reliable %v", len(r.Rows), r.ComparisonReliable)
	}
	for _, row := range r.Rows {
		if row.Values["requests_previous"] == nil || row.Values["requests_change"] != nil {
			t.Fatalf("unreliable comparison row %+v", row.Values)
		}
	}
}
