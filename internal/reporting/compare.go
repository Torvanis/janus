package reporting

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Comparison baselines (Definition.CompareTo).
const (
	// CompareToPrevious compares with the period immediately before (the
	// default; calendar presets use the previous calendar unit).
	CompareToPrevious = "previous_period"
	// CompareToLastYear compares with the same local dates one year
	// earlier (29 February maps to 28 February).
	CompareToLastYear = "same_period_last_year"
	// CompareToCustom compares with [CompareStart, CompareEnd).
	CompareToCustom = "custom"
)

// CompareHighlightMax bounds Definition.CompareHighlightPercent.
const CompareHighlightMax = 10000

// DefaultCompareHighlightPercent is the rule-based comparison's outlier
// threshold when the definition sets none.
const DefaultCompareHighlightPercent = 50

// Comparison describes the baseline of a compared result.
type Comparison struct {
	CompareTo string    `json:"compare_to"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	// HighlightPercent is the definition's highlight threshold (0: none).
	HighlightPercent float64 `json:"highlight_percent,omitempty"`
}

// Per-row comparison column suffixes: for each metric m of a grouped table,
// m+SuffixPrevious is the baseline value of the same group, m+SuffixChange
// the absolute change (current - baseline) and m+SuffixChangeRatio the
// relative change ((current - baseline) / baseline; null unless the
// baseline is positive). Changes are null when the comparison is not
// reliable (coverage), exactly like the rule-based comparison section.
const (
	SuffixPrevious    = "_previous"
	SuffixChange      = "_change"
	SuffixChangeRatio = "_change_ratio"
)

// CompareBase returns the metric (or calculated column) of a per-row
// comparison column key and the suffix ("" when key is not a comparison
// column).
func CompareBase(key string) (metric, suffix string) {
	for _, s := range []string{SuffixChangeRatio, SuffixPrevious, SuffixChange} {
		if base := strings.TrimSuffix(key, s); strings.HasSuffix(key, s) && (contains(metricIDs, base) || IsCalcKey(base)) {
			return strings.TrimSuffix(key, s), s
		}
	}
	return "", ""
}

// CompareColumns interleaves, after each metric column of cols, its
// baseline, change and relative-change columns.
func CompareColumns(cols []Column) []Column {
	out := make([]Column, 0, len(cols)*4)
	for _, c := range cols {
		out = append(out, c)
		if !contains(metricIDs, c.Key) && !IsCalcKey(c.Key) {
			continue
		}
		out = append(out,
			Column{Key: c.Key + SuffixPrevious, Label: c.Label + " (comparison period)", Unit: c.Unit, PerUnit: c.PerUnit},
			Column{Key: c.Key + SuffixChange, Label: c.Label + " change", Unit: c.Unit, PerUnit: c.PerUnit},
			Column{Key: c.Key + SuffixChangeRatio, Label: c.Label + " change %", Unit: "ratio"})
	}
	return out
}

// ApplyRowCompare adds the comparison values of each row: prev[i] holds the
// baseline values of rows[i] (prevApprox[i] its estimate bounds). changes
// false (unreliable coverage) keeps baseline values and nulls the changes.
func ApplyRowCompare(rows []Row, prev []map[string]*float64, prevApprox []map[string]Approx, metrics []string, changes bool) {
	for i := range rows {
		row := &rows[i]
		for _, m := range metrics {
			cur, base := row.Values[m], prev[i][m]
			row.Values[m+SuffixPrevious] = copyNumber(base)
			var change, ratio *float64
			if changes && cur != nil && base != nil {
				d := *cur - *base
				change = &d
				if *base > 0 {
					r := d / *base
					ratio = &r
				}
			}
			row.Values[m+SuffixChange] = change
			row.Values[m+SuffixChangeRatio] = ratio
			// Estimates: the baseline's bounds, and the change's bounds
			// from both values' bounds.
			ca, curEst := row.Approx[m]
			pa, baseEst := prevApprox[i][m]
			if !curEst && cur != nil {
				ca = Approx{Low: *cur, High: *cur}
			}
			if !baseEst && base != nil {
				pa = Approx{Low: *base, High: *base}
			}
			if baseEst {
				setApprox(row, m+SuffixPrevious, pa)
			}
			if (curEst || baseEst) && change != nil {
				setApprox(row, m+SuffixChange, Approx{Low: ca.Low - pa.High, High: ca.High - pa.Low})
				if ratio != nil && pa.Low > 0 {
					setApprox(row, m+SuffixChangeRatio, Approx{Low: ca.Low/pa.High - 1, High: ca.High/pa.Low - 1})
				}
			}
		}
	}
}

func setApprox(row *Row, key string, a Approx) {
	if row.Approx == nil {
		row.Approx = map[string]Approx{}
	}
	row.Approx[key] = a
}

func copyNumber(v *float64) *float64 {
	if v == nil {
		return nil
	}
	x := *v
	return &x
}

// CompareUnmatchedNote discloses baseline groups no row shows.
const CompareUnmatchedNote = "Some groups had activity only in the comparison period; they have no row in this table."

// ResolveBaseline returns the comparison period [start, end) of a report
// whose current period is [start, end).
func ResolveBaseline(d Definition, start, end time.Time) (time.Time, time.Time) {
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		loc = time.UTC
	}
	switch d.CompareTo {
	case CompareToCustom:
		s, e, err := compareCustom(d)
		if err == nil {
			return s, e
		}
	case CompareToLastYear:
		return YearEarlier(start, loc), YearEarlier(end, loc)
	}
	s := start.In(loc)
	period := d.Period
	if d.SourcePeriod != "" {
		period = d.SourcePeriod
	}
	switch period {
	case "previous_month":
		return s.AddDate(0, -1, 0), start
	case "previous_quarter":
		return s.AddDate(0, -3, 0), start
	case "yesterday":
		return s.AddDate(0, 0, -1), start
	case "last_90_days":
		return s.AddDate(0, 0, -90), start
	case "last_7_days":
		return s.AddDate(0, 0, -7), start
	case "last_30_days":
		return s.AddDate(0, 0, -30), start
	}
	// Explicit intervals and "to date" periods (today, this_month,
	// this_quarter, year_to_date) compare equal elapsed time immediately
	// before; complete calendar presets use local calendar arithmetic.
	return start.Add(-end.Sub(start)), start
}

// YearEarlier is t one year earlier in loc, keeping the local wall clock;
// 29 February becomes 28 February. A wall clock that does not exist that day
// (a daylight-saving gap) moves forward as time.Date normalizes it.
func YearEarlier(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	y, m, d := l.Date()
	if m == time.February && d == 29 {
		d = 28
	}
	out := time.Date(y-1, m, d, l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), loc)
	// time.Date may resolve a gap wall clock to the earlier side; move it
	// forward by the gap instead, so it never lands before the gap.
	o := out.In(loc)
	want := time.Date(y-1, m, d, l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), time.UTC)
	got := time.Date(o.Year(), o.Month(), o.Day(), o.Hour(), o.Minute(), o.Second(), o.Nanosecond(), time.UTC)
	if diff := want.Sub(got); diff > 0 {
		out = out.Add(diff)
	}
	return out
}

func compareCustom(d Definition) (time.Time, time.Time, error) {
	s, err := time.Parse(time.RFC3339, d.CompareStart)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("compare_start: %w", err)
	}
	e, err := time.Parse(time.RFC3339, d.CompareEnd)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("compare_end: %w", err)
	}
	if !s.Before(e) || e.Sub(s) > 366*24*time.Hour {
		return time.Time{}, time.Time{}, fmt.Errorf("comparison interval must be positive and at most 366 days")
	}
	return s, e, nil
}

// validateCompare checks the comparison fields.
func validateCompare(d Definition) error {
	switch d.CompareTo {
	case "", CompareToPrevious, CompareToLastYear:
		if d.CompareStart != "" || d.CompareEnd != "" {
			return fmt.Errorf("compare_start/compare_end only permitted for a custom comparison")
		}
	case CompareToCustom:
		if !d.Compare {
			return fmt.Errorf("a custom comparison period requires compare")
		}
		if _, _, err := compareCustom(d); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid compare_to %q: use previous_period, same_period_last_year or custom", d.CompareTo)
	}
	h := d.CompareHighlightPercent
	if math.IsNaN(h) || math.IsInf(h, 0) || h < 0 || h > CompareHighlightMax {
		return fmt.Errorf("compare_highlight_percent must be within 0..%d", CompareHighlightMax)
	}
	return nil
}
