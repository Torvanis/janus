package reporting

import (
	"strings"
	"testing"
)

// perUnitResult is a report whose spend is under one cent: a sub-cent total
// and a calculated cost per request (a money/count ratio) far below it.
func perUnitResult() Result {
	return Result{
		Definition: Definition{Metrics: []string{"requests", "cost_usd"}, Dimensions: []string{"model"}, Calculated: []CalculatedField{
			{Key: "calc_cpr", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"},
			{Key: "calc_markup", Label: "Cost with markup", Expression: "cost_usd * 1.2", Unit: "currency"},
		}},
		Columns: []Column{{Key: "model", Label: "model"}, {Key: "requests", Unit: "count"}, {Key: "cost_usd", Unit: "USD"}},
		Rows: []Row{
			{Dimensions: map[string]string{"model": "a"}, Values: map[string]*float64{"requests": f64(100), "cost_usd": f64(.0042)}},
		},
		Totals:         map[string]*float64{"requests": f64(100), "cost_usd": f64(.0042)},
		PreviousTotals: map[string]*float64{"requests": f64(50), "cost_usd": f64(.0042)},
	}
}

func perUnitColumn(t *testing.T, r Result, key string) Column {
	t.Helper()
	for _, c := range r.Columns {
		if c.Key == key {
			return c
		}
	}
	t.Fatalf("no column %s", key)
	return Column{}
}

// Delivery summaries keep a per-request money total exact; money totals keep
// the "<$0.01" summary.
func TestPerRequestMoneyDeliveryStaysExact(t *testing.T) {
	r := perUnitResult()
	ApplyCalculated(&r)
	got := map[string]string{}
	for _, s := range Summarize(r, 10).Totals {
		got[s.Key] = s.Value
	}
	for key, want := range map[string]string{"calc_cpr": "$0.000042", "cost_usd": "<$0.01", "calc_markup": "<$0.01"} {
		if got[key] != want {
			t.Errorf("delivery total %s = %q, want %q", key, got[key], want)
		}
	}
}

// Exports keep the raw number for both kinds of money.
func TestPerRequestMoneyExportsRaw(t *testing.T) {
	r := perUnitResult()
	ApplyCalculated(&r)
	text := exportText(t, r, "csv")
	for _, want := range []string{"0.000042", "0.0042"} {
		if !strings.Contains(text, want) {
			t.Errorf("CSV lacks raw %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, "<$0.01") || strings.Contains(text, "$0.000042") {
		t.Errorf("CSV must carry raw numbers:\n%s", text)
	}
}
