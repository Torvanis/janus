package reporting

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func financeTemplate(t *testing.T, id string) Definition {
	t.Helper()
	for _, d := range GetCatalog().Templates {
		if d.Template == id {
			return d
		}
	}
	t.Fatalf("template %s missing", id)
	return Definition{}
}

func TestFinanceTemplatesAndValidation(t *testing.T) {
	f, c := financeTemplate(t, "forecast"), financeTemplate(t, "chargeback")
	if f.Name != "Spend forecast vs budget" || f.Period != "this_month" || strings.Join(f.Sections, ",") != "forecast" || f.Finance == nil {
		t.Fatalf("forecast template: %+v", f)
	}
	if c.Name != "Chargeback and showback" || strings.Join(c.Sections, ",") != "chargeback" || ChargebackAllocateBy(c) != "cost_center" || ChargebackLineItems(c) != "model" {
		t.Fatalf("chargeback template: %+v", c)
	}
	// Finance families combine with the others as extra sections.
	mixed := GetCatalog().Templates[0]
	mixed.Sections = []string{"executive", "forecast", "chargeback"}
	if err := Validate(mixed); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(*FinanceOptions){
		"trend":      func(o *FinanceOptions) { o.TrendDays = 91 },
		"negative":   func(o *FinanceOptions) { o.TrendDays = -1 },
		"risk":       func(o *FinanceOptions) { o.AtRiskPercent = 1001 },
		"alloc":      func(o *FinanceOptions) { o.AllocateBy = "model" },
		"line":       func(o *FinanceOptions) { o.LineItems = "day" },
		"same":       func(o *FinanceOptions) { o.AllocateBy, o.LineItems = "team", "team" },
		"bill_to":    func(o *FinanceOptions) { o.BillTo = strings.Repeat("x", FinanceBillToMax+1) },
		"control":    func(o *FinanceOptions) { o.BillTo = "a\nb" },
		"note":       func(o *FinanceOptions) { o.Note = strings.Repeat("x", FinanceNoteMax+1) },
		"note_ctrl":  func(o *FinanceOptions) { o.Note = "a\x00b" },
		"note_utf8":  func(o *FinanceOptions) { o.Note = "\xff" },
		"default_eq": func(o *FinanceOptions) { o.AllocateBy, o.LineItems = "cost_center", "cost_center" },
	}
	for name, mutate := range bad {
		d := financeTemplate(t, "chargeback")
		o := *d.Finance
		mutate(&o)
		d.Finance = &o
		if err := Validate(d); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	ok := financeTemplate(t, "chargeback")
	ok.Finance = &FinanceOptions{AllocateBy: "team", LineItems: LineItemsNone, HideUnallocated: true, BillTo: "Acme · Finance", Note: "Line one\nLine two"}
	if err := Validate(ok); err != nil || ChargebackLineItems(ok) != "" {
		t.Fatalf("valid options refused: %v", err)
	}
}

func TestForecastHorizon(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	d := financeTemplate(t, "forecast")
	d.Timezone = "America/New_York"
	now := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)
	start, end, err := ResolvePeriod(d, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := ForecastHorizon(d, start, end); !got.Equal(time.Date(2026, 4, 1, 0, 0, 0, 0, ny)) {
		t.Fatalf("month horizon %v", got)
	}
	// A frozen run keeps its named source period.
	frozen := d
	frozen.Period, frozen.SourcePeriod, frozen.Start, frozen.End = "custom", "this_month", start.Format(time.RFC3339), end.Format(time.RFC3339)
	if got := ForecastHorizon(frozen, start, end); !got.Equal(time.Date(2026, 4, 1, 0, 0, 0, 0, ny)) {
		t.Fatalf("frozen horizon %v", got)
	}
	for period, want := range map[string]time.Time{"this_quarter": time.Date(2026, 4, 1, 0, 0, 0, 0, ny), "year_to_date": time.Date(2027, 1, 1, 0, 0, 0, 0, ny), "today": time.Date(2026, 3, 16, 0, 0, 0, 0, ny)} {
		p := d
		p.Period = period
		s, e, _ := ResolvePeriod(p, now)
		if got := ForecastHorizon(p, s, e); !got.Equal(want) {
			t.Fatalf("%s horizon %v want %v", period, got, want)
		}
	}
	closed := d
	closed.Period = "previous_month"
	s, e, _ := ResolvePeriod(closed, now)
	if got := ForecastHorizon(closed, s, e); !got.Equal(e) {
		t.Fatal("a closed period projects past its end")
	}
}

// financeFixture is a small chargeback + forecast result as the store
// renders it.
func financeFixture() Result {
	r := fixture()
	for _, tpl := range GetCatalog().Templates {
		if tpl.Template == "chargeback" {
			r.Definition = tpl
		}
	}
	r.Definition.Finance = &FinanceOptions{AllocateBy: "cost_center", LineItems: "model", BillTo: "Acme Research", Note: "Questions: finance@example.test"}
	r.Columns = []Column{{Key: "cost_center", Label: "cost center", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "cost_usd", Label: "Cost", Unit: "USD"}}
	r.Rows = []Row{{Dimensions: map[string]string{"cost_center": "cc-1"}, Values: map[string]*float64{"requests": ptr(3), "cost_usd": ptr(12.5)}}}
	cols := []Column{{Key: "cost_center", Label: "cost center", Unit: ""}, {Key: "line_type", Label: "Line", Unit: ""}, {Key: "model", Label: "model", Unit: ""}, {Key: "model_label", Label: "model name (current)", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "tokens_in", Label: "Input tokens", Unit: "tokens"}, {Key: "tokens_out", Label: "Output tokens", Unit: "tokens"}, {Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}, {Key: "share", Label: "Share of spend", Unit: "ratio"}}
	row := func(dims map[string]string, req, cost float64) Row {
		return Row{Dimensions: dims, Values: map[string]*float64{"requests": ptr(req), "tokens_in": ptr(req * 10), "tokens_out": ptr(req), "cost_usd": ptr(cost), "share": ptr(cost / 20)}}
	}
	r.Sections = []Section{
		{ID: SectionChargeback, Title: "Chargeback by cost center", Columns: cols, Rows: []Row{
			row(map[string]string{"cost_center": "cc-1", "line_type": LineItem, "model": "m-1", "model_label": "Model Alpha"}, 2, 10),
			row(map[string]string{"cost_center": "cc-1", "line_type": LineItem, "model": "m-2", "model_label": "Model Beta"}, 1, 2.5),
			row(map[string]string{"cost_center": "cc-1", "line_type": LineSubtotal}, 3, 12.5),
			row(map[string]string{"cost_center": "(unknown)", "line_type": LineUnallocated}, 1, 7.5),
			row(map[string]string{"line_type": LineTotal}, 4, 20),
		}, Notes: []string{"Unallocated: spend with no cost center recorded on the request."}},
		{ID: SectionChargebackSummary, Title: "Chargeback summary", Columns: []Column{{Key: "total_cost_usd", Label: "Total spend", Unit: "USD"}, {Key: "allocated_cost_usd", Label: "Allocated", Unit: "USD"}, {Key: "unallocated_cost_usd", Label: "Unallocated", Unit: "USD"}}, Rows: []Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"total_cost_usd": ptr(20), "allocated_cost_usd": ptr(12.5), "unallocated_cost_usd": ptr(7.5)}}}},
		{ID: SectionForecastBudgets, Title: "Budgets and spending limits", Columns: []Column{{Key: "budget", Label: "Budget", Unit: ""}, {Key: "status", Label: "Status", Unit: ""}, {Key: "amount_usd", Label: "Budget", Unit: "USD"}}, Rows: []Row{{Dimensions: map[string]string{"budget": "Org March", "status": "At risk"}, Values: map[string]*float64{"amount_usd": ptr(15)}}}},
	}
	return r
}

func TestFinanceExports(t *testing.T) {
	r := financeFixture()
	// CSV: the chargeback allocation table, from memory and streamed.
	csv := exportText(t, r, "csv")
	for _, want := range []string{"Line", "Subtotal", "Unallocated", "Total", "Model Alpha", "20"} {
		if !strings.Contains(csv, want) {
			t.Fatalf("csv missing %q:\n%s", want, csv)
		}
	}
	var streamed bytes.Buffer
	if err := ExportArtifact(&streamed, r, InlineRows(r), "csv"); err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	if err := Export(&plain, r, "csv"); err != nil {
		t.Fatal(err)
	}
	if body := streamed.String()[strings.Index(streamed.String(), "\n")+1:]; body != plain.String() {
		t.Fatalf("streamed csv differs:\n%s\n---\n%s", body, plain.String())
	}
	// The forecast's CSV is its budget table.
	f := r
	f.Definition = financeTemplate(t, "forecast")
	if csv := exportText(t, f, "csv"); !strings.Contains(csv, "At risk") || strings.Contains(csv, "Subtotal") {
		t.Fatalf("forecast csv:\n%s", csv)
	}
	// Other templates keep the primary table.
	o := r
	o.Definition = GetCatalog().Templates[0]
	if csv := exportText(t, o, "csv"); strings.Contains(csv, "Subtotal") {
		t.Fatal("finance table replaced another template's csv")
	}
	xlsx := exportText(t, r, "xlsx")
	for _, want := range []string{"Chargeback by cost center", "Chargeback summary", "Subtotal", "Budgets and spending limits"} {
		if !strings.Contains(xlsx, want) {
			t.Fatalf("xlsx missing %q", want)
		}
	}
}

func TestFinanceRedaction(t *testing.T) {
	r := financeFixture()
	before, _ := json.Marshal(r)
	out := RedactCosts(r)
	for _, s := range out.Sections {
		if IsFinanceSection(s.ID) {
			t.Fatalf("finance section %s kept", s.ID)
		}
	}
	if out.Definition.Finance == nil || out.Definition.Finance.BillTo != "" || out.Definition.Finance.Note != "" || out.Definition.Finance.AllocateBy != "cost_center" {
		t.Fatalf("finance options: %+v", out.Definition.Finance)
	}
	if !strings.Contains(strings.Join(out.Warnings, "|"), FinanceHiddenNote) {
		t.Fatal("plain note missing")
	}
	again := RedactCosts(out)
	if strings.Count(strings.Join(again.Warnings, "|"), FinanceHiddenNote) != 1 {
		t.Fatal("note repeated")
	}
	raw, _ := json.Marshal(out)
	for _, secret := range []string{"Acme Research", "finance@example.test", "12.5", "USD"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("leak: %s", secret)
		}
	}
	after, _ := json.Marshal(r)
	if !bytes.Equal(before, after) {
		t.Fatal("redaction mutated the original")
	}
	plain := RedactCosts(fixture())
	if strings.Contains(strings.Join(plain.Warnings, "|"), FinanceHiddenNote) {
		t.Fatal("finance note on a report without finance sections")
	}
}

func TestFinanceInvoicePDF(t *testing.T) {
	requirePDF(t)
	r := financeFixture()
	text := exportText(t, r, "pdf")
	for _, want := range []string{"CHARGEBACK STATEMENT", "Bill to", "Acme Research", "Period", "Line items", "Cost center: cc-1", "Model Alpha", "Subtotal · cc-1", "Unallocated (no cost center recorded)", "Total spend", "$20.00", "$7.50", "Notes", "Questions: finance@example.test", "Budgets and spending limits"} {
		if !strings.Contains(text, want) {
			t.Fatalf("invoice missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Complete report data") {
		t.Fatal("invoice repeated the raw data table")
	}
	// Without the chargeback section the normal layout is used.
	r.Sections = r.Sections[2:]
	if text := exportText(t, r, "pdf"); strings.Contains(text, "CHARGEBACK STATEMENT") || !strings.Contains(text, "Complete report data") {
		t.Fatal("invoice drawn without a chargeback table")
	}
}
