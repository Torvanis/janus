package httpapi

import (
	"errors"
	"net/http"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// Run again sources, reported as rerun.source in the 202 answer.
const (
	// rerunSourceSaved: the saved report's current settings.
	rerunSourceSaved = "saved_report"
	// rerunSourceRun: the run's own frozen definition.
	rerunSourceRun = "run"
)

// reportRerun queues Run again for run v (already checked: the caller may
// change it, it is not active, and it is not someone else's personal
// report).
//
//   - A run of a saved report (for a drill level: its path started at one)
//     runs the report as it is saved now, through the same steps as Run:
//     the caller's access to the saved report, its run-time parameters
//     (answered with the values the run was given) and its period, resolved
//     at enqueue time, so "last 7 days" means the last 7 days now. A saved
//     report the caller can no longer use is refused (403
//     report_access_denied) rather than quietly running old settings.
//   - A drill level re-applies its breadcrumb path (each step is a filter
//     plus a grouping) on top of those current settings. When the current
//     settings rule a step out (reporting.ReapplyDrill), the whole report
//     runs instead and the answer says rerun.drill_dropped, so the reader
//     can tell the person why the breadcrumbs are gone.
//   - An ad hoc run, a run whose saved report was deleted and a drill level
//     whose path started at someone else's run (drilled through a share)
//     run their frozen definition again, path included.
func (s *Server) reportRerun(w http.ResponseWriter, r *http.Request, u *store.User, v *store.ReportRun) {
	ctx := r.Context()
	origin := v
	if v.Drill != nil {
		root, e := s.Store.ReportRunByID(ctx, v.Drill.RootRunID)
		switch {
		case errors.Is(e, store.ErrNotFound):
			origin = nil
		case e != nil:
			reportStoreError(w, e)
			return
		default:
			origin = root
		}
	}
	var saved *store.ReportDefinition
	if origin != nil && origin.ReportID != "" && origin.OwnerUserID == v.OwnerUserID {
		found, e := s.Store.ReportDefinitionByID(ctx, origin.ReportID)
		if e != nil && !errors.Is(e, store.ErrNotFound) {
			reportStoreError(w, e)
			return
		}
		if e == nil {
			saved = found
		}
	}
	if saved == nil {
		s.reportEnqueueReply(w, r, u, v.ReportID, v.Definition, v.Drill, rerunAnswer(rerunSourceRun, false))
		return
	}
	if (!u.IsAdmin() && saved.OwnerUserID != u.ID && !saved.Shared) || !s.reportSavedScope(r, u, saved.Definition) {
		reportHTTPErrorCode(w, http.StatusForbidden, "report_access_denied", "You can no longer use the saved report this run came from.", nil)
		return
	}
	if saved.Definition.Scope == "self" && v.OwnerUserID != u.ID {
		reportHTTPErrorCode(w, http.StatusForbidden, "rerun_not_available", "Running someone else's personal report again is not available.", nil)
		return
	}
	d := saved.Definition
	if len(d.Parameters) > 0 {
		values := rerunParameterValues(d, origin.Definition)
		var ok bool
		if d, ok = s.reportApplyParameters(w, r, u, saved.Definition, &values); !ok {
			return
		}
	}
	if v.Drill == nil {
		s.reportEnqueueReply(w, r, u, saved.ID, d, nil, rerunAnswer(rerunSourceSaved, false))
		return
	}
	steps := make([]reporting.DrillStep, 0, len(v.Drill.Path))
	for _, p := range v.Drill.Path {
		steps = append(steps, reporting.DrillStep{Dimension: p.Dimension, Value: p.Value, NextDimension: p.NextDimension})
	}
	if drilled, ok := reporting.ReapplyDrill(d, origin.Definition, steps); ok {
		s.reportEnqueueReply(w, r, u, "", drilled, v.Drill, rerunAnswer(rerunSourceSaved, false))
		return
	}
	s.reportEnqueueReply(w, r, u, saved.ID, d, nil, rerunAnswer(rerunSourceSaved, true))
}

func rerunAnswer(source string, drillDropped bool) map[string]any {
	return map[string]any{"rerun": map[string]any{"source": source, "drill_dropped": drillDropped}}
}

// rerunParameterValues answers a saved report's current run-time
// parameters with the values an earlier run of it was given (ran is that
// run's frozen definition). A relative period answers as itself, so it
// resolves to now again.
func rerunParameterValues(saved, ran reporting.Definition) reporting.ParameterValues {
	var v reporting.ParameterValues
	if reporting.HasParameter(saved, reporting.ParameterTeam) {
		v.TeamID = ran.TeamID
	}
	if reporting.HasParameter(saved, reporting.ParameterModel) {
		v.Models = append([]string(nil), ran.Filters["model"]...)
	}
	if reporting.HasParameter(saved, reporting.ParameterPeriod) {
		v.Period = ran.SourcePeriod
		if v.Period == "" {
			v.Period = ran.Period
		}
		if v.Period == "custom" {
			v.Start, v.End = ran.Start, ran.End
		}
	}
	return v
}
