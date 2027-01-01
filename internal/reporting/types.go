// Package reporting defines versioned, storage-independent report contracts.
package reporting

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

type Definition struct {
	Version                 int                 `json:"version"`
	Name                    string              `json:"name"`
	Template                string              `json:"template"`
	Scope                   string              `json:"scope"`
	TeamID                  string              `json:"team_id"`
	Start                   string              `json:"start"`
	End                     string              `json:"end"`
	Period                  string              `json:"period"`
	SourcePeriod            string              `json:"source_period,omitempty"`
	Timezone                string              `json:"timezone"`
	Compare                 bool                `json:"compare"`
	GroupMode               string              `json:"group_mode"`
	Dimensions              []string            `json:"dimensions"`
	Metrics                 []string            `json:"metrics"`
	Filters                 map[string][]string `json:"filters"`
	Sections                []string            `json:"sections"`
	ScenarioDiscountPercent float64             `json:"scenario_discount_percent"`
	// Precision selects how percentile metrics are computed: "approximate"
	// (default; cube histograms) or "exact" (raw log, nearest rank), which
	// is limited to windows of at most ExactMaxWindow.
	Precision string `json:"precision,omitempty"`
	// TopN caps grouped tables: only the N largest groups (ranked by
	// TopNMetric, descending) are kept and every other group is combined
	// into one "Other" row (Row.Other) whose additive metrics are the exact
	// sums of the rows it replaces and whose distinct counts and ratios are
	// recomputed exactly from the combined requests. Keys are table ids:
	// MainTable for the primary table, a section id (e.g. "executive_users"),
	// or "*" for every grouped table without its own entry. Unset keeps
	// every group; the engine's hard group cap still applies.
	TopN map[string]int `json:"top_n,omitempty"`
	// TopNMetric ranks the groups; empty or absent from a table uses that
	// table's first metric.
	TopNMetric string `json:"top_n_metric,omitempty"`
	// CompareTo selects the baseline when Compare is on (see
	// CompareToPrevious, CompareToLastYear, CompareToCustom); empty is
	// CompareToPrevious. CompareStart/CompareEnd (RFC 3339) bound a custom
	// baseline.
	CompareTo    string `json:"compare_to,omitempty"`
	CompareStart string `json:"compare_start,omitempty"`
	CompareEnd   string `json:"compare_end,omitempty"`
	// CompareHighlightPercent marks changes of at least this many percent
	// (either direction) in the reader and the rule-based comparison
	// section; 0 keeps the section's default (50) and marks nothing.
	CompareHighlightPercent float64 `json:"compare_highlight_percent,omitempty"`
	// Parameters lists the fields a saved report asks for at run time
	// (ParameterTeam, ParameterModel, ParameterPeriod).
	Parameters []string `json:"parameters,omitempty"`
	// Calculated adds up to CalcMax columns computed from the report's
	// metrics with a safe formula (see calc.go), evaluated after
	// aggregation on the primary table's rows and the totals.
	Calculated []CalculatedField `json:"calculated,omitempty"`
	// Pivot opens a two-grouping table as a pivot table (rows x columns
	// of one metric) and adds it to spreadsheet exports. Keys are table
	// ids, as in TopN.
	Pivot map[string]PivotSpec `json:"pivot,omitempty"`
	// Finance tunes the finance sections (forecast, chargeback; finance.go).
	Finance *FinanceOptions `json:"finance,omitempty"`
	// SLA, Migration and Credentials configure the provider_sla,
	// migration and credentials families (see ops.go).
	SLA         *SLATarget      `json:"sla,omitempty"`
	Migration   *MigrationSpec  `json:"migration,omitempty"`
	Credentials *CredentialSpec `json:"credentials,omitempty"`
}

// MainTable is the table id of a result's primary grouped table (Result.Rows)
// in TopN, section paging and exports.
const MainTable = "main"

// OtherValue is the dimension value of a TopN "Other" row.
const OtherValue = "(other)"

// TopNMax bounds a TopN entry.
const TopNMax = 10000

// TopNInfo describes how a TopN cap shaped one table.
type TopNInfo struct {
	N      int    `json:"n"`
	Metric string `json:"metric"`
	// Groups is how many groups the table had before the cap.
	Groups int `json:"groups"`
	// OtherGroups is how many of them the Other row combines (0: no Other
	// row, every group is shown).
	OtherGroups int `json:"other_groups"`
}

// Note is the plain-language disclosure of a cap that produced an Other row
// ("" when every group is shown). Other is never produced silently.
func (t *TopNInfo) Note() string {
	if t == nil || t.OtherGroups == 0 {
		return ""
	}
	return fmt.Sprintf("Showing the top %d of %d groups by %s. The other %d groups are combined into one \"Other\" row: its counts, tokens and costs are exact sums, and its distinct users and rates are computed exactly over the combined requests.", t.N, t.Groups, label(t.Metric), t.OtherGroups)
}

// TopNFor returns the cap and ranking metric for one table of d (n 0: no cap).
func TopNFor(d Definition, table string, metrics []string) (n int, metric string) {
	n, ok := d.TopN[table]
	if !ok {
		n = d.TopN["*"]
	}
	if n <= 0 || len(metrics) == 0 {
		return 0, ""
	}
	metric = metrics[0]
	for _, m := range metrics {
		if m == d.TopNMetric {
			metric = m
		}
	}
	return n, metric
}

// Percentile precision modes.
const (
	PrecisionApproximate = "approximate"
	PrecisionExact       = "exact"
)

// ExactMaxWindow is the longest report period exact precision accepts: the
// raw log must be read row by row for nearest-rank percentiles.
const ExactMaxWindow = 7 * 24 * time.Hour

// Approx marks a metric value as a histogram estimate: the exact value lies
// in [Low, High].
type Approx struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

// QueryPlan describes where a result's figures came from.
type QueryPlan struct {
	// Engine is "planner" (hourly cube for whole hours plus raw edges,
	// aggregated in SQL) or "raw" (every matching request read).
	Engine string `json:"engine"`
	// Precision is "approximate" (percentiles from histograms; see the
	// approx fields) or "exact".
	Precision string `json:"precision"`
	// Fallback says why the raw engine answered, when it did.
	Fallback string `json:"fallback,omitempty"`
	// CubeWatermark: the cube is complete for whole hours before it.
	CubeWatermark *time.Time   `json:"cube_watermark,omitempty"`
	Periods       []PlanPeriod `json:"periods"`
}

// PlanPeriod is one queried interval's source breakdown.
type PlanPeriod struct {
	Period string    `json:"period"` // "current" or "previous"
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	// CubeHours whole hours were read from the cube (CubeRows rows);
	// RawRanges raw intervals were read from the request log.
	CubeHours int   `json:"cube_hours"`
	CubeRows  int64 `json:"cube_rows"`
	RawRanges int   `json:"raw_ranges"`
	// RawRows is the number of matching raw requests read.
	RawRows int64 `json:"raw_rows"`
	// LatestEventAt is the newest included request.
	LatestEventAt *time.Time `json:"latest_event_at,omitempty"`
}
type Scope struct {
	UserID    string   `json:"user_id"`
	TeamIDs   []string `json:"team_ids"`
	Admin     bool     `json:"admin"`
	HideCosts bool     `json:"-"`
}
type Column struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Unit  string `json:"unit"`
	// PerUnit marks a money column whose values are amounts per request (or
	// per token...): an average or a money/count ratio, not a total. Such
	// amounts show exactly (six decimals under one cent) where money totals
	// read "<$0.01".
	PerUnit bool `json:"per_unit,omitempty"`
}

// valueUnit is the unit a column's values are formatted in: a per-unit money
// column formats as unitUSDPerUnit, every other column in its own unit.
func (c Column) valueUnit() string {
	if c.PerUnit && strings.EqualFold(strings.TrimSpace(c.Unit), "usd") {
		return unitUSDPerUnit
	}
	return c.Unit
}

type Row struct {
	Dimensions map[string]string   `json:"dimensions"`
	Values     map[string]*float64 `json:"values"`
	// Approx lists the values that are histogram estimates, with bounds.
	Approx map[string]Approx `json:"approx,omitempty"`
	// Other marks the row that combines the groups a TopN cap left out.
	Other bool `json:"other,omitempty"`
}
type Result struct {
	Version            int                 `json:"version"`
	Definition         Definition          `json:"definition"`
	GeneratedAt        time.Time           `json:"generated_at"`
	DataCutoff         time.Time           `json:"data_cutoff"`
	Start              time.Time           `json:"start"`
	End                time.Time           `json:"end"`
	Columns            []Column            `json:"columns"`
	Rows               []Row               `json:"rows"`
	Totals             map[string]*float64 `json:"totals"`
	PreviousTotals     map[string]*float64 `json:"previous_totals"`
	ComparisonReliable *bool               `json:"comparison_reliable,omitempty"`
	ComparisonWarnings []string            `json:"comparison_warnings,omitempty"`
	Warnings           []string            `json:"warnings"`
	Sections           []Section           `json:"sections"`
	SourceRows         int64               `json:"source_rows"`
	// TotalsApprox and PreviousTotalsApprox mark estimated totals.
	TotalsApprox         map[string]Approx `json:"totals_approx,omitempty"`
	PreviousTotalsApprox map[string]Approx `json:"previous_totals_approx,omitempty"`
	// DataAsOf: every request created before this instant (and committed
	// when the report ran) is included.
	DataAsOf *time.Time `json:"data_as_of,omitempty"`
	Plan     *QueryPlan `json:"plan,omitempty"`
	// RowsTopN describes the TopN cap of the primary table, when set.
	RowsTopN *TopNInfo `json:"rows_top_n,omitempty"`
	// RowCount is the primary table's full row count. It is set on saved
	// results; when Paged, Rows holds only the first rows (a preview).
	RowCount int `json:"row_count,omitempty"`
	// Paged means the stored result is a summary: tables with Paged set
	// carry a preview, and their rows are read with the section endpoint
	// (GET /reports/runs/{id}/sections/{section}).
	Paged bool `json:"paged,omitempty"`
	// Comparison describes the baseline period (Compare on).
	Comparison *Comparison `json:"comparison,omitempty"`
}
type Section struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Columns []Column `json:"columns"`
	Rows    []Row    `json:"rows"`
	Notes   []string `json:"notes"`
	// TopN describes the section's TopN cap, when set.
	TopN *TopNInfo `json:"top_n,omitempty"`
	// RowCount is the full row count on saved results; Paged means Rows is
	// a preview of the first rows.
	RowCount int  `json:"row_count,omitempty"`
	Paged    bool `json:"paged,omitempty"`
}

// DataThrough is the instant every export states as "Data through": the
// executor's data_as_of when known, else the data cutoff.
func (r Result) DataThrough() time.Time {
	if r.DataAsOf != nil && !r.DataAsOf.IsZero() {
		return *r.DataAsOf
	}
	return r.DataCutoff
}

type CatalogItem struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Unit        string `json:"unit"`
	Description string `json:"description"`
}
type Catalog struct {
	Version    int           `json:"version"`
	Dimensions []CatalogItem `json:"dimensions"`
	Metrics    []CatalogItem `json:"metrics"`
	Templates  []Definition  `json:"templates"`
}

const dimensionIDs = "user team group model upstream requested_model modality model_family provider hosting client_app billing_source project cost_center service_token status error endpoint day week month"
const metricIDs = "requests tokens_in tokens_out tokens_cached cost_usd errors success_rate latency_p50_ms latency_p95_ms ttfb_p95_ms cache_hit_rate active_users quota_denials security_blocks fallbacks estimated_requests unpriced_requests classifier_runs classifier_cost_usd"
const baseFamilyIDs = "executive usage adoption portfolio quotas reliability efficiency integrations governance data_quality"
const familyIDs = baseFamilyIDs + " " + opsFamilyIDs
const templateIDs = familyIDs + " team_usage"

func contains(list, id string) bool {
	for _, s := range strings.Fields(list) {
		if s == id {
			return true
		}
	}
	return false
}
func label(id string) string {
	labels := map[string]string{
		"team_usage": "Team usage",
		"executive":  "Executive overview", "usage": "Usage and cost allocation", "adoption": "Adoption and engagement", "portfolio": "Model portfolio", "quotas": "Quotas and budgets", "reliability": "Reliability and performance", "efficiency": "Efficiency and optimization", "integrations": "Applications and integrations", "governance": "Governance and security", "data_quality": "Data quality and reconciliation",
		"tokens_in": "Input tokens", "tokens_out": "Output tokens", "tokens_cached": "Cached input tokens", "cost_usd": "Recorded cost (USD)", "latency_p50_ms": "Median latency", "latency_p95_ms": "95th-percentile latency", "ttfb_p95_ms": "95th-percentile time to first byte", "requested_model": "Requested model or alias", "client_app": "Application", "billing_source": "Paid by (organization or personal plan)", "service_token": "Service credential", "modality": "Request modality", "unpriced_requests": "Requests with incomplete pricing", "estimated_requests": "Requests with estimated usage", "classifier_runs": "Classifier runs", "classifier_cost_usd": "Cost of classifier runs (USD)",
	}
	if text, ok := labels[id]; ok {
		return text
	}
	if text, ok := financeLabels[id]; ok {
		return text
	}
	if text, ok := opsLabels[id]; ok {
		return text
	}
	if IsCalcKey(id) {
		if _, suffix := CompareBase(id); suffix == "" {
			text := strings.ReplaceAll(strings.TrimPrefix(id, CalcKeyPrefix), "_", " ")
			return "Calculated: " + text
		}
	}
	if m, suffix := CompareBase(id); suffix != "" {
		switch suffix {
		case SuffixPrevious:
			return label(m) + " (comparison period)"
		case SuffixChange:
			return label(m) + " change"
		default:
			return label(m) + " change %"
		}
	}
	text := strings.ReplaceAll(id, "_", " ")
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}
func metricUnit(id string) string {
	switch {
	case id == "cost_usd", id == "classifier_cost_usd":
		return "USD"
	case strings.HasSuffix(id, "_ms"):
		return "ms"
	case strings.HasSuffix(id, "_rate"):
		return "ratio"
	case strings.HasPrefix(id, "tokens_"):
		return "tokens"
	default:
		return "count"
	}
}

// GetCatalog returns fresh mutable copies. Template defaults are explicit;
// callers must apply their own defaults to ad-hoc definitions before Validate.
func GetCatalog() Catalog {
	c := Catalog{Version: 1}
	for _, id := range strings.Fields(dimensionIDs) {
		c.Dimensions = append(c.Dimensions, CatalogItem{id, label(id), "", "Group or filter by " + label(id)})
	}
	for _, id := range strings.Fields(metricIDs) {
		c.Metrics = append(c.Metrics, CatalogItem{id, label(id), metricUnit(id), "Observed " + label(id) + "; unavailable values are null"})
	}
	metrics := [][]string{{"requests", "cost_usd", "active_users"}, {"requests", "tokens_in", "tokens_out"}, {"active_users", "requests"}, {"requests", "cost_usd"}, {"quota_denials", "requests"}, {"errors", "success_rate", "latency_p95_ms"}, {"cache_hit_rate", "cost_usd"}, {"requests", "errors"}, {"security_blocks", "quota_denials"}, {"estimated_requests", "unpriced_requests"}, {"requests", "tokens_in", "tokens_out", "cost_usd"}}
	dims := [][]string{{"day"}, {"model"}, {"user"}, {"model_family"}, {"team"}, {"upstream"}, {"model"}, {"client_app"}, {"user"}, {"model"}, {"team", "model"}}
	for i, id := range strings.Fields(baseFamilyIDs + " team_usage") {
		section := id
		if id == "team_usage" {
			// The primary table groups by team and model; reuse the existing
			// usage-over-time analysis rather than requiring a new engine family.
			section = "usage"
		}
		c.Templates = append(c.Templates, Definition{Version: 1, Name: label(id), Template: id, Scope: "self", Period: "last_30_days", Timezone: "UTC", GroupMode: "historical", Dimensions: dims[i], Metrics: metrics[i], Sections: []string{section}, Filters: map[string][]string{}})
	}
	c.Templates = append(c.Templates, financeTemplates()...)
	c.Templates = append(c.Templates, opsTemplates()...)
	return c
}

// RedactCosts returns an independent snapshot containing only explicit known
// nonmonetary schemas. Titles and free-form financial commentary are withheld.
// Entity display labels are identifiers, not financial metrics.
func RedactCosts(r Result) Result {
	out := r
	// Calculated columns that show no money stay, named by their formula
	// (a free-text name is withheld like report titles).
	safeCalc := []CalculatedField{}
	for i, f := range r.Definition.Calculated {
		if !calcUsesCost(f) {
			name := "Calculated: " + f.Expression
			if utf8.RuneCountInString(name) > CalcLabelMax {
				name = fmt.Sprintf("Calculated column %d", i+1)
			}
			safeCalc = append(safeCalc, CalculatedField{Key: f.Key, Label: name, Expression: f.Expression, Unit: f.Unit})
		}
	}
	calcLabel := func(key string) (string, bool) {
		m, suffix := CompareBase(key)
		if m == "" {
			m = key
		}
		for _, f := range safeCalc {
			if f.Key == m {
				switch suffix {
				case SuffixPrevious:
					return f.Label + " (comparison period)", true
				case SuffixChange:
					return f.Label + " change", true
				case SuffixChangeRatio:
					return f.Label + " change %", true
				}
				return f.Label, true
			}
		}
		return "", false
	}
	redact := func(id string, cols []Column, rows []Row) ([]Column, []Row, func(map[string]*float64) map[string]*float64) {
		metrics := ""
		for _, k := range strings.Fields(metricIDs) {
			if k != "cost_usd" && k != "classifier_cost_usd" {
				metrics += " " + k
			}
		}
		for _, f := range safeCalc {
			metrics += " " + f.Key
		}
		for _, k := range strings.Fields(metrics) {
			metrics += " " + k + SuffixPrevious + " " + k + SuffixChange + " " + k + SuffixChangeRatio
		}
		dimensions := dimensionIDs
		for _, k := range strings.Fields(dimensionIDs) {
			dimensions += " " + k + "_label"
		}
		switch id {
		case "adoption":
			metrics += " eligible_users_current active_eligible_users adoption_ratio_current_census"
		case "efficiency_ratios":
			metrics += " output_input_ratio"
		case "cost_coverage":
			metrics += " priced_requests known_free_requests disabled_cost_requests unknown_cost_requests"
		case "data_quality":
			metrics += " unknown_group_requests unknown_classification_requests incomplete_requests disabled_cost_requests unknown_cost_requests"
		case "quota_history_coverage":
			metrics += " recorded_policy_versions"
		case "quota_windows":
			metrics += " limit observed utilization"
			dimensions += " quota policy_version window_start window_end metric"
		case "comparison":
			for _, k := range strings.Fields(metrics) {
				metrics += " " + k + "_relative_change " + k + "_outlier"
			}
		default:
			if keys, ok := opsSectionKeys[id]; ok {
				metrics += " " + keys[0]
				dimensions += " " + keys[1]
			}
		}
		// Unit declarations only narrow the schema, and apply to this table only.
		blocked := map[string]bool{}
		for _, c := range cols {
			if _, calc := calcLabel(c.Key); !contains("count tokens ms ratio percent", strings.ToLower(c.Unit)) && c.Unit != "" && (!calc || c.Unit != CalcUnitNumber) {
				blocked[c.Key] = true
			}
		}
		values := func(in map[string]*float64) map[string]*float64 {
			if in == nil {
				return nil
			}
			m := map[string]*float64{}
			for k, v := range in {
				if contains(metrics, k) && !blocked[k] {
					if v == nil {
						m[k] = nil
					} else {
						x := *v
						m[k] = &x
					}
				}
			}
			return m
		}
		var cc []Column
		if cols != nil {
			cc = []Column{}
		}
		for _, c := range cols {
			if !blocked[c.Key] && (contains(metrics, c.Key) || contains(dimensions, c.Key)) {
				unit := ""
				if contains(metrics, c.Key) {
					unit = metricUnit(c.Key)
					if c.Unit != "" {
						unit = strings.ToLower(c.Unit)
					}
					if strings.Contains(c.Key, "ratio") || strings.HasSuffix(c.Key, "_relative_change") || strings.HasSuffix(c.Key, SuffixChangeRatio) || c.Key == "utilization" {
						unit = "ratio"
					}
				}
				title := label(c.Key)
				if t, ok := calcLabel(c.Key); ok {
					title = t
					unit = c.Unit
				}
				cc = append(cc, Column{Key: c.Key, Label: title, Unit: unit, PerUnit: c.PerUnit})
			}
		}
		var rr []Row
		if rows != nil {
			rr = []Row{}
		}
		for _, row := range rows {
			// Quota quantities inherit the row's metric, not the generic column unit.
			// Unknown/missing metrics fail closed, including legacy snapshots.
			if id == "quota_windows" && !contains("requests tokens_in tokens_out", row.Dimensions["metric"]) {
				continue
			}
			var dd map[string]string
			if row.Dimensions != nil {
				dd = map[string]string{}
				for k, v := range row.Dimensions {
					if contains(dimensions, k) && !blocked[k] {
						dd[k] = v
					}
				}
			}
			rr = append(rr, Row{Dimensions: dd, Values: values(row.Values), Approx: keepApprox(row.Approx, values(row.Values)), Other: row.Other})
		}
		return cc, rr, values
	}
	var values func(map[string]*float64) map[string]*float64
	out.Columns, out.Rows, values = redact("", r.Columns, r.Rows)
	out.Totals = values(r.Totals)
	out.PreviousTotals = values(r.PreviousTotals)
	out.TotalsApprox = keepApprox(r.TotalsApprox, out.Totals)
	out.PreviousTotalsApprox = keepApprox(r.PreviousTotalsApprox, out.PreviousTotals)
	out.Definition.Name = "Usage report (costs disabled)"
	// Only exact built-in titles (including their already-redacted form) are
	// safe to retain. Never pass through arbitrary saved report names.
	if contains(templateIDs, r.Definition.Template) {
		canonical := label(r.Definition.Template)
		safe := canonical
		switch r.Definition.Template {
		case "usage":
			safe = "Usage and allocation"
		case "quotas":
			safe = "Quotas"
		}
		if r.Definition.Name == canonical || r.Definition.Name == safe {
			out.Definition.Name = safe
		}
	}
	out.Definition.ScenarioDiscountPercent = 0
	out.Definition.Finance = redactFinance(r.Definition.Finance)
	if r.Comparison != nil {
		c := *r.Comparison
		out.Comparison = &c
	}
	out.Definition.Dimensions = append([]string(nil), r.Definition.Dimensions...)
	out.Definition.Sections = append([]string(nil), r.Definition.Sections...)
	out.Definition.Calculated = nil
	if len(safeCalc) > 0 {
		out.Definition.Calculated = safeCalc
	}
	out.Definition.Pivot = nil
	for k, p := range r.Definition.Pivot {
		if _, ok := values(map[string]*float64{p.Metric: nil})[p.Metric]; ok {
			if out.Definition.Pivot == nil {
				out.Definition.Pivot = map[string]PivotSpec{}
			}
			out.Definition.Pivot[k] = p
		}
	}
	out.Definition.Metrics = []string{}
	for _, k := range r.Definition.Metrics {
		if _, ok := values(map[string]*float64{k: nil})[k]; ok {
			out.Definition.Metrics = append(out.Definition.Metrics, k)
		}
	}
	if r.Definition.Filters != nil {
		out.Definition.Filters = map[string][]string{}
		for k, v := range r.Definition.Filters {
			if contains(dimensionIDs, k) {
				out.Definition.Filters[k] = append([]string(nil), v...)
			}
		}
	}
	out.Sections = nil
	// Enumerated producer outputs, not arbitrary family-prefix passthrough.
	const analyses = "executive_users executive_models adoption_users portfolio_modality portfolio_model_family portfolio_provider portfolio_hosting portfolio_model reliability_errors efficiency_ratios integrations_client_app integrations_service_token integrations_endpoint cost_coverage quota_history_coverage quota_windows comparison"
	for _, s := range r.Sections {
		if !contains(familyIDs, s.ID) && !contains(analyses, s.ID) && !opsSection(s.ID) {
			continue
		}
		cc, rr, _ := redact(s.ID, s.Columns, s.Rows)
		out.Sections = append(out.Sections, Section{ID: s.ID, Title: label(s.ID), Columns: cc, Rows: rr, Notes: safeOperationalNotices(s.Notes), TopN: s.TopN, RowCount: s.RowCount, Paged: s.Paged})
	}
	out.ComparisonWarnings = nil
	if r.ComparisonReliable != nil {
		reliable := *r.ComparisonReliable
		out.ComparisonReliable = &reliable
		if !reliable {
			out.ComparisonWarnings = []string{"Comparison unavailable: coverage or baseline confidence is insufficient; changes and outlier flags are unavailable."}
		}
	}
	if len(r.ComparisonWarnings) > 0 && len(out.ComparisonWarnings) == 0 {
		out.ComparisonWarnings = []string{"Comparison caveats apply; original free-text details withheld in cost-disabled mode."}
	}
	out.ComparisonWarnings = append(out.ComparisonWarnings, safeOperationalNotices(r.ComparisonWarnings)...)
	out.Warnings = append(safeOperationalNotices(r.Warnings), "Original free-text warnings and notes withheld in cost-disabled mode; data-quality caveats may apply", "Cost reporting disabled for this deployment")
	if financeRequested(r.Definition) {
		out.Warnings = append(out.Warnings, FinanceHiddenNote)
	}
	return out
}

// safeOperationalNotices recognizes fixed producer messages and typed timestamps,
// never a keyword-based free-text pass. Unknown messages remain withheld.
func safeOperationalNotices(in []string) []string {
	out := []string{}
	for _, text := range in {
		prefix := ""
		body := text
		if strings.HasPrefix(body, "Previous period: ") {
			prefix = "Previous period: "
			body = strings.TrimPrefix(body, prefix)
		}
		safe := ""
		switch body {
		case "No matching recorded requests in this interval.",
			"No matching retained events; coverage start unavailable.",
			"Requested period is provisional: event timestamps are limited to data_cutoff; later-arriving records may change totals.",
			"Groups represent a current-member cohort, not historical membership.",
			"Group/team rows overlap and are nonadditive; totals count each request once.",
			"Historical group membership is unknown for some requests; current membership was not inferred.",
			"Some historical model classification is unknown.",
			"Status 0 is incomplete, not a successful response or an HTTP error.",
			"Current period precedes retention_before; comparison coverage is incomplete.",
			"Current period is provisional; comparison coverage is incomplete at data_cutoff.",
			"Comparison coverage is incomplete; recorded totals remain visible but changes/outlier flags are unavailable.",
			"No visible quota history for this interval; historical limits and utilization are unavailable.",
			"Some quota windows lack complete policy/usage coverage; utilization is null rather than a broad-range/current-limit ratio.",
			"Only recorded versions; no current policy is invented for earlier periods. Baselines apply only from their effective timestamp.",
			"Snapshot absence is historical unknown. Current memberships and taxonomy do not backfill facts. Earliest retained event is not proof of complete historical coverage.",
			"Denominator: currently active users in the authorized scope, not a reconstructed historical census. Numerator: those eligible users with matching recorded activity after report filters; filters narrow activity, not census eligibility.",
			"Every overlapping UTC calendar window is shown. Rolling windows are evaluated at the policy/report endpoint. Utilization is null unless the complete window is retained, inside the report, unfiltered and covered by the same historical policy. Values are observations, not live enforcement state.",
			"Output/input token ratio; null when no input tokens are observed.",
			CompareUnmatchedNote:
			safe = body
		}
		for _, pattern := range [][2]string{
			{"Coverage marker retention_before: ", ""},
			{"Earliest matching retained event: ", ""},
			{"Requested period precedes retention_before ", "; retained records cannot establish complete coverage."},
			{"Previous period precedes retention_before ", "; retained records cannot establish complete comparison coverage."},
		} {
			if strings.HasPrefix(body, pattern[0]) && strings.HasSuffix(body, pattern[1]) {
				stamp := strings.TrimSuffix(strings.TrimPrefix(body, pattern[0]), pattern[1])
				if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
					safe = pattern[0] + at.Format(time.RFC3339Nano) + pattern[1]
				}
			}
		}
		if safe != "" {
			out = append(out, prefix+safe)
		}
	}
	return out
}

// Validate requires explicit version, scope, period, timezone and group mode.
// Custom intervals are limited to 366 elapsed days; exceeding the bound errors,
// never truncates. Scope authorization is the caller's responsibility.
func Validate(d Definition) error {
	if d.Version != 1 {
		return fmt.Errorf("unsupported definition version %d", d.Version)
	}
	if !contains("self team organization", d.Scope) {
		return fmt.Errorf("invalid scope")
	}
	if (d.Scope == "team") != (d.TeamID != "") {
		return fmt.Errorf("team_id is required only for team scope")
	}
	if d.Timezone == "" || d.Timezone == "Local" {
		return fmt.Errorf("explicit IANA timezone required")
	}
	if _, err := time.LoadLocation(d.Timezone); err != nil {
		return fmt.Errorf("timezone: %w", err)
	}
	if !contains("historical current", d.GroupMode) {
		return fmt.Errorf("invalid group_mode")
	}
	if d.Template != "" && !contains(templateIDs, d.Template) && !IsFinanceFamily(d.Template) {
		return fmt.Errorf("invalid template")
	}
	if len(d.Dimensions) > 3 {
		return fmt.Errorf("at most three dimensions")
	}
	if len(d.Metrics) == 0 {
		return fmt.Errorf("at least one metric required")
	}
	check := func(values []string, allowed string) error {
		seen := map[string]bool{}
		for _, v := range values {
			if !contains(allowed, v) || seen[v] {
				return fmt.Errorf("unknown or duplicate field %q", v)
			}
			seen[v] = true
		}
		return nil
	}
	if err := check(d.Dimensions, dimensionIDs); err != nil {
		return err
	}
	if err := check(d.Metrics, metricIDs); err != nil {
		return err
	}
	if err := check(d.Sections, familyIDs+" "+financeTemplateIDs); err != nil {
		return err
	}
	for k, v := range d.Filters {
		if !contains(dimensionIDs, k) {
			return fmt.Errorf("unknown filter %q", k)
		}
		if len(v) == 0 {
			return fmt.Errorf("empty filter %q", k)
		}
		for _, s := range v {
			if strings.ContainsRune(s, 0) {
				return fmt.Errorf("NUL in filter")
			}
		}
	}
	for k, n := range d.TopN {
		if k == "" || len(k) > 64 || strings.Trim(k, "abcdefghijklmnopqrstuvwxyz0123456789_*") != "" || (strings.Contains(k, "*") && k != "*") {
			return fmt.Errorf("invalid top_n table %q", k)
		}
		if n < 1 || n > TopNMax {
			return fmt.Errorf("top_n must be within 1..%d", TopNMax)
		}
	}
	if d.TopNMetric != "" && !contains(metricIDs, d.TopNMetric) {
		return fmt.Errorf("unknown top_n_metric %q", d.TopNMetric)
	}
	if err := validateCompare(d); err != nil {
		return err
	}
	if err := validateParameters(d); err != nil {
		return err
	}
	if errs := ValidateCalculated(d.Calculated, d.Metrics); len(errs) > 0 {
		return errs
	}
	if err := validatePivot(d); err != nil {
		return err
	}
	if err := validateFinance(d); err != nil {
		return err
	}
	if err := validateOps(d); err != nil {
		return err
	}
	if math.IsNaN(d.ScenarioDiscountPercent) || math.IsInf(d.ScenarioDiscountPercent, 0) || d.ScenarioDiscountPercent < 0 || d.ScenarioDiscountPercent > 100 {
		return fmt.Errorf("discount must be finite and within 0..100")
	}
	if !contains(Periods, d.Period) {
		return fmt.Errorf("invalid period")
	}
	if d.SourcePeriod != "" && !contains(Periods, d.SourcePeriod) {
		return fmt.Errorf("invalid source period")
	}
	switch d.Precision {
	case "", PrecisionApproximate:
	case PrecisionExact:
		if err := exactWindowOK(d); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid precision %q: use approximate or exact", d.Precision)
	}
	if d.Period == "custom" {
		_, _, err := customPeriod(d)
		return err
	}
	if d.Start != "" || d.End != "" {
		return fmt.Errorf("start/end only permitted for custom period")
	}
	return nil
}

// exactWindowOK limits exact precision to periods the raw log can answer row
// by row.
func exactWindowOK(d Definition) error {
	long := fmt.Errorf("exact precision is limited to periods of at most 7 days; use approximate precision or a shorter period")
	switch d.Period {
	case "today", "yesterday", "last_7_days":
		return nil
	case "custom":
		s, e, err := customPeriod(d)
		if err != nil {
			return err
		}
		// Seven calendar days last an hour longer in the week the clocks go
		// back.
		if e.Sub(s) > ExactMaxWindow {
			loc, err := time.LoadLocation(d.Timezone)
			if err != nil || e.After(s.In(loc).AddDate(0, 0, 7)) {
				return long
			}
		}
		return nil
	}
	return long
}
func customPeriod(d Definition) (time.Time, time.Time, error) {
	s, err := time.Parse(time.RFC3339, d.Start)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("start: %w", err)
	}
	e, err := time.Parse(time.RFC3339, d.End)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("end: %w", err)
	}
	if !s.Before(e) || e.Sub(s) > 366*24*time.Hour {
		return time.Time{}, time.Time{}, fmt.Errorf("interval must be positive and at most 366 days")
	}
	return s, e, nil
}

// Periods lists every accepted period name. Rolling periods (last_N_days)
// end now; "to date" periods (today, this_month, this_quarter, year_to_date)
// run from the start of the local calendar unit to now; yesterday,
// previous_month and previous_quarter are complete local calendar units.
const Periods = "custom today yesterday last_7_days last_30_days last_90_days this_month previous_month this_quarter previous_quarter year_to_date"

// ResolvePeriod returns [start,end). Rolling periods end at now and subtract
// local calendar days, preserving wall-clock time across DST (not fixed hours).
func ResolvePeriod(d Definition, now time.Time) (start, end time.Time, err error) {
	if err = Validate(d); err != nil {
		return
	}
	if d.Period == "custom" {
		return customPeriod(d)
	}
	loc, _ := time.LoadLocation(d.Timezone)
	n := now.In(loc)
	end = n
	midnight := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	quarter := time.Date(n.Year(), n.Month()-(n.Month()-1)%3, 1, 0, 0, 0, 0, loc)
	switch d.Period {
	case "today":
		start = midnight
	case "yesterday":
		end = midnight
		start = midnight.AddDate(0, 0, -1)
	case "last_7_days":
		start = end.AddDate(0, 0, -7)
	case "last_30_days":
		start = end.AddDate(0, 0, -30)
	case "last_90_days":
		start = end.AddDate(0, 0, -90)
	case "this_month":
		start = time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, loc)
	case "previous_month":
		end = time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, loc)
		start = end.AddDate(0, -1, 0)
	case "this_quarter":
		start = quarter
	case "previous_quarter":
		end = quarter
		start = quarter.AddDate(0, -3, 0)
	case "year_to_date":
		start = time.Date(n.Year(), 1, 1, 0, 0, 0, 0, loc)
	}
	// A "to date" period asked for exactly at its first instant would be
	// empty; keep it a valid (one second) interval.
	if !start.Before(end) {
		end = start.Add(time.Second)
	}
	return
}

// keepApprox copies the approximation marks of the values kept.
func keepApprox(in map[string]Approx, kept map[string]*float64) map[string]Approx {
	var out map[string]Approx
	for k, a := range in {
		if _, ok := kept[k]; ok {
			if out == nil {
				out = map[string]Approx{}
			}
			out[k] = a
		}
	}
	return out
}
