package httpapi

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// Calculated columns and pivot tables (reports P2c).

const (
	reportPivotDefaultLimit = 200
	reportPivotMaxLimit     = 5000
)

func (s *Server) mountReportCalcPivotRoutes(r chi.Router) {
	r.Post("/reports/calculated/validate", s.reportCalculatedValidate)
	r.Get("/reports/runs/{id}/sections/{section}/pivot", s.reportRunPivot)
}

// reportDefinitionProblem writes the 400 for an invalid definition: field
// errors for calculated columns, a plain message for a pivot view, else
// the generic message.
func reportDefinitionProblem(w http.ResponseWriter, err error) {
	var ce reporting.CalcErrors
	var pe *reporting.PivotError
	switch {
	case errors.As(err, &ce) && len(ce) > 0:
		reportHTTPErrorCode(w, 400, "invalid_calculated", "Check the calculated columns: "+ce[0].Message, map[string]any{"field_errors": ce})
	case errors.As(err, &pe):
		reportHTTPErrorCode(w, 400, "invalid_pivot", pe.Message, nil)
	default:
		reportHTTPError(w, 400, "Invalid report definition")
	}
}

// reportCalculatedValidate serves POST /reports/calculated/validate: the
// builder's live check of calculated columns against the chosen metrics.
// Body {"calculated": [...], "metrics": [...]}; the answer is always 200
// for a well-formed body: {"valid", "field_errors", "columns"} where columns
// lists each valid column's inputs and display unit.
func (s *Server) reportCalculatedValidate(w http.ResponseWriter, r *http.Request) {
	if s.reportActor(w, r) == nil {
		return
	}
	var b struct {
		Calculated []reporting.CalculatedField `json:"calculated"`
		Metrics    []string                    `json:"metrics"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	if len(b.Calculated) > 4*reporting.CalcMax || len(b.Metrics) > 64 {
		reportHTTPError(w, 400, "Too many columns to check")
		return
	}
	errs := reporting.ValidateCalculated(b.Calculated, b.Metrics)
	bad := map[int]bool{}
	for _, e := range errs {
		bad[e.Index] = true
	}
	type column struct {
		Key    string   `json:"key"`
		Inputs []string `json:"inputs"`
		Unit   string   `json:"unit"`
	}
	columns := []column{}
	for i, f := range b.Calculated {
		if bad[i] {
			continue
		}
		e, err := reporting.ParseCalc(f.Expression, nil)
		if err != nil {
			continue
		}
		columns = append(columns, column{Key: f.Key, Inputs: e.Refs(), Unit: reporting.CalcColumnUnit(f.Unit)})
	}
	if errs == nil {
		errs = reporting.CalcErrors{}
	}
	WriteJSON(w, 200, map[string]any{"valid": len(errs) == 0, "field_errors": errs, "columns": columns})
}

// reportRunPivot serves GET /reports/runs/{id}/sections/{section}/pivot: a
// two-grouping table of a completed run as a pivot (rows=, cols=, metric=,
// top= columns before Other, limit= rows). format=csv|xlsx|pdf downloads
// the whole pivot instead. Same access rules as the section endpoint.
func (s *Server) reportRunPivot(w http.ResponseWriter, r *http.Request) {
	_, v := s.reportReadableRun(w, r, true)
	if v == nil {
		return
	}
	q := r.URL.Query()
	top := 0
	if t := q.Get("top"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n < 1 || n > reporting.PivotTopMax {
			reportHTTPErrorCode(w, 400, "invalid_query", "top must be a whole number from 1 to "+strconv.Itoa(reporting.PivotTopMax), nil)
			return
		}
		top = n
	}
	limit := reportPivotDefaultLimit
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > reportPivotMaxLimit {
			reportHTTPErrorCode(w, 400, "invalid_query", "limit must be a whole number from 1 to "+strconv.Itoa(reportPivotMaxLimit), nil)
			return
		}
		limit = n
	}
	format := strings.ToLower(q.Get("format"))
	switch format {
	case "", "json":
	case "csv", "xlsx":
	case "pdf":
		if !reporting.PDFAvailable {
			reportHTTPErrorCode(w, 400, "invalid_format", "PDF export is not available in the Janus FIPS edition; choose xlsx or csv", nil)
			return
		}
	default:
		reportHTTPErrorCode(w, 400, "invalid_format", "Choose csv, xlsx or pdf", nil)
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
	rows := make([]reporting.Row, 0, t.FullRowCount())
	collect := func(row reporting.Row) error { rows = append(rows, row); return nil }
	var e error
	if source != nil {
		e = source(key, collect)
	} else {
		e = s.Store.ReportRunTableRows(ctx, v, key, collect)
	}
	if errors.Is(e, store.ErrNotFound) {
		reportHTTPErrorCode(w, 410, "expired", "The report's rows are no longer stored; create a new run", nil)
		return
	}
	if e != nil {
		reportStoreError(w, e)
		return
	}
	t.Rows = rows
	p, err := reporting.BuildPivot(result, t, rows, q.Get("rows"), q.Get("cols"), q.Get("metric"), top)
	var pe *reporting.PivotError
	if errors.As(err, &pe) {
		reportHTTPErrorCode(w, 400, "invalid_pivot", pe.Message, map[string]any{"dimensions": reporting.PivotDimensions(result, t)})
		return
	}
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if format != "" && format != "json" {
		doc := reporting.PivotResult(result, p)
		var buf bytes.Buffer
		if err := reporting.ExportPivot(&buf, result, p, format); err != nil {
			reportHTTPError(w, 500, "Pivot export failed")
			return
		}
		name := reporting.DownloadName(doc, format)
		w.Header().Set("Content-Type", reporting.ContentType(format))
		w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(name, `"`, "")+`"`)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		s.audit(r, "report.pivot.download", "report_run", v.ID, nil, map[string]string{"format": format, "section": key, "owner_user_id": v.OwnerUserID})
		_, _ = w.Write(buf.Bytes())
		return
	}
	metrics := []map[string]string{}
	for _, c := range reporting.PivotMetrics(t, reporting.PivotDimensions(result, t)) {
		metrics = append(metrics, map[string]string{"key": c.Key, "label": c.Label, "unit": c.Unit})
	}
	shown := *p
	if len(shown.Body) > limit {
		// The Other groups row stays: it belongs with the totals.
		last := shown.Body[len(shown.Body)-1]
		shown.Body = append([]reporting.PivotRow(nil), shown.Body[:limit]...)
		if last.Other {
			shown.Body = append(shown.Body, last)
		}
	}
	WriteJSON(w, 200, map[string]any{"pivot": shown, "metrics": metrics, "dimensions": reporting.PivotDimensions(result, t), "limit": limit, "has_more": len(p.Body) > limit})
}
