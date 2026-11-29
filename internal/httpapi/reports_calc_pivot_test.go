package httpapi

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

func reportCalcDefinition() reporting.Definition {
	d := reportDefinitionHTTP()
	d.Dimensions = []string{"user", "model"}
	d.Metrics = []string{"requests", "cost_usd", "success_rate"}
	d.Calculated = []reporting.CalculatedField{{Key: "calc_cpr", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"}}
	return d
}

func TestReportingHTTPCalculatedValidation(t *testing.T) {
	h := newHarness(t)
	// The builder's live check: field errors in plain words, 200 either way.
	rr := reportingRequest(t, h, h.user, "POST", "/reports/calculated/validate", map[string]any{
		"metrics": []string{"requests", "cost_usd"},
		"calculated": []reporting.CalculatedField{
			{Key: "calc_ok", Label: "Cost per request", Expression: "cost_usd / requests", Unit: "currency"},
			{Key: "calc_bad", Label: "Output share", Expression: "tokens_out / requests", Unit: "ratio"},
			{Key: "calc_syntax", Label: "Broken", Expression: "requests /", Unit: "number"},
		},
	})
	var check struct {
		Valid       bool                       `json:"valid"`
		FieldErrors []reporting.CalcFieldError `json:"field_errors"`
		Columns     []struct {
			Key    string   `json:"key"`
			Inputs []string `json:"inputs"`
			Unit   string   `json:"unit"`
		} `json:"columns"`
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &check) != nil {
		t.Fatalf("validate: %d %s", rr.Code, rr.Body)
	}
	if check.Valid || len(check.FieldErrors) != 2 || check.FieldErrors[0].Index != 1 || check.FieldErrors[0].Field != "expression" ||
		!strings.Contains(check.FieldErrors[0].Message, "not in this report") || check.FieldErrors[1].Index != 2 {
		t.Fatalf("field errors: %s", rr.Body)
	}
	if len(check.Columns) != 1 || check.Columns[0].Key != "calc_ok" || check.Columns[0].Unit != "USD" || strings.Join(check.Columns[0].Inputs, ",") != "cost_usd,requests" {
		t.Fatalf("columns: %s", rr.Body)
	}
	if rr := reportingRequest(t, h, nil, "POST", "/reports/calculated/validate", map[string]any{}); rr.Code != 401 {
		t.Fatalf("anonymous: %d", rr.Code)
	}
	// Saving and running refuse an invalid formula with the same field errors.
	d := reportCalcDefinition()
	d.Calculated[0].Expression = "cost_usd / bogus"
	for _, path := range []string{"/reports", "/reports/runs", "/reports/estimate"} {
		rr := reportingRequest(t, h, h.user, "POST", path, map[string]any{"definition": d})
		var body struct {
			Error struct {
				Code        string                     `json:"code"`
				Message     string                     `json:"message"`
				FieldErrors []reporting.CalcFieldError `json:"field_errors"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		if rr.Code != 400 || body.Error.Code != "invalid_calculated" || len(body.Error.FieldErrors) != 1 || !strings.Contains(body.Error.Message, "Unknown metric \u201cbogus\u201d") {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body)
		}
	}
	// A pivot of a one-grouping report is refused in plain words.
	d = reportCalcDefinition()
	d.Dimensions = []string{"user"}
	d.Pivot = map[string]reporting.PivotSpec{reporting.MainTable: {Rows: "user", Columns: "model", Metric: "requests"}}
	rr = reportingRequest(t, h, h.user, "POST", "/reports", map[string]any{"definition": d})
	if rr.Code != 400 || !strings.Contains(rr.Body.String(), `"code":"invalid_pivot"`) || !strings.Contains(rr.Body.String(), "exactly two") {
		t.Fatalf("pivot: %d %s", rr.Code, rr.Body)
	}
	// A valid definition with calculated columns and a pivot saves.
	d.Dimensions = []string{"user", "model"}
	d.Pivot = map[string]reporting.PivotSpec{reporting.MainTable: {Rows: "model", Columns: "user", Metric: "calc_cpr"}}
	if rr = reportingRequest(t, h, h.user, "POST", "/reports", map[string]any{"definition": d}); rr.Code != 201 {
		t.Fatalf("save: %d %s", rr.Code, rr.Body)
	}
}

// reportPivotFixture completes a paged run grouped by user and model.
func reportPivotFixture(t *testing.T, h *harness) (*store.User, *store.ReportRun) {
	t.Helper()
	ctx := context.Background()
	oi, op, opr := store.ReportInlineRowLimit, store.ReportSectionPageRows, store.ReportPreviewRows
	store.ReportInlineRowLimit, store.ReportSectionPageRows, store.ReportPreviewRows = 10, 4, 3
	t.Cleanup(func() { store.ReportInlineRowLimit, store.ReportSectionPageRows, store.ReportPreviewRows = oi, op, opr })
	owner, _, err := h.store.UpsertUserFromIdentity(ctx, "sub-pivot-"+store.NewID(), store.NewID()+"@example.com", "Owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reportCalcDefinition()
	at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	num := func(v float64) *float64 { return &v }
	res := reporting.Result{Version: 1, Definition: d, GeneratedAt: at, DataCutoff: at, DataAsOf: &at,
		Columns: []reporting.Column{{Key: "user", Label: "User"}, {Key: "model", Label: "Model"}, {Key: "requests", Label: "Requests", Unit: "count"}, {Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"}, {Key: "success_rate", Label: "Success rate", Unit: "ratio"}},
		Totals:  map[string]*float64{"requests": num(0), "cost_usd": num(0), "success_rate": num(0.9)}}
	// 6 users x 14 models (84 rows): 10 model columns + Other.
	for u := 0; u < 6; u++ {
		for m := 0; m < 14; m++ {
			req, cost := float64((u+1)*(m+1)), float64(m)/10
			*res.Totals["requests"] += req
			*res.Totals["cost_usd"] += cost
			res.Rows = append(res.Rows, reporting.Row{Dimensions: map[string]string{"user": fmt.Sprintf("u%d", u), "user_label": fmt.Sprintf("User %d", u), "model": fmt.Sprintf("model-%02d", m)},
				Values: map[string]*float64{"requests": num(req), "cost_usd": num(cost), "success_rate": num(0.9)}})
		}
	}
	reporting.ApplyCalculated(&res)
	v, err := h.store.EnqueueReport(ctx, owner.ID, "", d)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := h.store.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.FinishReportRun(ctx, v.ID, claim.LeaseToken, &res, ""); err != nil {
		t.Fatal(err)
	}
	run, err := h.store.ReportRunByID(ctx, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !run.Result.Paged {
		t.Fatal("fixture should be stored paged")
	}
	return owner, run
}

func TestReportingHTTPPivot(t *testing.T) {
	h := newHarness(t)
	owner, run := reportPivotFixture(t, h)
	base := "/reports/runs/" + run.ID + "/sections/main/pivot"
	type resp struct {
		Pivot      reporting.Pivot     `json:"pivot"`
		Metrics    []map[string]string `json:"metrics"`
		Dimensions []string            `json:"dimensions"`
		HasMore    bool                `json:"has_more"`
	}
	get := func(u *store.User, q string) (int, resp, string) {
		rr := reportingRequest(t, h, u, "GET", base+q, nil)
		var r resp
		_ = json.Unmarshal(rr.Body.Bytes(), &r)
		return rr.Code, r, rr.Body.String()
	}
	code, r, body := get(owner, "")
	if code != 200 {
		t.Fatalf("pivot: %d %s", code, body)
	}
	p := r.Pivot
	// Built from every stored row (the summary holds only a preview).
	if p.Rows.Key != "user" || p.Columns.Key != "model" || p.Metric.Key != "requests" || len(p.Headers) != 11 || !p.Headers[10].Other || p.OtherColumns != 4 || p.RowCount != 6 {
		t.Fatalf("shape: %s", body)
	}
	if p.Body[0].Label != "User 5" || *p.Body[0].Total != 6*105 || *p.GrandTotal != 21*105 {
		t.Fatalf("totals: %s", body)
	}
	// Other column: the four smallest models (1..4 requests per user unit).
	if *p.Body[0].Cells[10] != 6*(1+2+3+4) || *p.ColumnTotals[10] != 21*(1+2+3+4) {
		t.Fatalf("other column: %v %v", *p.Body[0].Cells[10], *p.ColumnTotals[10])
	}
	if strings.Join(r.Dimensions, ",") != "user,model" || len(r.Metrics) != 4 {
		t.Fatalf("choices: %s", body)
	}
	// Swapped axes, a calculated value, row limit.
	code, r, body = get(owner, "?rows=model&cols=user&metric=calc_cpr&limit=5")
	if code != 200 || r.Pivot.Rows.Key != "model" || len(r.Pivot.Body) != 5 || !r.HasMore || r.Pivot.RowCount != 14 || r.Pivot.Metric.Unit != "USD" || !r.Pivot.Totals {
		t.Fatalf("swapped: %d %s", code, body)
	}
	// A rate has no row or column totals; the grand total is the report total.
	code, r, body = get(owner, "?metric=success_rate")
	if code != 200 || r.Pivot.Totals || r.Pivot.Body[0].Total != nil || *r.Pivot.GrandTotal != 0.9 {
		t.Fatalf("rate: %d %s", code, body)
	}
	for q, want := range map[string]int{"?metric=bogus": 400, "?rows=user&cols=user": 400, "?rows=team": 400, "?top=0": 400, "?limit=99999": 400, "?format=docx": 400} {
		if code, _, body := get(owner, q); code != want {
			t.Fatalf("%s: %d %s", q, code, body)
		}
	}
	if rr := reportingRequest(t, h, owner, "GET", "/reports/runs/"+run.ID+"/sections/nope/pivot", nil); rr.Code != 404 {
		t.Fatalf("unknown section: %d", rr.Code)
	}
	// Downloads: CSV with the Total row, and XLSX.
	rr := reportingRequest(t, h, owner, "GET", base+"?metric=requests&format=csv", nil)
	if rr.Code != 200 || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), `attachment; filename="janus-`) {
		t.Fatalf("csv: %d %v", rr.Code, rr.Header())
	}
	lines := strings.SplitN(rr.Body.String(), "\n", 2)
	recs, err := csv.NewReader(bytes.NewReader([]byte(lines[1]))).ReadAll()
	if err != nil || len(recs) != 8 || recs[0][0] != "User \u2193 / Model \u2192" || recs[0][1] != "model-13" || recs[7][0] != "Total" || recs[7][12] != "2205" {
		t.Fatalf("csv body: %v %q", err, recs)
	}
	if rr = reportingRequest(t, h, owner, "GET", base+"?format=xlsx", nil); rr.Code != 200 || !bytes.HasPrefix(rr.Body.Bytes(), []byte("PK")) {
		t.Fatalf("xlsx: %d", rr.Code)
	}
	// Same access as the sections endpoint.
	if code, _, _ := get(h.user, ""); code != 200 {
		t.Fatalf("admin: %d", code)
	}
	other, _, _ := h.store.UpsertUserFromIdentity(context.Background(), "sub-pivot-other", "pivot-other@example.com", "Other", false, false)
	if code, _, _ := get(other, ""); code != 403 {
		t.Fatalf("other user: %d", code)
	}
	if code, _, _ := get(nil, ""); code != 401 {
		t.Fatalf("anonymous: %d", code)
	}
	// One-grouping tables are refused with the table's groupings.
	if rr := reportingRequest(t, h, owner, "GET", "/reports/runs/"+run.ID+"/sections/main/pivot?rows=user&cols=user", nil); !strings.Contains(rr.Body.String(), `"dimensions":["user","model"]`) {
		t.Fatalf("refusal: %s", rr.Body)
	}
}
