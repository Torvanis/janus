package reporting

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"io"
	"strings"
	"testing"
	"time"
)

func namedFixture() Result {
	r := fixture()
	r.Definition.Name = "Demo — Executive overview"
	r.Columns = []Column{{Key: "team", Label: "team", Unit: ""}, {Key: "team_label", Label: "team name (current)", Unit: ""}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "tokens_out", Label: "Output tokens", Unit: "tokens"}, {Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}, {Key: "success_rate", Label: "Success rate", Unit: "ratio"}}
	r.Rows = []Row{{Dimensions: map[string]string{"team": "0b6f1c9e-opaque", "team_label": "Platform"}, Values: map[string]*float64{"requests": ptr(1500), "tokens_out": ptr(2637931), "cost_usd": ptr(278.650296), "success_rate": ptr(.975)}}}
	r.Sections = []Section{{ID: "cost_coverage", Title: "Recorded cost confidence", Columns: []Column{{Key: "priced_requests", Label: "priced requests", Unit: "count"}}, Rows: []Row{{Values: map[string]*float64{"priced_requests": ptr(5)}}}}}
	return r
}

func TestCSVReaderTable(t *testing.T) {
	var b bytes.Buffer
	if err := Export(&b, namedFixture(), "csv"); err != nil {
		t.Fatal(err)
	}
	records, err := csv.NewReader(&b).ReadAll() // strict: all rows same width
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"Team", "Requests", "Output tokens", "Recorded cost (USD)", "Success rate (%)"}, {"Platform", "1500", "2637931", "278.650296", "97.5"}}
	if len(records) != 2 || strings.Join(records[0], "|") != strings.Join(want[0], "|") || strings.Join(records[1], "|") != strings.Join(want[1], "|") {
		t.Fatalf("got %q", records)
	}
	if strings.Contains(b.String(), "0b6f1c9e") {
		t.Fatal("opaque identity in CSV")
	}
}

func TestXLSXReaderWorkbook(t *testing.T) {
	text := exportText(t, namedFixture(), "xlsx")
	for _, want := range []string{"Platform", "Team", "Output tokens", "Recorded cost (USD)", "Success rate", "Priced requests", "Recorded cost confidence", "Headline totals", "Prior period"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q", want)
		}
	}
	for _, bad := range []string{"0b6f1c9e", "(USD) (USD)", "team name (current)", "cost_usd", "Output tokens (tokens)"} {
		if strings.Contains(text, bad) {
			t.Fatalf("workbook shows %q", bad)
		}
	}
}

func TestSummaryUSD(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "$0.00"},
		{.0000042, "<$0.01"},
		{.0099999, "<$0.01"},
		{.01, "$0.01"},
		{-.0000042, "-<$0.01"},
		{-1.5, "-$1.50"},
		{1234567.891, "$1,234,567.89"},
	}
	for _, c := range cases {
		if got := summaryUSD(c.in); got != c.want {
			t.Errorf("summaryUSD(%v) = %q, want %q", c.in, got, c.want)
		}
	}
	// PDFs and delivery summaries go through formatValue.
	if got := formatValue(ptr(.0000042), "usd"); got != "<$0.01" {
		t.Errorf("formatValue sub-cent = %q", got)
	}
}

func TestPresentationFormatting(t *testing.T) {
	cases := map[string]string{
		formatValue(ptr(3909.0827), "USD"):  "$3,909.08",
		formatValue(ptr(-1234.5), "USD"):    "-$1,234.50",
		formatValue(ptr(.0042), "USD"):      "<$0.01",
		formatValue(ptr(2637931), "tokens"): "2,637,931",
		formatValue(ptr(.975), "ratio"):     "97.5%",
		formatValue(nil, "USD"):             "Unavailable",
		compactValue(ptr(2637931), "count"): "2.6M",
		headerWithUnit(Column{Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}, false):          "Recorded cost (USD)",
		headerWithUnit(Column{Key: "tokens_out", Label: "Output tokens", Unit: "tokens"}, false):           "Output tokens",
		headerWithUnit(Column{Key: "x", Label: "disabled cost requests", Unit: "count"}, false):            "Disabled cost requests",
		headerWithUnit(Column{Key: "team_label", Label: "team name (current)", Unit: ""}, false):           "Team",
		headerWithUnit(Column{Key: "latency_p95_ms", Label: "95th-percentile latency", Unit: "ms"}, false): "95th-percentile latency (ms)",
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
	text, dir := changeSummary(ptr(3909.08), ptr(1952.65), "USD")
	if dir != 1 || !strings.HasPrefix(text, "+100.2% vs prior") {
		t.Fatalf("change %q %d", text, dir)
	}
}

func TestDownloadName(t *testing.T) {
	r := namedFixture()
	r.GeneratedAt = time.Date(2026, 9, 20, 2, 0, 0, 0, time.UTC)
	if got := DownloadName(r, "pdf"); got != "janus-demo-executive-overview-2026-09-20.pdf" {
		t.Fatal(got)
	}
	r.Definition.Name = "Équipe / 模型"
	if got := DownloadName(r, "xlsx"); got != "janus-quipe-2026-09-20.xlsx" {
		t.Fatal(got)
	}
	r.Definition.Name = "模型"
	if got := DownloadName(r, "csv"); got != "janus-report-2026-09-20.csv" {
		t.Fatal(got)
	}
}

func TestReaderNoticesMergePriorPeriodDuplicates(t *testing.T) {
	r := fixture()
	r.Warnings = []string{"A.", "Previous period: A.", "B."}
	r.ComparisonWarnings = []string{"Previous period: A.", "Previous period: C."}
	got := strings.Join(readerNotices(r), "|")
	if got != "A. (Applies to this and the prior period.)|B.|Prior period: C." {
		t.Fatal(got)
	}
}

// TestPercentNeverRoundsUpToHundred: availability-style percentages keep two
// decimals near 100 and read 100% only when exactly 100, in the PDF/XLSX
// text formatter, the workbook and the CSV.
func TestPercentNeverRoundsUpToHundred(t *testing.T) {
	cases := []struct {
		got, want string
	}{
		{formatValue(ptr(.9995), "ratio"), "99.95%"},
		{formatValue(ptr(.99999), "ratio"), "99.99%"},
		{formatValue(ptr(.9999999), "ratio"), "99.99%"},
		{formatValue(ptr(1), "ratio"), "100%"},
		{formatValue(ptr(1.00001), "ratio"), "100.01%"},
		{formatValue(ptr(.995), "ratio"), "99.5%"},
		{formatValue(ptr(.9994), "ratio"), "99.94%"},
		{formatValue(ptr(.975), "ratio"), "97.5%"},
		{formatValue(ptr(.5), "ratio"), "50%"},
		{formatValue(ptr(0), "ratio"), "0%"},
		{formatValue(ptr(99.95), "percent"), "99.95%"},
		{formatValue(ptr(100), "percent"), "100%"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("got %q want %q", c.got, c.want)
		}
	}
	// The CSV writes the percentage itself (no float noise, never rounded).
	text := exportText(t, Result{Version: 1, Definition: GetCatalog().Templates[0], Columns: []Column{{Key: "upstream", Label: "Provider", Unit: ""}, {Key: "availability", Label: "Availability", Unit: "ratio"}},
		Rows: []Row{{Dimensions: map[string]string{"upstream": "steady-provider"}, Values: map[string]*float64{"availability": ptr(.9995)}}}}, "csv")
	if !strings.Contains(text, "steady-provider|99.95") {
		t.Fatalf("csv = %q", text)
	}
	// The workbook keeps the exact fraction; its percent format shows up to
	// two decimals, so 99.95% does not display as 100.0%.
	var b bytes.Buffer
	if err := Export(&b, Result{Version: 1, Definition: GetCatalog().Templates[0]}, "xlsx"); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil {
		t.Fatal(err)
	}
	styles := ""
	for _, f := range z.File {
		if f.Name == "xl/styles.xml" {
			rc, _ := f.Open()
			data, _ := io.ReadAll(rc)
			rc.Close()
			styles = string(data)
		}
	}
	if !strings.Contains(styles, `<numFmt numFmtId="166" formatCode="0.0#%"/>`) {
		t.Fatal("the workbook percent format is not 0.0#%")
	}
}
