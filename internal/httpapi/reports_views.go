package httpapi

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/store"
)

// Saved views of a saved report's results (per person): GET returns the
// caller's view ({"view": null} when none), PUT saves it, DELETE resets it.
// Only someone who may open the saved report may keep a view of it; a view
// holds presentation only (hidden columns, sort, search), never data.
func (s *Server) mountReportViewRoutes(r chi.Router) {
	r.Get("/reports/{id}/view", s.reportView)
	r.Put("/reports/{id}/view", s.reportView)
	r.Delete("/reports/{id}/view", s.reportView)
}

func (s *Server) reportView(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	saved, e := s.Store.ReportDefinitionByID(ctx, id)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	if (!u.IsAdmin() && saved.OwnerUserID != u.ID && !saved.Shared) || !s.reportSavedScope(r, u, saved.Definition) {
		reportHTTPError(w, 403, "Report access denied")
		return
	}
	switch r.Method {
	case http.MethodGet:
		v, e := s.Store.ReportViewFor(ctx, u.ID, id)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		WriteJSON(w, 200, map[string]any{"view": v})
	case http.MethodPut:
		var b struct {
			View store.ReportView `json:"view"`
		}
		if !reportDecode(w, r, &b) {
			return
		}
		v, e := s.Store.SaveReportView(ctx, u.ID, id, b.View)
		if errors.Is(e, store.ErrReportViewInvalid) {
			reportHTTPErrorCode(w, 400, "invalid_view", e.Error(), nil)
			return
		}
		if e != nil {
			reportStoreError(w, e)
			return
		}
		WriteJSON(w, 200, map[string]any{"view": v})
	default:
		if e := s.Store.DeleteReportView(ctx, u.ID, id); e != nil {
			reportStoreError(w, e)
			return
		}
		w.WriteHeader(204)
	}
}
