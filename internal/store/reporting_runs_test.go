package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

func reportRunsFixture(t *testing.T) (*Store, string, reporting.Definition) {
	t.Helper()
	s := newRollupStore(t)
	u, _, err := s.UpsertUserFromIdentity(context.Background(), "runs-owner-"+NewID(), NewID()+"@example.com", "Runs Owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	return s, u.ID, reporting.GetCatalog().Templates[0]
}

func TestReportRunTimestampsAreNullUntilSet(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	r, err := s.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	body := string(b)
	for _, want := range []string{`"started_at":null`, `"completed_at":null`, `"heartbeat_at":null`, `"result_purged_at":null`, `"phase":"queued"`, `"error_code":""`} {
		if !strings.Contains(body, want) {
			t.Fatalf("queued run JSON lacks %s: %s", want, body)
		}
	}
	if strings.Contains(body, "0001-01-01") {
		t.Fatalf("zero time serialized: %s", body)
	}
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.StartedAt == nil || claimed.HeartbeatAt == nil || claimed.CompletedAt != nil || claimed.Phase != ReportPhasePlanning {
		t.Fatalf("claimed run: %+v", claimed)
	}
	if err := s.FinishReportRun(ctx, r.ID, claimed.LeaseToken, &reporting.Result{Version: 1}, ""); err != nil {
		t.Fatal(err)
	}
	done, _ := s.ReportRunByID(ctx, r.ID)
	if done.CompletedAt == nil || done.Phase != ReportPhaseDone || !done.StartedAt.Equal(*claimed.StartedAt) {
		t.Fatalf("finished run: %+v", done)
	}
}

func TestReportQueuePosition(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	ids := []string{}
	for i := 0; i < 3; i++ {
		r, err := s.EnqueueReport(ctx, owner, "", d)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		time.Sleep(2 * time.Millisecond)
	}
	positions := func() map[string]any {
		runs, _, err := s.ListReportRunsPage(ctx, ReportRunQuery{OwnerUserID: owner})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FillReportQueuePositions(ctx, runs); err != nil {
			t.Fatal(err)
		}
		out := map[string]any{}
		for _, r := range runs {
			if r.QueuePosition == nil {
				out[r.ID] = nil
			} else {
				out[r.ID] = *r.QueuePosition
			}
		}
		return out
	}
	got := positions()
	if got[ids[0]] != 1 || got[ids[1]] != 2 || got[ids[2]] != 3 {
		t.Fatalf("positions %v", got)
	}
	if _, err := s.ClaimReportRun(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	got = positions()
	if got[ids[0]] != nil || got[ids[1]] != 1 || got[ids[2]] != 2 {
		t.Fatalf("positions after claim %v", got)
	}
}

func TestReportFailureCauses(t *testing.T) {
	cases := []struct {
		err      error
		scope    bool
		code     string
		fix      string
		retrying bool
	}{
		{fmt.Errorf("report exceeds 250000 source rows; select a shorter period or narrower user scope"), false, ReportCauseTooLarge, ReportFixShortenPeriod, false},
		{fmt.Errorf("too many report groups; narrow period or dimensions"), false, ReportCauseTooLarge, ReportFixFewerGroupings, false},
		{fmt.Errorf("wrap: %w", ErrReportTooLarge), false, ReportCauseTooLarge, ReportFixShortenPeriod, false},
		{fmt.Errorf("q: %w", context.DeadlineExceeded), false, ReportCauseTimeout, ReportFixRetry, true},
		{fmt.Errorf("report scope denied"), true, ReportCauseAccessChanged, ReportFixReviewAccess, false},
		{context.Canceled, false, ReportCauseCanceled, ReportFixRetry, true},
		{errors.New("connection reset"), false, ReportCauseInternal, ReportFixRetry, true},
	}
	for _, c := range cases {
		f := ClassifyReportError(c.err, c.scope)
		if f.Code != c.code || f.Fix != c.fix || f.Message == "" {
			t.Errorf("%v: got %+v want %s/%s", c.err, f, c.code, c.fix)
		}
		if reportRunRetryable("failed", f.Code) != c.retrying {
			t.Errorf("%s retryable=%v", f.Code, !c.retrying)
		}
	}
	if reportRunRetryable("failed", ReportCauseInvalidDefinition) || reportRunRetryable("failed", ReportCauseWorkerLost) != true {
		t.Fatal("invalid_definition must not retry, worker_lost must")
	}
	if !reportRunRetryable("expired", "") || !reportRunRetryable("cancelled", ReportCauseCanceled) || reportRunRetryable("complete", "") {
		t.Fatal("expired and canceled runs retry; complete runs do not")
	}
	if f := reportFailureForCode("query_timeout"); f.Code != ReportCauseTimeout || !strings.Contains(f.Message, "10 minute") {
		t.Fatalf("legacy timeout: %+v", f)
	}

	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	r, _ := s.EnqueueReport(ctx, owner, "", d)
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FailReportRun(ctx, r.ID, claimed.LeaseToken, reportFailure(ReportCauseTooLarge, ReportFixTurnOffCompare)); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ReportRunByID(ctx, r.ID)
	if got.Status != "failed" || got.ErrorCode != ReportCauseTooLarge || got.SuggestedFix != ReportFixTurnOffCompare || got.Retryable || !strings.Contains(got.Error, "Turn off comparison") {
		t.Fatalf("stored failure: %+v", got)
	}
	if err := s.CancelReportRun(ctx, r.ID); err == nil {
		t.Fatal("failed run canceled")
	}
	r2, _ := s.EnqueueReport(ctx, owner, "", d)
	if err := s.CancelReportRun(ctx, r2.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ReportRunByID(ctx, r2.ID)
	if got.ErrorCode != ReportCauseCanceled || !got.Retryable || got.CompletedAt == nil {
		t.Fatalf("canceled: %+v", got)
	}
}

func TestReportWorkerLostAfterThreeAttempts(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	r, _ := s.EnqueueReport(ctx, owner, "", d)
	for i := 0; i < 3; i++ {
		if _, err := s.ClaimReportRun(ctx, time.Millisecond); err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := s.ClaimReportRun(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("fourth claim: %v", err)
	}
	got, _ := s.ReportRunByID(ctx, r.ID)
	if got.Status != "failed" || got.ErrorCode != ReportCauseWorkerLost || !got.Retryable {
		t.Fatalf("lost: %+v", got)
	}
}

func TestReportExpiryKeepsFailedAndCanceled(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	failed, _ := s.EnqueueReport(ctx, owner, "", d)
	c, _ := s.ClaimReportRun(ctx, time.Minute)
	if err := s.FailReportRun(ctx, failed.ID, c.LeaseToken, reportFailure(ReportCauseTimeout, "")); err != nil {
		t.Fatal(err)
	}
	canceled, _ := s.EnqueueReport(ctx, owner, "", d)
	if err := s.CancelReportRun(ctx, canceled.ID); err != nil {
		t.Fatal(err)
	}
	complete, _ := s.EnqueueReport(ctx, owner, "", d)
	c, _ = s.ClaimReportRun(ctx, time.Minute)
	if err := s.FinishReportRun(ctx, complete.ID, c.LeaseToken, &reporting.Result{Version: 1}, ""); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(31 * 24 * time.Hour)
	if err := s.ExpireReportRuns(ctx, later); err != nil {
		t.Fatal(err)
	}
	purgedAt := map[string]string{}
	for id, want := range map[string]string{failed.ID: "failed", canceled.ID: "cancelled", complete.ID: "expired"} {
		var status, purged, result, code string
		if err := s.queryRow(ctx, `SELECT status,result_purged_at,result_json,error_code FROM report_run WHERE id=?`, id).Scan(&status, &purged, &result, &code); err != nil {
			t.Fatal(err)
		}
		if status != want || purged == "" || result != "" {
			t.Fatalf("%s: status=%s purged=%q result=%q", want, status, purged, result)
		}
		purgedAt[id] = purged
	}
	got, _ := s.ReportRunByID(ctx, failed.ID)
	if got.ErrorCode != ReportCauseTimeout || got.Status != "failed" {
		t.Fatalf("failure cause lost: %+v", got)
	}
	// A second pass leaves purged rows alone.
	if err := s.ExpireReportRuns(ctx, later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var purged string
	_ = s.queryRow(ctx, `SELECT result_purged_at FROM report_run WHERE id=?`, failed.ID).Scan(&purged)
	if purged != purgedAt[failed.ID] {
		t.Fatalf("purged twice: %s vs %s", purged, purgedAt[failed.ID])
	}
}

func TestReportHeartbeatAndRelease(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	r, _ := s.EnqueueReport(ctx, owner, "", d)
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	leaseUntil := func() time.Time {
		var v string
		if err := s.queryRow(ctx, `SELECT lease_until FROM report_run WHERE id=?`, r.ID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return ParseTime(v)
	}
	before := leaseUntil()
	if err := s.HeartbeatReportRun(ctx, r.ID, claimed.LeaseToken, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if after := leaseUntil(); !after.After(before.Add(8 * time.Minute)) {
		t.Fatalf("lease not extended: %s -> %s", before, after)
	}
	if err := s.HeartbeatReportRun(ctx, r.ID, "other", time.Minute); !errors.Is(err, ErrReportConflict) {
		t.Fatalf("foreign heartbeat: %v", err)
	}
	if err := s.ReleaseReportRun(ctx, r.ID, claimed.LeaseToken); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ReportRunByID(ctx, r.ID)
	if got.Status != "queued" || got.Attempts != 0 || got.RequeueCount != 1 || got.StartedAt != nil || got.Phase != ReportPhaseQueued {
		t.Fatalf("released: %+v", got)
	}
	// Another worker claims it at once, without waiting for the old lease.
	again, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil || again.ID != r.ID || again.Attempts != 1 {
		t.Fatalf("reclaim: %+v %v", again, err)
	}
	if err := s.HeartbeatReportRun(ctx, r.ID, claimed.LeaseToken, time.Minute); !errors.Is(err, ErrReportConflict) {
		t.Fatal("old lease still heartbeats")
	}
	if err := s.CancelReportRun(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.HeartbeatReportRun(ctx, r.ID, again.LeaseToken, time.Minute); !errors.Is(err, ErrReportConflict) {
		t.Fatal("canceled run heartbeats")
	}
}

func TestReportRunsPageOwnerFilter(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	other, _, err := s.UpsertUserFromIdentity(ctx, "runs-other", "other@example.com", "Other", false, false)
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]bool{}
	for i := 0; i < 5; i++ {
		r, err := s.EnqueueReport(ctx, owner, "", d)
		if err != nil {
			t.Fatal(err)
		}
		mine[r.ID] = true
		if _, err := s.EnqueueReport(ctx, other.ID, "", d); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		page, next, err := s.ListReportRunsPage(ctx, ReportRunQuery{OwnerUserID: owner, Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for i, r := range page {
			if !mine[r.ID] || seen[r.ID] || r.Result != nil {
				t.Fatalf("page %d: unexpected run %s", pages, r.ID)
			}
			if i > 0 && page[i-1].CreatedAt.Before(r.CreatedAt) {
				t.Fatal("not newest first")
			}
			seen[r.ID] = true
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("seen=%d pages=%d", len(seen), pages)
	}
	all, next, err := s.ListReportRunsPage(ctx, ReportRunQuery{Limit: 100})
	if err != nil || len(all) != 10 || next != "" {
		t.Fatalf("all owners: %d %q %v", len(all), next, err)
	}
	active, _, err := s.ListReportRunsPage(ctx, ReportRunQuery{OwnerUserID: owner, Statuses: []string{"running"}})
	if err != nil || len(active) != 0 {
		t.Fatalf("status filter: %d %v", len(active), err)
	}
	if _, _, err := s.ListReportRunsPage(ctx, ReportRunQuery{Cursor: "%%%"}); !errors.Is(err, ErrReportCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
}

func TestReportActiveLimitIsAtomic(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	const workers, limit = 24, 10
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, refused := 0, 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.EnqueueReportLimited(ctx, owner, "", d, limit)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				admitted++
			case errors.Is(err, ErrReportActiveLimit):
				refused++
			default:
				t.Errorf("enqueue: %v", err)
			}
		}()
	}
	wg.Wait()
	if admitted != limit || refused != workers-limit {
		t.Fatalf("admitted=%d refused=%d", admitted, refused)
	}
	var n int
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM report_run WHERE owner_user_id=?`, owner).Scan(&n)
	if n != limit {
		t.Fatalf("rows=%d", n)
	}
}

// seedReportRollup writes request counts for owner into usage_rollup at the
// given hours and moves the watermark past them, as the roller would.
func seedReportRollup(t *testing.T, s *Store, owner string, counts map[time.Time]int64) {
	t.Helper()
	ctx := context.Background()
	for h, n := range counts {
		if err := s.exec(ctx, `INSERT INTO usage_rollup(bucket,user_id,model_name,request_count) VALUES (?,?,?,?)`, FormatTime(floorHour(h)), owner, "m", n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.setRollupWatermark(ctx, floorHour(time.Now()).Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// Pre-flight counts only the raw requests a run reads one by one: a period
// of 1.2M requests served by the hourly cube is admitted (with its total and
// a duration estimate), an exact-precision run of the same days and raw
// requests after the cube watermark still count toward the limit.
func TestReportPreflightRefusesOversizedRuns(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	old := reportMaxRows
	t.Cleanup(func() { reportMaxRows = old })
	reportMaxRows = 50
	now := time.Now().UTC()
	day := floorHour(now).Add(-24 * time.Hour)
	d.Period, d.Start, d.End = "custom", day.Add(-6*24*time.Hour).Format(time.RFC3339), day.Format(time.RFC3339)
	d.Filters = map[string][]string{}
	d.Compare = false
	start, end, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := reportPrevious(d, start, end)
	seed := func(from time.Time, n int, tag string) {
		t.Helper()
		var evs []*UsageEvent
		for i := 0; i < n; i++ {
			evs = append(evs, &UsageEvent{ID: tag + "-" + strconv.Itoa(i), UserID: owner, ModelName: "m", HTTPStatus: 200, CreatedAt: from.Add(time.Duration(i) * time.Minute)})
		}
		if err := s.InsertUsageEvents(ctx, evs, false); err != nil {
			t.Fatal(err)
		}
	}
	seed(start.Add(30*time.Hour), 40, "cur")
	seed(ps.Add(30*time.Hour), 60, "prev")
	reportCubeBuild(t, s, now, time.Time{})
	// 1.2M more requests in one cube hour (as the roller would store them).
	if err := s.exec(ctx, `INSERT INTO report_cube_hourly(bucket,dim_key,user_id,model_name,request_count,first_at,last_at) VALUES (?,?,?,?,?,?,?)`,
		FormatTime(start.Add(50*time.Hour)), "synthetic", owner, "m", 1200000, FormatTime(start.Add(50*time.Hour)), FormatTime(start.Add(50*time.Hour))); err != nil {
		t.Fatal(err)
	}

	est, err := s.PreflightReportRun(ctx, owner, d, now)
	if err != nil || !est.Known || est.Engine != reportEnginePlanner || est.CurrentRequests != 0 || est.PreviousRequests != nil ||
		est.TotalRequests != 1200040 || est.EstimatedSeconds == nil || *est.EstimatedSeconds <= 0 || est.Chunks < 1 {
		t.Fatalf("cube-served period: %+v %v", est, err)
	}
	d.Compare = true
	// The comparison period's totals are one SQL aggregate, which the row
	// limit does not apply to: a huge previous period alone never refuses.
	est, err = s.PreflightReportRun(ctx, owner, d, now)
	if err != nil || est.PreviousRequests == nil || *est.PreviousRequests != 0 || est.PreviousTotalRequests == nil || *est.PreviousTotalRequests != 60 {
		t.Fatalf("cube-served comparison: %+v %v", est, err)
	}

	// Exact precision runs the raw engine, and this report's tables are
	// compared row by row, which reads the previous period's rows: its 60
	// are over the limit of 50.
	d.Precision = reporting.PrecisionExact
	est, err = s.PreflightReportRun(ctx, owner, d, now)
	var tooLarge *ReportTooLargeError
	if !errors.As(err, &tooLarge) || !errors.Is(err, ErrReportTooLarge) || est.Engine != reportEngineRaw {
		t.Fatalf("exact compare not refused: %+v %v", est, err)
	}
	if tooLarge.Failure.Fix != ReportFixTurnOffCompare || *tooLarge.Estimate.PreviousRequests != 51 || !strings.Contains(tooLarge.Failure.Message, "Turn off comparison") {
		t.Fatalf("compare refusal: %+v", tooLarge)
	}
	if f := s.TooLargeFailureFor(ctx, owner, d, reportFailure(ReportCauseTooLarge, "")); f.Fix != ReportFixTurnOffCompare {
		t.Fatalf("runtime fix: %+v", f)
	}
	d.Compare = false
	if est, err = s.PreflightReportRun(ctx, owner, d, now); err != nil || est.CurrentRequests != 40 || est.TotalRequests != 40 {
		t.Fatalf("exact current fits: %+v %v", est, err)
	}
	seed(start.Add(80*time.Hour), 20, "more")
	_, err = s.PreflightReportRun(ctx, owner, d, now)
	if !errors.As(err, &tooLarge) || tooLarge.Failure.Fix != ReportFixShortenPeriod || tooLarge.Estimate.CurrentRequests != 51 || !strings.Contains(tooLarge.Failure.Message, "exact-precision") {
		t.Fatalf("exact current refusal: %v", err)
	}
	// Approximate: those hours are cube hours (settled; the cube is the
	// record), so nothing is read raw.
	d.Precision = reporting.PrecisionApproximate
	if est, err = s.PreflightReportRun(ctx, owner, d, now); err != nil || est.CurrentRequests != 0 {
		t.Fatalf("approximate after late rows: %+v %v", est, err)
	}
	// A filter narrows the count: another user's traffic only.
	d.Filters = map[string][]string{"user": {"someone-else"}}
	if est, err = s.PreflightReportRun(ctx, owner, d, now); err != nil || !est.Known || est.TotalRequests != 0 {
		t.Fatalf("user filter: %+v %v", est, err)
	}
	// Raw requests after the cube watermark count toward the limit.
	d.Filters = map[string][]string{}
	d.End = now.Add(time.Hour).Format(time.RFC3339)
	cov, err := s.ReportCubeCoverage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var tail []*UsageEvent
	for i := 0; i < 55; i++ {
		at := cov.To.Add(now.Sub(cov.To) * time.Duration(i) / 56)
		tail = append(tail, &UsageEvent{ID: "tail-" + strconv.Itoa(i), UserID: owner, ModelName: "m", HTTPStatus: 200, CreatedAt: at})
	}
	if err := s.InsertUsageEvents(ctx, tail, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PreflightReportRun(ctx, owner, d, now); !errors.As(err, &tooLarge) || tooLarge.Estimate.CurrentRequests != 51 || tooLarge.Estimate.Engine != reportEnginePlanner {
		t.Fatalf("raw tail not counted: %v", err)
	}
}

func TestReportScheduleLastRun(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	def := &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	sched := &ReportSchedule{ReportID: def.ID, OwnerUserID: owner, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true}
	if err := s.SaveReportSchedule(ctx, sched); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListReportSchedules(ctx)
	if err != nil || len(list) != 1 || list[0].LastRunAt != nil || list[0].LastStatus != "" {
		t.Fatalf("before first run: %+v %v", list, err)
	}
	b, _ := json.Marshal(list[0])
	if !strings.Contains(string(b), `"last_run_at":null`) {
		t.Fatalf("json: %s", b)
	}
	if n, err := s.EnqueueDueReports(ctx, sched.NextRunAt.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("enqueue due: %d %v", n, err)
	}
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FailReportRun(ctx, claimed.ID, claimed.LeaseToken, reportFailure(ReportCauseTimeout, "")); err != nil {
		t.Fatal(err)
	}
	list, err = s.ListReportSchedules(ctx)
	if err != nil || len(list) != 1 {
		t.Fatal(err)
	}
	got := list[0]
	if got.LastRunID != claimed.ID || got.LastRunAt == nil || got.LastStatus != "failed" || got.LastErrorCode != ReportCauseTimeout || got.LastError == "" {
		t.Fatalf("last run: %+v", got)
	}
}

// The comparison period counts against the limit when its rows are read:
// always for the planner (its raw parts are capped), and for the raw engine
// only with calendar-bucket filters (otherwise one aggregate totals it).
func TestReportPreviousReadsRowsByEngine(t *testing.T) {
	s, _, d := reportRunsFixture(t)
	d.Filters = map[string][]string{}
	d.Compare, d.Dimensions, d.Sections, d.Template = true, nil, nil, ""
	if !s.reportPreviousReadsRows(d, reportEnginePlanner) {
		t.Fatal("planner comparison period not counted")
	}
	if s.reportPreviousReadsRows(d, reportEngineRaw) {
		t.Fatal("raw-engine aggregate comparison period counted")
	}
	d.Filters = map[string][]string{"day": {"2026-01-05"}}
	if !s.reportPreviousReadsRows(d, reportEngineRaw) {
		t.Fatal("raw-engine comparison period with a calendar filter not counted")
	}
	// Per-row comparison reads the comparison period's rows.
	d.Filters, d.Dimensions = map[string][]string{}, []string{"model"}
	if !reportCompareGrouped(d) || !s.reportPreviousReadsRows(d, reportEngineRaw) {
		t.Fatal("raw-engine per-row comparison period not counted")
	}
}
