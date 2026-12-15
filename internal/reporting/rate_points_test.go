package reporting

import (
	"bytes"
	"encoding/csv"
	"math"
	"strconv"
	"strings"
	"testing"
)

// comparedRateFixture is a compared table with a rate (success rate, ratio
// unit) and a count, as CompareColumns and ApplyRowCompare build it.
func comparedRateFixture() Result {
	r := fixture()
	r.Definition.Compare = true
	r.Definition.CompareHighlightPercent = 10
	r.Columns = CompareColumns([]Column{{Key: "model", Label: "Model", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "success_rate", Label: "Success rate", Unit: "ratio"}})
	r.Rows = []Row{{Dimensions: map[string]string{"model": "gpt"}, Values: map[string]*float64{"requests": ptr(150), "success_rate": ptr(.931)}}}
	ApplyRowCompare(r.Rows, []map[string]*float64{{"requests": ptr(100), "success_rate": ptr(.991)}}, []map[string]Approx{{}}, []string{"requests", "success_rate"}, true)
	r.Totals = map[string]*float64{"requests": ptr(150), "success_rate": ptr(.931)}
	r.PreviousTotals = map[string]*float64{"requests": ptr(100), "success_rate": ptr(.991)}
	return r
}

func TestRateChangesReadInPoints(t *testing.T) {
	text, dir := changeSummary(ptr(.931), ptr(.991), "ratio")
	if text != "-6.0 points vs prior (99.1%)" || dir != -1 {
		t.Fatalf("rate change %q %d", text, dir)
	}
	if text, dir = changeSummary(ptr(.9912), ptr(.991), "ratio"); dir != 0 || !strings.HasPrefix(text, "No change vs prior") {
		t.Fatalf("tiny rate change %q %d", text, dir)
	}
	// A rate that was 0% rose by points, not "New this period".
	if text, _ = changeSummary(ptr(.25), ptr(0), "ratio"); text != "+25.0 points vs prior (0%)" {
		t.Fatalf("rate from zero %q", text)
	}
	if text, _ = changeSummary(ptr(93.1), ptr(99.1), "percent"); text != "-6.0 points vs prior (99.1%)" {
		t.Fatalf("percent-unit rate %q", text)
	}
	// Counts keep their relative change.
	if text, _ = changeSummary(ptr(150), ptr(100), "count"); !strings.HasPrefix(text, "+50% vs prior") {
		t.Fatalf("count change %q", text)
	}
}

func TestExportsShowRateChangeInPointsWithoutPercentOfPercent(t *testing.T) {
	r := comparedRateFixture()
	cols := displayColumns(r.Columns, r.Rows)
	keys := []string{}
	for _, c := range cols {
		keys = append(keys, c.Key+":"+c.Unit)
	}
	want := "model:|requests:count|requests_previous:count|requests_change:count|requests_change_ratio:ratio|success_rate:ratio|success_rate_previous:ratio|success_rate_change:ratio_points"
	if strings.Join(keys, "|") != want {
		t.Fatalf("display columns\n got %s\nwant %s", strings.Join(keys, "|"), want)
	}
	if got := headerWithUnit(cols[len(cols)-1], false); got != "Success rate change (points)" {
		t.Fatalf("header %q", got)
	}
	if got := formatValue(r.Rows[0].Values["success_rate_change"], unitRatioPoints); got != "-6.0 points" {
		t.Fatalf("points value %q", got)
	}

	// CSV: the points column holds points (-6), the rate's relative change is gone.
	var b bytes.Buffer
	if err := Export(&b, r, "csv"); err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(&b).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	head, row := records[0], records[1]
	if strings.Contains(strings.Join(head, "|"), "Success rate change %") {
		t.Fatalf("CSV keeps the rate's percent change: %q", head)
	}
	pts, err := strconv.ParseFloat(row[len(row)-1], 64)
	if head[len(head)-1] != "Success rate change (points)" || err != nil || math.Abs(pts+6) > 1e-9 {
		t.Fatalf("CSV points %q = %q", head[len(head)-1], row[len(row)-1])
	}

	// The rule-based comparison section reads a rate's change in points too.
	if p, ok := comparisonPoints(r, "success_rate"); !ok || math.Abs(p+6) > 1e-9 {
		t.Fatalf("comparison points %v %v", p, ok)
	}
	if _, ok := comparisonPoints(r, "requests"); ok {
		t.Fatal("requests read as points")
	}

	// XLSX: points are stored as numbers with the points format; totals too.
	sh := tableSheet("Data", r.Columns, r.Rows, nil)
	last := sh.rows[1][len(sh.rows[1])-1]
	if last.style != xsPoints || last.num == nil || *last.num > -5.99 || *last.num < -6.01 {
		t.Fatalf("XLSX points cell %+v", last)
	}
	if !strings.Contains(xlsxStyles, `formatCode="+0.0&quot; points&quot;`) || !strings.Contains(xlsxStyles, `<cellXfs count="14">`) {
		t.Fatal("XLSX points style missing")
	}
	sum := summarySheet(r)
	found := false
	for _, line := range sum.rows {
		if len(line) == 4 && line[0].text == "Success rate" {
			found = true
			if line[3].style != xsPoints || line[3].num == nil || *line[3].num > -5.99 || *line[3].num < -6.01 {
				t.Fatalf("summary rate change %+v", line[3])
			}
		}
	}
	if !found {
		t.Fatal("summary has no success rate row")
	}
}
