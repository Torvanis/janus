package reporting

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// streamFixtures are varied results: labels, dates, notes, an empty table,
// a fact section, a comparison, duplicate section ids and no main table.
func streamFixtures() map[string]Result {
	base := fixture()
	rich := fixture()
	at := time.Date(2026, 3, 10, 10, 30, 0, 0, time.UTC)
	rich.DataAsOf = &at
	rich.Columns = []Column{{Key: "day", Label: "Day", Unit: ""}, {Key: "user", Label: "User", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "cost_usd", Label: "Cost", Unit: "USD"}, {Key: "success_rate", Label: "Success", Unit: "ratio"}}
	rich.Rows = nil
	for i := 0; i < 37; i++ {
		rich.Rows = append(rich.Rows, Row{Dimensions: map[string]string{"day": fmt.Sprintf("2026-02-%02d", i%28+1), "user": fmt.Sprintf("u%d", i), "user_label": strings.Repeat("Name ", i%12)},
			Values: map[string]*float64{"requests": ptr(float64(i * 7)), "cost_usd": ptr(float64(i) / 3), "success_rate": ptr(0.5)}})
	}
	rich.Sections = append(rich.Sections,
		Section{ID: "cost_coverage", Title: "Cost", Columns: []Column{{Key: "priced_requests", Label: "Priced", Unit: "count"}}, Rows: []Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"priced_requests": ptr(3)}}}, Notes: []string{"fact"}},
		Section{ID: "comparison", Columns: []Column{{Key: "requests_relative_change", Label: "Change", Unit: "ratio"}}, Rows: []Row{{Dimensions: map[string]string{}, Values: map[string]*float64{"requests_relative_change": ptr(0.25), "requests_outlier": ptr(0)}}}},
		Section{ID: "executive_users", Title: "Users", Columns: []Column{{Key: "user", Label: "User", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}}, Rows: []Row{}, Notes: []string{"No matching recorded requests in this interval."}},
		Section{ID: "usage", Title: "Usage again", Columns: []Column{{Key: "model", Label: "Model", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}}, Rows: []Row{{Dimensions: map[string]string{"model": "m", "extra": "x"}, Values: map[string]*float64{"requests": ptr(1.5), "tokens_in": ptr(4)}}}},
	)
	noMain := fixture()
	noMain.Columns, noMain.Rows = nil, nil
	return map[string]Result{"base": base, "rich": rich, "no-main": noMain}
}

// pagedView is what results v2 stores for r: a preview of each table.
func pagedView(r Result, preview int) Result {
	out := r
	out.Paged = true
	out.RowCount = len(r.Rows)
	out.Sections = append([]Section(nil), r.Sections...)
	if len(out.Rows) > preview {
		out.Rows = out.Rows[:preview]
	}
	for i := range out.Sections {
		out.Sections[i].RowCount = len(r.Sections[i].Rows)
		if len(out.Sections[i].Rows) > preview {
			out.Sections[i].Rows = out.Sections[i].Rows[:preview]
			out.Sections[i].Paged = true
		}
	}
	return out
}

func TestExportArtifactMatchesExport(t *testing.T) {
	for name, full := range streamFixtures() {
		for _, mode := range []string{"inline", "paged"} {
			summary, src := full, InlineRows(full)
			if mode == "paged" {
				summary = pagedView(full, 2)
			}
			label := name + "/" + mode
			// XLSX: byte-identical to the in-memory exporter over all rows.
			var want, got bytes.Buffer
			if err := Export(&want, full, "xlsx"); err != nil {
				t.Fatal(err)
			}
			if err := ExportArtifact(&got, summary, src, "xlsx"); err != nil {
				t.Fatal(label, err)
			}
			if !bytes.Equal(want.Bytes(), got.Bytes()) {
				t.Fatalf("%s: streamed XLSX differs from Export", label)
			}
			// CSV: a "Data through" comment line, then Export's CSV.
			want.Reset()
			got.Reset()
			_ = Export(&want, full, "csv")
			if err := ExportArtifact(&got, summary, src, "csv"); err != nil {
				t.Fatal(label, err)
			}
			first, rest, _ := strings.Cut(got.String(), "\n")
			if first != "# Data through "+full.DataThrough().UTC().Format(time.RFC3339) || rest != want.String() {
				t.Fatalf("%s: CSV\n%s\nwant\n%s", label, got.String(), want.String())
			}
			// JSON: the full result plus data_through.
			got.Reset()
			if err := ExportArtifact(&got, summary, src, "json"); err != nil {
				t.Fatal(label, err)
			}
			var head struct {
				DataThrough string `json:"data_through"`
			}
			var back Result
			if err := json.Unmarshal(got.Bytes(), &head); err != nil || head.DataThrough == "" {
				t.Fatalf("%s: data_through %v %q", label, err, got.String())
			}
			if err := json.Unmarshal(got.Bytes(), &back); err != nil {
				t.Fatal(err)
			}
			expect := full
			if mode == "paged" {
				expect.RowCount = len(full.Rows)
				expect.Sections = append([]Section(nil), full.Sections...)
				for i := range expect.Sections {
					expect.Sections[i].RowCount = len(full.Sections[i].Rows)
				}
			}
			a, _ := json.Marshal(expect)
			b, _ := json.Marshal(back)
			if !bytes.Equal(a, b) {
				t.Fatalf("%s: JSON differs\n%s\n%s", label, a, b)
			}
			if PDFAvailable {
				got.Reset()
				if err := ExportArtifact(&got, summary, src, "pdf"); err != nil || !bytes.HasPrefix(got.Bytes(), []byte("%PDF")) {
					t.Fatalf("%s: pdf %v", label, err)
				}
			}
		}
	}
}

// TestExportArtifactCSVParsesBackToRows: every row of the table, in order,
// read back with a comment-aware CSV reader.
func TestExportArtifactCSVParsesBackToRows(t *testing.T) {
	r := streamFixtures()["rich"]
	var b bytes.Buffer
	if err := ExportArtifact(&b, pagedView(r, 3), InlineRows(r), "csv"); err != nil {
		t.Fatal(err)
	}
	rd := csv.NewReader(bufio.NewReader(&b))
	rd.Comment = '#'
	recs, err := rd.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != len(r.Rows)+1 || strings.Join(recs[0], "|") != "Day|Requests|Cost (USD)|Success (%)|User label" {
		t.Fatalf("records %d header %v", len(recs), recs[0])
	}
	for i, row := range r.Rows {
		want := []string{row.Dimensions["day"], value(row.Values["requests"]), value(row.Values["cost_usd"]), "50", safeCSV(row.Dimensions["user_label"])}
		if !reflect.DeepEqual(recs[i+1], want) {
			t.Fatalf("row %d: %q want %q", i, recs[i+1], want)
		}
	}
}

func TestExportArtifactRejectsBadRows(t *testing.T) {
	r := fixture()
	bad := r
	nan := 0.0
	nan = nan / nan
	bad.Rows = []Row{{Dimensions: map[string]string{"user": "x"}, Values: map[string]*float64{"requests": &nan}}}
	for _, f := range []string{"csv", "xlsx", "json"} {
		if ExportArtifact(&bytes.Buffer{}, r, InlineRows(bad), f) == nil {
			t.Fatalf("%s accepted NaN", f)
		}
	}
	amb := r
	amb.Rows = []Row{{Dimensions: map[string]string{"requests": "x"}, Values: map[string]*float64{"requests": ptr(1)}}}
	if ExportArtifact(&bytes.Buffer{}, r, InlineRows(amb), "csv") == nil {
		t.Fatal("ambiguous key accepted")
	}
	if ExportArtifact(&bytes.Buffer{}, r, InlineRows(r), "doc") == nil {
		t.Fatal("unknown format")
	}
	if !reflect.DeepEqual(r, fixture()) {
		t.Fatal("result mutated")
	}
}
