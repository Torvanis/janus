//go:build !fips

package reporting

import (
	"math"
	"testing"
)

func TestPDFChangeMarkMatchesTheWebRule(t *testing.T) {
	for _, c := range []struct {
		ratio, highlight float64
		want             string
	}{
		{0.1, 10, "▲"}, {-0.1, 10, "▼"}, {0.0999, 10, ""}, {0.5, 0, ""}, {0, 10, ""}, {math.Inf(1), 10, ""}, {-2, 50, "▼"},
	} {
		if got := pdfChangeMark(c.ratio, c.highlight); got != c.want {
			t.Errorf("pdfChangeMark(%v, %v) = %q, want %q", c.ratio, c.highlight, got, c.want)
		}
	}
	if pdfHighlight(Result{Definition: Definition{CompareHighlightPercent: 10}}) != 0 {
		t.Error("a result that does not compare has a highlight")
	}
}

// A rate's change is in points, marked when the points reach the highlight
// threshold (the web reader's pointsMark).
func TestPDFRateChangeMarkedByPoints(t *testing.T) {
	r := comparedRateFixture()
	cols, folded := pdfCompareFold(displayColumns(r.Columns, r.Rows))
	if _, ok := folded["success_rate_change"]; ok {
		t.Fatal("rate change folded with a percent change")
	}
	var rate Column
	for _, c := range cols {
		if c.Key == "success_rate_change" {
			rate = c
		}
	}
	if !pdfHasPoints(cols) || rate.Key == "" {
		t.Fatalf("no points column in %v", cols)
	}
	if text, marked := pdfCell(r.Rows[0], rate, folded, 10); text != "-6.0 points" || marked {
		t.Fatalf("6 points under a 10 threshold: %q %v", text, marked)
	}
	if text, marked := pdfCell(r.Rows[0], rate, folded, 5); text != "▼ -6.0 points" || !marked {
		t.Fatalf("6 points over a 5 threshold: %q %v", text, marked)
	}
	// Requests keep their folded relative change.
	if text, _ := pdfCell(r.Rows[0], Column{Key: "requests_change", Label: "Requests change", Unit: "count"}, folded, 10); text != "+50\n▲ +50%" {
		t.Fatalf("requests change %q", text)
	}
}
