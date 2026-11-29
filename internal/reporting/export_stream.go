package reporting

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Saved export artifacts (results v2).
//
// ExportArtifact writes the same CSV, XLSX, PDF and JSON documents as Export,
// but reads every table's rows from a RowSource, so a large paged result is
// streamed from storage row by row instead of being held in memory:
//
//   - CSV streams the primary table row by row. Its first line is a comment,
//     "# Data through <RFC 3339 UTC>", then the header and data rows exactly
//     as Export writes them (read it with a CSV reader that skips '#'
//     comment lines; spreadsheets show it as the first cell).
//   - XLSX streams each table sheet into the archive (two passes over the
//     rows: column formats and widths, then the cells). The Summary sheet
//     carries "Data through". For a small result the bytes equal Export's.
//   - JSON is the Result object with every row, plus a leading
//     "data_through" field; it is streamed table by table.
//   - PDF is the summary and the tables' first rows (the PDF layout is a
//     reading document, not a data dump); a paged result says so in its
//     notices. "Data through" is on the cover.

// RowSource streams every row of one table (Table.Key) in stored order.
type RowSource func(table string, fn func(Row) error) error

// InlineRows serves the rows a result holds itself (a complete result).
func InlineRows(r Result) RowSource {
	return func(table string, fn func(Row) error) error {
		t, ok := r.Table(table)
		if !ok {
			return fmt.Errorf("unknown report table %q", table)
		}
		for _, row := range t.Rows {
			if err := fn(row); err != nil {
				return err
			}
		}
		return nil
	}
}

// ExportArtifact writes r (whose paged tables are read from rows) as format.
func ExportArtifact(w io.Writer, r Result, rows RowSource, format string) error {
	format = strings.ToLower(format)
	if ContentType(format) == "" {
		return fmt.Errorf("unsupported export format %q", format)
	}
	xlsx := format == "xlsx"
	if err := validText(reflect.ValueOf(r), xlsx); err != nil {
		return err
	}
	if _, err := json.Marshal(r); err != nil {
		return fmt.Errorf("invalid report result: %w", err)
	}
	if format != "json" {
		for _, t := range r.Tables() {
			seen := map[string]bool{}
			for _, c := range t.Columns {
				if seen[c.Key] {
					return fmt.Errorf("duplicate column %q", c.Key)
				}
				seen[c.Key] = true
			}
		}
	}
	checked := func(table string, fn func(Row) error) error {
		return rows(table, func(row Row) error {
			if err := validText(reflect.ValueOf(row), xlsx); err != nil {
				return err
			}
			for k, v := range row.Values {
				if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0)) {
					return fmt.Errorf("invalid report result: non-finite value %q", k)
				}
				if format != "json" {
					if _, ok := row.Dimensions[k]; ok {
						return fmt.Errorf("ambiguous dimension/value key %q", k)
					}
				}
			}
			return fn(row)
		})
	}
	w = checkedWriter{w}
	switch format {
	case "csv":
		return streamCSV(w, r, checked)
	case "xlsx":
		return streamXLSX(w, r, checked)
	case "json":
		return streamJSON(w, r, checked)
	case "pdf":
		return exportPDF(w, pdfSummary(r))
	}
	return fmt.Errorf("unsupported export format %q", format)
}

// DataThroughLine is the CSV comment line of a saved export.
func DataThroughLine(r Result) string {
	return "# Data through " + r.DataThrough().UTC().Format(time.RFC3339)
}

// orderedTables is orderedSections as tables (with their keys).
func orderedTables(r Result) []Table {
	out := append([]Table(nil), r.Tables()[1:]...)
	rank := func(t Table) int {
		switch r.Sections[t.Section].ID {
		case "comparison":
			return 1
		case "cost_coverage":
			return 2
		}
		return 0
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

// tableScan is the first pass over a table: every key any row uses, whether
// each value column is integral, the widest cell per column and the count.
type tableScan struct {
	synth    Row
	integral map[string]bool
	width    map[string]float64
	// numeric: some row has a non-null value; eur: widest EUR text.
	numeric map[string]bool
	eur     map[string]float64
	count   int
}

func scanRows(rows RowSource, key string) (tableScan, error) {
	sc := tableScan{synth: Row{Dimensions: map[string]string{}, Values: map[string]*float64{}}, integral: map[string]bool{}, width: map[string]float64{}, numeric: map[string]bool{}, eur: map[string]float64{}}
	err := rows(key, func(row Row) error {
		sc.count++
		for k, v := range row.Dimensions {
			sc.synth.Dimensions[k] = ""
			sc.width[k] = math.Max(sc.width[k], float64(utf8.RuneCountInString(v)))
		}
		for k, v := range row.Values {
			sc.synth.Values[k] = nil
			if _, ok := sc.integral[k]; !ok {
				sc.integral[k] = true
			}
			if v != nil {
				sc.numeric[k] = true
				sc.eur[k] = math.Max(sc.eur[k], float64(utf8.RuneCountInString(formatValue(v, "eur"))))
				if *v != math.Trunc(*v) {
					sc.integral[k] = false
				}
			}
		}
		return nil
	})
	return sc, err
}

// display returns the columns Export would show for these rows.
func (sc tableScan) display(cols []Column) []Column {
	if sc.count == 0 {
		return displayColumns(cols, []Row{})
	}
	return displayColumns(cols, []Row{sc.synth})
}

func streamCSV(w io.Writer, r Result, rows RowSource) error {
	key := MainTable
	cols := r.Columns
	if i, ok := FinanceCSVSection(r); ok {
		key, cols = r.Tables()[i+1].Key, r.Sections[i].Columns
	} else if len(r.Columns) == 0 {
		for _, t := range orderedTables(r) {
			s := r.Sections[t.Section]
			if !factSection(s) && s.ID != "comparison" && len(s.Columns) > 0 {
				key, cols = t.Key, s.Columns
				break
			}
		}
	}
	sc, err := scanRows(rows, key)
	if err != nil {
		return err
	}
	cols = sc.display(cols)
	if _, err := io.WriteString(w, DataThroughLine(r)+"\n"); err != nil {
		return err
	}
	c := csv.NewWriter(w)
	head := make([]string, len(cols))
	for i, col := range cols {
		head[i] = safeCSV(csvHeader(col))
	}
	if err := c.Write(head); err != nil {
		return err
	}
	err = rows(key, func(row Row) error {
		line := make([]string, len(cols))
		for i, col := range cols {
			if s, ok := row.Dimensions[col.Key]; ok {
				line[i] = safeCSV(s)
				continue
			}
			v := csvNumber(row.Values[col.Key], col.Unit)
			line[i] = value(v)
		}
		return c.Write(line)
	})
	if err != nil {
		return err
	}
	c.Flush()
	return c.Error()
}

// xlsxPart is one worksheet: built in memory (small sheets) or streamed.
type xlsxPart struct {
	sh    xsheet
	table string // streamed table key ("" = sh.rows is complete)
	cols  []Column
	notes []string
	scan  tableScan
}

func streamXLSX(w io.Writer, r Result, rows RowSource) error {
	used := map[string]bool{"summary": true, "data": true, "about": true}
	parts := []xlsxPart{{sh: summarySheet(r)}}
	table := func(name, key string, cols []Column, notes []string) error {
		sc, err := scanRows(rows, key)
		if err != nil {
			return err
		}
		if sc.count+len(notes)+3 > 1048576 {
			return fmt.Errorf("XLSX row limit exceeded")
		}
		parts = append(parts, xlsxPart{sh: xsheet{name: name, freezeRow: 1, tableHeader: 1}, table: key, cols: cols, notes: notes, scan: sc})
		return nil
	}
	if err := table("Data", MainTable, r.Columns, nil); err != nil {
		return err
	}
	for _, t := range orderedTables(r) {
		s := r.Sections[t.Section]
		title := sectionTitle(s)
		if s.ID == "comparison" && len(s.Rows) == 1 {
			title = "Change vs prior period"
		}
		name := sheetName(title, used)
		switch {
		case s.ID == "comparison" && len(s.Rows) == 1 && !t.Paged:
			parts = append(parts, xlsxPart{sh: comparisonSheet(name, r, s)})
		case factSection(s) && !t.Paged:
			parts = append(parts, xlsxPart{sh: factSheet(name, s)})
		default:
			if err := table(name, t.Key, s.Columns, s.Notes); err != nil {
				return err
			}
		}
	}
	pivots, err := pivotSheets(r, rows, used)
	if err != nil {
		return err
	}
	for _, sh := range pivots {
		parts = append(parts, xlsxPart{sh: sh})
	}
	parts = append(parts, xlsxPart{sh: aboutSheet(r)})
	content := `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/><Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>`
	workbook := `<?xml version="1.0" encoding="UTF-8"?><workbook xmlns="` + spreadsheetNS + `" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>`
	defined := ""
	rels := `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`
	z := zip.NewWriter(w)
	entry := func(path string) (io.Writer, error) {
		return z.CreateHeader(&zip.FileHeader{Name: path, Method: zip.Deflate, Modified: r.GeneratedAt.UTC()})
	}
	for i, p := range parts {
		n := i + 1
		path := fmt.Sprintf("xl/worksheets/sheet%d.xml", n)
		f, err := entry(path)
		if err != nil {
			return err
		}
		sh := p.sh
		if p.table == "" {
			data, err := worksheet(sh)
			if err != nil {
				return err
			}
			if _, err := io.WriteString(f, data); err != nil {
				return err
			}
		} else if sh, err = streamTableSheet(f, p, rows); err != nil {
			return err
		}
		content += fmt.Sprintf(`<Override PartName="/%s" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, path)
		workbook += fmt.Sprintf(`<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, xmlText(sh.name), n, n)
		rels += fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, n, n)
		if sh.filter != "" {
			ref := strings.ReplaceAll(sh.filter, ":", ":$")
			defined += fmt.Sprintf(`<definedName name="_xlnm._FilterDatabase" localSheetId="%d" hidden="1">'%s'!$%s</definedName>`, i, xmlText(strings.ReplaceAll(sh.name, "'", "''")), dollarRef(ref))
		}
	}
	workbook += `</sheets>`
	if defined != "" {
		workbook += `<definedNames>` + defined + `</definedNames>`
	}
	rels += fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>`, len(parts)+1)
	stamp := r.GeneratedAt.UTC().Format("2006-01-02T15:04:05Z")
	for _, f := range [][2]string{
		{"[Content_Types].xml", content + `</Types>`},
		{"xl/workbook.xml", workbook + `</workbook>`},
		{"xl/styles.xml", xlsxStyles},
		{"xl/_rels/workbook.xml.rels", rels + `</Relationships>`},
		{"docProps/core.xml", `<?xml version="1.0" encoding="UTF-8"?><cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:dcterms="http://purl.org/dc/terms/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"><dc:title>` + xmlText(r.Definition.Name) + `</dc:title><dc:creator>Janus</dc:creator><dcterms:created xsi:type="dcterms:W3CDTF">` + stamp + `</dcterms:created></cp:coreProperties>`},
		{"_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/><Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/></Relationships>`},
	} {
		e, err := entry(f[0])
		if err != nil {
			return err
		}
		if _, err := io.WriteString(e, f[1]); err != nil {
			return err
		}
	}
	return z.Close()
}

// streamTableSheet writes tableSheet's worksheet, streaming the data rows.
func streamTableSheet(w io.Writer, p xlsxPart, rows RowSource) (xsheet, error) {
	sc := p.scan
	cols := sc.display(p.cols)
	sh := p.sh
	head := []xcell{}
	for _, c := range cols {
		head = append(head, txt(headerWithUnit(c, false), xsHeader))
	}
	// Column widths as autoWidths computes them over the whole sheet.
	widths := make([]float64, len(cols))
	for i, c := range cols {
		n := float64(utf8.RuneCountInString(headerWithUnit(c, false)))
		if sc.count > 0 {
			if _, ok := sc.synth.Values[c.Key]; ok {
				if strings.EqualFold(c.Unit, "eur") {
					n = math.Max(n, sc.eur[c.Key])
				} else if sc.numeric[c.Key] {
					n = math.Max(n, 14)
				}
			} else if wd, ok := sc.width[c.Key]; ok {
				if dateDimension(c.Key) {
					// Dates render as numbers (width 14) when they parse.
					wd = math.Max(wd, 14)
				}
				n = math.Max(n, wd)
			}
		}
		widths[i] = math.Max(10, math.Min(48, n+2))
	}
	var tail [][]xcell
	if sc.count == 0 {
		tail = append(tail, []xcell{txt("No rows returned for this period. This is not a confirmed zero.", xsMuted)})
	} else if len(cols) > 0 {
		sh.filter = "A1:" + cellRef(len(cols)-1, sc.count+1)
	}
	if len(p.notes) > 0 {
		tail = append(tail, nil)
		for _, n := range p.notes {
			tail = append(tail, []xcell{txt(n, xsMuted)})
		}
	}
	for _, row := range tail {
		for i := range row {
			if i < len(widths) && !(row[i].style == xsMuted && len(row) == 1) {
				widths[i] = math.Max(widths[i], math.Min(48, float64(utf8.RuneCountInString(row[i].text))+2))
			}
		}
	}
	if len(widths) == 0 && len(tail) > 0 {
		widths = autoWidths(tail, 10, 48)
	}
	sh.widths = widths
	sw := sheetWriter{w: w, sh: sh}
	sw.open()
	if err := sw.row(head); err != nil {
		return sh, err
	}
	n := 0
	err := rows(p.table, func(row Row) error {
		n++
		line := make([]xcell, len(cols))
		for i, c := range cols {
			if s, ok := row.Dimensions[c.Key]; ok {
				if v, ok := excelDate(s); ok && dateDimension(c.Key) {
					line[i] = num(v, xsDate)
				} else {
					line[i] = txt(s, xsText)
				}
				continue
			}
			line[i] = numberCell(row.Values[c.Key], c.Unit, sc.integral[c.Key] || !hasKey(sc.integral, c.Key))
		}
		return sw.row(line)
	})
	if err != nil {
		return sh, err
	}
	if n != sc.count {
		return sh, fmt.Errorf("report table %q changed while exporting", p.table)
	}
	for _, row := range tail {
		if err := sw.row(row); err != nil {
			return sh, err
		}
	}
	sw.close()
	return sh, sw.err
}

func hasKey(m map[string]bool, k string) bool { _, ok := m[k]; return ok }

// streamJSON writes the result object with every row and a leading
// "data_through". Each table's rows are written in place of a marker.
func streamJSON(w io.Writer, r Result, rows RowSource) error {
	out := r
	out.Paged = false
	out.Sections = append([]Section(nil), r.Sections...)
	tables := r.Tables()
	marker := func(i int) []Row {
		return []Row{{Dimensions: map[string]string{fmt.Sprintf("__janus_export_rows_%d__", i): ""}}}
	}
	for i, t := range tables {
		if t.Section < 0 {
			out.Rows = marker(i)
		} else {
			out.Sections[t.Section].Rows = marker(i)
			out.Sections[t.Section].Paged = false
		}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return err
	}
	through, _ := json.Marshal(r.DataThrough().UTC().Format(time.RFC3339))
	if _, err := io.WriteString(w, `{"data_through":`+string(through)+`,`); err != nil {
		return err
	}
	body = body[1:]
	for i, t := range tables {
		m, _ := json.Marshal(marker(i))
		at := bytes.Index(body, m)
		if at < 0 {
			return fmt.Errorf("report export: table %q not found", t.Key)
		}
		if _, err := w.Write(body[:at]); err != nil {
			return err
		}
		body = body[at+len(m):]
		if t.Rows == nil && !t.Paged {
			// Keep a producer's null table as null.
			if _, err := io.WriteString(w, "null"); err != nil {
				return err
			}
			continue
		}
		if _, err := io.WriteString(w, "["); err != nil {
			return err
		}
		first := true
		err := rows(t.Key, func(row Row) error {
			b, err := json.Marshal(row)
			if err != nil {
				return err
			}
			if !first {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			first = false
			_, err = w.Write(b)
			return err
		})
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, "]"); err != nil {
			return err
		}
	}
	if _, err := w.Write(body); err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n")
	return err
}

// pdfSummary is the result the PDF lays out: the summary with each paged
// table's first rows, and a notice saying so.
func pdfSummary(r Result) Result {
	if !r.Paged {
		return r
	}
	out := r
	out.Warnings = append(append([]string(nil), r.Warnings...), "This PDF shows the first rows of each large table. Download the CSV or XLSX export for every row.")
	return out
}
