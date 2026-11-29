//go:build !fips

package reporting

import (
	"strings"
)

// invoice draws a chargeback report as an invoice-style statement: a header
// with who it is for and the period, the line items grouped by allocation
// with subtotals, the totals and the notes. It returns the section ids it
// drew (nil when r is not a chargeback statement), so the caller does not
// repeat them. Everything comes from the frozen result.
func (d *reportPDF) invoice(r Result) map[string]bool {
	if r.Definition.Template != "chargeback" {
		return nil
	}
	var table, summary *Section
	for i := range r.Sections {
		switch r.Sections[i].ID {
		case SectionChargeback:
			table = &r.Sections[i]
		case SectionChargebackSummary:
			summary = &r.Sections[i]
		}
	}
	if table == nil {
		return nil
	}
	p := d.p
	loc := reportLocation(r)
	alloc, line := ChargebackAllocateBy(r.Definition), ChargebackLineItems(r.Definition)
	d.paragraphc("CHARGEBACK STATEMENT", 8, pdfAccent, true)
	d.headingSized(r.Definition.Name, 20)

	// Header: bill-to on the left, statement facts on the right.
	billTo := scopeText(r.Definition)
	if r.Definition.Finance != nil && strings.TrimSpace(r.Definition.Finance.BillTo) != "" {
		billTo = strings.TrimSpace(r.Definition.Finance.BillTo)
	}
	facts := [][2]string{{"Period", periodText(r)}, {"Timezone", zoneText(r)}}
	if !r.GeneratedAt.IsZero() {
		facts = append(facts, [2]string{"Issued", r.GeneratedAt.In(loc).Format("Jan 2, 2006")})
	}
	if !r.DataThrough().IsZero() {
		facts = append(facts, [2]string{"Data through", r.DataThrough().In(loc).Format("Jan 2, 2006 15:04 MST")})
	}
	facts = append(facts, [2]string{"Allocated by", label(alloc)})
	h := 8 + float64(len(facts))*5
	d.room(h + 6)
	y := p.GetY() + 1
	half := d.width() / 2
	d.fill(rgb{247, 248, 252})
	d.draw(pdfLine)
	p.SetLineWidth(.2)
	p.RoundedRect(16, y, d.width(), h, 2, "1234", "DF")
	d.atc(20, y+2.5, half-8, 4, "Bill to", 8, false, pdfMuted, "L")
	p.SetFont("Go", "B", 11)
	by := y + 7
	for _, l := range p.SplitText(d.text(billTo), half-8) {
		if by > y+h-4 {
			break
		}
		d.atc(20, by, half-8, 5, l, 11, true, pdfInk, "L")
		by += 5
	}
	for i, f := range facts {
		fy := y + 2.5 + float64(i)*5
		d.atc(16+half, fy, 28, 4.5, f[0], 8, false, pdfMuted, "L")
		p.SetFont("Go", "", 8.5)
		d.atc(16+half+28, fy, half-32, 4.5, d.fit(f[1], half-32), 8.5, false, pdfInk, "L")
	}
	p.SetY(y + h + 6)

	// Line items.
	d.headingSized("Line items", 13)
	widths := []float64{d.width() * .52, d.width() * .14, d.width() * .16, d.width() * .18}
	header := []string{"Description", "Requests", "Tokens", "Amount"}
	d.aligns = []string{"L", "R", "R", "R"}
	d.cells(header, widths, 8.5, true, 0)
	name := func(row Row, key string) string {
		if v := row.Dimensions[key+"_label"]; v != "" && v != "(unknown)" && !strings.HasPrefix(v, "Unknown/deleted: ") {
			return v
		}
		v := row.Dimensions[key]
		if v == "" || v == "(unknown)" {
			return "Not recorded"
		}
		return v
	}
	tokens := func(row Row) *float64 {
		a, b := row.Values["tokens_in"], row.Values["tokens_out"]
		if a == nil || b == nil {
			return nil
		}
		t := *a + *b
		return &t
	}
	what := label(alloc)
	index := 0
	group := ""
	for _, row := range table.Rows {
		kind := row.Dimensions["line_type"]
		desc := ""
		bold := false
		switch kind {
		case LineItem:
			if g := row.Dimensions[alloc]; g != group {
				group = g
				d.marked = []bool{true, false, false, false}
				d.rowFragments([]string{what + ": " + name(row, alloc), "", "", ""}, widths, 8.5, index, func() { d.cells(header, widths, 8.5, true, 0) }, "Line items")
				index++
			}
			desc = "    " + name(row, line)
		case LineSubtotal:
			if line == "" {
				desc = what + ": " + name(row, alloc)
			} else {
				desc = "Subtotal · " + name(row, alloc)
				bold = true
			}
			group = ""
		case LineUnallocated:
			desc = "Unallocated (no " + strings.ToLower(what) + " recorded)"
		case LineTotal:
			desc, bold = "Total", true
		default:
			continue
		}
		d.marked = []bool{bold, bold, bold, bold}
		d.rowFragments([]string{desc, pdfNumber(row.Values["requests"], "count"), pdfNumber(tokens(row), "tokens"), pdfNumber(row.Values["cost_usd"], "USD")}, widths, 8.5, index, func() { d.cells(header, widths, 8.5, true, 0) }, "Line items")
		index++
	}
	d.marked = nil
	d.aligns = nil
	p.SetY(p.GetY() + 4)

	// Totals.
	if summary != nil && len(summary.Rows) == 1 {
		v := summary.Rows[0].Values
		lines := [][2]string{{"Total spend", pdfNumber(v["total_cost_usd"], "USD")}, {"Allocated", pdfNumber(v["allocated_cost_usd"], "USD")}, {"Unallocated", pdfNumber(v["unallocated_cost_usd"], "USD")}}
		d.room(8 + float64(len(lines))*6)
		x := 16 + d.width()*.5
		w := d.width() * .5
		for i, l := range lines {
			ly := p.GetY()
			bold := i == 0
			d.atc(x, ly, w*.55, 6, l[0], 9.5, bold, pdfInk, "L")
			d.atc(x+w*.55, ly, w*.45, 6, l[1], 9.5, bold, pdfInk, "R")
			p.SetY(ly + 6)
		}
		d.draw(pdfAccent)
		p.SetLineWidth(.4)
		p.Line(x, p.GetY()+1, 16+d.width(), p.GetY()+1)
		p.SetY(p.GetY() + 6)
	}

	// Notes: the statement note, the table's notes and the reader caveats.
	notes := []string{}
	if r.Definition.Finance != nil && strings.TrimSpace(r.Definition.Finance.Note) != "" {
		notes = append(notes, strings.TrimSpace(r.Definition.Finance.Note))
	}
	notes = append(notes, table.Notes...)
	if summary != nil {
		notes = append(notes, summary.Notes...)
	}
	d.headingSized("Notes", 13)
	for _, n := range notes {
		d.paragraph(n, 8.5)
	}
	d.notices(readerNotices(r))
	return map[string]bool{SectionChargeback: true, SectionChargebackSummary: true}
}

func zoneText(r Result) string {
	if r.Definition.Timezone == "" {
		return "UTC"
	}
	return r.Definition.Timezone
}
