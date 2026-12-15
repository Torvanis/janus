package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

func reportHTTPError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]any{"error": map[string]string{"message": message}})
}

// reportHTTPErrorCode writes {"error":{"code","message",...extra}}; extra
// carries typed details such as cause, suggested_fix and estimate.
func reportHTTPErrorCode(w http.ResponseWriter, status int, code, message string, extra map[string]any) {
	body := map[string]any{"code": code, "message": message}
	for k, v := range extra {
		body[k] = v
	}
	WriteJSON(w, status, map[string]any{"error": body})
}

// reportMaxActiveRuns is how many queued or running runs one user may have.
const reportMaxActiveRuns = 10

func reportStoreError(w http.ResponseWriter, err error) {
	status := 500
	if errors.Is(err, store.ErrNotFound) {
		status = 404
	}
	if errors.Is(err, store.ErrReportConflict) {
		status = 409
	}
	reportHTTPError(w, status, "Report operation unavailable")
}
func reportDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		reportHTTPError(w, 400, "Invalid report request")
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		reportHTTPError(w, 400, "Expected one JSON object")
		return false
	}
	return true
}

// reportDecodeOptional is reportDecode for endpoints whose body is optional:
// an empty body is treated as {}.
func reportDecodeOptional(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err == io.EOF {
		return true
	} else if err != nil {
		reportHTTPError(w, 400, "Invalid report request")
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		reportHTTPError(w, 400, "Expected one JSON object")
		return false
	}
	return true
}

func (s *Server) reportActor(w http.ResponseWriter, r *http.Request) *store.User {
	u := UserFrom(r.Context())
	if u == nil {
		reportHTTPError(w, 401, "Sign in required")
		return nil
	}
	fresh, e := s.Store.UserByID(r.Context(), u.ID)
	if e != nil || !fresh.IsActive {
		reportHTTPError(w, 403, "Report access denied")
		return nil
	}
	return fresh
}
func (s *Server) reportScope(r *http.Request, u *store.User, d reporting.Definition) bool {
	_, e := s.Store.ResolveReportScope(r.Context(), u.ID, d)
	return e == nil
}
func (s *Server) reportValid(w http.ResponseWriter, r *http.Request, u *store.User, d reporting.Definition) bool {
	if err := reporting.Validate(d); err != nil {
		reportDefinitionProblem(w, err)
		return false
	}
	if !s.reportScope(r, u, d) {
		reportHTTPError(w, 403, "Report scope denied")
		return false
	}
	return true
}

// reportSavedScope is reportScope for a saved definition: one whose team
// is a run-time parameter is usable by anyone who may report on at least
// one team (the chosen team is checked at run time).
func (s *Server) reportSavedScope(r *http.Request, u *store.User, d reporting.Definition) bool {
	if !reporting.HasParameter(d, reporting.ParameterTeam) {
		return s.reportScope(r, u, d)
	}
	if u.IsAdmin() || s.reportScope(r, u, d) {
		return true
	}
	teams, e := s.Store.TeamsForUser(r.Context(), u.ID)
	if e != nil {
		return false
	}
	for _, t := range teams {
		check := d
		check.TeamID = t.ID
		if s.reportScope(r, u, check) {
			return true
		}
	}
	return false
}

// reportApplyParameters answers a saved definition's run-time parameters
// with the runner's values, validated against the runner's access. It
// writes the error response and returns false when the values are refused.
func (s *Server) reportApplyParameters(w http.ResponseWriter, r *http.Request, u *store.User, saved reporting.Definition, v *reporting.ParameterValues) (reporting.Definition, bool) {
	if v == nil {
		reportHTTPErrorCode(w, 400, "parameters_required", "This report asks for values before it runs.", map[string]any{"parameters": saved.Parameters})
		return saved, false
	}
	d, e := s.Store.ResolveReportParameters(r.Context(), u.ID, saved, *v)
	var pe *store.ReportParameterError
	switch {
	case errors.As(e, &pe):
		reportHTTPErrorCode(w, 400, "invalid_parameters", pe.Message, map[string]any{"parameters": saved.Parameters})
		return saved, false
	case errors.Is(e, store.ErrReportScopeDenied):
		reportHTTPError(w, 403, "Report scope denied")
		return saved, false
	case e != nil:
		reportStoreError(w, e)
		return saved, false
	}
	return d, true
}

func (s *Server) mountReportRoutes(r chi.Router) {
	r.Get("/reports/catalog", s.reportCatalog)
	r.Get("/reports/options", s.reportOptions)
	r.Get("/reports/budgets", s.reportBudgets)
	r.Post("/reports/budgets", s.reportBudgets)
	r.Put("/reports/budgets/{id}", s.reportBudgets)
	r.Delete("/reports/budgets/{id}", s.reportBudgets)
	r.Get("/reports/schedules", s.reportSchedules)
	r.Post("/reports/schedules", s.gateFeature("reports_scheduled", s.gateCreate("report schedule", s.reportSchedules)))
	r.Put("/reports/schedules/{id}", s.reportSchedules)
	r.Delete("/reports/schedules/{id}", s.reportSchedules)
	r.Get("/reports/estimate", s.reportEstimate)
	r.Post("/reports/estimate", s.reportEstimate)
	r.Get("/reports/runs", s.reportRuns)
	r.Post("/reports/runs", s.reportRuns)
	r.Get("/reports/runs/{id}", s.reportRuns)
	r.Post("/reports/runs/{id}/cancel", s.reportRuns)
	r.Post("/reports/runs/{id}/retry", s.reportRuns)
	r.Post("/reports/runs/{id}/rerun", s.reportRuns)
	r.Get("/reports/runs/{id}/download", s.reportRuns)
	s.mountReportResultRoutes(r)
	s.mountReportCalcPivotRoutes(r)
	s.mountReportDeliveryRoutes(r)
	s.mountReportViewRoutes(r)
	r.Post("/reports/runs/{id}/drill", s.reportDrill)
	s.mountReportTemplateRoutes(r)
	r.Get("/reports", s.reportDefinitions)
	r.Post("/reports", s.gateCreate("report", s.reportDefinitions))
	r.Put("/reports/{id}", s.reportDefinitions)
	r.Delete("/reports/{id}", s.reportDefinitions)
}
func (s *Server) reportRunAllowed(r *http.Request, u *store.User, v store.ReportRun) bool {
	// Administrators may inspect the owner's frozen self results, never rerun under that owner.
	return u.IsAdmin() || (v.OwnerUserID == u.ID && s.reportScope(r, u, v.Definition))
}
func (s *Server) reportRunView(v store.ReportRun) store.ReportRun {
	v.LeaseToken = ""
	if s.Config != nil && s.Config.LocalOnly {
		v.Definition = reporting.RedactCosts(reporting.Result{Definition: v.Definition}).Definition
		if v.Result != nil {
			clean := reporting.RedactCosts(*v.Result)
			v.Result = &clean
		}
	}
	return v
}
func (s *Server) reportEnqueue(w http.ResponseWriter, r *http.Request, u *store.User, reportID string, d reporting.Definition) {
	s.reportEnqueueDrill(w, r, u, reportID, d, nil)
}

// reportEnqueueDrill is reportEnqueue for a run that carries a drill-down
// path (nil: an ordinary run). The definition is validated against the
// caller's current access either way.
func (s *Server) reportEnqueueDrill(w http.ResponseWriter, r *http.Request, u *store.User, reportID string, d reporting.Definition, drill *store.ReportDrill) {
	s.reportEnqueueReply(w, r, u, reportID, d, drill, nil)
}

// reportEnqueueReply is reportEnqueueDrill with extra fields in the 202
// answer next to "run".
func (s *Server) reportEnqueueReply(w http.ResponseWriter, r *http.Request, u *store.User, reportID string, d reporting.Definition, drill *store.ReportDrill, extra map[string]any) {
	if !s.reportValid(w, r, u, d) {
		return
	}
	// Pre-flight: refuse a run that cannot fit before it is queued.
	if _, e := s.Store.PreflightReportRun(r.Context(), u.ID, d, time.Now().UTC()); e != nil {
		var tooLarge *store.ReportTooLargeError
		if errors.As(e, &tooLarge) {
			reportHTTPErrorCode(w, 422, store.ReportCauseTooLarge, tooLarge.Failure.Message, map[string]any{
				"cause": store.ReportCauseTooLarge, "suggested_fix": tooLarge.Failure.Fix, "estimate": tooLarge.Estimate})
			return
		}
		reportStoreError(w, e)
		return
	}
	var v *store.ReportRun
	var e error
	if drill != nil {
		v, e = s.Store.EnqueueReportDrill(r.Context(), u.ID, reportID, d, reportMaxActiveRuns, drill)
	} else {
		v, e = s.Store.EnqueueReportLimited(r.Context(), u.ID, reportID, d, reportMaxActiveRuns)
	}
	if errors.Is(e, store.ErrReportActiveLimit) {
		reportHTTPErrorCode(w, 429, "too_many_active", "You already have "+strconv.Itoa(reportMaxActiveRuns)+" reports queued or running. Wait for one to finish or cancel one.", map[string]any{"limit": reportMaxActiveRuns})
		return
	}
	if e != nil {
		reportStoreError(w, e)
		return
	}
	if drill != nil {
		step := drill.Path[len(drill.Path)-1]
		s.audit(r, "report.drill", "report_run", v.ID, nil, map[string]any{"report_id": reportID, "parent_run_id": drill.ParentRunID,
			"root_run_id": drill.RootRunID, "depth": len(drill.Path), "dimension": step.Dimension, "value": step.Value, "next_dimension": step.NextDimension})
	} else {
		s.audit(r, "report.run", "report_run", v.ID, nil, map[string]string{"report_id": reportID})
	}
	runs := []store.ReportRun{*v}
	_ = s.Store.FillReportQueuePositions(r.Context(), runs)
	resp := map[string]any{"run": s.reportRunView(runs[0])}
	for k, x := range extra {
		resp[k] = x
	}
	WriteJSON(w, 202, resp)
}

// reportRunList serves GET /reports/runs: the caller's runs, newest first,
// paged with limit/cursor. Administrators may pass all=true for every
// owner's runs or owner_user_id=<id> for one owner's.
func (s *Server) reportRunList(w http.ResponseWriter, r *http.Request, u *store.User) {
	q := r.URL.Query()
	query := store.ReportRunQuery{OwnerUserID: u.ID, Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			reportHTTPErrorCode(w, 400, "invalid_limit", "limit must be a positive whole number", nil)
			return
		}
		query.Limit = n
	}
	all := q.Get("all") == "true" || q.Get("all") == "1"
	owner := q.Get("owner_user_id")
	if (all || (owner != "" && owner != u.ID)) && !u.IsAdmin() {
		reportHTTPErrorCode(w, 403, "admin_required", "Only administrators can list other users' reports", nil)
		return
	}
	if all {
		query.OwnerUserID = ""
	}
	if owner != "" {
		query.OwnerUserID = owner
	}
	if v := q.Get("status"); v != "" {
		for _, st := range strings.Split(v, ",") {
			st = strings.TrimSpace(st)
			if st == "active" {
				query.Statuses = append(query.Statuses, "queued", "running")
				continue
			}
			if !slices.Contains([]string{"queued", "running", "complete", "failed", "cancelled", "expired"}, st) {
				reportHTTPErrorCode(w, 400, "invalid_status", "status must be a comma list of queued, running, complete, failed, cancelled, expired or active", nil)
				return
			}
			query.Statuses = append(query.Statuses, st)
		}
	}
	page, next, e := s.Store.ListReportRunsPage(r.Context(), query)
	if errors.Is(e, store.ErrReportCursor) {
		reportHTTPErrorCode(w, 400, "invalid_cursor", "The page cursor is not valid; start from the first page", nil)
		return
	}
	if e != nil {
		reportStoreError(w, e)
		return
	}
	// Owners only see runs their current access still covers. Scope depends
	// only on (scope, team), so resolve each combination once per request.
	allowed := map[string]bool{}
	out := make([]store.ReportRun, 0, len(page))
	for _, v := range page {
		if !u.IsAdmin() {
			if v.OwnerUserID != u.ID {
				continue
			}
			key := v.Definition.Scope + "\x00" + v.Definition.TeamID
			ok, seen := allowed[key]
			if !seen {
				ok = s.reportScope(r, u, v.Definition)
				allowed[key] = ok
			}
			if !ok {
				continue
			}
		}
		out = append(out, v)
	}
	if e := s.Store.FillReportQueuePositions(r.Context(), out); e != nil {
		reportStoreError(w, e)
		return
	}
	for i := range out {
		out[i] = s.reportRunView(out[i])
	}
	var cursor any
	if next != "" {
		cursor = next
	}
	WriteJSON(w, 200, map[string]any{"runs": out, "next_cursor": cursor, "has_more": next != ""})
}

func (s *Server) reportRuns(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	if id == "" && r.Method == "GET" {
		s.reportRunList(w, r, u)
		return
	}
	if id == "" {
		var b struct {
			Definition reporting.Definition `json:"definition"`
			ReportID   string               `json:"report_id"`
			// Parameters answers a saved report's run-time prompts; the
			// run's definition is then the saved one with these values.
			Parameters *reporting.ParameterValues `json:"parameters"`
		}
		if !reportDecode(w, r, &b) {
			return
		}
		d := b.Definition
		if b.ReportID != "" {
			saved, e := s.Store.ReportDefinitionByID(ctx, b.ReportID)
			if e != nil {
				reportStoreError(w, e)
				return
			}
			if (!u.IsAdmin() && saved.OwnerUserID != u.ID && !saved.Shared) || !s.reportSavedScope(r, u, saved.Definition) {
				reportHTTPError(w, 403, "Report access denied")
				return
			}
			if len(saved.Definition.Parameters) > 0 {
				var ok bool
				if d, ok = s.reportApplyParameters(w, r, u, saved.Definition, b.Parameters); !ok {
					return
				}
			} else if b.Parameters != nil && !b.Parameters.Empty() {
				reportHTTPErrorCode(w, 400, "invalid_parameters", "This report has no run-time parameters.", nil)
				return
			}
		} else if b.Parameters != nil && !b.Parameters.Empty() {
			reportHTTPErrorCode(w, 400, "invalid_parameters", "Parameters apply to saved reports only.", nil)
			return
		}
		s.reportEnqueue(w, r, u, b.ReportID, d)
		return
	}
	v, e := s.Store.ReportRunByID(ctx, id)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	ok, share := s.reportRunAccess(w, r, u, v)
	if !ok {
		return
	}
	// People who see the run through a share may read it, not change it.
	if share != nil && (strings.HasSuffix(r.URL.Path, "/cancel") || strings.HasSuffix(r.URL.Path, "/retry") || strings.HasSuffix(r.URL.Path, "/rerun")) {
		reportHTTPError(w, 403, "Only the person who ran this report can change it")
		return
	}
	if strings.HasSuffix(r.URL.Path, "/download") {
		s.reportDownload(w, r, *v)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/cancel") {
		var b struct{}
		if !reportDecode(w, r, &b) {
			return
		}
		if e = s.Store.CancelReportRun(ctx, id); e != nil {
			reportStoreError(w, e)
			return
		}
		v, e = s.Store.ReportRunByID(ctx, id)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		s.audit(r, "report.cancel", "report_run", id, nil, nil)
	} else if strings.HasSuffix(r.URL.Path, "/retry") {
		var b struct{}
		if !reportDecode(w, r, &b) {
			return
		}
		if v.Status != "failed" && v.Status != "cancelled" && v.Status != "expired" {
			reportHTTPErrorCode(w, 409, "not_retryable", "Only failed, canceled or expired runs can be retried", map[string]any{"status": v.Status})
			return
		}
		if !v.Retryable {
			// The same frozen definition fails the same way again: say why
			// and what to change instead of queueing a doomed run.
			reportHTTPErrorCode(w, 409, "not_retryable", "This run would fail again for the same reason. "+v.Error, map[string]any{
				"cause": v.ErrorCode, "suggested_fix": v.SuggestedFix})
			return
		}
		// A retried drill-down keeps its breadcrumbs.
		s.reportEnqueueDrill(w, r, u, v.ReportID, v.Definition, v.Drill)
		return
	} else if strings.HasSuffix(r.URL.Path, "/rerun") {
		// Run again: a run of a saved report runs the report as it is
		// saved now; any other run (ad hoc, or its saved report deleted)
		// runs its frozen definition again. A drill level keeps its
		// breadcrumbs (the new run takes the last step's place); see
		// reportRerun.
		var b struct{}
		if !reportDecode(w, r, &b) {
			return
		}
		if v.Status == "queued" || v.Status == "running" {
			reportHTTPErrorCode(w, 409, "run_active", "This report is still running.", map[string]any{"status": v.Status})
			return
		}
		// A personal report covers its owner; run by someone else it would
		// quietly show their own usage instead.
		if v.Definition.Scope == "self" && v.OwnerUserID != u.ID {
			reportHTTPErrorCode(w, 403, "rerun_not_available", "Running someone else's personal report again is not available.", nil)
			return
		}
		s.reportRerun(w, r, u, v)
		return
	}
	runs := []store.ReportRun{*v}
	if e := s.Store.FillReportQueuePositions(ctx, runs); e != nil {
		reportStoreError(w, e)
		return
	}
	s.auditReportView(r, u, *v)
	s.auditReportShareView(r, u, share)
	view := s.reportRunView(runs[0])
	resp := map[string]any{"run": view}
	if share != nil {
		// The reader shows who shared it, until when, and labels snapshots.
		resp["share"] = share
	}
	WriteJSON(w, 200, resp)
}
func (s *Server) reportDownload(w http.ResponseWriter, r *http.Request, v store.ReportRun) {
	if v.Status == "expired" || !v.ExpiresAt.After(time.Now()) {
		reportHTTPError(w, 410, "Report expired; create a new run")
		return
	}
	if v.Status != "complete" || v.Result == nil {
		reportHTTPError(w, 409, "Report is not complete")
		return
	}
	format := r.URL.Query().Get("format")
	if format == "pdf" && !reporting.PDFAvailable {
		reportHTTPError(w, 400, "PDF export is not available in the Janus FIPS edition; choose xlsx, csv or json")
		return
	}
	if !slices.Contains(reporting.Formats(), format) {
		reportHTTPError(w, 400, "Choose "+strings.Join(reporting.Formats(), ", "))
		return
	}
	// Results v2: a paged result is a summary; export every row.
	full, e := s.Store.ReportRunFullResult(r.Context(), &v)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	v.Result = full
	v = s.reportRunView(v)
	f, e := os.CreateTemp("", "janus-report-*")
	if e != nil {
		reportStoreError(w, e)
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if e = reporting.Export(f, *v.Result, format); e != nil {
		reportHTTPError(w, 500, "Report export failed")
		return
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		reportStoreError(w, e)
		return
	}
	info, e := f.Stat()
	if e != nil {
		reportStoreError(w, e)
		return
	}
	name := reporting.DownloadName(*v.Result, format)
	w.Header().Set("Content-Type", reporting.ContentType(format))
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, name, info.ModTime(), f)
	s.audit(r, "report.download", "report_run", v.ID, nil, map[string]string{"format": format})
}
func (s *Server) reportDefinitionView(v store.ReportDefinition) store.ReportDefinition {
	if s.Config != nil && s.Config.LocalOnly {
		v.Definition = reporting.RedactCosts(reporting.Result{Definition: v.Definition}).Definition
	}
	return v
}
func (s *Server) reportDefinitions(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	if r.Method == "GET" {
		all, e := s.Store.ListReportDefinitions(ctx)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		out := []store.ReportDefinition{}
		for _, v := range all {
			if (u.IsAdmin() || v.OwnerUserID == u.ID || v.Shared) && s.reportSavedScope(r, u, v.Definition) {
				out = append(out, s.reportDefinitionView(v))
			}
		}
		WriteJSON(w, 200, map[string]any{"reports": out})
		return
	}
	var old *store.ReportDefinition
	if id != "" {
		var e error
		old, e = s.Store.ReportDefinitionByID(ctx, id)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		if (!u.IsAdmin() && old.OwnerUserID != u.ID) || !s.reportSavedScope(r, u, old.Definition) {
			reportHTTPError(w, 403, "Report access denied")
			return
		}
	}
	if r.Method == "DELETE" {
		if e := s.Store.DeleteReportDefinition(ctx, id); e != nil {
			reportStoreError(w, e)
			return
		}
		s.audit(r, "report.delete", "report", id, old, nil)
		w.WriteHeader(204)
		return
	}
	var body struct {
		Definition reporting.Definition `json:"definition"`
		Shared     bool                 `json:"shared"`
		Revision   int                  `json:"revision"`
	}
	if !reportDecode(w, r, &body) || !s.reportValid(w, r, u, body.Definition) {
		return
	}
	v := store.ReportDefinition{OwnerUserID: u.ID, Definition: body.Definition, Shared: body.Shared}
	status := 201
	if old != nil {
		v = *old
		v.Definition = body.Definition
		v.Shared = body.Shared
		v.Revision = body.Revision
		status = 200
	}
	if e := s.Store.SaveReportDefinitionBy(ctx, &v, u.ID); e != nil {
		reportStoreError(w, e)
		return
	}
	s.audit(r, "report.save", "report", v.ID, old, v)
	WriteJSON(w, status, map[string]any{"report": s.reportDefinitionView(v)})
}
