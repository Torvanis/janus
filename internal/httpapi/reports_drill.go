package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// reportDrill serves POST /reports/runs/{id}/drill: a derived run of a
// completed run, narrowed to one value of one dimension (a value the run's
// result actually shows) and grouped by another dimension. It goes through
// the normal run path, so the caller's current scope, the definition rules,
// the pre-flight size check and the active-run limit all apply again; the
// new run belongs to the caller and records its drill-down path.
func (s *Server) reportDrill(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var b struct {
		// Table is the result table the value was picked in: "main" (the
		// default) or a section's table key.
		Table         string `json:"table"`
		Dimension     string `json:"dimension"`
		Value         string `json:"value"`
		NextDimension string `json:"next_dimension"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	if b.Table == "" {
		b.Table = reporting.MainTable
	}
	parent, e := s.Store.ReportRunByID(r.Context(), chi.URLParam(r, "id"))
	if e != nil {
		reportStoreError(w, e)
		return
	}
	if ok, _ := s.reportRunAccess(w, r, u, parent); !ok {
		return
	}
	if parent.Status != "complete" || parent.Result == nil {
		reportHTTPErrorCode(w, http.StatusConflict, "drill_not_ready", "Drill-down is available once the report has finished.", map[string]any{"status": parent.Status})
		return
	}
	// A personal report covers its owner; run under someone else it would
	// quietly show the other person's own usage instead.
	if parent.Definition.Scope == "self" && parent.OwnerUserID != u.ID {
		reportHTTPErrorCode(w, http.StatusForbidden, "drill_not_available", "Drill-down on someone else's personal report is not available.", nil)
		return
	}
	if parent.Drill != nil && len(parent.Drill.Path) >= reporting.DrillMaxDepth {
		reportHTTPErrorCode(w, http.StatusUnprocessableEntity, "drill_too_deep",
			"You can drill down at most "+strconv.Itoa(reporting.DrillMaxDepth)+" levels. Go back a level to drill another way.", map[string]any{"max_depth": reporting.DrillMaxDepth})
		return
	}
	if err := reporting.ValidateDrill(parent.Definition, b.Dimension, b.Value, b.NextDimension); err != nil {
		reportHTTPErrorCode(w, http.StatusBadRequest, "invalid_drill", "This drill-down is not valid: "+err.Error()+".", nil)
		return
	}
	label, e := s.Store.ReportRunDrillLabel(r.Context(), parent, b.Table, b.Dimension, b.Value)
	if errors.Is(e, store.ErrNotFound) {
		reportHTTPErrorCode(w, http.StatusUnprocessableEntity, "drill_value_not_in_result", "That value is not in this report's results.", nil)
		return
	}
	if e != nil {
		reportStoreError(w, e)
		return
	}
	drill, e := store.NextReportDrill(parent, store.ReportDrillStep{Dimension: b.Dimension, Value: b.Value, Label: label, NextDimension: b.NextDimension})
	if e != nil {
		reportStoreError(w, e)
		return
	}
	s.reportEnqueueDrill(w, r, u, "", reporting.DrillDefinition(parent.Definition, b.Dimension, b.Value, b.NextDimension), drill)
}
