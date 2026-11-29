package reporting

import "strconv"

// Table is one grouped table of a result: the primary table (ID MainTable)
// or a section. Key addresses it in section paging and exports; it is the
// section id, with "~2", "~3"… appended to repeated ids.
type Table struct {
	Key      string
	Title    string
	Columns  []Column
	Rows     []Row
	Notes    []string
	RowCount int
	Paged    bool
	TopN     *TopNInfo
	// Section is the index in Result.Sections (-1: primary table).
	Section int
}

// FullRowCount is the table's complete row count (RowCount when the result
// was saved by results v2, else the rows present).
func (t Table) FullRowCount() int {
	if t.RowCount > len(t.Rows) {
		return t.RowCount
	}
	return len(t.Rows)
}

// Tables lists the primary table first, then every section in order.
func (r Result) Tables() []Table {
	out := []Table{{Key: MainTable, Title: "Data", Columns: r.Columns, Rows: r.Rows, RowCount: r.RowCount, Paged: r.Paged && r.RowCount > len(r.Rows), TopN: r.RowsTopN, Section: -1}}
	seen := map[string]int{MainTable: 1}
	for i, s := range r.Sections {
		key := s.ID
		seen[key]++
		if n := seen[key]; n > 1 {
			key += "~" + strconv.Itoa(n)
		}
		out = append(out, Table{Key: key, Title: s.Title, Columns: s.Columns, Rows: s.Rows, Notes: s.Notes, RowCount: s.RowCount, Paged: s.Paged, TopN: s.TopN, Section: i})
	}
	return out
}

// Table returns the table with key.
func (r Result) Table(key string) (Table, bool) {
	for _, t := range r.Tables() {
		if t.Key == key {
			return t, true
		}
	}
	return Table{}, false
}
