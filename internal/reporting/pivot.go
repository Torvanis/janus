package reporting

// Pivot tables: a table grouped by exactly two dimensions, reshaped as rows
// (one dimension) by columns (the other) of one metric, with row, column and
// grand totals. Built on the server from the stored rows, so the reader and
// the exports show the same figures.

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// PivotSpec is a definition's pivot view of one table.
type PivotSpec struct {
	Rows    string `json:"rows"`
	Columns string `json:"columns"`
	Metric  string `json:"metric"`
	// Top is how many column values are shown before the rest are combined
	// into Other (0: PivotTopDefault).
	Top int `json:"top,omitempty"`
}

// Pivot limits.
const (
	PivotTopDefault = 10
	PivotTopMax     = 20
	pivotSpecMax    = 8
)

// additiveIDs are the metrics whose group values add up to the total of the
// combined groups (counts, tokens and recorded cost).
const additiveIDs = "requests tokens_in tokens_out tokens_cached cost_usd errors quota_denials security_blocks fallbacks estimated_requests unpriced_requests classifier_runs classifier_cost_usd"

// PivotHeader is one column of a pivot.
type PivotHeader struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Other marks the column that combines the values beyond Top.
	Other bool `json:"other,omitempty"`
}

// PivotRow is one row of a pivot: a cell per column and the row total.
type PivotRow struct {
	Key   string     `json:"key"`
	Label string     `json:"label"`
	Cells []*float64 `json:"cells"`
	Total *float64   `json:"total"`
	// Other marks the row of groups a top-groups limit combined: it has a
	// total but no cells (its groups span every column).
	Other bool `json:"other,omitempty"`
}

// Pivot is the pivot view of one table.
type Pivot struct {
	Table   string        `json:"table"`
	Title   string        `json:"title"`
	Metric  Column        `json:"metric"`
	Rows    Column        `json:"rows"`
	Columns Column        `json:"columns"`
	Headers []PivotHeader `json:"column_values"`
	Body    []PivotRow    `json:"row_values"`
	// ColumnTotals has one total per header.
	ColumnTotals []*float64 `json:"column_totals"`
	GrandTotal   *float64   `json:"grand_total"`
	// Totals is false when the metric cannot be added up across groups
	// (rates, percentiles, distinct users): row and column totals are null.
	Totals bool `json:"totals"`
	// RowCount is the number of rows (Body may be a first page of them).
	RowCount int `json:"row_count"`
	// OtherColumns is how many column values the Other column combines.
	OtherColumns int      `json:"other_columns"`
	Notes        []string `json:"notes"`
}

// PivotDimensions lists the grouping keys of a table: the definition's
// dimensions for the primary table, else the columns rows hold as text that
// are not display-name companions.
func PivotDimensions(r Result, t Table) []string {
	if t.Key == MainTable {
		return append([]string(nil), r.Definition.Dimensions...)
	}
	out := []string{}
	for _, c := range t.Columns {
		if strings.HasSuffix(c.Key, "_label") || strings.HasSuffix(c.Key, "_name") {
			continue
		}
		for _, row := range t.Rows {
			if _, ok := row.Dimensions[c.Key]; ok {
				out = append(out, c.Key)
				break
			}
		}
	}
	return out
}

// PivotMetrics lists the value columns of a table a pivot can show.
func PivotMetrics(t Table, dims []string) []Column {
	out := []Column{}
	for _, c := range t.Columns {
		if _, s := CompareBase(c.Key); s != "" || containsKey(dims, c.Key) || strings.HasSuffix(c.Key, "_label") || strings.HasSuffix(c.Key, "_name") {
			continue
		}
		out = append(out, c)
	}
	return out
}

// PivotError is a request for a pivot the table cannot answer.
type PivotError struct{ Message string }

func (e *PivotError) Error() string { return e.Message }

// pivotComposer adds up a metric across groups: the metric itself when it
// is additive, or the inputs of a calculated column whose inputs all are
// (the formula is then applied to the sums). nil when the metric cannot be
// combined.
type pivotComposer struct {
	inputs []string
	expr   *CalcExpr
}

func newPivotComposer(d Definition, metric string) *pivotComposer {
	if contains(additiveIDs, metric) {
		return &pivotComposer{inputs: []string{metric}}
	}
	for _, f := range d.Calculated {
		if f.Key != metric {
			continue
		}
		e, err := ParseCalc(f.Expression, nil)
		if err != nil {
			return nil
		}
		for _, k := range e.refs {
			if !contains(additiveIDs, k) {
				return nil
			}
		}
		return &pivotComposer{inputs: e.refs, expr: e}
	}
	return nil
}

// pivotSum holds the summed inputs of a set of groups; missing marks an
// input some group lacks (the combined value is then unknown).
type pivotSum struct {
	v       map[string]float64
	missing bool
	n       int
}

func (s *pivotSum) add(c *pivotComposer, row Row) {
	if s.v == nil {
		s.v = map[string]float64{}
	}
	s.n++
	for _, k := range c.inputs {
		x := row.Values[k]
		if x == nil {
			s.missing = true
			continue
		}
		s.v[k] += *x
	}
}

func (s *pivotSum) merge(o *pivotSum) {
	if o == nil || o.n == 0 {
		return
	}
	if s.v == nil {
		s.v = map[string]float64{}
	}
	s.n += o.n
	s.missing = s.missing || o.missing
	for k, v := range o.v {
		s.v[k] += v
	}
}

func (s *pivotSum) value(c *pivotComposer) *float64 {
	if c == nil || s == nil || s.n == 0 || s.missing {
		return nil
	}
	if c.expr == nil {
		return finite(s.v[c.inputs[0]])
	}
	vals := map[string]*float64{}
	for k, v := range s.v {
		x := v
		vals[k] = &x
	}
	return c.expr.Eval(vals)
}

type pivotCell struct {
	value *float64
	sum   pivotSum
}

// BuildPivot reshapes rows (every row of table t of r) as a pivot. Empty
// rowsDim/colsDim/metric take the table's dimensions in order and its first
// metric; top 0 is PivotTopDefault.
func BuildPivot(r Result, t Table, rows []Row, rowsDim, colsDim, metric string, top int) (*Pivot, error) {
	dims := PivotDimensions(r, t)
	if len(dims) != 2 {
		return nil, &PivotError{"A pivot table needs a table grouped by exactly two things."}
	}
	if rowsDim == "" && colsDim == "" {
		rowsDim, colsDim = dims[0], dims[1]
	}
	if rowsDim == "" {
		rowsDim = otherOf(dims, colsDim)
	}
	if colsDim == "" {
		colsDim = otherOf(dims, rowsDim)
	}
	if rowsDim == colsDim || !containsKey(dims, rowsDim) || !containsKey(dims, colsDim) {
		return nil, &PivotError{"Choose the table's two groupings for rows and columns: " + strings.Join(dims, " and ") + "."}
	}
	metrics := PivotMetrics(t, dims)
	if len(metrics) == 0 {
		return nil, &PivotError{"This table has no values to show in a pivot table."}
	}
	var m Column
	if metric == "" {
		m = metrics[0]
	} else {
		found := false
		for _, c := range metrics {
			if c.Key == metric {
				m, found = c, true
			}
		}
		if !found {
			return nil, &PivotError{"Choose a value this table shows."}
		}
	}
	if top == 0 {
		top = PivotTopDefault
	}
	if top < 1 || top > PivotTopMax {
		return nil, &PivotError{fmt.Sprintf("Show from 1 to %d columns.", PivotTopMax)}
	}
	comp := newPivotComposer(r.Definition, m.Key)
	dimColumn := func(key string) Column {
		for _, c := range t.Columns {
			if c.Key == key {
				return Column{Key: key, Label: columnTitle(c)}
			}
		}
		return Column{Key: key, Label: label(key)}
	}
	p := &Pivot{Table: t.Key, Title: t.Title, Metric: Column{Key: m.Key, Label: columnTitle(m), Unit: m.Unit, PerUnit: m.PerUnit}, Rows: dimColumn(rowsDim), Columns: dimColumn(colsDim), Totals: comp != nil, Notes: []string{}}
	shown := func(row Row, dim string) (string, string) {
		key := row.Dimensions[dim]
		text := row.Dimensions[dim+"_label"]
		if text == "" {
			text = key
		}
		if text == "" {
			text = "Unknown"
		}
		return key, text
	}
	// Ranking: the metric's combined value when it adds up, else requests
	// when the table has them, else the sum of the shown values.
	rankBy := func(row Row) float64 {
		if comp == nil {
			if v := row.Values["requests"]; v != nil {
				return *v
			}
		}
		if v := row.Values[m.Key]; v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
			return *v
		}
		return 0
	}
	cells := map[string]map[string]*pivotCell{}
	rowLabel, colLabel := map[string]string{}, map[string]string{}
	rowOrder, colOrder := []string{}, []string{}
	rowRank, colRank := map[string]float64{}, map[string]float64{}
	rowSum, colSum := map[string]*pivotSum{}, map[string]*pivotSum{}
	var otherGroups *pivotSum
	var otherValue *float64
	otherRow := false
	for _, row := range rows {
		if row.Other {
			otherRow = true
			if otherGroups == nil {
				otherGroups = &pivotSum{}
			}
			if comp != nil {
				otherGroups.add(comp, row)
			}
			otherValue = row.Values[m.Key]
			continue
		}
		rk, rl := shown(row, rowsDim)
		ck, cl := shown(row, colsDim)
		if _, ok := rowLabel[rk]; !ok {
			rowLabel[rk] = rl
			rowOrder = append(rowOrder, rk)
			cells[rk] = map[string]*pivotCell{}
			rowSum[rk] = &pivotSum{}
		}
		if _, ok := colLabel[ck]; !ok {
			colLabel[ck] = cl
			colOrder = append(colOrder, ck)
			colSum[ck] = &pivotSum{}
		}
		c := cells[rk][ck]
		if c == nil {
			c = &pivotCell{value: copyNumber(row.Values[m.Key])}
			cells[rk][ck] = c
		} else {
			c.value = nil // a repeated pair is combined below, or unknown
		}
		if comp != nil {
			c.sum.add(comp, row)
			rowSum[rk].add(comp, row)
			colSum[ck].add(comp, row)
		}
		rowRank[rk] += rankBy(row)
		colRank[ck] += rankBy(row)
	}
	if comp != nil {
		for _, ck := range colOrder {
			if v := colSum[ck].value(comp); v != nil {
				colRank[ck] = *v
			}
		}
		for _, rk := range rowOrder {
			if v := rowSum[rk].value(comp); v != nil {
				rowRank[rk] = *v
			}
		}
	}
	byRank := func(order []string, rank map[string]float64, labels map[string]string) {
		sort.SliceStable(order, func(i, j int) bool {
			a, b := order[i], order[j]
			if rank[a] != rank[b] {
				return rank[a] > rank[b]
			}
			return strings.ToLower(labels[a]) < strings.ToLower(labels[b])
		})
	}
	byRank(colOrder, colRank, colLabel)
	byRank(rowOrder, rowRank, rowLabel)
	// Day, week and month columns read in calendar order.
	if dateDimension(colsDim) {
		sort.SliceStable(colOrder, func(i, j int) bool { return colOrder[i] < colOrder[j] })
	}
	if dateDimension(rowsDim) {
		sort.SliceStable(rowOrder, func(i, j int) bool { return rowOrder[i] < rowOrder[j] })
	}
	kept := colOrder
	var rest []string
	if len(colOrder) > top {
		ranked := append([]string(nil), colOrder...)
		byRank(ranked, colRank, colLabel)
		keep := map[string]bool{}
		for _, k := range ranked[:top] {
			keep[k] = true
		}
		kept = nil
		for _, k := range colOrder {
			if keep[k] {
				kept = append(kept, k)
			} else {
				rest = append(rest, k)
			}
		}
	}
	for _, k := range kept {
		p.Headers = append(p.Headers, PivotHeader{Key: k, Label: colLabel[k]})
	}
	if len(rest) > 0 {
		p.Headers = append(p.Headers, PivotHeader{Key: OtherValue, Label: "Other", Other: true})
		p.OtherColumns = len(rest)
	}
	for _, rk := range rowOrder {
		pr := PivotRow{Key: rk, Label: rowLabel[rk], Cells: make([]*float64, 0, len(p.Headers))}
		for _, ck := range kept {
			c := cells[rk][ck]
			switch {
			case c == nil:
				pr.Cells = append(pr.Cells, nil)
			case c.value != nil || comp == nil:
				pr.Cells = append(pr.Cells, finitePtr(c.value))
			default:
				pr.Cells = append(pr.Cells, c.sum.value(comp))
			}
		}
		if len(rest) > 0 {
			var o *float64
			if comp != nil {
				s := &pivotSum{}
				for _, ck := range rest {
					if c := cells[rk][ck]; c != nil {
						s.merge(&c.sum)
					}
				}
				o = s.value(comp)
			}
			pr.Cells = append(pr.Cells, o)
		}
		if comp != nil {
			pr.Total = rowSum[rk].value(comp)
		}
		p.Body = append(p.Body, pr)
	}
	if otherRow {
		pr := PivotRow{Key: OtherValue, Label: "Other groups", Cells: make([]*float64, len(p.Headers)), Other: true}
		if comp != nil {
			pr.Total = otherGroups.value(comp)
		} else {
			pr.Total = finitePtr(otherValue)
		}
		p.Body = append(p.Body, pr)
	}
	p.RowCount = len(p.Body)
	p.ColumnTotals = make([]*float64, len(p.Headers))
	all := &pivotSum{}
	if comp != nil {
		for i, ck := range kept {
			p.ColumnTotals[i] = colSum[ck].value(comp)
		}
		if len(rest) > 0 {
			s := &pivotSum{}
			for _, ck := range rest {
				s.merge(colSum[ck])
			}
			p.ColumnTotals[len(kept)] = s.value(comp)
		}
		for _, rk := range rowOrder {
			all.merge(rowSum[rk])
		}
		all.merge(otherGroups)
		p.GrandTotal = all.value(comp)
	}
	// The primary table's grand total is the report total, which is exact
	// for every metric (including rates and distinct users).
	if t.Key == MainTable {
		if v, ok := r.Totals[m.Key]; ok {
			p.GrandTotal = finitePtr(v)
		}
	}
	if len(rest) > 0 {
		p.Notes = append(p.Notes, fmt.Sprintf("Columns show the top %d %s values by %s. The other %d are combined into Other.", len(kept), strings.ToLower(p.Columns.Label), pivotRankName(p, comp), len(rest)))
	}
	if comp == nil {
		note := fmt.Sprintf("%s cannot be added up across groups, so row and column totals are left blank", p.Metric.Label)
		if len(rest) > 0 {
			note += " and the Other column is blank"
		}
		if p.GrandTotal != nil {
			note += ". The grand total is the report total"
		}
		p.Notes = append(p.Notes, note+".")
	}
	if pivotOverlaps(rowsDim) || pivotOverlaps(colsDim) {
		p.Notes = append(p.Notes, "Teams and groups can overlap, so totals across them can count a request more than once.")
	}
	if otherRow {
		p.Notes = append(p.Notes, "Other groups combines the groups the report's top-groups limit left out. It has a total but no cells.")
	}
	return p, nil
}

func pivotRankName(p *Pivot, comp *pivotComposer) string {
	if comp == nil {
		return "requests"
	}
	return strings.ToLower(p.Metric.Label)
}

func pivotOverlaps(dim string) bool { return dim == "team" || dim == "group" }

func otherOf(dims []string, k string) string {
	for _, d := range dims {
		if d != k {
			return d
		}
	}
	return ""
}

func finitePtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	return finite(*v)
}

// PivotResult is the pivot as a one-table result, so the CSV, XLSX and PDF
// exporters render it like any report table: a row per row value, a column
// per column value and a closing Total row and column.
func PivotResult(r Result, p *Pivot) Result {
	out := Result{Version: r.Version, Definition: r.Definition, GeneratedAt: r.GeneratedAt, DataCutoff: r.DataCutoff, Start: r.Start, End: r.End, DataAsOf: r.DataAsOf, Comparison: r.Comparison, Warnings: append([]string{}, p.Notes...), Sections: []Section{}, Totals: map[string]*float64{}}
	out.Definition.Name = strings.TrimSpace(r.Definition.Name + " (pivot)")
	out.Columns, out.Rows = pivotTable(p)
	return out
}

// pivotTable is the pivot's rectangular form (see PivotResult).
func pivotTable(p *Pivot) ([]Column, []Row) {
	rowKey := p.Rows.Key
	cols := []Column{{Key: rowKey, Label: p.Rows.Label + " \u2193 / " + p.Columns.Label + " \u2192"}}
	for i, h := range p.Headers {
		cols = append(cols, Column{Key: "pivot_" + strconv.Itoa(i), Label: h.Label, Unit: p.Metric.Unit, PerUnit: p.Metric.PerUnit})
	}
	cols = append(cols, Column{Key: "pivot_total", Label: "Total", Unit: p.Metric.Unit, PerUnit: p.Metric.PerUnit})
	rows := make([]Row, 0, len(p.Body)+1)
	for _, b := range p.Body {
		row := Row{Dimensions: map[string]string{rowKey: b.Label}, Values: map[string]*float64{"pivot_total": b.Total}}
		for i := range p.Headers {
			row.Values["pivot_"+strconv.Itoa(i)] = b.Cells[i]
		}
		rows = append(rows, row)
	}
	total := Row{Dimensions: map[string]string{rowKey: "Total"}, Values: map[string]*float64{"pivot_total": p.GrandTotal}}
	for i := range p.Headers {
		total.Values["pivot_"+strconv.Itoa(i)] = p.ColumnTotals[i]
	}
	return cols, append(rows, total)
}

// pivotSheets builds the pivot sheets a definition asks for (Definition.Pivot)
// from the stored rows. A pivot the result cannot answer is left out.
func pivotSheets(r Result, rows RowSource, used map[string]bool) ([]xsheet, error) {
	keys := make([]string, 0, len(r.Definition.Pivot))
	for k := range r.Definition.Pivot {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []xsheet{}
	for _, k := range keys {
		spec := r.Definition.Pivot[k]
		t, ok := r.Table(k)
		if !ok {
			continue
		}
		all := []Row{}
		if err := rows(k, func(row Row) error { all = append(all, row); return nil }); err != nil {
			return nil, err
		}
		t.Rows = all
		p, err := BuildPivot(r, t, all, spec.Rows, spec.Columns, spec.Metric, spec.Top)
		if err != nil {
			continue
		}
		title := "Pivot"
		if k != MainTable {
			title += " " + t.Title
		}
		out = append(out, pivotSheet(sheetName(title, used), p))
	}
	return out, nil
}

// validatePivot checks Definition.Pivot; problems are *PivotError.
func validatePivot(d Definition) error {
	if len(d.Pivot) > pivotSpecMax {
		return &PivotError{fmt.Sprintf("A report can have at most %d pivot views.", pivotSpecMax)}
	}
	ident := func(s string) bool {
		return s != "" && len(s) <= 64 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
	}
	for k, p := range d.Pivot {
		if !ident(k) {
			return &PivotError{"A pivot view names a table that is not valid."}
		}
		if !ident(p.Rows) || !ident(p.Columns) || !ident(p.Metric) || p.Rows == p.Columns {
			return &PivotError{"A pivot table needs two different groupings and one value."}
		}
		if p.Top < 0 || p.Top > PivotTopMax {
			return &PivotError{fmt.Sprintf("A pivot table can show from 1 to %d columns.", PivotTopMax)}
		}
		if k != MainTable {
			continue
		}
		if len(d.Dimensions) != 2 || !containsKey(d.Dimensions, p.Rows) || !containsKey(d.Dimensions, p.Columns) {
			return &PivotError{"A pivot table needs a report grouped by exactly two things, used as its rows and columns."}
		}
		ok := containsKey(d.Metrics, p.Metric)
		for _, f := range d.Calculated {
			ok = ok || f.Key == p.Metric
		}
		if !ok {
			return &PivotError{"The pivot table's value must be one of the report's metrics or calculated columns."}
		}
	}
	return nil
}

// pivotHeader is a pivot column heading: the value as written (a model or
// user name keeps its case) plus the metric's unit, as table headers show it.
func pivotHeader(text, unit string, raw bool) string {
	c := Column{Key: "pivot", Label: "x", Unit: unit}
	h := headerWithUnit(c, false)
	if raw {
		h = csvHeader(c)
	}
	return text + strings.TrimPrefix(h, "X")
}

// pivotSheet is the pivot as a worksheet (the Total row closes it).
func pivotSheet(name string, p *Pivot) xsheet {
	cols, body := pivotTable(p)
	sh := tableSheet(name, cols, body, p.Notes)
	shown := displayColumns(cols, body)
	for i, c := range shown {
		if i > 0 && i < len(sh.rows[0]) {
			sh.rows[0][i] = txt(pivotHeader(c.Label, c.Unit, false), xsHeader)
		}
	}
	sh.widths = autoWidths(sh.rows, 10, 48)
	return sh
}

// ExportPivot writes a pivot of r as csv, xlsx or pdf.
func ExportPivot(w io.Writer, r Result, p *Pivot, format string) error {
	doc := PivotResult(r, p)
	switch strings.ToLower(format) {
	case "csv":
		if err := validText(reflect.ValueOf(doc)); err != nil {
			return err
		}
		cols, body := pivotTable(p)
		if _, err := io.WriteString(w, DataThroughLine(r)+"\n"); err != nil {
			return err
		}
		c := csv.NewWriter(w)
		head := []string{safeCSV(columnTitle(cols[0]))}
		for _, col := range cols[1:] {
			head = append(head, safeCSV(pivotHeader(col.Label, col.Unit, true)))
		}
		if err := c.Write(head); err != nil {
			return err
		}
		for _, row := range body {
			line := []string{safeCSV(row.Dimensions[cols[0].Key])}
			for _, col := range cols[1:] {
				line = append(line, value(csvNumber(row.Values[col.Key], col.Unit)))
			}
			if err := c.Write(line); err != nil {
				return err
			}
		}
		c.Flush()
		return c.Error()
	case "xlsx":
		if err := validText(reflect.ValueOf(doc)); err != nil {
			return err
		}
		used := map[string]bool{"about": true}
		return writeWorkbook(checkedWriter{w}, doc, []xsheet{pivotSheet(sheetName("Pivot", used), p), aboutSheet(doc)})
	case "pdf":
		return Export(w, doc, "pdf")
	}
	return fmt.Errorf("unsupported pivot export format %q", format)
}
