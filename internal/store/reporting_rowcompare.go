package store

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Per-row comparison (Definition.Compare on a grouped table).
//
// Every grouped table (the main table and each grouped section) gets, per
// metric, the baseline value of the same group, the absolute change and the
// relative change (reporting.ApplyRowCompare). The baseline groups come from
// the baseline period's own source, asked the same grouping question as the
// current period:
//
//   - planner: the baseline planSource (cube hours plus raw edges, SQL GROUP
//     BY; the chunked executor answers the same questions per chunk), so a
//     compared report never reads the baseline row by row;
//   - raw engine (exact precision, or no whole cube hour): the baseline's
//     requests, bounded by the same raw row cap the pre-flight estimate
//     already counts for the baseline period.
//
// Groups match by their dimension values. Calendar dimensions (day, week,
// month) are shifted from the baseline onto the current period first: by
// one year for same_period_last_year (29 February onto 28 February, weeks
// by 52 weeks so Mondays stay Mondays), otherwise by the local calendar
// distance between the two period starts (whole weeks for weeks, whole
// months for months). Baseline groups that shift onto the same current
// group are merged from their mergeable aggregates.
//
// A top_n Other row's baseline is every baseline group no kept row matches,
// merged the same way the current Other row is (exact sums, exact distinct
// users). Without an Other row, baseline groups no row matches are
// disclosed with reporting.CompareUnmatchedNote.
//
// Changes are null when the comparison is not reliable (retention or
// provisional coverage), exactly like the rule-based comparison section;
// baseline values stay visible.

// reportRowComparer attaches per-row comparison values to grouped tables.
type reportRowComparer struct {
	base    reportSource
	shift   reportBaselineShift
	changes bool
}

// apply adds the comparison values to rows (grouped by dims, before label
// decoration) and reports whether baseline groups were left unmatched.
func (c *reportRowComparer) apply(ctx context.Context, dims, metrics []string, rows []reporting.Row) (bool, error) {
	vals, approx, unmatched, err := c.base.baseline(ctx, dims, metrics, rows, c.shift.label)
	if err != nil {
		return false, err
	}
	reporting.ApplyRowCompare(rows, vals, approx, metrics, c.changes)
	return unmatched, nil
}

// reportCompareGrouped reports whether d has a grouped table to compare.
func reportCompareGrouped(d reporting.Definition) bool {
	return d.Compare && len(reportCompareSpecs(d)) > 0
}

// reportCompareSpecs lists the grouped (dims, metrics) questions a compared
// report also asks of its baseline period.
func reportCompareSpecs(d reporting.Definition) [][2][]string {
	out := [][2][]string{}
	for _, sp := range reportGroupingSpecs(d) {
		if len(sp[0]) > 0 {
			out = append(out, sp)
		}
	}
	return out
}

// reportBaselineShift maps a baseline group's calendar labels onto the
// current period.
type reportBaselineShift struct {
	lastYear bool
	days     int
	months   int
}

func newReportBaselineShift(d reporting.Definition, start, baseStart time.Time, loc *time.Location) reportBaselineShift {
	if d.CompareTo == reporting.CompareToLastYear {
		return reportBaselineShift{lastYear: true}
	}
	date := func(t time.Time) time.Time {
		l := t.In(loc)
		return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
	}
	a, b := date(baseStart), date(start)
	return reportBaselineShift{
		days:   int(math.Round(b.Sub(a).Hours() / 24)),
		months: (b.Year()*12 + int(b.Month())) - (a.Year()*12 + int(a.Month())),
	}
}

// label shifts one baseline dimension value (non-calendar values and
// unparsable labels pass unchanged).
func (sh reportBaselineShift) label(dim, v string) string {
	switch dim {
	case "day", "week":
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			return v
		}
		switch {
		case sh.lastYear && dim == "week":
			t = t.AddDate(0, 0, 364)
		case sh.lastYear:
			y, m, d := t.Date()
			if m == time.February && d == 29 {
				d = 28
			}
			t = time.Date(y+1, m, d, 0, 0, 0, 0, time.UTC)
		case dim == "week":
			t = t.AddDate(0, 0, int(math.Round(float64(sh.days)/7))*7)
		default:
			t = t.AddDate(0, 0, sh.days)
		}
		return t.Format("2006-01-02")
	case "month":
		t, err := time.Parse("2006-01", v)
		if err != nil {
			return v
		}
		if sh.lastYear {
			return t.AddDate(1, 0, 0).Format("2006-01")
		}
		return t.AddDate(0, sh.months, 0).Format("2006-01")
	}
	return v
}

// reportGroupKey is a group's key over dims (values shifted when shift is
// set).
func reportGroupKey(dims []string, values map[string]string, shift func(dim, v string) string) string {
	vals := make([]string, len(dims))
	for i, d := range dims {
		vals[i] = values[d]
		if shift != nil {
			vals[i] = shift(d, vals[i])
		}
	}
	b, _ := json.Marshal(vals)
	return string(b)
}

// reportBaselineKeys returns the keys of the kept (non-Other) rows and
// whether rows has an Other row.
func reportBaselineKeys(dims []string, rows []reporting.Row) (map[string]bool, bool) {
	kept := map[string]bool{}
	other := false
	for _, row := range rows {
		if row.Other {
			other = true
			continue
		}
		kept[reportGroupKey(dims, row.Dimensions, nil)] = true
	}
	return kept, other
}

func (f reportFactSource) baseline(_ context.Context, dims, metrics []string, rows []reporting.Row, shift func(dim, v string) string) ([]map[string]*float64, []map[string]reporting.Approx, bool, error) {
	buckets, err := reportBuckets(reportFactsFor(f.facts, metrics), dims, f.loc)
	if err != nil {
		return nil, nil, false, err
	}
	by := map[string][]*reportFact{}
	order := []string{}
	for _, b := range buckets {
		k := reportGroupKey(dims, b.dims, shift)
		if _, ok := by[k]; !ok {
			order = append(order, k)
		}
		by[k] = append(by[k], b.facts...)
	}
	kept, other := reportBaselineKeys(dims, rows)
	vals := make([]map[string]*float64, len(rows))
	approx := make([]map[string]reporting.Approx, len(rows))
	for i, row := range rows {
		var facts []*reportFact
		if row.Other {
			for _, k := range order {
				if !kept[k] {
					facts = append(facts, by[k]...)
				}
			}
		} else {
			facts = by[reportGroupKey(dims, row.Dimensions, nil)]
		}
		vals[i] = reportMetrics(facts, metrics)
	}
	return vals, approx, reportBaselineUnmatched(order, kept, other), nil
}

func (ps *planSource) baseline(ctx context.Context, dims, metrics []string, rows []reporting.Row, shift func(dim, v string) string) ([]map[string]*float64, []map[string]reporting.Approx, bool, error) {
	buckets, err := ps.bucketsFor(ctx, dims, metrics)
	if err != nil {
		return nil, nil, false, err
	}
	by := map[string]*planAgg{}
	order := []string{}
	for _, b := range buckets {
		k := reportGroupKey(dims, b.dims, shift)
		a := by[k]
		if a == nil {
			a = &planAgg{}
			by[k] = a
			order = append(order, k)
		}
		a.merge(&b.agg)
	}
	kept, other := reportBaselineKeys(dims, rows)
	vals := make([]map[string]*float64, len(rows))
	approx := make([]map[string]reporting.Approx, len(rows))
	for i, row := range rows {
		agg := &planAgg{}
		if row.Other {
			for _, k := range order {
				if !kept[k] {
					agg.merge(by[k])
				}
			}
		} else if a := by[reportGroupKey(dims, row.Dimensions, nil)]; a != nil {
			agg = a
		}
		vals[i], approx[i] = agg.metrics(metrics)
	}
	return vals, approx, reportBaselineUnmatched(order, kept, other), nil
}

func reportBaselineUnmatched(order []string, kept map[string]bool, other bool) bool {
	if other {
		return false
	}
	for _, k := range order {
		if !kept[k] {
			return true
		}
	}
	return false
}
