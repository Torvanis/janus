package reporting

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"io"
	"strings"
	"testing"
)

func pivotFixture() Result {
	row := func(user, model string, req, cost float64, rate *float64) Row {
		return Row{Dimensions: map[string]string{"user": user, "user_label": strings.ToUpper(user), "model": model, "model_label": model},
			Values: map[string]*float64{"requests": f64(req), "cost_usd": f64(cost), "success_rate": rate}}
	}
	r := Result{
		Definition: Definition{Name: "Spend", Dimensions: []string{"user", "model"}, Metrics: []string{"requests", "cost_usd", "success_rate"},
			Calculated: []CalculatedField{{Key: "calc_cpr", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"}}},
		Columns: []Column{{Key: "user", Label: "user"}, {Key: "user_label", Label: "user name (current)"}, {Key: "model", Label: "model"}, {Key: "model_label", Label: "model name (current)"},
			{Key: "requests", Label: "Requests", Unit: "count"}, {Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}, {Key: "success_rate", Label: "Success rate", Unit: "ratio"}},
		Rows: []Row{
			row("u1", "m1", 10, 1, f64(1)),
			row("u1", "m2", 30, 3, f64(0.9)),
			row("u2", "m1", 5, 2, f64(0.8)),
			row("u2", "m3", 1, 0, f64(1)),
			row("u3", "m4", 2, 0.5, nil),
		},
		Totals: map[string]*float64{"requests": f64(48), "cost_usd": f64(6.5), "success_rate": f64(0.93)},
	}
	ApplyCalculated(&r)
	return r
}

func TestBuildPivotAdditive(t *testing.T) {
	r := pivotFixture()
	tb, _ := r.Table(MainTable)
	p, err := BuildPivot(r, tb, r.Rows, "", "", "requests", 2)
	if err != nil {
		t.Fatal(err)
	}
	heads := []string{}
	for _, h := range p.Headers {
		heads = append(heads, h.Label)
	}
	// Top 2 models by requests: m2 (30), m1 (15); m3 and m4 combine into Other.
	if got := strings.Join(heads, ","); got != "m2,m1,Other" || p.OtherColumns != 2 {
		t.Fatalf("headers %s (%d other)", got, p.OtherColumns)
	}
	if p.Rows.Key != "user" || p.Columns.Key != "model" || !p.Totals {
		t.Fatalf("pivot axes %+v %+v", p.Rows, p.Columns)
	}
	want := map[string][]any{
		"U1": {30.0, 10.0, nil, 40.0},
		"U2": {nil, 5.0, 1.0, 6.0},
		"U3": {nil, nil, 2.0, 2.0},
	}
	order := []string{}
	for _, b := range p.Body {
		order = append(order, b.Label)
		w := want[b.Label]
		for i, c := range b.Cells {
			if deref(c) != w[i] {
				t.Fatalf("%s cell %d = %v, want %v", b.Label, i, deref(c), w[i])
			}
		}
		if deref(b.Total) != w[3] {
			t.Fatalf("%s total %v", b.Label, deref(b.Total))
		}
	}
	if strings.Join(order, ",") != "U1,U2,U3" {
		t.Fatalf("rows ranked %v", order)
	}
	if deref(p.ColumnTotals[0]) != 30.0 || deref(p.ColumnTotals[1]) != 15.0 || deref(p.ColumnTotals[2]) != 3.0 || deref(p.GrandTotal) != 48.0 {
		t.Fatalf("column totals %v %v %v grand %v", deref(p.ColumnTotals[0]), deref(p.ColumnTotals[1]), deref(p.ColumnTotals[2]), deref(p.GrandTotal))
	}
	if len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "top 2 model values by requests. The other 2 are combined into Other") {
		t.Fatalf("notes %v", p.Notes)
	}
	// Swapped axes.
	p, err = BuildPivot(r, tb, r.Rows, "model", "user", "requests", 0)
	if err != nil || p.Rows.Key != "model" || len(p.Headers) != 3 || p.OtherColumns != 0 {
		t.Fatalf("swapped: %v %+v", err, p)
	}
}

func TestBuildPivotCalculatedAndRates(t *testing.T) {
	r := pivotFixture()
	tb, _ := r.Table(MainTable)
	// A calculated column over additive inputs: Other and totals are the
	// formula over the summed inputs (a ratio of sums, not a sum of ratios).
	p, err := BuildPivot(r, tb, r.Rows, "user", "model", "calc_cpr", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Totals || p.Metric.Unit != "USD" {
		t.Fatalf("calc pivot %+v", p.Metric)
	}
	// Columns: m4 (0.25 per request) is the top value; m1, m2 and m3
	// combine into Other. Rows rank by their own ratio: U2, U3, U1.
	if len(p.Headers) != 2 || p.Headers[0].Label != "m4" || !p.Headers[1].Other {
		t.Fatalf("headers %+v", p.Headers)
	}
	u1 := p.Body[2]
	if u1.Label != "U1" || u1.Cells[0] != nil || deref(u1.Cells[1]) != 0.1 || deref(u1.Total) != 0.1 {
		t.Fatalf("u1 %s %v %v %v", u1.Label, deref(u1.Cells[0]), deref(u1.Cells[1]), deref(u1.Total))
	}
	for _, b := range p.Body {
		if b.Label == "U2" && deref(b.Total) != 2.0/6 {
			t.Fatalf("u2 total %v, want 2/6", deref(b.Total))
		}
	}
	if deref(p.GrandTotal) != 6.5/48 {
		t.Fatalf("grand %v", deref(p.GrandTotal))
	}
	// A rate cannot be added up: cells only, the report total as grand total.
	p, err = BuildPivot(r, tb, r.Rows, "user", "model", "success_rate", 1)
	if err != nil {
		t.Fatal(err)
	}
	if p.Totals || p.Body[0].Total != nil || p.ColumnTotals[0] != nil || deref(p.GrandTotal) != 0.93 {
		t.Fatalf("rate totals %+v", p)
	}
	if p.Body[0].Cells[len(p.Body[0].Cells)-1] != nil {
		t.Fatal("Other cannot combine a rate")
	}
	if !strings.Contains(strings.Join(p.Notes, " "), "Success rate cannot be added up across groups") {
		t.Fatalf("notes %v", p.Notes)
	}
}

func TestBuildPivotErrorsAndOther(t *testing.T) {
	r := pivotFixture()
	tb, _ := r.Table(MainTable)
	for _, c := range [][3]string{{"user", "user", ""}, {"team", "model", ""}, {"user", "model", "bogus"}, {"user", "model", "requests_change"}} {
		if _, err := BuildPivot(r, tb, r.Rows, c[0], c[1], c[2], 0); err == nil {
			t.Fatalf("%v: want an error", c)
		}
	}
	if _, err := BuildPivot(r, tb, r.Rows, "", "", "", PivotTopMax+1); err == nil {
		t.Fatal("top beyond the cap")
	}
	one := r
	one.Definition.Dimensions = []string{"user"}
	if _, err := BuildPivot(one, tb, r.Rows, "", "", "", 0); err == nil || !strings.Contains(err.Error(), "exactly two") {
		t.Fatalf("one dimension: %v", err)
	}
	// A top-groups Other row is a total-only row; overlapping teams are noted.
	rows := append([]Row(nil), r.Rows...)
	rows = append(rows, Row{Other: true, Dimensions: map[string]string{"user": OtherValue, "model": OtherValue}, Values: map[string]*float64{"requests": f64(7), "cost_usd": f64(1)}})
	p, err := BuildPivot(r, tb, rows, "", "", "requests", 0)
	if err != nil {
		t.Fatal(err)
	}
	last := p.Body[len(p.Body)-1]
	if !last.Other || deref(last.Total) != 7.0 || last.Cells[0] != nil {
		t.Fatalf("other groups row %+v", last)
	}
	if !strings.Contains(strings.Join(p.Notes, " "), "Other groups combines") {
		t.Fatalf("notes %v", p.Notes)
	}
}

func TestPivotExports(t *testing.T) {
	r := pivotFixture()
	tb, _ := r.Table(MainTable)
	p, err := BuildPivot(r, tb, r.Rows, "", "", "cost_usd", 2)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := ExportPivot(&buf, r, p, "csv"); err != nil {
		t.Fatal(err)
	}
	if line, _ := buf.ReadString('\n'); !strings.HasPrefix(line, "# Data through ") {
		t.Fatalf("first line %q", line)
	}
	recs, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(recs[0], "|"); got != "User \u2193 / Model \u2192|m1 (USD)|m2 (USD)|Other (USD)|Total (USD)" {
		t.Fatalf("header %s", got)
	}
	if got := strings.Join(recs[len(recs)-1], "|"); got != "Total|3|3|0.5|6.5" {
		t.Fatalf("total row %s", got)
	}
	buf.Reset()
	if err := ExportPivot(&buf, r, p, "xlsx"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(pivotXLSXFile(t, buf.Bytes(), "xl/worksheets/sheet1.xml"), []byte("m2 (USD)")) {
		t.Fatal("pivot sheet headers keep the value's case")
	}
	// The run's own XLSX adds a Pivot sheet when the definition asks for one.
	r.Definition.Pivot = map[string]PivotSpec{MainTable: {Rows: "user", Columns: "model", Metric: "calc_cpr"}}
	for _, stream := range []bool{false, true} {
		buf.Reset()
		if stream {
			err = ExportArtifact(&buf, r, InlineRows(r), "xlsx")
		} else {
			err = Export(&buf, r, "xlsx")
		}
		if err != nil {
			t.Fatal(err)
		}
		wb := pivotXLSXFile(t, buf.Bytes(), "xl/workbook.xml")
		if !strings.Contains(string(wb), `<sheet name="Pivot"`) {
			t.Fatalf("stream=%v: no pivot sheet in %s", stream, wb)
		}
	}
}

func TestValidatePivot(t *testing.T) {
	d := Definition{Version: 1, Scope: "self", Period: "last_7_days", Timezone: "UTC", GroupMode: "historical", Metrics: []string{"requests", "cost_usd"}, Dimensions: []string{"user", "model"},
		Calculated: []CalculatedField{{Key: "calc_cpr", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"}}}
	for _, spec := range []PivotSpec{{Rows: "user", Columns: "model", Metric: "requests"}, {Rows: "model", Columns: "user", Metric: "calc_cpr", Top: 5}} {
		d.Pivot = map[string]PivotSpec{MainTable: spec}
		if err := Validate(d); err != nil {
			t.Fatalf("%+v: %v", spec, err)
		}
	}
	bad := []PivotSpec{{Rows: "user", Columns: "user", Metric: "requests"}, {Rows: "user", Columns: "team", Metric: "requests"}, {Rows: "user", Columns: "model", Metric: "errors"}, {Rows: "user", Columns: "model", Metric: "requests", Top: 99}}
	for _, spec := range bad {
		d.Pivot = map[string]PivotSpec{MainTable: spec}
		err := Validate(d)
		if _, ok := err.(*PivotError); !ok {
			t.Fatalf("%+v: error %T %v", spec, err, err)
		}
	}
	d.Pivot = map[string]PivotSpec{"bad key!": {Rows: "a", Columns: "b", Metric: "c"}}
	if Validate(d) == nil {
		t.Fatal("bad table key accepted")
	}
}

func pivotXLSXFile(t *testing.T, doc []byte, name string) []byte {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(doc), int64(len(doc)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := z.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	return b
}
