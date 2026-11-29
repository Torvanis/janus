package reportdelivery

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

func sampleResult(rows int) reporting.Result {
	d := reporting.GetCatalog().Templates[0]
	d.Name = "Weekly spend"
	n := 1234.0
	start := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	r := reporting.Result{Version: 1, Definition: d, Start: start, End: start.AddDate(0, 0, 7), DataCutoff: start.AddDate(0, 0, 7),
		Columns: []reporting.Column{{Key: "model", Label: "Model"}, {Key: "requests", Label: "Requests", Unit: "count"}},
		Totals:  map[string]*float64{"requests": &n}}
	for i := 0; i < rows; i++ {
		r.Rows = append(r.Rows, reporting.Row{Dimensions: map[string]string{"model": strings.Repeat("model-name-", 8) + string(rune('a'+i%26))}, Values: map[string]*float64{"requests": &n}})
	}
	return r
}

func TestExportLimitedLinksInsteadOfAttachingLargeFiles(t *testing.T) {
	small, err := exportLimited(sampleResult(3), "csv", 1<<20)
	if err != nil || small == nil || len(small.Data) == 0 || small.ContentType == "" {
		t.Fatalf("small file %+v %v", small, err)
	}
	if _, err := exportLimited(sampleResult(20000), "csv", 1<<20); !errors.Is(err, errTooLarge) {
		t.Fatalf("large file not refused: %v", err)
	}
}

func TestPayloadShapes(t *testing.T) {
	sum := reporting.Summarize(sampleResult(1), 4)
	if sum.Name != "Weekly spend" || sum.Period != "Nov 16 – Nov 22, 2026" || len(sum.Totals) != 1 || sum.Totals[0].Value != "1,234" || sum.DataThrough != "Nov 23, 2026 00:00 UTC" {
		t.Fatalf("summary %+v", sum)
	}
	teams := Payload(store.ReportWebhookTeams, sum, "https://j/reports?run=1", "1", false).(map[string]any)
	if teams["@type"] != "MessageCard" || teams["title"] != "Weekly spend" {
		t.Fatalf("teams %+v", teams)
	}
	js := Payload(store.ReportWebhookJSON, sum, "https://j/reports?run=1", "1", true).(map[string]any)
	if js["event"] != "report.test" || js["link"] != "https://j/reports?run=1" || js["data_through"] != sum.DataThrough {
		t.Fatalf("json %+v", js)
	}
}

func TestBuildEmailHeadersCannotBeInjected(t *testing.T) {
	msg := string(BuildEmail("reports@x.test", "a@x.test", "Spend\r\nBcc: evil@x.test", "body", &Attachment{Name: "r.csv", ContentType: "text/csv", Data: []byte("a,b")}))
	if strings.Contains(msg, "\r\nBcc:") {
		t.Fatalf("header injection:\n%s", msg)
	}
	if !strings.Contains(msg, "multipart/mixed") || !strings.Contains(msg, "filename=\"r.csv\"") {
		t.Fatalf("attachment part missing:\n%s", msg)
	}
}
