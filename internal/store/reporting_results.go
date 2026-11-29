package store

import (
	"context"
	"encoding/json"

	"github.com/torvanis/janus/internal/reporting"
)

// Results v2 (0099): a completed run keeps a summary on report_run.result_json
// (definition, totals, previous totals, warnings, plan, data_as_of and every
// table's metadata including its full row count) and, when the result is
// large, each table's rows in report_run_section pages.
//
//   - Results with at most ReportInlineRowLimit rows over all tables are
//     stored whole in result_json, exactly as before 0099, so GET run returns
//     the full result and today's UI keeps working. No pages are written.
//   - Larger results store every table in pages of ReportSectionPageRows rows
//     and result_json keeps the first ReportPreviewRows rows of each table,
//     with Result.Paged and the table's Paged set. Clients page, sort and
//     search with GET /reports/runs/{id}/sections/{table}.
//
// Runs saved before 0099 have a full result_json and no pages; every reader
// treats them like small results.
var reportResultsMigration = migration{name: "0099_report_results_v2", stmt: []string{
	`CREATE TABLE IF NOT EXISTS report_run_section (
		run_id TEXT NOT NULL,
		section_id TEXT NOT NULL,
		page INTEGER NOT NULL,
		row_count INTEGER NOT NULL,
		rows_json TEXT NOT NULL,
		PRIMARY KEY (run_id, section_id, page)
	)`,
	// Saved export artifacts (see reporting_exports.go).
	`CREATE TABLE IF NOT EXISTS report_export (
		id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL,
		owner_user_id TEXT NOT NULL,
		format TEXT NOT NULL,
		status TEXT NOT NULL,
		size BIGINT NOT NULL DEFAULT 0,
		sha256 TEXT NOT NULL DEFAULT '',
		storage_key TEXT NOT NULL DEFAULT '',
		file_name TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL,
		created_at TEXT NOT NULL,
		started_at TEXT NOT NULL DEFAULT '',
		completed_at TEXT NOT NULL DEFAULT '',
		expires_at TEXT NOT NULL,
		error TEXT NOT NULL DEFAULT '',
		lease_token TEXT NOT NULL DEFAULT '',
		lease_until TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_report_export_run ON report_export(run_id, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_report_export_claim ON report_export(status, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_report_export_expiry ON report_export(expires_at)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_report_export_expiry`,
	`DROP INDEX IF EXISTS idx_report_export_claim`,
	`DROP INDEX IF EXISTS idx_report_export_run`,
	`DROP TABLE IF EXISTS report_export`,
	`DROP TABLE IF EXISTS report_run_section`,
}}

// Results v2 sizes. Variables only so tests can shrink them.
var (
	// ReportInlineRowLimit is the most rows (all tables) a result may have
	// and still be stored and served whole.
	ReportInlineRowLimit = 5000
	// ReportSectionPageRows is the rows per stored page.
	ReportSectionPageRows = 500
	// ReportPreviewRows is the rows of each paged table kept in the summary.
	ReportPreviewRows = 100
)

type reportSectionPage struct {
	table string
	page  int
	rows  []reporting.Row
}

// splitReportResult returns the summary to store on report_run and, for a
// large result, its pages. Every table gets its row count; result is not
// modified.
func splitReportResult(result *reporting.Result) (reporting.Result, []reportSectionPage) {
	summary := *result
	summary.Sections = append([]reporting.Section(nil), result.Sections...)
	total := len(result.Rows)
	for _, s := range result.Sections {
		total += len(s.Rows)
	}
	summary.RowCount = len(result.Rows)
	for i := range summary.Sections {
		summary.Sections[i].RowCount = len(summary.Sections[i].Rows)
	}
	if total <= ReportInlineRowLimit {
		return summary, nil
	}
	var pages []reportSectionPage
	paginate := func(table string, rows []reporting.Row) {
		for p := 0; p*ReportSectionPageRows < len(rows); p++ {
			end := min((p+1)*ReportSectionPageRows, len(rows))
			pages = append(pages, reportSectionPage{table: table, page: p, rows: rows[p*ReportSectionPageRows : end]})
		}
	}
	summary.Paged = true
	for _, t := range result.Tables() {
		paginate(t.Key, t.Rows)
		preview := t.Rows
		if len(preview) > ReportPreviewRows {
			preview = preview[:ReportPreviewRows]
		}
		if t.Section < 0 {
			summary.Rows = preview
			continue
		}
		summary.Sections[t.Section].Rows = preview
		summary.Sections[t.Section].Paged = len(t.Rows) > len(preview)
	}
	return summary, pages
}

func (s *Store) saveReportSections(ctx context.Context, runID string, pages []reportSectionPage) error {
	if err := s.exec(ctx, `DELETE FROM report_run_section WHERE run_id=?`, runID); err != nil {
		return err
	}
	for _, p := range pages {
		b, err := json.Marshal(p.rows)
		if err != nil {
			return errReportInvalid
		}
		if err := s.exec(ctx, `INSERT INTO report_run_section(run_id,section_id,page,row_count,rows_json) VALUES (?,?,?,?,?)`, runID, p.table, p.page, len(p.rows), string(b)); err != nil {
			return err
		}
	}
	return nil
}

// ReportRunTableRows calls fn with every row of one table of a completed
// run, in stored order: from the pages of a paged table, else from the
// result itself. run.Result must be the stored (unredacted) result.
func (s *Store) ReportRunTableRows(ctx context.Context, run *ReportRun, table string, fn func(reporting.Row) error) error {
	return s.reportRunTableRange(ctx, run, table, 0, -1, fn)
}

// ReportRunTableSlice returns rows [offset, offset+limit) of one table,
// reading only the pages that hold them.
func (s *Store) ReportRunTableSlice(ctx context.Context, run *ReportRun, table string, offset, limit int) ([]reporting.Row, error) {
	out := []reporting.Row{}
	err := s.reportRunTableRange(ctx, run, table, offset, limit, func(r reporting.Row) error {
		out = append(out, r)
		return nil
	})
	return out, err
}

func (s *Store) reportRunTableRange(ctx context.Context, run *ReportRun, table string, offset, limit int, fn func(reporting.Row) error) error {
	if run == nil || run.Result == nil {
		return ErrNotFound
	}
	t, ok := run.Result.Table(table)
	if !ok {
		return ErrNotFound
	}
	if offset < 0 {
		offset = 0
	}
	emit := func(rows []reporting.Row, first int) error {
		for i, r := range rows {
			at := first + i
			if at < offset || (limit >= 0 && at >= offset+limit) {
				continue
			}
			if err := fn(r); err != nil {
				return err
			}
		}
		return nil
	}
	if !t.Paged {
		return emit(t.Rows, 0)
	}
	// Pages are dense from 0 and all but the last hold the page size used
	// when the run was saved (page 0's row count).
	var size int
	err := s.queryRow(ctx, `SELECT row_count FROM report_run_section WHERE run_id=? AND section_id=? AND page=0`, run.ID, table).Scan(&size)
	if err != nil || size <= 0 {
		// Pages purged with the result: never serve the preview as if it
		// were the whole table.
		return ErrNotFound
	}
	if limit == 0 {
		return nil
	}
	lo, hi := offset/size, 1<<30
	if limit > 0 {
		hi = (offset + limit - 1) / size
	}
	rows, err := s.query(ctx, `SELECT row_count,rows_json FROM report_run_section WHERE run_id=? AND section_id=? AND page>=? AND page<=? ORDER BY page`, run.ID, table, lo, hi)
	if err != nil {
		return reportError(err)
	}
	defer rows.Close()
	first := lo * size
	for rows.Next() {
		var n int
		var body string
		if err := rows.Scan(&n, &body); err != nil {
			return reportError(err)
		}
		var part []reporting.Row
		if err := json.Unmarshal([]byte(body), &part); err != nil {
			return errReportStorage
		}
		if err := emit(part, first); err != nil {
			return err
		}
		first += n
	}
	if err := rows.Err(); err != nil {
		return reportError(err)
	}
	return nil
}

// ReportRunFullResult returns run.Result with every paged table filled from
// its pages (for exports). Small and legacy results are returned as is.
func (s *Store) ReportRunFullResult(ctx context.Context, run *ReportRun) (*reporting.Result, error) {
	if run == nil || run.Result == nil {
		return nil, ErrNotFound
	}
	if !run.Result.Paged {
		return run.Result, nil
	}
	full := *run.Result
	full.Sections = append([]reporting.Section(nil), run.Result.Sections...)
	for _, t := range run.Result.Tables() {
		if !t.Paged {
			continue
		}
		rows := make([]reporting.Row, 0, t.FullRowCount())
		if err := s.ReportRunTableRows(ctx, run, t.Key, func(r reporting.Row) error { rows = append(rows, r); return nil }); err != nil {
			return nil, err
		}
		if t.Section < 0 {
			full.Rows = rows
		} else {
			full.Sections[t.Section].Rows = rows
			full.Sections[t.Section].Paged = false
		}
	}
	full.Paged = false
	return &full, nil
}

// purgeReportSections removes the pages of runs whose result retention
// ended (called from ExpireReportRuns).
func (s *Store) purgeReportSections(ctx context.Context, now string) error {
	return s.exec(ctx, `DELETE FROM report_run_section WHERE run_id IN (SELECT id FROM report_run WHERE expires_at<=?)`, now)
}
