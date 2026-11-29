package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// The run JSON carries the queue v2 progress model: progress, phase, lane,
// rows_scanned, eta_seconds (null while estimating), eta_start_seconds and
// data_as_of, on detail and list responses alike.
func TestReportingHTTPRunProgressFields(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	run, err := h.store.EnqueueReport(ctx, h.user.ID, "", reportDefinitionHTTP())
	if err != nil {
		t.Fatal(err)
	}
	queued := reportingRequest(t, h, h.user, "GET", "/reports/runs/"+run.ID, nil)
	for _, want := range []string{`"phase":"queued"`, `"lane":"interactive"`, `"queue_position":1`, `"eta_start_seconds":null`, `"eta_seconds":null`, `"progress":{"done":0,"total":0,"percent":0`, `"rows_scanned":0`, `"data_as_of":null`} {
		if !strings.Contains(queued.Body.String(), want) {
			t.Fatalf("queued run lacks %s: %s", want, queued.Body.String())
		}
	}
	claimed, err := h.store.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	chunks := []store.ReportChunk{
		{Seq: 0, Period: "current", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour), EstimatedRows: 300},
		{Seq: 1, Period: "current", Start: now.Add(-time.Hour), End: now, EstimatedRows: 100},
	}
	if err := h.store.SaveReportRunPlan(ctx, claimed.ID, claimed.LeaseToken, time.Minute, chunks, store.ReportPlanInfo{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.StartReportChunk(ctx, claimed.ID, claimed.LeaseToken, 0, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CompleteReportChunk(ctx, claimed.ID, claimed.LeaseToken, 0, json.RawMessage(`{}`), 280, time.Second, time.Minute); err != nil {
		t.Fatal(err)
	}
	rr := reportingRequest(t, h, h.user, "GET", "/reports/runs/"+run.ID, nil)
	var body struct {
		Run map[string]any `json:"run"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	p, _ := body.Run["progress"].(map[string]any)
	if rr.Code != 200 || body.Run["phase"] != "scanning" || p["done"] != float64(300) || p["total"] != float64(400) || p["percent"] != float64(75) || p["chunks_done"] != float64(1) || body.Run["rows_scanned"] != float64(280) || body.Run["eta_seconds"] != nil || body.Run["queue_position"] != nil {
		t.Fatalf("running run: %d %s", rr.Code, rr.Body.String())
	}
	list := reportingRequest(t, h, h.user, "GET", "/reports/runs", nil)
	if !strings.Contains(list.Body.String(), `"percent":75`) {
		t.Fatalf("list lacks progress: %s", list.Body.String())
	}
}
