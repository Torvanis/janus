package httpapi

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

type reportRunsPage struct {
	Runs       []map[string]any `json:"runs"`
	NextCursor *string          `json:"next_cursor"`
	HasMore    bool             `json:"has_more"`
}

type reportErrorBody struct {
	Error struct {
		Code         string                `json:"code"`
		Message      string                `json:"message"`
		Cause        string                `json:"cause"`
		SuggestedFix string                `json:"suggested_fix"`
		Estimate     *store.ReportEstimate `json:"estimate"`
	} `json:"error"`
}

func TestReportingHTTPRunsListPagingAndOwner(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	member, _, err := h.store.UpsertUserFromIdentity(ctx, "runs-member", "member@example.test", "Member", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reportDefinitionHTTP()
	for i := 0; i < 3; i++ {
		if _, err := h.store.EnqueueReport(ctx, member.ID, "", d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.EnqueueReport(ctx, h.user.ID, "", d); err != nil {
		t.Fatal(err)
	}
	get := func(u *store.User, path string) (int, reportRunsPage, string) {
		rr := reportingRequest(t, h, u, "GET", path, nil)
		var p reportRunsPage
		_ = json.Unmarshal(rr.Body.Bytes(), &p)
		return rr.Code, p, rr.Body.String()
	}
	code, page, body := get(member, "/reports/runs?limit=2")
	if code != 200 || len(page.Runs) != 2 || !page.HasMore || page.NextCursor == nil {
		t.Fatalf("first page: %d %s", code, body)
	}
	for _, want := range []string{`"started_at":null`, `"completed_at":null`, `"phase":"queued"`, `"queue_position":`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s in %s", want, body)
		}
	}
	if strings.Contains(body, "0001-01-01") {
		t.Fatal("zero time in run list")
	}
	code, page2, body := get(member, "/reports/runs?limit=2&cursor="+*page.NextCursor)
	if code != 200 || len(page2.Runs) != 1 || page2.HasMore || page2.NextCursor != nil {
		t.Fatalf("second page: %d %s", code, body)
	}
	// An administrator sees only their own runs by default, everyone's on request.
	if _, p, _ := get(h.user, "/reports/runs"); len(p.Runs) != 1 {
		t.Fatalf("admin default: %d runs", len(p.Runs))
	}
	if _, p, _ := get(h.user, "/reports/runs?all=true"); len(p.Runs) != 4 {
		t.Fatalf("admin all: %d runs", len(p.Runs))
	}
	if _, p, _ := get(h.user, "/reports/runs?owner_user_id="+member.ID); len(p.Runs) != 3 {
		t.Fatalf("admin owner filter: %d runs", len(p.Runs))
	}
	if code, _, _ := get(member, "/reports/runs?all=true"); code != 403 {
		t.Fatalf("member all=true: %d", code)
	}
	if code, _, _ := get(member, "/reports/runs?owner_user_id="+h.user.ID); code != 403 {
		t.Fatalf("member owner filter: %d", code)
	}
	if code, _, _ := get(member, "/reports/runs?cursor=bogus"); code != 400 {
		t.Fatalf("bad cursor: %d", code)
	}
	if code, p, _ := get(member, "/reports/runs?status=active"); code != 200 || len(p.Runs) != 3 {
		t.Fatalf("active filter: %d %d", code, len(p.Runs))
	}
	if code, _, _ := get(member, "/reports/runs?status=bogus"); code != 400 {
		t.Fatalf("bad status: %d", code)
	}
}

func TestReportingHTTPRetryRefusesDeterministicFailures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	d := reportDefinitionHTTP()
	fail := func(code string) string {
		r, err := h.store.EnqueueReport(ctx, h.user.ID, "", d)
		if err != nil {
			t.Fatal(err)
		}
		c, err := h.store.ClaimReportRun(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.FailReportRun(ctx, r.ID, c.LeaseToken, store.ReportFailure{Code: code}); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	tooLarge := fail(store.ReportCauseTooLarge)
	rr := reportingRequest(t, h, h.user, "GET", "/reports/runs/"+tooLarge, nil)
	if !strings.Contains(rr.Body.String(), `"error_code":"too_large"`) || !strings.Contains(rr.Body.String(), `"retryable":false`) {
		t.Fatalf("detail: %s", rr.Body)
	}
	rr = reportingRequest(t, h, h.user, "POST", "/reports/runs/"+tooLarge+"/retry", map[string]any{})
	var e reportErrorBody
	_ = json.Unmarshal(rr.Body.Bytes(), &e)
	if rr.Code != 409 || e.Error.Code != "not_retryable" || e.Error.Cause != store.ReportCauseTooLarge || e.Error.SuggestedFix == "" {
		t.Fatalf("too_large retry: %d %s", rr.Code, rr.Body)
	}
	timeout := fail(store.ReportCauseTimeout)
	rr = reportingRequest(t, h, h.user, "POST", "/reports/runs/"+timeout+"/retry", map[string]any{})
	if rr.Code != 202 {
		t.Fatalf("timeout retry: %d %s", rr.Code, rr.Body)
	}
}

// reportingBulkRequests inserts n raw requests of user at one instant.
func reportingBulkRequests(t *testing.T, h *harness, user string, at time.Time, n int, tag string) {
	t.Helper()
	_, err := h.store.DB().ExecContext(context.Background(), `INSERT INTO usage_event(id,created_at,user_id,model_name,http_status)
		WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < ?) SELECT ? || i, ?, ?, 'm', 200 FROM seq`,
		n, tag+"-", store.FormatTime(at), user)
	if err != nil {
		t.Fatal(err)
	}
}

// reportingRowLimit lowers the row limit of a report for one test: writing
// 250,000 requests to be over the real one takes two minutes under -race. The
// value itself is checked in internal/store (TestReportRowLimit).
func reportingRowLimit(t *testing.T) int {
	t.Helper()
	t.Cleanup(store.LowerReportRowLimit(3000))
	return 3000
}

func TestReportingHTTPPreflightRefusesOversizedRun(t *testing.T) {
	h := newHarness(t)
	d := reporting.GetCatalog().Templates[0] // self scope
	d.Period = "last_7_days"
	d.Filters = map[string][]string{}
	now := time.Now().UTC()
	start, _, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		t.Fatal(err)
	}
	// Heavy raw traffic (no cube yet) just before the current period: only
	// the comparison period is too large.
	limit := reportingRowLimit(t)
	reportingBulkRequests(t, h, h.user.ID, start.Add(-3*24*time.Hour), limit+5, "prev")
	d.Compare = true
	rr := reportingRequest(t, h, h.user, "POST", "/reports/runs", map[string]any{"definition": d})
	var e reportErrorBody
	_ = json.Unmarshal(rr.Body.Bytes(), &e)
	if rr.Code != 422 || e.Error.Code != store.ReportCauseTooLarge || e.Error.SuggestedFix != store.ReportFixTurnOffCompare || e.Error.Estimate == nil || *e.Error.Estimate.PreviousRequests != int64(limit+1) {
		t.Fatalf("compare preflight: %d %s", rr.Code, rr.Body)
	}
	d.Compare = false
	rr = reportingRequest(t, h, h.user, "POST", "/reports/runs", map[string]any{"definition": d})
	if rr.Code != 202 {
		t.Fatalf("without compare: %d %s", rr.Code, rr.Body)
	}
	if !strings.Contains(rr.Body.String(), `"queue_position":1`) {
		t.Fatalf("queue position missing: %s", rr.Body)
	}
}

// GET/POST /reports/estimate: the builder's preview of a run's size and
// duration, under the same rules as POST /reports/runs, without queueing.
func TestReportingHTTPEstimate(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	member, _, err := h.store.UpsertUserFromIdentity(ctx, "estimate-member", "estimate@example.test", "Member", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reporting.GetCatalog().Templates[0] // self scope
	d.Period = "last_7_days"
	d.Filters = map[string][]string{}
	d.Compare = false
	now := time.Now().UTC()
	start, _, _ := reporting.ResolvePeriod(d, now)
	reportingBulkRequests(t, h, member.ID, start.Add(26*time.Hour), 120, "cur")
	type body struct {
		Estimate     store.ReportEstimate `json:"estimate"`
		Admitted     bool                 `json:"admitted"`
		Cause        string               `json:"cause"`
		SuggestedFix string               `json:"suggested_fix"`
		Message      string               `json:"message"`
	}
	post := func(u *store.User, d reporting.Definition) (int, body, string) {
		rr := reportingRequest(t, h, u, "POST", "/reports/estimate", map[string]any{"definition": d})
		var b body
		_ = json.Unmarshal(rr.Body.Bytes(), &b)
		return rr.Code, b, rr.Body.String()
	}
	code, b, raw := post(member, d)
	if code != 200 || !b.Admitted || !b.Estimate.Known || b.Estimate.TotalRequests != 120 || b.Estimate.CurrentRequests != 120 || b.Estimate.EstimatedSeconds == nil || b.Estimate.Engine != "raw" {
		t.Fatalf("self estimate: %d %s", code, raw)
	}
	if !strings.Contains(raw, `"total_requests":120`) || !strings.Contains(raw, `"estimated_seconds":`) {
		t.Fatalf("estimate fields: %s", raw)
	}
	// Nothing was queued.
	if runs, _, _ := h.store.ListReportRunsPage(ctx, store.ReportRunQuery{OwnerUserID: member.ID}); len(runs) != 0 {
		t.Fatalf("estimate queued %d runs", len(runs))
	}
	// GET with the definition in the query string; cached for repeats.
	q, _ := json.Marshal(d)
	rr := reportingRequest(t, h, member, "GET", "/reports/estimate?definition="+url.QueryEscape(string(q)), nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"total_requests":120`) {
		t.Fatalf("GET estimate: %d %s", rr.Code, rr.Body)
	}
	reportingBulkRequests(t, h, member.ID, start.Add(27*time.Hour), 5, "late")
	if _, b, _ := post(member, d); b.Estimate.TotalRequests != 120 {
		t.Fatalf("repeat within the TTL not cached: %d", b.Estimate.TotalRequests)
	}
	// Scope rules: a member may not estimate the organization; another
	// user's self report counts that user's own requests (none here).
	org := d
	org.Scope = "organization"
	if code, _, raw := post(member, org); code != 403 {
		t.Fatalf("member organization estimate: %d %s", code, raw)
	}
	if code, b, raw := post(h.user, d); code != 200 || b.Estimate.TotalRequests != 0 {
		t.Fatalf("admin self estimate: %d %s", code, raw)
	}
	if code, b, raw := post(h.user, org); code != 200 || b.Estimate.TotalRequests != 125 {
		t.Fatalf("admin organization estimate: %d %s", code, raw)
	}
	bad := d
	bad.Period = "forever"
	if code, _, _ := post(member, bad); code != 400 {
		t.Fatalf("invalid definition: %d", code)
	}
	if rr := reportingRequest(t, h, member, "GET", "/reports/estimate?definition=%7Bnope", nil); rr.Code != 400 {
		t.Fatalf("malformed GET: %d", rr.Code)
	}
	if rr := reportingRequest(t, h, nil, "POST", "/reports/estimate", map[string]any{"definition": d}); rr.Code != 401 {
		t.Fatalf("anonymous: %d", rr.Code)
	}
	// Over the limit: admitted=false with the refusal a run would get.
	limit := reportingRowLimit(t)
	reportingBulkRequests(t, h, member.ID, start.Add(30*time.Hour), limit, "bulk")
	d.Timezone = "Europe/Paris" // a new definition: not cached
	code, b, raw = post(member, d)
	if code != 200 || b.Admitted || b.Cause != store.ReportCauseTooLarge || b.SuggestedFix == "" || b.Message == "" || b.Estimate.CurrentRequests != int64(limit+1) || b.Estimate.EstimatedSeconds != nil {
		t.Fatalf("refused estimate: %d %s", code, raw)
	}
}

func TestReportingHTTPScheduleLastRunFields(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	def := &store.ReportDefinition{OwnerUserID: h.user.ID, Definition: reportDefinitionHTTP()}
	if err := h.store.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	sched := &store.ReportSchedule{ReportID: def.ID, OwnerUserID: h.user.ID, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true}
	if err := h.store.SaveReportSchedule(ctx, sched); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.EnqueueDueReports(ctx, sched.NextRunAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	rr := reportingRequest(t, h, h.user, "GET", "/reports/schedules", nil)
	for _, want := range []string{`"last_status":"queued"`, `"last_run_at":"`, `"last_error":""`, `"last_error_code":""`} {
		if !strings.Contains(rr.Body.String(), want) {
			t.Fatalf("schedule lacks %s: %s", want, rr.Body)
		}
	}
}
