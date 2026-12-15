//go:build !fips

package reporting

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// pdfSLAVerdict mirrors the web reader's reliability summary (SLASummary.tsx)
// for a provider_sla report: a headline ("2 of 25 providers missed a target
// this period · …") and the providers furthest from target. Both come from
// the frozen provider_sla_summary and provider_sla sections; without the
// summary there is no verdict.
func pdfSLAVerdict(r Result) (headline, furthest string) {
	if r.Definition.Template != FamilyProviderSLA {
		return "", ""
	}
	var summary map[string]*float64
	var rows []Row
	for _, s := range r.Sections {
		switch s.ID {
		case "provider_sla_summary":
			if len(s.Rows) > 0 {
				summary = s.Rows[0].Values
			}
		case "provider_sla":
			rows = s.Rows
		}
	}
	if summary == nil {
		return "", ""
	}
	value := func(m map[string]*float64, k string) (float64, bool) {
		if v := m[k]; v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
			return *v, true
		}
		return 0, false
	}
	providers, _ := value(summary, "upstreams")
	breaching, _ := value(summary, "upstreams_breaching")
	if providers == 0 {
		return "No provider handled requests in this period, so there is nothing to measure yet.", ""
	}
	switch {
	case breaching == 0 && providers == 1:
		headline = "The provider met its targets"
	case breaching == 0:
		headline = "All " + grouped(providers, 0) + " providers met their targets"
	case providers == 1:
		headline = grouped(breaching, 0) + " of 1 provider missed a target"
	default:
		headline = grouped(breaching, 0) + " of " + grouped(providers, 0) + " providers missed a target"
	}
	headline += " this period"
	if a, ok := value(summary, "availability"); ok {
		headline += " · availability " + pdfPercent(a)
		if t, ok := value(summary, "availability_target"); ok {
			headline += " vs " + pdfPercent(t) + " target"
		}
	}
	if t, ok := value(summary, "latency_p95_target_ms"); ok {
		headline += " · 95th-percentile latency target " + pdfDuration(t)
	}
	headline += "."

	// The breaching providers, lowest availability first, then slowest.
	offenders := []Row{}
	for _, row := range rows {
		a, _ := value(row.Values, "availability_breach")
		l, _ := value(row.Values, "latency_breach")
		if a == 1 || l == 1 {
			offenders = append(offenders, row)
		}
	}
	or := func(row Row, k string, d float64) float64 {
		if v, ok := value(row.Values, k); ok {
			return v
		}
		return d
	}
	sort.SliceStable(offenders, func(i, j int) bool {
		ai, aj := or(offenders[i], "availability", 1), or(offenders[j], "availability", 1)
		if ai != aj {
			return ai < aj
		}
		return or(offenders[i], "latency_p95_ms", 0) > or(offenders[j], "latency_p95_ms", 0)
	})
	const shown = 3
	if len(offenders) == 0 {
		return headline, ""
	}
	list := []string{}
	for _, row := range offenders[:min(shown, len(offenders))] {
		name := slaProviderName(row)
		facts := []string{}
		if s := row.Dimensions["sla_status"]; s != "" {
			facts = append(facts, strings.ToLower(s[:1])+s[1:])
		}
		if a, ok := value(row.Values, "availability"); ok {
			facts = append(facts, "availability "+pdfPercent(a))
		}
		if l, ok := value(row.Values, "latency_p95_ms"); ok {
			if _, approx := row.Approx["latency_p95_ms"]; approx {
				facts = append(facts, "95th-percentile latency ≈ "+pdfDuration(l))
			} else {
				facts = append(facts, "95th-percentile latency "+pdfDuration(l))
			}
		}
		if len(facts) > 0 {
			name += " (" + strings.Join(facts, ", ") + ")"
		}
		list = append(list, name)
	}
	furthest = "Furthest from target: "
	if int(breaching) > len(list) {
		furthest = "Furthest from target (" + strconv.Itoa(len(list)) + " of " + grouped(breaching, 0) + "): "
	}
	return headline, furthest + strings.Join(list, "; ") + "."
}

// slaProviderName is a provider's name as the report tables show it: the
// reader's upstream_label, the upstream id when the upstream no longer exists
// (its label is "Unknown/deleted: <id>"), and "Unknown" when neither is set.
func slaProviderName(row Row) string {
	if v := row.Dimensions["upstream_label"]; v != "" && v != "(unknown)" && !strings.HasPrefix(v, "Unknown/deleted: ") {
		return v
	}
	if v := row.Dimensions["upstream"]; v != "" && v != "(unknown)" {
		return v
	}
	return "Unknown"
}

// pdfPercent is a ratio as a percentage with up to two decimals: 0.995 →
// 99.5%; only exactly 1 reads as 100%.
func pdfPercent(v float64) string { return percentText(v*100, 2) }

// pdfDuration is a latency in plain units: "850 ms", "10 s", "1.5 s".
func pdfDuration(ms float64) string {
	if math.Abs(ms) < 1000 {
		return grouped(math.Round(ms), 0) + " ms"
	}
	s := ms / 1000
	// Three significant digits, as the web reader shows.
	scale := math.Pow(10, 2-math.Floor(math.Log10(math.Abs(s))))
	return trimmed(math.Round(s*scale)/scale, 2) + " s"
}

// pdfRankingMetric is the metric that ranks s in the PDF's category ranking
// and whether the lowest value ranks first. ok is false when s should not be
// ranked at all. It follows the web reader: provider reliability ranks by
// availability, worst first; chargeback ranks by spend; the forecast budget
// table ranks by spend so far, never by the budget amount.
func pdfRankingMetric(r Result, s Section) (c Column, ascending, ok bool) {
	has := func(key string) (Column, bool) {
		for _, c := range s.Columns {
			if c.Key != key {
				continue
			}
			for _, row := range s.Rows {
				if row.Values[key] != nil {
					return c, true
				}
			}
		}
		return Column{}, false
	}
	switch {
	case s.ID == SectionForecastBudgets:
		c, ok = has("spent_usd")
		return c, false, ok
	case r.Definition.Template == FamilyProviderSLA:
		if c, ok := has("availability"); ok {
			return c, true, true
		}
		if c, ok := has("success_rate"); ok {
			return c, true, true
		}
	case r.Definition.Template == "chargeback":
		if c, ok := has("cost_usd"); ok {
			return c, false, true
		}
	}
	c, ok = pdfChartMetric(s.Columns, s.Rows)
	return c, false, ok
}

// pdfRankingSection drops status and breach-flag columns from the provider
// reliability table before ranking it, so a row is named by its provider
// alone, as in the web reader's chart.
func pdfRankingSection(s Section) Section {
	if s.ID != "provider_sla" {
		return s
	}
	cols := []Column{}
	for _, c := range s.Columns {
		if c.Key != "sla_status" && !strings.HasSuffix(c.Key, "_breach") {
			cols = append(cols, c)
		}
	}
	s.Columns = cols
	rows := make([]Row, len(s.Rows))
	for i, row := range s.Rows {
		dims := make(map[string]string, len(row.Dimensions))
		for k, v := range row.Dimensions {
			if k != "sla_status" {
				dims[k] = v
			}
		}
		row.Dimensions = dims
		rows[i] = row
	}
	s.Rows = rows
	return s
}
