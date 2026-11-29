package reporting

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func f64(v float64) *float64 { return &v }

func TestCalcParseAndEval(t *testing.T) {
	vals := map[string]*float64{"requests": f64(200), "errors": f64(10), "cost_usd": f64(5), "tokens_in": f64(1000), "tokens_out": f64(250), "latency_p95_ms": f64(900), "fallbacks": f64(0)}
	cases := []struct {
		expr string
		want *float64
	}{
		{"cost_usd / requests", f64(0.025)},
		{"tokens_out / tokens_in", f64(0.25)},
		{"(errors / requests) * 100", f64(5)},
		{"errors / requests * 100", f64(5)},     // left associative
		{"requests - errors - 10", f64(180)},    // left associative
		{"requests - errors * 2", f64(180)},     // * binds tighter
		{"(requests - errors) * 2", f64(380)},   // parentheses
		{"-errors + requests", f64(190)},        // unary minus
		{"- -errors", f64(10)},                  // double unary
		{"requests / -errors", f64(-20)},        // unary in divisor
		{"+requests", f64(200)},                 // unary plus
		{"abs(errors - requests)", f64(190)},    // abs
		{"min(errors, requests, 3)", f64(3)},    // min
		{"max(errors, requests) / 2", f64(100)}, // max
		{"MAX(errors, requests)", f64(200)},     // function names ignore case
		{"0.5 * requests", f64(100)},            // decimals
		{".5 * requests", f64(100)},             // leading dot
		{"latency_p95_ms / 1000", f64(0.9)},     // non-additive input
		{"errors / fallbacks", nil},             // division by zero -> null
		{"requests / (errors - 10)", nil},       // computed zero divisor
		{"(errors / fallbacks) + 1", nil},       // null propagates
		{"min(errors / fallbacks, 1)", nil},     // null through functions
		{"active_users / requests", nil},        // missing input -> null
	}
	for _, c := range cases {
		e, err := ParseCalc(c.expr, nil)
		if err != nil {
			t.Fatalf("%q: %v", c.expr, err)
		}
		got := e.Eval(vals)
		if (got == nil) != (c.want == nil) || (got != nil && math.Abs(*got-*c.want) > 1e-12) {
			t.Fatalf("%q = %v, want %v", c.expr, deref(got), deref(c.want))
		}
	}
	// Overflow to Inf is null, never Inf in JSON.
	big := map[string]*float64{"requests": f64(1e300)}
	e, err := ParseCalc("requests * requests", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := e.Eval(big); v != nil {
		t.Fatalf("overflow = %v, want null", *v)
	}
	if v := e.Eval(map[string]*float64{"requests": f64(math.NaN())}); v != nil {
		t.Fatalf("NaN input = %v, want null", *v)
	}
	if got := strings.Join(mustParse(t, "cost_usd / requests + cost_usd").Refs(), ","); got != "cost_usd,requests" {
		t.Fatalf("refs = %s", got)
	}
}

func deref(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func mustParse(t *testing.T, s string) *CalcExpr {
	t.Helper()
	e, err := ParseCalc(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestCalcParseErrors(t *testing.T) {
	cases := map[string]string{
		"":                      "write a formula",
		"   ":                   "write a formula",
		"requests /":            "ends too early",
		"/ requests":            "needs a number or metric before it",
		"requests // errors":    "needs a number or metric before it",
		"requests errors":       "is unexpected",
		"(requests / errors":    "closing parenthesis is missing",
		"requests / errors)":    "no matching opening parenthesis",
		")":                     "no matching opening parenthesis",
		"()":                    "no matching opening parenthesis",
		"foo / requests":        "unknown metric \u201cfoo\u201d",
		"Requests / errors":     "metric names are lowercase",
		"sqrt(requests)":        "not a function you can use",
		"abs(requests, errors)": "abs takes exactly one value",
		"min(requests)":         "min needs at least two values",
		"max(requests,":         "ends too early",
		"min(requests errors)":  "closing parenthesis is missing",
		"requests / 0":          "dividing by 0",
		"requests / 0.0":        "dividing by 0",
		"1 + 2":                 "at least one metric",
		"requests % 2":          "\u201c%\u201d is not allowed",
		"requests; drop table":  "\u201c;\u201d is not allowed",
		"requests = 1":          "\u201c=\u201d is not allowed",
		"1.2.3 * requests":      "not a number",
		"requests * 1e9":        "is unexpected",
		"requests \u00d7 2":     "\u201c\u00d7\u201d is not allowed",
		strings.Repeat("(", 20) + "requests" + strings.Repeat(")", 20): "nests too deeply",
		strings.Repeat("-", 20) + "requests":                           "nests too deeply",
		"errors" + strings.Repeat("+1", 40):                            "too long",
		strings.Repeat("x", CalcExprMax+1):                             "limited to 200 characters",
	}
	for src, want := range cases {
		_, err := ParseCalc(src, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want it to mention %q", src, err, want)
		}
	}
}

// TestCalcParseFuzzish feeds random token soup to the parser: it must never
// panic, and whatever parses must evaluate to a finite number or null.
func TestCalcParseFuzzish(t *testing.T) {
	parts := []string{"requests", "errors", "cost_usd", "1", "0", "2.5", "+", "-", "*", "/", "(", ")", ",", "min(", "max(", "abs(", " ", "foo", "%", "."}
	vals := map[string]*float64{"requests": f64(3), "errors": f64(0), "cost_usd": f64(1.5)}
	seed := uint32(1)
	next := func(n int) int {
		seed = seed*1664525 + 1013904223
		return int(seed>>8) % n
	}
	parsed := 0
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for j, n := 0, 1+next(14); j < n; j++ {
			b.WriteString(parts[next(len(parts))])
		}
		e, err := ParseCalc(b.String(), nil)
		if err != nil {
			if msg := err.Error(); msg == "" || strings.ContainsAny(msg[:1], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
				t.Fatalf("%q: message %q should be a lowercase clause", b.String(), msg)
			}
			continue
		}
		parsed++
		if v := e.Eval(vals); v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0)) {
			t.Fatalf("%q evaluated to %v", b.String(), *v)
		}
	}
	if parsed < 50 {
		t.Fatalf("only %d random formulas parsed; the generator is too strict to be useful", parsed)
	}
}

func TestValidateCalculated(t *testing.T) {
	metrics := []string{"requests", "cost_usd", "errors"}
	ok := CalculatedField{Key: "calc_cost_per_request", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"}
	if errs := ValidateCalculated([]CalculatedField{ok}, metrics); len(errs) != 0 {
		t.Fatalf("valid field refused: %+v", errs)
	}
	cases := []struct {
		f     CalculatedField
		field string
		want  string
	}{
		{CalculatedField{Key: "cost_per_request", Label: "A", Expression: "requests", Unit: "number"}, "key", "start with calc_"},
		{CalculatedField{Key: "calc_Bad", Label: "A", Expression: "requests", Unit: "number"}, "key", "lowercase"},
		{CalculatedField{Key: "calc_x_change", Label: "A", Expression: "requests", Unit: "number"}, "key", "cannot end with"},
		{CalculatedField{Key: "calc_a", Label: " ", Expression: "requests", Unit: "number"}, "label", "Enter a name"},
		{CalculatedField{Key: "calc_a", Label: strings.Repeat("n", 61), Expression: "requests", Unit: "number"}, "label", "limited to 60"},
		{CalculatedField{Key: "calc_a", Label: "a\nb", Expression: "requests", Unit: "number"}, "label", "line breaks"},
		{CalculatedField{Key: "calc_a", Label: "A", Expression: "requests", Unit: "dollars"}, "unit", "number, currency, percent or ratio"},
		{CalculatedField{Key: "calc_a", Label: "A", Expression: "tokens_out / requests", Unit: "number"}, "expression", "\u201ctokens_out\u201d is not in this report; add it to the metrics"},
		{CalculatedField{Key: "calc_a", Label: "A", Expression: "bogus / requests", Unit: "number"}, "expression", "Unknown metric \u201cbogus\u201d."},
		{CalculatedField{Key: "calc_a", Label: "A", Expression: "requests /", Unit: "number"}, "expression", "The formula ends too early"},
	}
	for _, c := range cases {
		errs := ValidateCalculated([]CalculatedField{c.f}, metrics)
		if len(errs) != 1 || errs[0].Field != c.field || errs[0].Index != 0 || !strings.Contains(errs[0].Message, c.want) {
			t.Errorf("%+v: got %+v, want %s: %q", c.f, errs, c.field, c.want)
		}
	}
	dup := []CalculatedField{ok, ok}
	errs := ValidateCalculated(dup, metrics)
	if len(errs) != 2 || errs[0].Index != 1 || errs[0].Field != "key" || errs[1].Field != "label" {
		t.Fatalf("duplicates: %+v", errs)
	}
	many := make([]CalculatedField, CalcMax+1)
	for i := range many {
		many[i] = CalculatedField{Key: "calc_" + string(rune('a'+i)), Label: string(rune('A' + i)), Expression: "requests", Unit: "number"}
	}
	if errs := ValidateCalculated(many, metrics); len(errs) != 1 || errs[0].Index != -1 || !strings.Contains(errs[0].Message, "at most 10") {
		t.Fatalf("too many: %+v", errs)
	}
	// Validate returns the field errors as CalcErrors.
	d := Definition{Version: 1, Scope: "self", Period: "last_7_days", Timezone: "UTC", GroupMode: "historical", Metrics: metrics, Calculated: []CalculatedField{cases[7].f}}
	err := Validate(d)
	if _, isCalc := err.(CalcErrors); !isCalc {
		t.Fatalf("Validate error %T %v, want CalcErrors", err, err)
	}
	d.Calculated = []CalculatedField{ok}
	if err := Validate(d); err != nil {
		t.Fatal(err)
	}
}

func calcResult() Result {
	return Result{
		Definition: Definition{Metrics: []string{"requests", "cost_usd", "errors", "latency_p95_ms", "success_rate"}, Dimensions: []string{"model"}, Calculated: []CalculatedField{
			{Key: "calc_cpr", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"},
			{Key: "calc_err_pct", Label: "Error rate", Expression: "(errors / requests) * 100", Unit: "percent"},
			{Key: "calc_slow", Label: "Seconds at p95", Expression: "latency_p95_ms / 1000", Unit: "number"},
			{Key: "calc_ok", Label: "Success", Expression: "success_rate", Unit: "ratio"},
		}},
		Columns: []Column{{Key: "model", Label: "model"}, {Key: "requests", Unit: "count"}, {Key: "cost_usd", Unit: "USD"}, {Key: "errors", Unit: "count"}, {Key: "latency_p95_ms", Unit: "ms"}, {Key: "success_rate", Unit: "ratio"}},
		Rows: []Row{
			{Dimensions: map[string]string{"model": "a"}, Values: map[string]*float64{"requests": f64(100), "cost_usd": f64(2), "errors": f64(5), "latency_p95_ms": f64(800), "success_rate": f64(0.95)}, Approx: map[string]Approx{"latency_p95_ms": {700, 900}}},
			{Dimensions: map[string]string{"model": "b"}, Values: map[string]*float64{"requests": f64(0), "cost_usd": f64(0), "errors": f64(0), "latency_p95_ms": nil, "success_rate": nil}},
		},
		Totals:         map[string]*float64{"requests": f64(100), "cost_usd": f64(2), "errors": f64(5), "latency_p95_ms": f64(800), "success_rate": f64(0.95)},
		PreviousTotals: map[string]*float64{"requests": f64(50), "cost_usd": f64(2), "errors": f64(1), "success_rate": f64(0.98)},
	}
}

func TestApplyCalculated(t *testing.T) {
	r := calcResult()
	ApplyCalculated(&r)
	keys := []string{}
	for _, c := range r.Columns {
		keys = append(keys, c.Key+":"+c.Unit)
	}
	if got := strings.Join(keys[6:], " "); got != "calc_cpr:USD calc_err_pct:percent calc_slow:number calc_ok:ratio" {
		t.Fatalf("columns %s", got)
	}
	a := r.Rows[0].Values
	if *a["calc_cpr"] != 0.02 || *a["calc_err_pct"] != 5 || *a["calc_slow"] != 0.8 || *a["calc_ok"] != 0.95 {
		t.Fatalf("row a %v %v %v", *a["calc_cpr"], *a["calc_err_pct"], *a["calc_slow"])
	}
	if ap := r.Rows[0].Approx["calc_slow"]; math.Abs(ap.Low-0.7) > 1e-12 || math.Abs(ap.High-0.9) > 1e-12 {
		t.Fatalf("estimate bounds %+v", ap)
	}
	b := r.Rows[1].Values
	for _, k := range []string{"calc_cpr", "calc_err_pct", "calc_slow"} {
		if v, ok := b[k]; !ok || v != nil {
			t.Fatalf("row b %s = %v, want null present", k, v)
		}
	}
	if *r.Totals["calc_cpr"] != 0.02 || *r.PreviousTotals["calc_cpr"] != 0.04 || *r.PreviousTotals["calc_err_pct"] != 2 {
		t.Fatalf("totals %v / %v", *r.Totals["calc_cpr"], *r.PreviousTotals["calc_cpr"])
	}
	if v, ok := r.PreviousTotals["calc_slow"]; !ok || v != nil {
		t.Fatalf("previous totals without an input must be null")
	}
	if _, err := json.Marshal(r); err != nil {
		t.Fatal(err) // never Inf/NaN
	}
}

func TestApplyCalculatedRowCompare(t *testing.T) {
	r := calcResult()
	r.Columns = CompareColumns(r.Columns)
	prev := []map[string]*float64{
		{"requests": f64(50), "cost_usd": f64(2), "errors": f64(1), "latency_p95_ms": f64(1000), "success_rate": f64(0.98)},
		{"requests": f64(10), "cost_usd": f64(1), "errors": f64(0), "latency_p95_ms": nil, "success_rate": f64(1)},
	}
	ApplyRowCompare(r.Rows, prev, []map[string]Approx{{}, {}}, r.Definition.Metrics, true)
	reliable := true
	r.ComparisonReliable = &reliable
	ApplyCalculated(&r)
	want := []string{"calc_cpr", "calc_cpr_previous", "calc_cpr_change", "calc_cpr_change_ratio"}
	got := []string{}
	for _, c := range r.Columns[len(r.Columns)-16 : len(r.Columns)-12] {
		got = append(got, c.Key)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("compare columns %v", got)
	}
	v := r.Rows[0].Values
	if *v["calc_cpr_previous"] != 0.04 || math.Abs(*v["calc_cpr_change"]+0.02) > 1e-12 || math.Abs(*v["calc_cpr_change_ratio"]+0.5) > 1e-12 {
		t.Fatalf("row compare %v %v %v", *v["calc_cpr_previous"], *v["calc_cpr_change"], *v["calc_cpr_change_ratio"])
	}
	// A ratio calculated column changes in points in the exports.
	cols := displayColumns(r.Columns, r.Rows)
	for _, c := range cols {
		if c.Key == "calc_ok_change" && c.Unit != unitRatioPoints {
			t.Fatalf("ratio change unit %q", c.Unit)
		}
		if c.Key == "calc_ok_change_ratio" || c.Key == "calc_err_pct_change_ratio" {
			t.Fatalf("a rate's relative change must be left out")
		}
	}
	// Unreliable coverage keeps the baseline and nulls the change.
	r = calcResult()
	r.Columns = CompareColumns(r.Columns)
	ApplyRowCompare(r.Rows, prev, []map[string]Approx{{}, {}}, r.Definition.Metrics, false)
	unreliable := false
	r.ComparisonReliable = &unreliable
	ApplyCalculated(&r)
	if r.Rows[0].Values["calc_cpr_previous"] == nil || r.Rows[0].Values["calc_cpr_change"] != nil {
		t.Fatal("unreliable comparison must keep the baseline and null the change")
	}
}

func TestRedactCostsCalculated(t *testing.T) {
	r := calcResult()
	ApplyCalculated(&r)
	out := RedactCosts(r)
	keys := map[string]Column{}
	for _, c := range out.Columns {
		keys[c.Key] = c
	}
	if _, ok := keys["calc_cpr"]; ok {
		t.Fatal("a cost calculated column must be withheld")
	}
	if c, ok := keys["calc_err_pct"]; !ok || c.Label != "Calculated: (errors / requests) * 100" || c.Unit != "percent" {
		t.Fatalf("non-cost calculated column %+v", c)
	}
	if c, ok := keys["calc_slow"]; !ok || c.Unit != "number" {
		t.Fatalf("number calculated column %+v", c)
	}
	if _, ok := out.Rows[0].Values["calc_cpr"]; ok {
		t.Fatal("cost calculated value leaked")
	}
	if _, ok := out.Totals["calc_cpr"]; ok {
		t.Fatal("cost calculated total leaked")
	}
	for _, f := range out.Definition.Calculated {
		if f.Key == "calc_cpr" || strings.Contains(f.Label, "Error rate") {
			t.Fatalf("redacted definition kept %+v", f)
		}
	}
	if len(out.Definition.Calculated) != 3 {
		t.Fatalf("redacted definition %+v", out.Definition.Calculated)
	}
}

func TestCalcLabelAndCompareBase(t *testing.T) {
	if m, s := CompareBase("calc_x_change_ratio"); m != "calc_x" || s != SuffixChangeRatio {
		t.Fatalf("CompareBase = %q %q", m, s)
	}
	if m, s := CompareBase("calc_x"); m != "" || s != "" {
		t.Fatalf("CompareBase(calc_x) = %q %q", m, s)
	}
	if !IsCalcKey("calc_a1_b") || IsCalcKey("calc_") || IsCalcKey("calc_A") || IsCalcKey("requests") {
		t.Fatal("IsCalcKey")
	}
}
