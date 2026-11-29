package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

func reportResultsRows(prefix string, n int) []reporting.Row {
	out := make([]reporting.Row, n)
	for i := range out {
		v := float64(i * 3)
		out[i] = reporting.Row{Dimensions: map[string]string{"model": fmt.Sprintf("%s-%03d", prefix, i)}, Values: map[string]*float64{"requests": &v}}
	}
	return out
}

// reportCompleteRun enqueues, claims and finishes a run with result.
func reportCompleteRun(t *testing.T, s *Store, owner string, d reporting.Definition, result reporting.Result) *ReportRun {
	t.Helper()
	ctx := context.Background()
	r, err := s.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil || claimed.ID != r.ID {
		t.Fatalf("claim: %v", err)
	}
	if err := s.FinishReportRun(ctx, r.ID, claimed.LeaseToken, &result, ""); err != nil {
		t.Fatal(err)
	}
	done, err := s.ReportRunByID(ctx, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func reportSectionPageCount(t *testing.T, s *Store, runID string) int {
	t.Helper()
	var n int
	if err := s.queryRow(context.Background(), `SELECT COUNT(*) FROM report_run_section WHERE run_id=?`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func reportShrinkPaging(t *testing.T, inline, page, preview int) {
	t.Helper()
	oi, op, opr := ReportInlineRowLimit, ReportSectionPageRows, ReportPreviewRows
	ReportInlineRowLimit, ReportSectionPageRows, ReportPreviewRows = inline, page, preview
	t.Cleanup(func() { ReportInlineRowLimit, ReportSectionPageRows, ReportPreviewRows = oi, op, opr })
}

func TestReportResultsSmallStaysInline(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	result := reporting.Result{Version: 1, Definition: d, Columns: []reporting.Column{{Key: "model"}, {Key: "requests", Unit: "count"}}, Rows: reportResultsRows("m", 7),
		Sections: []reporting.Section{{ID: "executive_users", Columns: []reporting.Column{{Key: "requests"}}, Rows: reportResultsRows("u", 3)}}}
	run := reportCompleteRun(t, s, owner, d, result)
	if run.Result == nil || run.Result.Paged || len(run.Result.Rows) != 7 || run.Result.RowCount != 7 || run.Result.Sections[0].RowCount != 3 || run.Result.Sections[0].Paged {
		t.Fatalf("small result: %+v", run.Result)
	}
	if n := reportSectionPageCount(t, s, run.ID); n != 0 {
		t.Fatalf("small result wrote %d pages", n)
	}
	got, err := s.ReportRunTableSlice(context.Background(), run, "executive_users", 1, 5)
	if err != nil || len(got) != 2 || got[0].Dimensions["model"] != "u-001" {
		t.Fatalf("inline slice: %v %+v", err, got)
	}
	// Legacy (pre-0099) stored result: no row counts, no pages.
	legacy := result
	b, _ := json.Marshal(legacy)
	if err := s.exec(context.Background(), `UPDATE report_run SET result_json=? WHERE id=?`, string(b), run.ID); err != nil {
		t.Fatal(err)
	}
	old, err := s.ReportRunByID(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	full, err := s.ReportRunFullResult(context.Background(), old)
	if err != nil || len(full.Rows) != 7 {
		t.Fatalf("legacy full: %v", err)
	}
	if rows, err := s.ReportRunTableSlice(context.Background(), old, reporting.MainTable, 5, 10); err != nil || len(rows) != 2 {
		t.Fatalf("legacy slice: %v %d", err, len(rows))
	}
}

func TestReportResultsPagedRoundTrip(t *testing.T) {
	reportShrinkPaging(t, 10, 4, 2)
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	result := reporting.Result{Version: 1, Definition: d, DataAsOf: &at, Columns: []reporting.Column{{Key: "model"}, {Key: "requests", Unit: "count"}}, Rows: reportResultsRows("m", 11),
		Totals:   map[string]*float64{"requests": new(float64)},
		Warnings: []string{"w"},
		Sections: []reporting.Section{
			{ID: "executive_users", Title: "Users", Rows: reportResultsRows("u", 9), Notes: []string{"n"}},
			{ID: "executive_users", Title: "Again", Rows: reportResultsRows("x", 3)},
			{ID: "cost_coverage", Rows: reportResultsRows("c", 1)},
		}}
	run := reportCompleteRun(t, s, owner, d, result)
	sum := run.Result
	if !sum.Paged || len(sum.Rows) != 2 || sum.RowCount != 11 || !sum.Sections[0].Paged || sum.Sections[0].RowCount != 9 || len(sum.Sections[0].Rows) != 2 ||
		!sum.Sections[1].Paged || sum.Sections[2].Paged || len(sum.Sections[2].Rows) != 1 || sum.DataAsOf == nil || len(sum.Warnings) != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	// 3 + 3 + 1 + 1 pages (11, 9, 3, 1 rows at 4 per page).
	if n := reportSectionPageCount(t, s, run.ID); n != 8 {
		t.Fatalf("pages %d", n)
	}
	for _, tc := range []struct {
		table string
		want  []reporting.Row
	}{{reporting.MainTable, result.Rows}, {"executive_users", result.Sections[0].Rows}, {"executive_users~2", result.Sections[1].Rows}, {"cost_coverage", result.Sections[2].Rows}} {
		var got []reporting.Row
		if err := s.ReportRunTableRows(ctx, run, tc.table, func(r reporting.Row) error { got = append(got, r); return nil }); err != nil {
			t.Fatal(tc.table, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: rows differ", tc.table)
		}
		for _, w := range [][2]int{{0, 1}, {3, 5}, {4, 4}, {7, 100}, {50, 3}} {
			slice, err := s.ReportRunTableSlice(ctx, run, tc.table, w[0], w[1])
			if err != nil {
				t.Fatal(err)
			}
			lo, hi := min(w[0], len(tc.want)), min(w[0]+w[1], len(tc.want))
			if !reflect.DeepEqual(slice, append([]reporting.Row{}, tc.want[lo:hi]...)) {
				t.Fatalf("%s slice %v: got %d rows", tc.table, w, len(slice))
			}
		}
	}
	if _, err := s.ReportRunTableSlice(ctx, run, "nope", 0, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown table: %v", err)
	}
	full, err := s.ReportRunFullResult(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if full.Paged || !reflect.DeepEqual(full.Rows, result.Rows) || !reflect.DeepEqual(full.Sections[0].Rows, result.Sections[0].Rows) || !reflect.DeepEqual(full.Sections[1].Rows, result.Sections[1].Rows) {
		t.Fatal("full result differs")
	}
	// Retention: the pages go with the result.
	if err := s.exec(ctx, `UPDATE report_run SET expires_at=? WHERE id=?`, FormatTime(time.Now().Add(-time.Minute)), run.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ExpireReportRuns(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n := reportSectionPageCount(t, s, run.ID); n != 0 {
		t.Fatalf("pages after purge %d", n)
	}
	if _, err := s.ReportRunTableSlice(ctx, run, reporting.MainTable, 0, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("purged pages served: %v", err)
	}
}

func TestReportExportStoreLifecycle(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	run := reportCompleteRun(t, s, owner, d, reporting.Result{Version: 1, Definition: d})
	e, created, err := s.CreateReportExport(ctx, run, "csv", owner)
	if err != nil || !created || e.Status != ReportExportQueued || !e.ExpiresAt.After(time.Now()) || e.ExpiresAt.After(run.ExpiresAt) {
		t.Fatalf("create: %v %+v", err, e)
	}
	again, created, err := s.CreateReportExport(ctx, run, "csv", owner)
	if err != nil || created || again.ID != e.ID {
		t.Fatalf("export not generated once: %v %v", err, again)
	}
	other, created, _ := s.CreateReportExport(ctx, run, "json", owner)
	if !created || other.ID == e.ID {
		t.Fatal("second format reused")
	}
	c, err := s.ClaimReportExport(ctx, time.Minute)
	if err != nil || c.ID != e.ID || c.Status != ReportExportRunning || c.LeaseToken == "" || c.Attempts != 1 {
		t.Fatalf("claim: %v %+v", err, c)
	}
	if err := s.CompleteReportExport(ctx, c.ID, "wrong", 1, "x", "database:k", "f.csv"); !errors.Is(err, ErrReportConflict) {
		t.Fatalf("unfenced complete: %v", err)
	}
	if err := s.CompleteReportExport(ctx, c.ID, c.LeaseToken, 12, "abc", "database:reports/k", "f.csv"); err != nil {
		t.Fatal(err)
	}
	c2, err := s.ClaimReportExport(ctx, time.Minute)
	if err != nil || c2.ID != other.ID {
		t.Fatalf("claim 2: %v", err)
	}
	if err := s.FailReportExport(ctx, c2.ID, c2.LeaseToken, "boom"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimReportExport(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty queue: %v", err)
	}
	list, err := s.ListReportExports(ctx, run.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v %d", err, len(list))
	}
	got, _ := s.ReportExportByID(ctx, e.ID)
	if got.Status != ReportExportComplete || got.Size != 12 || got.SHA256 != "abc" || got.StorageKey != "database:reports/k" || got.CompletedAt == nil {
		t.Fatalf("complete: %+v", got)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "database:reports/k") {
		t.Fatal("storage key leaked to JSON")
	}
	// A failed export may be created again.
	if _, created, _ := s.CreateReportExport(ctx, run, "json", owner); !created {
		t.Fatal("failed export blocks a new one")
	}
	// Expiry and purge listing.
	if err := s.ExpireReportExports(ctx, time.Now().Add(400*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	purge, err := s.ReportExportsToPurge(ctx, 10)
	if err != nil || len(purge) != 1 || purge[0].ID != e.ID {
		t.Fatalf("purge list: %v %+v", err, purge)
	}
	if err := s.ClearReportExportStorage(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	if purge, _ := s.ReportExportsToPurge(ctx, 10); len(purge) != 0 {
		t.Fatal("purged export listed again")
	}
	if got, _ := s.ReportExportByID(ctx, e.ID); got.Status != ReportExportExpired {
		t.Fatalf("status %s", got.Status)
	}
}
