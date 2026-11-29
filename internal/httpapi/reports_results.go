package httpapi

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/blobstore"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// Results v2 endpoints: section paging and saved exports. Every endpoint
// applies the same checks as GET /reports/runs/{id}: the owner while their
// current access still covers the run's scope, or an administrator.

const (
	reportSectionDefaultLimit = 100
	reportSectionMaxLimit     = 1000
)

func (s *Server) mountReportResultRoutes(r chi.Router) {
	r.Get("/reports/runs/{id}/sections/{section}", s.reportRunSection)
	r.Get("/reports/runs/{id}/exports", s.reportRunExports)
	r.Post("/reports/runs/{id}/exports", s.reportRunExports)
	r.Get("/reports/runs/{id}/exports/{export}/download", s.reportExportDownload)
}

// reportReadableRun loads a run the caller may read; complete requires a
// completed, unexpired result.
func (s *Server) reportReadableRun(w http.ResponseWriter, r *http.Request, complete bool) (*store.User, *store.ReportRun) {
	u := s.reportActor(w, r)
	if u == nil {
		return nil, nil
	}
	v, e := s.Store.ReportRunByID(r.Context(), chi.URLParam(r, "id"))
	if e != nil {
		reportStoreError(w, e)
		return nil, nil
	}
	if ok, _ := s.reportRunAccess(w, r, u, v); !ok {
		return nil, nil
	}
	if complete {
		if v.Status == "expired" || !v.ExpiresAt.After(time.Now()) {
			reportHTTPErrorCode(w, 410, "expired", "Report expired; create a new run", nil)
			return nil, nil
		}
		if v.Status != "complete" || v.Result == nil {
			reportHTTPErrorCode(w, 409, "not_complete", "Report is not complete", map[string]any{"status": v.Status})
			return nil, nil
		}
	}
	return u, v
}

type reportSectionQuery struct {
	offset, limit int
	sort, dir, q  string
}

func reportSectionParams(r *http.Request) (reportSectionQuery, string) {
	q := r.URL.Query()
	p := reportSectionQuery{limit: reportSectionDefaultLimit, sort: q.Get("sort"), dir: strings.ToLower(q.Get("dir")), q: strings.TrimSpace(q.Get("q"))}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > reportSectionMaxLimit {
			return p, "limit must be a whole number from 1 to " + strconv.Itoa(reportSectionMaxLimit)
		}
		p.limit = n
	}
	switch {
	case q.Get("cursor") != "":
		b, err := base64.RawURLEncoding.DecodeString(q.Get("cursor"))
		n, err2 := strconv.Atoi(strings.TrimPrefix(string(b), "o:"))
		if err != nil || err2 != nil || !strings.HasPrefix(string(b), "o:") || n < 0 {
			return p, "The page cursor is not valid; start from the first page"
		}
		p.offset = n
	case q.Get("page") != "":
		n, err := strconv.Atoi(q.Get("page"))
		if err != nil || n < 1 || n > 1<<20 {
			return p, "page must be a whole number from 1"
		}
		p.offset = (n - 1) * p.limit
	case q.Get("offset") != "":
		n, err := strconv.Atoi(q.Get("offset"))
		if err != nil || n < 0 {
			return p, "offset must be a whole number from 0"
		}
		p.offset = n
	}
	if p.dir != "" && p.dir != "asc" && p.dir != "desc" {
		return p, "dir must be asc or desc"
	}
	if len(p.q) > 200 {
		return p, "q is limited to 200 characters"
	}
	return p, ""
}

// reportSectionCursor encodes an offset as an opaque page cursor.
func reportSectionCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(offset)))
}

// reportRunSection serves GET /reports/runs/{id}/sections/{section}: one
// table's rows with server-side paging (limit with cursor, page or offset),
// sort (sort=<column key>&dir=asc|desc; nulls last, the Other row last) and
// search (q: case-insensitive substring of the table's dimension columns).
func (s *Server) reportRunSection(w http.ResponseWriter, r *http.Request) {
	_, v := s.reportReadableRun(w, r, true)
	if v == nil {
		return
	}
	p, bad := reportSectionParams(r)
	if bad != "" {
		reportHTTPErrorCode(w, 400, "invalid_query", bad, nil)
		return
	}
	ctx := r.Context()
	key := chi.URLParam(r, "section")
	result := *v.Result
	var source reporting.RowSource
	if s.Config != nil && s.Config.LocalOnly {
		full, e := s.Store.ReportRunFullResult(ctx, v)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		result = reporting.RedactCosts(*full)
		source = reporting.InlineRows(result)
	}
	t, ok := result.Table(key)
	if !ok {
		reportHTTPErrorCode(w, 404, "unknown_section", "This report has no section "+strconv.Quote(key), nil)
		return
	}
	if p.sort != "" && !slices.ContainsFunc(t.Columns, func(c reporting.Column) bool { return c.Key == p.sort }) {
		reportHTTPErrorCode(w, 400, "invalid_sort", "sort must be one of the section's column keys", nil)
		return
	}
	var rows []reporting.Row
	total := t.FullRowCount()
	var e error
	switch {
	case p.sort == "" && p.q == "" && source == nil:
		rows, e = s.Store.ReportRunTableSlice(ctx, v, key, p.offset, p.limit)
	default:
		all := make([]reporting.Row, 0, total)
		collect := func(row reporting.Row) error { all = append(all, row); return nil }
		if source != nil {
			e = source(key, collect)
		} else {
			e = s.Store.ReportRunTableRows(ctx, v, key, collect)
		}
		if e == nil {
			all = reportFilterRows(all, t.Columns, p.q)
			reportSortRows(all, t.Columns, p.sort, p.dir)
			total = len(all)
			lo, hi := min(p.offset, total), min(p.offset+p.limit, total)
			rows = all[lo:hi]
		}
	}
	if errors.Is(e, store.ErrNotFound) {
		reportHTTPErrorCode(w, 410, "expired", "The report's rows are no longer stored; create a new run", nil)
		return
	}
	if e != nil {
		reportStoreError(w, e)
		return
	}
	var next any
	if p.offset+len(rows) < total {
		next = reportSectionCursor(p.offset + len(rows))
	}
	WriteJSON(w, 200, map[string]any{
		"section": map[string]any{"key": t.Key, "title": t.Title, "columns": t.Columns, "notes": t.Notes, "row_count": t.FullRowCount(), "paged": t.Paged, "top_n": t.TopN},
		"rows":    rows, "total": total, "offset": p.offset, "limit": p.limit, "next_cursor": next, "has_more": next != nil,
	})
}

// reportFilterRows keeps rows whose dimension columns contain q.
func reportFilterRows(rows []reporting.Row, cols []reporting.Column, q string) []reporting.Row {
	if q == "" {
		return rows
	}
	needle := strings.ToLower(q)
	out := rows[:0]
	for _, row := range rows {
		for _, c := range cols {
			if v, ok := row.Dimensions[c.Key]; ok && strings.Contains(strings.ToLower(v), needle) {
				out = append(out, row)
				break
			}
		}
	}
	return out
}

// reportSortRows sorts by one column: dimensions as text, metrics as
// numbers; null values last in either direction; the Other row always last;
// ties keep stored order.
func reportSortRows(rows []reporting.Row, cols []reporting.Column, key, dir string) {
	if key == "" {
		return
	}
	desc := dir == "desc"
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Other != b.Other {
			return b.Other
		}
		da, aok := a.Dimensions[key]
		db, bok := b.Dimensions[key]
		if aok || bok {
			if aok != bok {
				return aok
			}
			la, lb := strings.ToLower(da), strings.ToLower(db)
			if la == lb {
				return false
			}
			return (la < lb) != desc
		}
		va, vb := a.Values[key], b.Values[key]
		switch {
		case va == nil || vb == nil:
			return va != nil && vb == nil
		case *va == *vb || math.IsNaN(*va) || math.IsNaN(*vb):
			return false
		}
		return (*va < *vb) != desc
	})
}

// reportRunExports serves GET (list) and POST (create) /reports/runs/{id}/exports.
func (s *Server) reportRunExports(w http.ResponseWriter, r *http.Request) {
	u, v := s.reportReadableRun(w, r, r.Method == http.MethodPost)
	if v == nil {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet {
		list, e := s.Store.ListReportExports(ctx, v.ID)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		WriteJSON(w, 200, map[string]any{"exports": list, "formats": reporting.Formats()})
		return
	}
	var b struct {
		Format string `json:"format"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	format := strings.ToLower(b.Format)
	if format == "pdf" && !reporting.PDFAvailable {
		reportHTTPErrorCode(w, 400, "invalid_format", "PDF export is not available in the Janus FIPS edition; choose xlsx, csv or json", nil)
		return
	}
	if !slices.Contains(reporting.Formats(), format) {
		reportHTTPErrorCode(w, 400, "invalid_format", "Choose "+strings.Join(reporting.Formats(), ", "), nil)
		return
	}
	e, created, err := s.Store.CreateReportExport(ctx, v, format, u.ID)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	status := 200
	if created {
		status = 202
		s.audit(r, "report.export.generate", "report_export", e.ID, nil, map[string]string{"run_id": v.ID, "format": format, "owner_user_id": v.OwnerUserID})
	}
	WriteJSON(w, status, map[string]any{"export": e})
}

// reportExportDownload streams a saved export. The artifact never changes,
// so it is privately cacheable and carries its SHA-256 as the ETag.
func (s *Server) reportExportDownload(w http.ResponseWriter, r *http.Request) {
	_, v := s.reportReadableRun(w, r, false)
	if v == nil {
		return
	}
	ctx := r.Context()
	e, err := s.Store.ReportExportByID(ctx, chi.URLParam(r, "export"))
	if err != nil || e.RunID != v.ID {
		reportHTTPErrorCode(w, 404, "not_found", "Export not found", nil)
		return
	}
	switch e.Status {
	case store.ReportExportComplete:
	case store.ReportExportExpired:
		reportHTTPErrorCode(w, 410, "expired", "This export expired; create a new one", nil)
		return
	case store.ReportExportFailed:
		reportHTTPErrorCode(w, 409, "export_failed", e.Error, nil)
		return
	default:
		reportHTTPErrorCode(w, 409, "not_ready", "The export is still being generated", map[string]any{"status": e.Status})
		return
	}
	kind, key, ok := blobstore.ParseRef(e.StorageKey)
	if !ok {
		reportHTTPErrorCode(w, 410, "expired", "This export is no longer stored; create a new one", nil)
		return
	}
	st, err := s.blobs().For(ctx, kind)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	data, err := st.Get(ctx, key)
	if errors.Is(err, blobstore.ErrNotFound) {
		reportHTTPErrorCode(w, 410, "expired", "This export is no longer stored; create a new one", nil)
		return
	}
	if err != nil {
		reportStoreError(w, err)
		return
	}
	name := e.FileName
	if name == "" {
		name = "report" + reporting.Extension(e.Format)
	}
	w.Header().Set("Content-Type", reporting.ContentType(e.Format))
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(name, `"`, "")+`"`)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if e.SHA256 != "" {
		w.Header().Set("ETag", `"`+e.SHA256+`"`)
	}
	modified := e.CreatedAt
	if e.CompletedAt != nil {
		modified = *e.CompletedAt
	}
	s.audit(r, "report.export.download", "report_export", e.ID, nil, map[string]string{"run_id": v.ID, "format": e.Format, "owner_user_id": v.OwnerUserID})
	http.ServeContent(w, r, name, modified, bytes.NewReader(data))
}
