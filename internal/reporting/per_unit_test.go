package reporting

import "testing"

func TestCalcPerUnit(t *testing.T) {
	cases := map[string]bool{
		"cost_usd / requests":                      true,
		"(cost_usd / requests) * 1000":             true,
		"cost_usd / (tokens_in + tokens_out)":      true,
		"-cost_usd / requests":                     true,
		"abs(cost_usd / requests)":                 true,
		"max(cost_usd / requests, 0.001)":          true,
		"cost_usd / requests - cost_usd / errors":  true,
		"latency_p95_ms * 0.00001":                 true,
		"cost_usd":                                 false,
		"cost_usd * 1.2":                           false,
		"cost_usd / 1000":                          false,
		"cost_usd + cost_usd / requests":           false, // mixed: a total plus a rate
		"cost_usd * success_rate":                  false,
		"min(cost_usd, requests * 0.01)":           false,
		"cost_usd / requests * requests":           false,
		"(cost_usd - cost_usd / requests * 10) /2": false,
	}
	for expr, want := range cases {
		e, err := ParseCalc(expr, nil)
		if err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		if got := e.PerUnit(); got != want {
			t.Errorf("PerUnit(%s) = %v, want %v", expr, got, want)
		}
	}
	r := perUnitResult()
	ApplyCalculated(&r)
	if !perUnitColumn(t, r, "calc_cpr").PerUnit || perUnitColumn(t, r, "calc_markup").PerUnit || perUnitColumn(t, r, "cost_usd").PerUnit {
		t.Fatalf("column flags %+v", r.Columns)
	}
}

func TestFormatPerUnitUSD(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "$0.00"},
		{.000042, "$0.000042"},
		{.0099999, "$0.010000"},
		{-.000042, "-$0.000042"},
		{.0487, "$0.05"},
		{1234.5, "$1,234.50"},
	}
	for _, c := range cases {
		if got := formatValue(&c.in, unitUSDPerUnit); got != c.want {
			t.Errorf("per-unit %v = %q, want %q", c.in, got, c.want)
		}
	}
}
