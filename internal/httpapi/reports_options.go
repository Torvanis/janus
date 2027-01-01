package httpapi

import (
	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) reportCatalog(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	c := reporting.GetCatalog()
	if !u.IsAdmin() {
		// Security and credential reports cover the whole organization:
		// only administrators see them.
		templates := []reporting.Definition{}
		for _, d := range c.Templates {
			if !reporting.AdminOnly(d) {
				templates = append(templates, d)
			}
		}
		c.Templates = templates
	}
	if s.Config != nil && s.Config.LocalOnly {
		metrics := []reporting.CatalogItem{}
		for _, m := range c.Metrics {
			if m.ID != "cost_usd" && m.ID != "classifier_cost_usd" {
				metrics = append(metrics, m)
			}
		}
		c.Metrics = metrics
		// Finance templates show money only; with costs off they would
		// produce nothing, so they are not offered.
		templates := []reporting.Definition{}
		for _, d := range c.Templates {
			if !reporting.IsFinanceFamily(d.Template) {
				templates = append(templates, reporting.RedactCosts(reporting.Result{Definition: d}).Definition)
			}
		}
		c.Templates = templates
	}
	WriteJSON(w, 200, c)
}

// reportOptions serves the builder's filter values: bounded to a recent window
// (days, default 90), at most limit per dimension (default 200), optionally
// narrowed by q (substring of value or name) and dim (comma-separated
// dimensions). truncated[dim] means more values exist: search with q.
func (s *Server) reportOptions(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	query := r.URL.Query()
	d := reporting.GetCatalog().Templates[1]
	d.Scope = query.Get("scope")
	if d.Scope == "" {
		d.Scope = "self"
	}
	d.TeamID = query.Get("team_id")
	if !s.reportValid(w, r, u, d) {
		return
	}
	req := store.ReportOptionsRequest{Q: query.Get("q")}
	for _, p := range []struct {
		name string
		dst  *int
	}{{"days", &req.Days}, {"limit", &req.Limit}} {
		if v := query.Get(p.name); v != "" {
			n, e := strconv.Atoi(v)
			if e != nil || n <= 0 {
				reportHTTPError(w, 400, "Invalid "+p.name)
				return
			}
			*p.dst = n
		}
	}
	for _, v := range query["dim"] {
		req.Dimensions = append(req.Dimensions, strings.Split(v, ",")...)
	}
	req, e := store.NormalizeReportOptionsRequest(req)
	if e != nil {
		reportHTTPError(w, 400, "Invalid options request: "+e.Error())
		return
	}
	out, e := s.Store.ReportFilterOptions(r.Context(), u.ID, d, req)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	// Team selectors also include currently authorized teams without recent
	// use. A failure here only leaves those out; it never fails the builder.
	if list, ok := out.Dimensions["team"]; ok {
		var teams []*store.Team
		if u.IsAdmin() {
			teams, e = s.Store.ListTeams(r.Context())
		} else {
			teams, e = s.Store.TeamsForUser(r.Context(), u.ID)
		}
		if e != nil && s.Logger != nil {
			s.Logger.Warn("report options: list teams", "err", e)
		}
		seen := map[string]bool{}
		for _, v := range list {
			seen[v.ID] = true
		}
		needle := strings.ToLower(req.Q)
		for _, team := range teams {
			if seen[team.ID] || (needle != "" && !strings.Contains(strings.ToLower(team.Name), needle) && !strings.Contains(strings.ToLower(team.ID), needle)) {
				continue
			}
			check := d
			check.Scope = "team"
			check.TeamID = team.ID
			if !s.reportScope(r, u, check) {
				continue
			}
			if len(list) >= req.Limit {
				out.Truncated["team"] = true
				break
			}
			list = append(list, store.ReportFilterOption{ID: team.ID, Label: team.Name})
		}
		out.Dimensions["team"] = list
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	WriteJSON(w, 200, out)
}
func (s *Server) reportBudgetScope(r *http.Request, u *store.User, b store.ReportBudget) bool {
	d := reporting.Definition{}
	switch b.Scope {
	case "user":
		if b.SubjectID != u.ID && !u.IsAdmin() {
			return false
		}
		d.Scope = "self"
	case "team":
		d.Scope = "team"
		d.TeamID = b.SubjectID
	case "organization":
		d.Scope = "organization"
	default:
		return false
	}
	return s.reportScope(r, u, d)
}
func (s *Server) reportBudgets(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	if s.Config != nil && s.Config.LocalOnly {
		reportHTTPError(w, 403, "Budget reporting disabled")
		return
	}
	ctx := r.Context()
	all, e := s.Store.ListReportBudgets(ctx)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	id := chi.URLParam(r, "id")
	if r.Method == "GET" {
		out := []store.ReportBudget{}
		for _, b := range all {
			if (b.OwnerUserID == u.ID || u.IsAdmin()) && s.reportBudgetScope(r, u, b) {
				out = append(out, b)
			}
		}
		WriteJSON(w, 200, map[string]any{"budgets": out})
		return
	}
	var old *store.ReportBudget
	if id != "" {
		for _, b := range all {
			if b.ID == id {
				copy := b
				old = &copy
				break
			}
		}
		if old == nil {
			reportHTTPError(w, 404, "Budget not found")
			return
		}
		if (!u.IsAdmin() && old.OwnerUserID != u.ID) || !s.reportBudgetScope(r, u, *old) {
			reportHTTPError(w, 403, "Budget access denied")
			return
		}
	}
	if r.Method == "DELETE" {
		if e = s.Store.DeleteReportBudget(ctx, id); e != nil {
			reportStoreError(w, e)
			return
		}
		s.audit(r, "report.budget.delete", "report_budget", id, old, nil)
		w.WriteHeader(204)
		return
	}
	var b struct {
		Name       string    `json:"name"`
		Scope      string    `json:"scope"`
		SubjectID  string    `json:"subject_id"`
		AmountNano int64     `json:"amount_nanousd"`
		Start      time.Time `json:"start"`
		End        time.Time `json:"end"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	if strings.TrimSpace(b.Name) == "" || len(b.Name) > 200 || b.AmountNano < 0 || b.Start.IsZero() || !b.End.After(b.Start) || b.End.Year() > 9999 || b.Start.Year() < 1 || (b.Scope != "user" && b.Scope != "team" && b.Scope != "organization") || (b.Scope != "organization" && b.SubjectID == "") || (b.Scope == "organization" && b.SubjectID != "") {
		reportHTTPError(w, 400, "Invalid budget name, scope, amount or interval")
		return
	}
	v := store.ReportBudget{Name: b.Name, OwnerUserID: u.ID, Scope: b.Scope, SubjectID: b.SubjectID, AmountNano: b.AmountNano, Start: b.Start, End: b.End}
	status := 201
	if old != nil {
		v.ID = old.ID
		v.OwnerUserID = old.OwnerUserID
		status = 200
		if v.Scope != old.Scope || v.SubjectID != old.SubjectID {
			reportHTTPError(w, 400, "Budget scope and subject cannot be reassigned")
			return
		}
	}
	if !s.reportBudgetScope(r, u, v) {
		reportHTTPError(w, 403, "Budget scope denied")
		return
	}
	if e = s.Store.SaveReportBudget(ctx, &v); e != nil {
		reportStoreError(w, e)
		return
	}
	s.audit(r, "report.budget.save", "report_budget", v.ID, old, v)
	WriteJSON(w, status, map[string]any{"budget": v})
}
func (s *Server) reportScheduleAllowed(r *http.Request, u *store.User, v store.ReportSchedule) bool {
	if !u.IsAdmin() && v.OwnerUserID != u.ID {
		return false
	}
	d, e := s.Store.ReportDefinitionByID(r.Context(), v.ReportID)
	return e == nil && d.OwnerUserID == v.OwnerUserID && s.reportSavedScope(r, u, d.Definition)
}
func (s *Server) reportSchedules(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	all, e := s.Store.ListReportSchedules(ctx)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	id := chi.URLParam(r, "id")
	if r.Method == "GET" {
		out := []store.ReportSchedule{}
		for _, v := range all {
			if s.reportScheduleAllowed(r, u, v) {
				out = append(out, v)
			}
		}
		WriteJSON(w, 200, map[string]any{"schedules": out})
		return
	}
	var old *store.ReportSchedule
	if id != "" {
		for _, v := range all {
			if v.ID == id {
				copy := v
				old = &copy
				break
			}
		}
		if old == nil {
			reportHTTPError(w, 404, "Schedule not found")
			return
		}
		if !s.reportScheduleAllowed(r, u, *old) {
			reportHTTPError(w, 403, "Schedule access denied")
			return
		}
	}
	if r.Method == "DELETE" {
		if e = s.Store.DeleteReportSchedule(ctx, id); e != nil {
			reportStoreError(w, e)
			return
		}
		s.audit(r, "report.schedule.delete", "report_schedule", id, old, nil)
		w.WriteHeader(204)
		return
	}
	var b struct {
		ReportID  string `json:"report_id"`
		Frequency string `json:"frequency"`
		Timezone  string `json:"timezone"`
		At        string `json:"at"`
		Weekday   int    `json:"weekday"`
		Monthday  int    `json:"monthday"`
		Enabled   bool   `json:"enabled"`
		// Delivery is who is told and how; omitted on update keeps it.
		Delivery *store.ReportScheduleDelivery `json:"delivery"`
		// Parameters answers the report's run-time parameters for every
		// scheduled run (required when the report has parameters; omitted
		// on update keeps the schedule's current answers).
		Parameters *reporting.ParameterValues `json:"parameters"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	v := store.ReportSchedule{OwnerUserID: u.ID, ReportID: b.ReportID, Frequency: b.Frequency, Timezone: b.Timezone, At: b.At, Weekday: b.Weekday, Monthday: b.Monthday, Enabled: b.Enabled, Parameters: b.Parameters}
	status := 201
	if old != nil {
		v.ID = old.ID
		v.OwnerUserID = old.OwnerUserID
		v.Delivery = old.Delivery
		if b.Parameters == nil {
			v.Parameters = old.Parameters
		}
		status = 200
	}
	if b.Delivery != nil {
		v.Delivery = *b.Delivery
		if v.Delivery.Email && (old == nil || !old.Delivery.Email) && !s.reportEmailConfigured() {
			reportHTTPErrorCode(w, 400, "email_not_set_up", "Email is not set up on this server. Ask an administrator to set it up, or choose another way to send.", nil)
			return
		}
	}
	d, e := s.Store.ReportDefinitionByID(ctx, v.ReportID)
	if e != nil {
		reportStoreError(w, e)
		return
	}
	if d.OwnerUserID != v.OwnerUserID || !s.reportSavedScope(r, u, d.Definition) {
		reportHTTPError(w, 403, "Schedules require an owned report and authorized scope")
		return
	}
	runDef := d.Definition
	if len(d.Definition.Parameters) > 0 {
		// Values are checked against the schedule owner's access.
		owner, e := s.Store.UserByID(ctx, v.OwnerUserID)
		if e != nil {
			reportStoreError(w, e)
			return
		}
		var ok bool
		if runDef, ok = s.reportApplyParameters(w, r, owner, d.Definition, v.Parameters); !ok {
			return
		}
	} else if b.Parameters != nil && !b.Parameters.Empty() {
		reportHTTPErrorCode(w, 400, "invalid_parameters", "This report has no run-time parameters.", nil)
		return
	} else {
		// The report stopped asking: stored answers are dropped.
		v.Parameters = nil
	}
	if _, e = s.Store.ResolveReportScope(ctx, v.OwnerUserID, runDef); e != nil {
		reportHTTPError(w, 403, "Schedule owner access changed")
		return
	}
	if _, e = store.NextReportSchedule(v, time.Now()); e != nil {
		reportHTTPError(w, 400, "Invalid schedule; use daily, weekly or monthly with IANA timezone and HH:MM")
		return
	}
	if e = s.Store.SaveReportSchedule(ctx, &v); e != nil {
		if reportValidationError(w, e, "invalid_delivery") {
			return
		}
		reportStoreError(w, e)
		return
	}
	s.audit(r, "report.schedule.save", "report_schedule", v.ID, old, v)
	WriteJSON(w, status, map[string]any{"schedule": v})
}
