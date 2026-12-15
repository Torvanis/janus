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
	r.Columns = []Column{{Key: "upstream", Label: "Provider", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "success_rate", Label: "Success rate", Unit: "ratio"}}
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
	sla := Section{ID: "provider_sla", Title: "Provider SLA", Columns: []Column{{Key: "upstream", Label: "Provider", Unit: ""}, {Key: "sla_status", Label: "Status", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "availability", Label: "Availability", Unit: "ratio"}, {Key: "latency_p95_ms", Label: "95th-percentile latency", Unit: "ms"}, {Key: "availability_breach", Label: "Availability below target (1 = yes)", Unit: "count"}, {Key: "latency_breach", Label: "Latency over target (1 = yes)", Unit: "count"}}}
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
		{ID: "provider_sla_summary", Title: "Provider SLA summary", Columns: []Column{{Key: "upstreams", Label: "Providers", Unit: "count"}}, Rows: []Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"availability_target": ptr(0.995), "latency_p95_target_ms": ptr(10000), "upstreams": ptr(float64(len(providers))), "upstreams_breaching": ptr(broken), "availability": ptr(0.998)}}}},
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

// TestPDFSLAVerdictNamesProviders models a stored SLA result: rows keyed by
// upstream id and decorated with upstream_label, as the reader stores them.
func TestPDFSLAVerdictNamesProviders(t *testing.T) {
	r := slaFixture(true)
	ids := map[string]string{"shaky-provider": "30b4008f-5c1e-4c2a-9f7e-0d6a1b2c3d4e", "slow-provider": "7a1c2d3e-0000-4000-8000-000000000002"}
	labels := map[string]string{"shaky-provider": "Openrouter", "slow-provider": "Unknown/deleted: 7a1c2d3e-0000-4000-8000-000000000002"}
	for i := range r.Sections {
		if r.Sections[i].ID != "provider_sla" {
			continue
		}
		s := &r.Sections[i]
		s.Columns = append([]Column{s.Columns[0], {Key: "upstream_label", Label: "Provider name (current)"}}, s.Columns[1:]...)
		for _, row := range s.Rows {
			name := row.Dimensions["upstream"]
			row.Dimensions["upstream_label"] = name
			if id, ok := ids[name]; ok {
				row.Dimensions["upstream"], row.Dimensions["upstream_label"] = id, labels[name]
			}
		}
	}
	_, f := pdfSLAVerdict(r)
	// A deleted upstream has no name left: its id is all there is.
	want := "Furthest from target: Openrouter (availability below target, availability 95%, 95th-percentile latency 400 ms); 7a1c2d3e-0000-4000-8000-000000000002 (latency over target, availability 99.8%, 95th-percentile latency 12 s)."
	if f != want {
		t.Fatalf("furthest = %q\nwant      %q", f, want)
	}
	if text := exportText(t, r, "pdf"); !strings.Contains(text, "Furthest from target: Openrouter") {
		t.Fatal("the SLA PDF verdict shows the upstream id instead of its name")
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
	cb.Columns = []Column{{Key: "cost_center", Label: "Cost center", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}}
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
	budgets := Section{ID: SectionForecastBudgets, Title: "Budgets and spending limits", Columns: []Column{{Key: "budget", Label: "Budget", Unit: ""}, {Key: "amount_usd", Label: "Budget", Unit: "USD"}, {Key: "spent_usd", Label: "Spent so far", Unit: "USD"}}, Rows: []Row{
		{Dimensions: map[string]string{"budget": "big-budget"}, Values: map[string]*float64{"amount_usd": ptr(10000), "spent_usd": ptr(5)}},
		{Dimensions: map[string]string{"budget": "small-budget"}, Values: map[string]*float64{"amount_usd": ptr(100), "spent_usd": ptr(90)}},
	}}
	fc := fixture()
	fc.Definition.Template = "forecast"
	fc.Rows = nil
	fc.Columns = []Column{{Key: "day", Label: "Day", Unit: ""}, {Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}}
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

// TestPDFSLARankingFillsShareAndKeepsNearHundredPercents: the SLA ranking
// ranks by availability (a ratio, which cannot be split into shares), so its
// Share column shows each provider's share of the requests; 99.95%
// availability never reads as 100%.
func TestPDFSLARankingFillsShareAndKeepsNearHundredPercents(t *testing.T) {
	text := exportText(t, slaFixture(true), "pdf")
	rank := text[strings.Index(text, "Category ranking"):]
	rank = rank[:strings.Index(rank, "Unavailable is not zero")]
	// 10,050 requests: busy 9,000, steady 700, slow 300, shaky 50.
	for _, row := range []struct{ name, avail, share string }{
		{"shaky-provider", "95%", "0.5%"},
		{"slow-provider", "99.8%", "3%"},
		{"busy-provider", "99.9%", "89.6%"},
		{"steady-provider", "99.95%", "7%"},
	} {
		i := strings.Index(rank, row.name+"\n")
		if i < 0 {
			t.Fatalf("%s missing from the ranking", row.name)
		}
		// Each ranking row reads: rank, provider, availability, share.
		cells := strings.SplitN(rank[i:], "\n", 4)
		if cells[1] != row.avail || cells[2] != row.share {
			t.Fatalf("%s ranking row %q; want availability %s and share %s", row.name, cells[:3], row.avail, row.share)
		}
	}
	if strings.Contains(rank, "100%") {
		t.Fatalf("the ranking rounds a near-100%% value to 100%%:\n%s", rank)
	}
	for v, want := range map[float64]string{.99999: "99.99%", .9995: "99.95%", 1: "100%", .998: "99.8%"} {
		if got := pdfPercent(v); got != want {
			t.Errorf("pdfPercent(%v) = %q, want %q", v, got, want)
		}
	}
	if !strings.Contains(rank, "Share is each group's share of all requests") {
		t.Fatalf("the ranking note does not say what Share measures:\n%s", rank)
	}
}
