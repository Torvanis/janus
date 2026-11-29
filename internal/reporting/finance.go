package reporting

import (
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Finance report types (review item 15, part A):
//
//   - forecast: month-to-date (or quarter/year-to-date) spend projected to
//     the end of the period at the average and at the recent daily rate,
//     compared with reporting budgets and cost spending limits.
//   - chargeback: spend allocated to cost centers, projects or teams, with
//     optional line items, subtotals, an unallocated bucket and an
//     invoice-style PDF.
//
// Both are section families (Definition.Sections) and built-in templates.
// Every figure comes from the report source, so the planner, chunked and
// raw engines give identical results. They show money only: with costs
// hidden, every finance section is withheld and a plain note says why.

// financeTemplateIDs are the finance section families and template ids.
const financeTemplateIDs = "forecast chargeback"

// Finance section ids.
const (
	SectionForecast          = "forecast"
	SectionForecastBudgets   = "forecast_budgets"
	SectionForecastDaily     = "forecast_daily"
	SectionChargeback        = "chargeback"
	SectionChargebackSummary = "chargeback_summary"
)

// Chargeback line types (the line_type dimension of the chargeback table).
const (
	LineItem        = "Line item"
	LineSubtotal    = "Subtotal"
	LineUnallocated = "Unallocated"
	LineTotal       = "Total"
)

// Finance option bounds.
const (
	FinanceTrendDaysDefault = 7
	FinanceTrendDaysMax     = 90
	FinanceAtRiskDefault    = 100
	FinanceBillToMax        = 120
	FinanceNoteMax          = 1000
)

// FinanceAllocations are the groupings chargeback can allocate spend by.
const FinanceAllocations = "cost_center project team"

// FinanceLineItems are the line-item groupings chargeback accepts
// (LineItemsNone: no line items, one line per allocation).
const FinanceLineItems = "model user provider model_family client_app service_token project cost_center team"

// LineItemsNone turns chargeback line items off.
const LineItemsNone = "none"

// FinanceOptions tunes the finance sections. Zero values take defaults.
type FinanceOptions struct {
	// TrendDays is the recent-trend window of the forecast (1..90,
	// default 7 days).
	TrendDays int `json:"trend_days,omitempty"`
	// AtRiskPercent flags a budget at risk when the high end of its
	// projection reaches this percent of the budget (1..1000, default 100).
	AtRiskPercent float64 `json:"at_risk_percent,omitempty"`
	// AllocateBy is the chargeback grouping: cost_center (default),
	// project or team.
	AllocateBy string `json:"allocate_by,omitempty"`
	// LineItems breaks each allocation down (default model; "none" for one
	// line per allocation).
	LineItems string `json:"line_items,omitempty"`
	// HideUnallocated leaves spend with no allocation out of the
	// chargeback table and its total (it is still stated in a note).
	HideUnallocated bool `json:"hide_unallocated,omitempty"`
	// BillTo and Note are printed on the invoice-style PDF.
	BillTo string `json:"bill_to,omitempty"`
	Note   string `json:"note,omitempty"`
}

// IsFinanceFamily reports whether id is a finance section family.
func IsFinanceFamily(id string) bool { return contains(financeTemplateIDs, id) }

// IsFinanceSection reports whether id is a section a finance family emits.
func IsFinanceSection(id string) bool {
	return contains(SectionForecast+" "+SectionForecastBudgets+" "+SectionForecastDaily+" "+SectionChargeback+" "+SectionChargebackSummary, id)
}

var financeLabels = map[string]string{
	"forecast":   "Spend forecast vs budget",
	"chargeback": "Chargeback and showback",
}

// ForecastTrendDays is the forecast's recent-trend window in days.
func ForecastTrendDays(d Definition) int {
	if d.Finance == nil || d.Finance.TrendDays <= 0 {
		return FinanceTrendDaysDefault
	}
	return d.Finance.TrendDays
}

// ForecastAtRiskPercent is the share of a budget that flags it at risk.
func ForecastAtRiskPercent(d Definition) float64 {
	if d.Finance == nil || d.Finance.AtRiskPercent <= 0 {
		return FinanceAtRiskDefault
	}
	return d.Finance.AtRiskPercent
}

// ChargebackAllocateBy is the chargeback's allocation grouping.
func ChargebackAllocateBy(d Definition) string {
	if d.Finance == nil || d.Finance.AllocateBy == "" {
		return "cost_center"
	}
	return d.Finance.AllocateBy
}

// ChargebackLineItems is the chargeback's line-item grouping ("" for none).
func ChargebackLineItems(d Definition) string {
	if d.Finance == nil || d.Finance.LineItems == "" {
		return "model"
	}
	if d.Finance.LineItems == LineItemsNone {
		return ""
	}
	return d.Finance.LineItems
}

// ForecastHorizon is the end of the period the forecast projects to: the
// end of the calendar unit of a "to date" period (today, this month, this
// quarter, year to date), else the period's own end (nothing to project).
// A frozen run's custom period keeps its named source period.
func ForecastHorizon(d Definition, start, end time.Time) time.Time {
	period := d.Period
	if period == "custom" && d.SourcePeriod != "" {
		period = d.SourcePeriod
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		loc = time.UTC
	}
	s := start.In(loc)
	var h time.Time
	switch period {
	case "today":
		h = s.AddDate(0, 0, 1)
	case "this_month":
		h = s.AddDate(0, 1, 0)
	case "this_quarter":
		h = s.AddDate(0, 3, 0)
	case "year_to_date":
		h = s.AddDate(1, 0, 0)
	default:
		return end
	}
	if h.Before(end) {
		return end
	}
	return h
}

// financeTemplates are the built-in finance templates.
func financeTemplates() []Definition {
	return []Definition{
		{Version: 1, Name: label("forecast"), Template: "forecast", Scope: "self", Period: "this_month", Timezone: "UTC", GroupMode: "historical",
			Dimensions: []string{"day"}, Metrics: []string{"cost_usd", "requests"}, Sections: []string{"forecast"}, Filters: map[string][]string{},
			Finance: &FinanceOptions{TrendDays: FinanceTrendDaysDefault, AtRiskPercent: FinanceAtRiskDefault}},
		{Version: 1, Name: label("chargeback"), Template: "chargeback", Scope: "self", Period: "previous_month", Timezone: "UTC", GroupMode: "historical",
			Dimensions: []string{"cost_center"}, Metrics: []string{"requests", "tokens_in", "tokens_out", "cost_usd"}, Sections: []string{"chargeback"}, Filters: map[string][]string{},
			Finance: &FinanceOptions{AllocateBy: "cost_center", LineItems: "model"}},
	}
}

// validateFinance checks the finance options.
func validateFinance(d Definition) error {
	f := d.Finance
	if f == nil {
		return nil
	}
	if f.TrendDays < 0 || f.TrendDays > FinanceTrendDaysMax {
		return fmt.Errorf("finance trend_days must be within 1..%d", FinanceTrendDaysMax)
	}
	if f.AtRiskPercent != f.AtRiskPercent || f.AtRiskPercent < 0 || f.AtRiskPercent > 1000 {
		return fmt.Errorf("finance at_risk_percent must be within 1..1000")
	}
	if f.AllocateBy != "" && !contains(FinanceAllocations, f.AllocateBy) {
		return fmt.Errorf("finance allocate_by must be one of: %s", strings.ReplaceAll(FinanceAllocations, " ", ", "))
	}
	if f.LineItems != "" && f.LineItems != LineItemsNone && !contains(FinanceLineItems, f.LineItems) {
		return fmt.Errorf("unknown finance line_items %q", f.LineItems)
	}
	if f.LineItems != "" && f.LineItems == ChargebackAllocateBy(d) {
		return fmt.Errorf("finance line_items must differ from allocate_by")
	}
	for _, t := range []struct {
		name, value string
		max         int
		lines       bool
	}{{"bill_to", f.BillTo, FinanceBillToMax, false}, {"note", f.Note, FinanceNoteMax, true}} {
		if !utf8.ValidString(t.value) || utf8.RuneCountInString(t.value) > t.max {
			return fmt.Errorf("finance %s must be at most %d characters", t.name, t.max)
		}
		for _, r := range t.value {
			if unicode.IsControl(r) && !(t.lines && r == '\n') {
				return fmt.Errorf("finance %s contains a control character", t.name)
			}
		}
	}
	return nil
}

// redactFinance keeps the structural finance options and withholds the
// free text (bill-to and note), like report titles in cost-hidden mode.
func redactFinance(f *FinanceOptions) *FinanceOptions {
	if f == nil {
		return nil
	}
	out := *f
	out.BillTo, out.Note = "", ""
	return &out
}

// FinanceHiddenNote is the plain note a cost-hidden result carries when its
// definition asks for finance sections.
const FinanceHiddenNote = "Spend forecasts and chargeback need recorded costs, which are turned off here, so those parts of the report are left out."

// financeRequested reports whether d asks for a finance section family.
func financeRequested(d Definition) bool {
	families := d.Sections
	if len(families) == 0 && d.Template != "" {
		families = []string{d.Template}
	}
	for _, f := range families {
		if IsFinanceFamily(f) {
			return true
		}
	}
	return false
}

// FinanceCSVSection is the index of the section a finance template's CSV
// export writes (the chargeback allocation table, or the forecast's budget
// table when it has rows); ok is false for every other report, whose CSV
// keeps the primary table.
func FinanceCSVSection(r Result) (int, bool) {
	want := ""
	switch r.Definition.Template {
	case "chargeback":
		want = SectionChargeback
	case "forecast":
		want = SectionForecastBudgets
	default:
		return 0, false
	}
	for i, s := range r.Sections {
		if s.ID == want && len(s.Columns) > 0 && (len(s.Rows) > 0 || s.RowCount > 0) {
			return i, true
		}
	}
	return 0, false
}
