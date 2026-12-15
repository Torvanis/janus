//go:build !fips

package reporting

import "testing"

// A per-request money column keeps the exact amount in PDF tables; money
// totals keep the "<$0.01" summary.
func TestPerRequestMoneyPDFStaysExact(t *testing.T) {
	r := perUnitResult()
	ApplyCalculated(&r)
	row := r.Rows[0]
	for key, want := range map[string]string{"calc_cpr": "$0.000042", "cost_usd": "<$0.01", "calc_markup": "<$0.01"} {
		if got, _ := pdfCell(row, perUnitColumn(t, r, key), nil, 0); got != want {
			t.Errorf("PDF cell %s = %q, want %q", key, got, want)
		}
	}
}

// The comparison columns of a per-request amount are per-request amounts too.
func TestPerRequestMoneyCompareColumnsStayExact(t *testing.T) {
	r := perUnitResult()
	r.Columns = CompareColumns(r.Columns)
	prev := []map[string]*float64{{"requests": f64(50), "cost_usd": f64(.0042)}}
	ApplyRowCompare(r.Rows, prev, []map[string]Approx{{}}, r.Definition.Metrics, true)
	reliable := true
	r.ComparisonReliable = &reliable
	ApplyCalculated(&r)
	row := r.Rows[0]
	for key, want := range map[string]string{"calc_cpr_previous": "$0.000084", "cost_usd_previous": "<$0.01"} {
		if got, _ := pdfCell(row, perUnitColumn(t, r, key), nil, 0); got != want {
			t.Errorf("PDF cell %s = %q, want %q", key, got, want)
		}
	}
}

// A PDF chart scale of per-request amounts keeps sub-cent digits.
func TestPerUnitAxis(t *testing.T) {
	if got := axisValue(.00002, unitUSDPerUnit); got != "$0.000020" {
		t.Errorf("axis = %q", got)
	}
	if got := axisValue(.00002, "USD"); got != "<$0.01" {
		t.Errorf("summary axis = %q", got)
	}
}
