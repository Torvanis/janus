package reporting

// Calculated columns: a definition may add up to CalcMax metrics computed from
// the report's own metrics with a small, safe formula language:
//
//	numbers           12, 0.5, 100
//	metric keys       requests, cost_usd, tokens_out
//	operators         + - * / and unary minus, with the usual precedence
//	parentheses       (errors / requests) * 100
//	functions         min(a, b, ...), max(a, b, ...), abs(x)
//
// Formulas are parsed here (recursive descent) and evaluated in Go after the
// report is aggregated: never as SQL, never with eval. A formula only reads
// the finished values of one row (or the totals), so every engine (raw,
// planner, chunked) gives the same answer. A value that cannot be computed
// (a missing input, division by zero, a non-finite result) is null.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CalculatedField is one calculated column of a definition.
type CalculatedField struct {
	// Key is the column key: CalcKeyPrefix followed by lowercase letters,
	// digits and underscores.
	Key   string `json:"key"`
	Label string `json:"label"`
	// Expression is the formula over the definition's metric keys.
	Expression string `json:"expression"`
	// Unit is how values read: number, currency (USD), percent (a value
	// already multiplied by 100) or ratio (a fraction shown as a percent).
	Unit string `json:"unit"`
}

// Calculated column limits.
const (
	CalcMax        = 10
	CalcExprMax    = 200
	CalcLabelMax   = 60
	CalcKeyPrefix  = "calc_"
	calcKeyMax     = 48
	calcNodeMax    = 64
	calcDepthMax   = 12
	calcUnitList   = "number currency percent ratio"
	calcCostMetric = "cost_usd"
)

// Calculated column units.
const (
	CalcUnitNumber   = "number"
	CalcUnitCurrency = "currency"
	CalcUnitPercent  = "percent"
	CalcUnitRatio    = "ratio"
)

// CalcFieldError is a plain-language problem with one calculated column.
type CalcFieldError struct {
	// Index is the column's position in Definition.Calculated (-1: the list).
	Index int `json:"index"`
	// Field is key, label, expression or unit ("" for the whole list).
	Field   string `json:"field"`
	Message string `json:"message"`
}

// CalcErrors lists every problem found; it is the error Validate returns for
// calculated columns, so handlers can answer with field errors.
type CalcErrors []CalcFieldError

func (e CalcErrors) Error() string {
	if len(e) == 0 {
		return "calculated columns are invalid"
	}
	return "calculated column: " + e[0].Message
}

// IsCalcKey reports whether key is shaped like a calculated column key.
func IsCalcKey(key string) bool {
	if !strings.HasPrefix(key, CalcKeyPrefix) || len(key) <= len(CalcKeyPrefix) || len(key) > calcKeyMax {
		return false
	}
	return strings.Trim(key[len(CalcKeyPrefix):], "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// CalcColumnUnit is the Column.Unit of a calculated unit.
func CalcColumnUnit(unit string) string {
	switch unit {
	case CalcUnitCurrency:
		return "USD"
	case CalcUnitPercent, CalcUnitRatio:
		return unit
	}
	return CalcUnitNumber
}

// calcNode is one node of a parsed formula.
type calcNode struct {
	op   byte // 'n' number, 'm' metric, '+', '-', '*', '/', 'u' unary minus, 'f' function
	num  float64
	name string // metric key or function name
	args []*calcNode
}

// CalcExpr is a parsed formula.
type CalcExpr struct {
	root *calcNode
	refs []string
}

// Refs lists the metric keys the formula reads, in first-use order.
func (e *CalcExpr) Refs() []string { return append([]string(nil), e.refs...) }

type calcToken struct {
	kind byte // 'n' number, 'i' identifier, or the operator/punctuation byte
	text string
	pos  int // 1-based character position
}

type calcParser struct {
	toks  []calcToken
	i     int
	nodes int
	known func(string) error
	refs  []string
	seen  map[string]bool
}

func calcQuote(s string) string { return "\u201c" + s + "\u201d" }

func calcTokens(src string) ([]calcToken, error) {
	var out []calcToken
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == ' ' || c == '\t':
			i++
		case c >= '0' && c <= '9' || c == '.':
			j := i
			dots := 0
			for j < len(src) && (src[j] >= '0' && src[j] <= '9' || src[j] == '.') {
				if src[j] == '.' {
					dots++
				}
				j++
			}
			if dots > 1 || src[i:j] == "." {
				return nil, fmt.Errorf("%s is not a number", calcQuote(src[i:j]))
			}
			out = append(out, calcToken{'n', src[i:j], i + 1})
			i = j
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_':
			j := i
			for j < len(src) && (src[j] >= 'a' && src[j] <= 'z' || src[j] >= 'A' && src[j] <= 'Z' || src[j] >= '0' && src[j] <= '9' || src[j] == '_') {
				j++
			}
			out = append(out, calcToken{'i', src[i:j], i + 1})
			i = j
		case strings.IndexByte("+-*/(),", c) >= 0:
			out = append(out, calcToken{c, string(c), i + 1})
			i++
		default:
			r, _ := utf8.DecodeRuneInString(src[i:])
			return nil, fmt.Errorf("%s is not allowed. Use numbers, metric names, + - * / and parentheses", calcQuote(string(r)))
		}
	}
	return out, nil
}

func (p *calcParser) peek() *calcToken {
	if p.i < len(p.toks) {
		return &p.toks[p.i]
	}
	return nil
}

func (p *calcParser) node(n *calcNode) (*calcNode, error) {
	p.nodes++
	if p.nodes > calcNodeMax {
		return nil, fmt.Errorf("this formula is too long; use at most %d numbers, metrics and operators", calcNodeMax)
	}
	return n, nil
}

// expr: term (('+'|'-') term)*
func (p *calcParser) expr(depth int) (*calcNode, error) {
	left, err := p.term(depth)
	if err != nil {
		return nil, err
	}
	for t := p.peek(); t != nil && (t.kind == '+' || t.kind == '-'); t = p.peek() {
		p.i++
		right, err := p.term(depth)
		if err != nil {
			return nil, err
		}
		if left, err = p.node(&calcNode{op: t.kind, args: []*calcNode{left, right}}); err != nil {
			return nil, err
		}
	}
	return left, nil
}

// term: unary (('*'|'/') unary)*
func (p *calcParser) term(depth int) (*calcNode, error) {
	left, err := p.unary(depth)
	if err != nil {
		return nil, err
	}
	for t := p.peek(); t != nil && (t.kind == '*' || t.kind == '/'); t = p.peek() {
		p.i++
		right, err := p.unary(depth)
		if err != nil {
			return nil, err
		}
		if t.kind == '/' && right.op == 'n' && right.num == 0 {
			return nil, fmt.Errorf("dividing by 0 never gives a value")
		}
		if left, err = p.node(&calcNode{op: t.kind, args: []*calcNode{left, right}}); err != nil {
			return nil, err
		}
	}
	return left, nil
}

// unary: ('-'|'+') unary | primary
func (p *calcParser) unary(depth int) (*calcNode, error) {
	t := p.peek()
	if t != nil && (t.kind == '-' || t.kind == '+') {
		p.i++
		if depth+1 > calcDepthMax {
			return nil, fmt.Errorf("this formula nests too deeply")
		}
		inner, err := p.unary(depth + 1)
		if err != nil {
			return nil, err
		}
		if t.kind == '+' {
			return inner, nil
		}
		return p.node(&calcNode{op: 'u', args: []*calcNode{inner}})
	}
	return p.primary(depth)
}

func (p *calcParser) primary(depth int) (*calcNode, error) {
	t := p.peek()
	if t == nil {
		if p.i == 0 {
			return nil, fmt.Errorf("write a formula, for example cost_usd / requests")
		}
		return nil, fmt.Errorf("the formula ends too early; add a number or metric after %s", calcQuote(p.toks[p.i-1].text))
	}
	switch t.kind {
	case 'n':
		p.i++
		v, err := strconv.ParseFloat(t.text, 64)
		if err != nil || math.IsInf(v, 0) {
			return nil, fmt.Errorf("%s is not a number", calcQuote(t.text))
		}
		return p.node(&calcNode{op: 'n', num: v})
	case 'i':
		p.i++
		name := strings.ToLower(t.text)
		if next := p.peek(); next != nil && next.kind == '(' {
			return p.call(name, t, depth)
		}
		if name != t.text {
			return nil, fmt.Errorf("metric names are lowercase: write %s", calcQuote(name))
		}
		if err := p.known(name); err != nil {
			return nil, err
		}
		if !p.seen[name] {
			p.seen[name] = true
			p.refs = append(p.refs, name)
		}
		return p.node(&calcNode{op: 'm', name: name})
	case '(':
		p.i++
		if depth+1 > calcDepthMax {
			return nil, fmt.Errorf("this formula nests too deeply")
		}
		inner, err := p.expr(depth + 1)
		if err != nil {
			return nil, err
		}
		if c := p.peek(); c == nil || c.kind != ')' {
			return nil, fmt.Errorf("a closing parenthesis is missing")
		}
		p.i++
		return inner, nil
	case ')':
		return nil, fmt.Errorf("%s at position %d has no matching opening parenthesis or comes too early", calcQuote(")"), t.pos)
	}
	return nil, fmt.Errorf("%s at position %d needs a number or metric before it", calcQuote(t.text), t.pos)
}

func (p *calcParser) call(name string, t *calcToken, depth int) (*calcNode, error) {
	switch name {
	case "min", "max", "abs":
	default:
		return nil, fmt.Errorf("%s is not a function you can use; use min, max or abs", calcQuote(t.text))
	}
	if depth+1 > calcDepthMax {
		return nil, fmt.Errorf("this formula nests too deeply")
	}
	p.i++ // (
	n := &calcNode{op: 'f', name: name}
	for {
		arg, err := p.expr(depth + 1)
		if err != nil {
			return nil, err
		}
		n.args = append(n.args, arg)
		c := p.peek()
		if c != nil && c.kind == ',' {
			p.i++
			continue
		}
		if c == nil || c.kind != ')' {
			return nil, fmt.Errorf("a closing parenthesis is missing after %s(", name)
		}
		p.i++
		break
	}
	switch {
	case name == "abs" && len(n.args) != 1:
		return nil, fmt.Errorf("abs takes exactly one value")
	case name != "abs" && len(n.args) < 2:
		return nil, fmt.Errorf("%s needs at least two values, separated by commas", name)
	}
	return p.node(n)
}

// ParseCalc parses a formula. known checks each metric key (nil accepts any
// catalog metric).
func ParseCalc(src string, known func(string) error) (*CalcExpr, error) {
	if known == nil {
		known = func(k string) error {
			if !contains(metricIDs, k) {
				return fmt.Errorf("unknown metric %s", calcQuote(k))
			}
			return nil
		}
	}
	if utf8.RuneCountInString(src) > CalcExprMax {
		return nil, fmt.Errorf("formulas are limited to %d characters", CalcExprMax)
	}
	toks, err := calcTokens(src)
	if err != nil {
		return nil, err
	}
	p := &calcParser{toks: toks, known: known, seen: map[string]bool{}}
	root, err := p.expr(0)
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t != nil {
		if t.kind == ')' {
			return nil, fmt.Errorf("%s at position %d has no matching opening parenthesis", calcQuote(")"), t.pos)
		}
		return nil, fmt.Errorf("%s at position %d is unexpected; join values with + - * or /", calcQuote(t.text), t.pos)
	}
	if len(p.refs) == 0 {
		return nil, fmt.Errorf("a formula must use at least one metric")
	}
	return &CalcExpr{root: root, refs: p.refs}, nil
}

// finite returns v when it is a real number, else nil.
func finite(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

// Eval computes the formula over values: nil when an input is missing,
// a division is by zero or the result is not a finite number.
func (e *CalcExpr) Eval(values map[string]*float64) *float64 {
	v, ok := e.root.eval(values)
	if !ok {
		return nil
	}
	return finite(v)
}

func (n *calcNode) eval(values map[string]*float64) (float64, bool) {
	switch n.op {
	case 'n':
		return n.num, true
	case 'm':
		v := values[n.name]
		if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
			return 0, false
		}
		return *v, true
	case 'u':
		v, ok := n.args[0].eval(values)
		return -v, ok
	case 'f':
		vals := make([]float64, len(n.args))
		for i, a := range n.args {
			v, ok := a.eval(values)
			if !ok {
				return 0, false
			}
			vals[i] = v
		}
		out := vals[0]
		switch n.name {
		case "abs":
			return math.Abs(out), true
		case "min":
			for _, v := range vals[1:] {
				out = math.Min(out, v)
			}
		case "max":
			for _, v := range vals[1:] {
				out = math.Max(out, v)
			}
		}
		return out, true
	}
	a, ok := n.args[0].eval(values)
	if !ok {
		return 0, false
	}
	b, ok := n.args[1].eval(values)
	if !ok {
		return 0, false
	}
	var out float64
	switch n.op {
	case '+':
		out = a + b
	case '-':
		out = a - b
	case '*':
		out = a * b
	case '/':
		if b == 0 {
			return 0, false
		}
		out = a / b
	}
	return out, !math.IsNaN(out) && !math.IsInf(out, 0)
}

// interval evaluates bounds of the formula over input bounds (interval
// arithmetic); ok is false when no finite bounds follow (a divisor's range
// includes zero).
func (n *calcNode) interval(b map[string]Approx) (Approx, bool) {
	switch n.op {
	case 'n':
		return Approx{n.num, n.num}, true
	case 'm':
		a, ok := b[n.name]
		return a, ok
	case 'u':
		a, ok := n.args[0].interval(b)
		return Approx{-a.High, -a.Low}, ok
	case 'f':
		var out Approx
		for i, arg := range n.args {
			a, ok := arg.interval(b)
			if !ok {
				return Approx{}, false
			}
			switch {
			case n.name == "abs":
				lo, hi := math.Abs(a.Low), math.Abs(a.High)
				out = Approx{math.Min(lo, hi), math.Max(lo, hi)}
				if a.Low <= 0 && a.High >= 0 {
					out.Low = 0
				}
			case i == 0:
				out = a
			case n.name == "min":
				out = Approx{math.Min(out.Low, a.Low), math.Min(out.High, a.High)}
			default:
				out = Approx{math.Max(out.Low, a.Low), math.Max(out.High, a.High)}
			}
		}
		return out, true
	}
	x, ok := n.args[0].interval(b)
	if !ok {
		return Approx{}, false
	}
	y, ok := n.args[1].interval(b)
	if !ok {
		return Approx{}, false
	}
	switch n.op {
	case '+':
		return Approx{x.Low + y.Low, x.High + y.High}, true
	case '-':
		return Approx{x.Low - y.High, x.High - y.Low}, true
	case '/':
		if y.Low <= 0 && y.High >= 0 {
			return Approx{}, false
		}
		y = Approx{1 / y.High, 1 / y.Low}
	}
	p := []float64{x.Low * y.Low, x.Low * y.High, x.High * y.Low, x.High * y.High}
	out := Approx{p[0], p[0]}
	for _, v := range p[1:] {
		out.Low, out.High = math.Min(out.Low, v), math.Max(out.High, v)
	}
	return out, !math.IsNaN(out.Low) && !math.IsNaN(out.High) && !math.IsInf(out.Low, 0) && !math.IsInf(out.High, 0)
}

// evalApprox computes the value and, when an input is an estimate, its
// bounds (the value itself when no finite bounds follow).
func (e *CalcExpr) evalApprox(values map[string]*float64, approx map[string]Approx) (*float64, *Approx) {
	v := e.Eval(values)
	if v == nil {
		return nil, nil
	}
	estimated := false
	bounds := map[string]Approx{}
	for _, k := range e.refs {
		if a, ok := approx[k]; ok {
			estimated = true
			bounds[k] = a
		} else {
			bounds[k] = Approx{*values[k], *values[k]}
		}
	}
	if !estimated {
		return v, nil
	}
	a, ok := e.root.interval(bounds)
	if !ok || a.Low > *v || a.High < *v {
		a = Approx{*v, *v}
	}
	return v, &a
}

// ValidateCalculated checks the calculated columns of a definition whose
// metrics are metrics. Every problem is reported, in order.
func ValidateCalculated(fields []CalculatedField, metrics []string) CalcErrors {
	var errs CalcErrors
	if len(fields) == 0 {
		return nil
	}
	if len(fields) > CalcMax {
		errs = append(errs, CalcFieldError{-1, "", fmt.Sprintf("A report can have at most %d calculated columns.", CalcMax)})
	}
	inReport := map[string]bool{}
	for _, m := range metrics {
		inReport[m] = true
	}
	keys, labels := map[string]bool{}, map[string]bool{}
	for i, f := range fields {
		add := func(field, msg string) { errs = append(errs, CalcFieldError{i, field, msg}) }
		switch {
		case !IsCalcKey(f.Key):
			add("key", "Column keys start with calc_ and use only lowercase letters, digits and underscores (up to 48 characters).")
		case strings.HasSuffix(f.Key, SuffixPrevious) || strings.HasSuffix(f.Key, SuffixChange) || strings.HasSuffix(f.Key, SuffixChangeRatio):
			add("key", "Column keys cannot end with _previous, _change or _change_ratio.")
		case keys[f.Key]:
			add("key", "Two calculated columns use the same key.")
		}
		keys[f.Key] = true
		label := strings.TrimSpace(f.Label)
		switch {
		case label == "":
			add("label", "Enter a name for this column.")
		case utf8.RuneCountInString(label) > CalcLabelMax:
			add("label", fmt.Sprintf("Names are limited to %d characters.", CalcLabelMax))
		case strings.IndexFunc(label, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 || !utf8.ValidString(label):
			add("label", "Names cannot contain line breaks or control characters.")
		case labels[strings.ToLower(label)]:
			add("label", "Two calculated columns have the same name.")
		}
		labels[strings.ToLower(label)] = true
		if !contains(calcUnitList, f.Unit) {
			add("unit", "Choose how values read: number, currency, percent or ratio.")
		}
		_, err := ParseCalc(f.Expression, func(k string) error {
			if !contains(metricIDs, k) {
				return fmt.Errorf("unknown metric %s", calcQuote(k))
			}
			if !inReport[k] {
				return fmt.Errorf("%s is not in this report; add it to the metrics or remove it from the formula", calcQuote(k))
			}
			return nil
		})
		if err != nil {
			add("expression", sentence(err.Error()))
		}
	}
	return errs
}

// calcVolumeMetrics are the metrics that grow with traffic (counts and
// money summed over requests). Rates, percentiles and latencies do not.
const calcVolumeMetrics = "requests tokens_in tokens_out tokens_cached cost_usd errors active_users quota_denials security_blocks fallbacks estimated_requests unpriced_requests classifier_runs classifier_cost_usd"

// PerUnit reports whether the formula is an amount per unit of traffic (cost
// per request, cost per token): its volume degree is zero (or below), as for
// a sum divided by a count. A formula that grows with traffic (cost_usd * 1.2), a
// plain constant or a sum of mixed degrees is not.
func (e *CalcExpr) PerUnit() bool {
	deg, free, ok := e.root.volume()
	return ok && !free && deg <= 0
}

// volume is the node's degree in traffic volume (dimensional analysis: a
// volume metric is 1, a rate 0, a/b is deg a - deg b); free is true for a
// constant, which takes the degree of what it is combined with. ok is false
// when terms of different degrees are added.
func (n *calcNode) volume() (deg int, free, ok bool) {
	switch n.op {
	case 'n':
		return 0, true, true
	case 'm':
		if contains(calcVolumeMetrics, n.name) {
			return 1, false, true
		}
		return 0, false, true
	case 'u':
		return n.args[0].volume()
	case '*', '/':
		a, af, aok := n.args[0].volume()
		b, bf, bok := n.args[1].volume()
		if n.op == '/' {
			b = -b
		}
		return a + b, af && bf, aok && bok
	}
	// '+', '-' and the functions (abs, min, max): every argument has one degree.
	deg, free, ok = 0, true, true
	for _, a := range n.args {
		d, f, aok := a.volume()
		switch {
		case !aok:
			return 0, false, false
		case f:
		case free:
			deg, free = d, false
		case d != deg:
			return 0, false, false
		}
	}
	return deg, free, ok
}

// calcCompiled is a definition's calculated columns, parsed.
type calcCompiled struct {
	field CalculatedField
	expr  *CalcExpr
}

func compileCalculated(fields []CalculatedField) []calcCompiled {
	out := make([]calcCompiled, 0, len(fields))
	for _, f := range fields {
		e, err := ParseCalc(f.Expression, nil)
		if err != nil {
			continue // Validate refuses such definitions; never guess.
		}
		out = append(out, calcCompiled{f, e})
	}
	return out
}

// calcUsesCost reports whether a calculated column shows money.
func calcUsesCost(f CalculatedField) bool {
	if f.Unit == CalcUnitCurrency {
		return true
	}
	e, err := ParseCalc(f.Expression, nil)
	if err != nil {
		return true
	}
	for _, k := range e.refs {
		if k == calcCostMetric {
			return true
		}
	}
	return false
}

// ApplyCalculated adds the definition's calculated columns to r: one column
// per field on the primary table (after the metric columns), its value on
// every row, on the totals and on the comparison totals. When the primary
// table carries per-row comparison columns, each calculated column gets its
// own (baseline, change, relative change), computed exactly as for metrics
// by ApplyRowCompare. Sections are left unchanged.
func ApplyCalculated(r *Result) {
	calcs := compileCalculated(r.Definition.Calculated)
	if len(calcs) == 0 {
		return
	}
	compared := false
	for _, c := range r.Columns {
		if _, s := CompareBase(c.Key); s == SuffixPrevious {
			compared = true
			break
		}
	}
	keys := make([]string, 0, len(calcs))
	for _, c := range calcs {
		col := Column{Key: c.field.Key, Label: strings.TrimSpace(c.field.Label), Unit: CalcColumnUnit(c.field.Unit)}
		col.PerUnit = c.field.Unit == CalcUnitCurrency && c.expr.PerUnit()
		if compared {
			r.Columns = append(r.Columns, CompareColumns([]Column{col})...)
		} else {
			r.Columns = append(r.Columns, col)
		}
		keys = append(keys, c.field.Key)
	}
	var prev []map[string]*float64
	var prevApprox []map[string]Approx
	if compared {
		prev = make([]map[string]*float64, len(r.Rows))
		prevApprox = make([]map[string]Approx, len(r.Rows))
	}
	for i := range r.Rows {
		row := &r.Rows[i]
		if row.Values == nil {
			row.Values = map[string]*float64{}
		}
		var base map[string]*float64
		var baseApprox map[string]Approx
		if compared {
			base, baseApprox = map[string]*float64{}, map[string]Approx{}
			for k, v := range row.Values {
				if m, s := CompareBase(k); s == SuffixPrevious {
					base[m] = v
				}
			}
			for k, a := range row.Approx {
				if m, s := CompareBase(k); s == SuffixPrevious {
					baseApprox[m] = a
				}
			}
			prev[i], prevApprox[i] = map[string]*float64{}, map[string]Approx{}
		}
		for _, c := range calcs {
			v, a := c.expr.evalApprox(row.Values, row.Approx)
			row.Values[c.field.Key] = v
			if a != nil {
				setApprox(row, c.field.Key, *a)
			}
			if compared {
				pv, pa := c.expr.evalApprox(base, baseApprox)
				prev[i][c.field.Key] = pv
				if pa != nil {
					prevApprox[i][c.field.Key] = *pa
				}
			}
		}
	}
	if compared {
		ApplyRowCompare(r.Rows, prev, prevApprox, keys, r.ComparisonReliable != nil && *r.ComparisonReliable)
	}
	r.Totals, r.TotalsApprox = calcTotals(calcs, r.Totals, r.TotalsApprox)
	if r.PreviousTotals != nil {
		r.PreviousTotals, r.PreviousTotalsApprox = calcTotals(calcs, r.PreviousTotals, r.PreviousTotalsApprox)
	}
}

func calcTotals(calcs []calcCompiled, totals map[string]*float64, approx map[string]Approx) (map[string]*float64, map[string]Approx) {
	if totals == nil {
		totals = map[string]*float64{}
	}
	for _, c := range calcs {
		v, a := c.expr.evalApprox(totals, approx)
		totals[c.field.Key] = v
		if a != nil {
			if approx == nil {
				approx = map[string]Approx{}
			}
			approx[c.field.Key] = *a
		}
	}
	return totals, approx
}

// sentence capitalizes a lowercase clause and ends it with a period.
func sentence(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[n:] + "."
}
