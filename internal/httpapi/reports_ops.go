package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/store"
)

// Report operations (admin), retention settings, definition versions and
// report.view auditing.
//
//	GET  /api/v1/admin/reports/operations              queue, running runs, failures, hourly summaries, slots
//	GET  /api/v1/admin/reports/retention               retention settings
//	PUT  /api/v1/admin/reports/retention               change retention settings
//	POST /api/v1/admin/reports/runs/{id}/retry         run a failed run again for its owner
//	GET  /api/v1/reports/{id}/revisions                a saved report's versions, newest first
//	GET  /api/v1/reports/{id}/revisions/{n}            one version
//	POST /api/v1/reports/{id}/revisions/{n}/restore    make version n current (writes a new version)
//
// Canceling from the operations page uses POST /api/v1/reports/runs/{id}/cancel
// (administrators may cancel any run). Retrying uses the admin route above:
// the user route re-runs under the caller's own access, which for another
// person's run would change whose data the report reads.

func (s *Server) mountReportOpsAdminRoutes(r chi.Router) {
	r.Get("/admin/reports/operations", s.handleReportOperations)
	r.Get("/admin/reports/retention", s.handleReportRetention)
	r.Put("/admin/reports/retention", s.handleReportRetention)
	r.Post("/admin/reports/runs/{id}/retry", s.handleAdminReportRetry)
	s.mountReportDeliveryAdminRoutes(r)
}

func (s *Server) mountReportRevisionRoutes(r chi.Router) {
	r.Get("/reports/{id}/revisions", s.handleReportRevisions)
	r.Get("/reports/{id}/revisions/{n}", s.handleReportRevisions)
	r.Post("/reports/{id}/revisions/{n}/restore", s.handleReportRevisionRestore)
}

func (s *Server) handleReportOperations(w http.ResponseWriter, r *http.Request) {
	snap, err := s.Store.ReportOperations(r.Context(), time.Now())
	if err != nil {
		reportStoreError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, snap)
}

func (s *Server) handleReportRetention(w http.ResponseWriter, r *http.Request) {
	before, err := s.Store.ReportRetention(r.Context())
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if r.Method == http.MethodGet {
		WriteJSON(w, http.StatusOK, map[string]any{"retention": before, "defaults": store.DefaultReportRetention()})
		return
	}
	var body store.ReportRetentionSettings
	if !reportDecode(w, r, &body) {
		return
	}
	if err := s.Store.SetReportRetention(r.Context(), body); err != nil {
		var ve *store.ValidationError
		if errors.As(err, &ve) {
			reportHTTPErrorCode(w, http.StatusBadRequest, "invalid_retention", ve.Message, nil)
			return
		}
		reportStoreError(w, err)
		return
	}
	after, err := s.Store.ReportRetention(r.Context())
	if err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.retention.save", "system", store.SettingReportRetention, before, after)
	WriteJSON(w, http.StatusOK, map[string]any{"retention": after, "defaults": store.DefaultReportRetention()})
}

// handleAdminReportRetry queues a failed, canceled or expired run again for
// its owner, under the owner's current access.
func (s *Server) handleAdminReportRetry(w http.ResponseWriter, r *http.Request) {
	var b struct{}
	if !reportDecode(w, r, &b) {
		return
	}
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	v, err := s.Store.ReportRunByID(ctx, id)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if v.Status != "failed" && v.Status != "cancelled" && v.Status != "expired" {
		reportHTTPErrorCode(w, http.StatusConflict, "not_retryable", "Only failed, canceled or expired runs can be retried", map[string]any{"status": v.Status})
		return
	}
	if !v.Retryable {
		reportHTTPErrorCode(w, http.StatusConflict, "not_retryable", "This run would fail again for the same reason. "+v.Error, map[string]any{"cause": v.ErrorCode, "suggested_fix": v.SuggestedFix})
		return
	}
	owner, err := s.Store.UserByID(ctx, v.OwnerUserID)
	if err != nil || !owner.IsActive {
		reportHTTPErrorCode(w, http.StatusConflict, "owner_inactive", "The person who requested this report can no longer run reports", nil)
		return
	}
	if _, e := s.Store.ResolveReportScope(ctx, owner.ID, v.Definition); e != nil {
		reportHTTPErrorCode(w, http.StatusConflict, "access_changed", "The owner's access changed; they need to review the report before it runs again", nil)
		return
	}
	run, err := s.Store.EnqueueReportLimited(ctx, owner.ID, v.ReportID, v.Definition, reportMaxActiveRuns)
	if errors.Is(err, store.ErrReportActiveLimit) {
		reportHTTPErrorCode(w, http.StatusTooManyRequests, "too_many_active", "The owner already has "+strconv.Itoa(reportMaxActiveRuns)+" reports queued or running", map[string]any{"limit": reportMaxActiveRuns})
		return
	}
	if err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.run", "report_run", run.ID, nil, map[string]string{"report_id": v.ReportID, "retry_of": v.ID, "owner_user_id": owner.ID, "by": "administrator"})
	runs := []store.ReportRun{*run}
	_ = s.Store.FillReportQueuePositions(ctx, runs)
	WriteJSON(w, http.StatusAccepted, map[string]any{"run": s.reportRunView(runs[0])})
}

// auditReportView records report.view when someone opens a run they do not
// own (an administrator reading another person's run), or every view when
// the "audit all views" setting is on. Repeated views of one run by one
// person are recorded at most once a minute (the result page polls).
func (s *Server) auditReportView(r *http.Request, u *store.User, v store.ReportRun) {
	if u == nil || r.Method != http.MethodGet {
		return
	}
	if v.OwnerUserID == u.ID {
		ret, err := s.Store.ReportRetention(r.Context())
		if err != nil || !ret.AuditAllViews {
			return
		}
	}
	if s.RateLimits != nil {
		if ok, _ := s.RateLimits.Allow("report-view:"+u.ID+"|"+v.ID, 1, time.Now()); !ok {
			return
		}
	}
	s.audit(r, "report.view", "report_run", v.ID, nil, map[string]string{"owner_user_id": v.OwnerUserID, "report_id": v.ReportID, "status": v.Status})
}

// reportRevisionAccess loads a definition the caller may see (write: may edit).
func (s *Server) reportRevisionAccess(w http.ResponseWriter, r *http.Request, u *store.User, write bool) *store.ReportDefinition {
	def, err := s.Store.ReportDefinitionByID(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return nil
	}
	allowed := u.IsAdmin() || def.OwnerUserID == u.ID || (!write && def.Shared)
	if !allowed || !s.reportScope(r, u, def.Definition) {
		reportHTTPError(w, http.StatusForbidden, "Report access denied")
		return nil
	}
	return def
}

func (s *Server) reportRevisionView(v store.ReportDefinitionRevision) store.ReportDefinitionRevision {
	v.Definition = s.reportDefinitionView(store.ReportDefinition{Definition: v.Definition}).Definition
	return v
}

func (s *Server) handleReportRevisions(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	def := s.reportRevisionAccess(w, r, u, false)
	if def == nil {
		return
	}
	if raw := chi.URLParam(r, "n"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			reportHTTPErrorCode(w, http.StatusBadRequest, "invalid_revision", "Version must be a positive whole number", nil)
			return
		}
		v, err := s.Store.ReportDefinitionRevisionByNumber(r.Context(), def.ID, n)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"revision": s.reportRevisionView(*v)})
		return
	}
	list, err := s.Store.ListReportDefinitionRevisions(r.Context(), def.ID)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	for i := range list {
		list[i] = s.reportRevisionView(list[i])
	}
	WriteJSON(w, http.StatusOK, map[string]any{"revisions": list, "current_revision": def.Revision})
}

func (s *Server) handleReportRevisionRestore(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	def := s.reportRevisionAccess(w, r, u, true)
	if def == nil {
		return
	}
	var body struct {
		// Revision is the current revision the caller saw (0 = do not check).
		Revision int `json:"revision"`
	}
	if !reportDecode(w, r, &body) {
		return
	}
	n, err := strconv.Atoi(chi.URLParam(r, "n"))
	if err != nil || n < 1 {
		reportHTTPErrorCode(w, http.StatusBadRequest, "invalid_revision", "Version must be a positive whole number", nil)
		return
	}
	target, err := s.Store.ReportDefinitionRevisionByNumber(r.Context(), def.ID, n)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if n == def.Revision {
		reportHTTPErrorCode(w, http.StatusConflict, "already_current", "This version is already the current one", nil)
		return
	}
	// The restored settings must still be valid and within the caller's access.
	if !s.reportValid(w, r, u, target.Definition) {
		return
	}
	restored, err := s.Store.RestoreReportDefinitionRevision(r.Context(), def.ID, n, body.Revision, u.ID)
	if errors.Is(err, store.ErrReportConflict) {
		reportHTTPErrorCode(w, http.StatusConflict, "report_changed", "This report changed since you opened it. Reload the versions and try again.", nil)
		return
	}
	if err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.definition.restore", "report", def.ID, def, map[string]any{"restored_from": n, "revision": restored.Revision, "definition": restored.Definition})
	WriteJSON(w, http.StatusOK, map[string]any{"report": s.reportDefinitionView(*restored)})
}
