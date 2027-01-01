package reporting

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// workbookText is every part of an XLSX export; each must be well-formed XML.
func workbookText(t *testing.T, r Result) string {
	t.Helper()
	var b bytes.Buffer
	if err := Export(&b, r, "xlsx"); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	all := ""
	for _, f := range z.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		dec := xml.NewDecoder(bytes.NewReader(raw))
		for {
			if _, err := dec.Token(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", f.Name, err)
			}
		}
		all += string(raw)
	}
	return all
}

func guideResult() Result {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	through, one := day(2026, 2, 1), 1.0
	return Result{Version: 1, Definition: Definition{Version: 1, Name: "R", Timezone: "UTC", Compare: true}, Start: day(2026, 1, 1), End: day(2026, 2, 1),
		GeneratedAt: day(2026, 12, 29), DataCutoff: day(2026, 12, 29), DataAsOf: &through,
		Columns: []Column{{Key: "model", Label: "model"}, {Key: "requests", Label: "Requests", Unit: "count"}},
		Rows:    []Row{{Dimensions: map[string]string{"model": "plain"}, Values: map[string]*float64{"requests": &one}}}}
}

// Files say which period the comparison really covers.
func TestExportGuideNamesTheComparisonPeriod(t *testing.T) {
	r := guideResult()
	r.Comparison = &Comparison{CompareTo: CompareToLastYear, Start: r.Start.AddDate(-1, 0, 0), End: r.End.AddDate(-1, 0, 0)}
	if s := workbookText(t, r); strings.Contains(s, "immediately before") || !strings.Contains(s, "Prior-period values cover Jan 1 – Jan 31, 2025.") {
		t.Error("compared with last year, the workbook does not say so")
	}
	r.Comparison.CompareTo = CompareToPrevious
	if s := workbookText(t, r); !strings.Contains(s, "immediately before this period") {
		t.Error("the previous period is no longer described")
	}
}

// Every file of one run states the same "Data through".
func TestExportsAgreeOnDataThrough(t *testing.T) {
	r := guideResult()
	if s := workbookText(t, r); !strings.Contains(s, "Feb 1, 2026 00:00 UTC") {
		t.Error("the workbook does not say the data runs through the period's end")
	}
	if got := DataThroughLine(r); got != "# Data through 2026-02-01T00:00:00Z" {
		t.Error(got)
	}
	pdf := exportText(t, r, "pdf")
	if !strings.Contains(pdf, "Data through Feb 1, 2026") || strings.Contains(pdf, "Data through Dec 29, 2026") {
		t.Error("the PDF states another time")
	}
}

// Characters a workbook cannot hold are replaced, not refused.
func TestWorkbookReplacesControlCharacters(t *testing.T) {
	r := guideResult()
	r.Rows[0].Dimensions["model"] = "bad\x01\x1f\uffffname"
	if s := workbookText(t, r); !strings.Contains(s, "bad\uFFFD\uFFFD\uFFFDname") {
		t.Error("the name is not in the workbook")
	}
}
