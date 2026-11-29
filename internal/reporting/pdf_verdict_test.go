//go:build !fips

package reporting

import (
	"strings"
	"testing"
)

// slaFixture is a provider reliability result: the main data ranks by
// requests, the SLA table holds availability per provider.
func slaFixture(breaching bool) Result {
	r := fixture()
	r.Definition.Template = FamilyProviderSLA
	r.Definition.Name = "Provider reliability"
	r.Columns = []Column{{"upstream", "Provider", ""}, {"requests", "Requests", "count"}, {"success_rate", "Success rate", "ratio"}}
	type p struct {
		name     string
		requests float64
		avail    float64
		p95      float64
	}
	providers := []p{{"busy-provider", 9000, 0.999, 800}, {"shaky-provider", 50, 0.95, 400}, {"slow-provider", 300, 0.998, 12000}, {"steady-provider", 700, 0.9995, 600}}
	if !breaching {
		providers = []p{{"busy-provider", 9000, 0.999, 800}, {"steady-provider", 700, 0.9995, 600}}
	}
	r.Rows = nil
	sla := Section{ID: "provider_sla", Title: "Provider SLA", Columns: []Column{{"upstream", "Provider", ""}, {"sla_status", "Status", ""}, {"requests", "Requests", "count"}, {"availability", "Availability", "ratio"}, {"latency_p95_ms", "95th-percentile latency", "ms"}, {"availability_breach", "Availability below target (1 = yes)", "count"}, {"latency_breach", "Latency over target (1 = yes)", "count"}}}
	broken := 0.
	for _, x := range providers {
		ab, lb, status := 0., 0., "Meets targets"
		if x.avail < 0.995 {
			ab, status = 1, "Availability below target"
		}
		if x.p95 > 10000 {
			lb, status = 1, "Latency over target"
		}
		broken += max(ab, lb)
		r.Rows = append(r.Rows, Row{Dimensions: map[string]string{"upstream": x.name}, Values: map[string]*float64{"requests": ptr(x.requests), "success_rate": ptr(x.avail)}})
		sla.Rows = append(sla.Rows, Row{Dimensions: map[string]string{"upstream": x.name, "sla_status": status}, Values: map[string]*float64{"requests": ptr(x.requests), "availability": ptr(x.avail), "latency_p95_ms": ptr(x.p95), "availability_breach": ptr(ab), "latency_breach": ptr(lb)}})
	}
	r.Sections = []Section{
		{ID: "provider_sla_summary", Title: "Provider SLA summary", Columns: []Column{{"upstreams", "Providers", "count"}}, Rows: []Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"availability_target": ptr(0.995), "latency_p95_target_ms": ptr(10000), "upstreams": ptr(float64(len(providers))), "upstreams_breaching": ptr(broken), "availability": ptr(0.998)}}}},
		sla,
	}
	r.Totals = map[string]*float64{"requests": ptr(10050)}
	r.PreviousTotals = nil
	r.Warnings = nil
	return r
}

func TestPDFSLAVerdictHeadline(t *testing.T) {
	h, f := pdfSLAVerdict(slaFixture(true))
	if h != "2 of 4 providers missed a target this period · availability 99.8% vs 99.5% target · 95th-percentile latency target 10 s." {
		t.Fatalf("headline = %q", h)
	}
	if f != "Furthest from target: shaky-provider (availability below target, availability 95%, 95th-percentile latency 400 ms); slow-provider (latency over target, availability 99.8%, 95th-percentile latency 12 s)." {
		t.Fatalf("furthest = %q", f)
	}
	h, f = pdfSLAVerdict(slaFixture(false))
	if h != "All 2 providers met their targets this period · availability 99.8% vs 99.5% target · 95th-percentile latency target 10 s." || f != "" {
		t.Fatalf("all met: %q %q", h, f)
	}
	usage := fixture()
	if h, f := pdfSLAVerdict(usage); h != "" || f != "" {
		t.Fatalf("a usage report got a verdict: %q %q", h, f)
	}
	for ms, want := range map[float64]string{850: "850 ms", 10000: "10 s", 1500: "1.5 s", 12345: "12.3 s", 1234567: "1,230 s"} {
		if got := pdfDuration(ms); got != want {
			t.Fatalf("pdfDuration(%v) = %q, want %q", ms, got, want)
		}
	}
}

func TestPDFSLARanksByAvailabilityLowestFirst(t *testing.T) {
	text := exportText(t, slaFixture(true), "pdf")
	if !strings.Contains(text, "2 of 4 providers missed a target") {
		t.Fatal("the SLA PDF has no verdict headline")
	}
	if !strings.Contains(text, "Availability · Provider SLA · lowest 4 of 4") {
		t.Fatal("the SLA ranking is not by availability, lowest first")
	}
	rank := text[strings.Index(text, "Category ranking"):]
	order := []int{strings.Index(rank, "shaky-provider"), strings.Index(rank, "slow-provider"), strings.Index(rank, "busy-provider"), strings.Index(rank, "steady-provider")}
	for i := 1; i < len(order); i++ {
		if order[i-1] < 0 || order[i-1] > order[i] {
			t.Fatalf("ranking order %v; want shaky, slow, busy, steady", order)
		}
	}
	if strings.Contains(rank[:strings.Index(rank, "steady-provider")], "Availability below target ·") {
		t.Fatal("ranking labels repeat the SLA status")
	}
}

func TestPDFFinanceRankings(t *testing.T) {
	// Chargeback without its statement table falls back to the cover page and
	// ranks cost centers by spend, not requests.
	cb := fixture()
	cb.Definition.Template = "chargeback"
	cb.Columns = []Column{{"cost_center", "Cost center", ""}, {"requests", "Requests", "count"}, {"cost_usd", "Recorded cost (USD)", "USD"}}
	cb.Rows = []Row{
		{Dimensions: map[string]string{"cost_center": "many-cheap"}, Values: map[string]*float64{"requests": ptr(9000), "cost_usd": ptr(10)}},
		{Dimensions: map[string]string{"cost_center": "few-costly"}, Values: map[string]*float64{"requests": ptr(10), "cost_usd": ptr(900)}},
	}
	cb.Sections = nil
	c, asc, ok := pdfRankingMetric(cb, Section{ID: "data", Columns: cb.Columns, Rows: cb.Rows})
	if !ok || asc || c.Key != "cost_usd" {
		t.Fatalf("chargeback ranking metric = %+v %v %v", c, asc, ok)
	}
	text := exportText(t, cb, "pdf")
	rank := text[strings.Index(text, "Category ranking"):]
	if !strings.Contains(rank, "Recorded cost (USD) · Main data · top 2 of 2") || strings.Index(rank, "few-costly") > strings.Index(rank, "many-cheap") {
		t.Fatal("chargeback ranking is not by spend")
	}

	// Forecast budgets rank by spend so far, never by the budget amount; with
	// no spend to compare, the budget table is not ranked at all.
	budgets := Section{ID: SectionForecastBudgets, Title: "Budgets and spending limits", Columns: []Column{{"budget", "Budget", ""}, {"amount_usd", "Budget", "USD"}, {"spent_usd", "Spent so far", "USD"}}, Rows: []Row{
		{Dimensions: map[string]string{"budget": "big-budget"}, Values: map[string]*float64{"amount_usd": ptr(10000), "spent_usd": ptr(5)}},
		{Dimensions: map[string]string{"budget": "small-budget"}, Values: map[string]*float64{"amount_usd": ptr(100), "spent_usd": ptr(90)}},
	}}
	fc := fixture()
	fc.Definition.Template = "forecast"
	fc.Rows = nil
	fc.Columns = []Column{{"day", "Day", ""}, {"cost_usd", "Recorded cost (USD)", "USD"}}
	fc.Sections = []Section{budgets}
	if c, _, ok := pdfRankingMetric(fc, budgets); !ok || c.Key != "spent_usd" {
		t.Fatalf("budget ranking metric = %+v %v", c, ok)
	}
	text = exportText(t, fc, "pdf")
	rank = text[strings.Index(text, "Category ranking"):]
	if !strings.Contains(rank, "Spent so far · Budgets and spending limits") || strings.Index(rank, "small-budget") > strings.Index(rank, "big-budget") {
		t.Fatal("forecast budgets are not ranked by spend")
	}
	for i := range budgets.Rows {
		budgets.Rows[i].Values["spent_usd"] = nil
	}
	fc.Sections = []Section{budgets}
	if _, _, ok := pdfRankingMetric(fc, budgets); ok {
		t.Fatal("budgets without spend are ranked")
	}
	if text = exportText(t, fc, "pdf"); strings.Contains(text, "Category ranking") {
		t.Fatal("budgets without spend were ranked by amount")
	}
}
