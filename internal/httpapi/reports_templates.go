package httpapi

import (
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// Organization report templates (item 16).
//
//	GET    /api/v1/reports/org-templates                 published templates the caller may use
//	POST   /api/v1/reports/org-templates                 publish a saved report (administrators)
//	PUT    /api/v1/reports/org-templates/{id}            update: a new version (administrators)
//	DELETE /api/v1/reports/org-templates/{id}            unpublish (administrators)
//	GET    /api/v1/reports/org-templates/{id}/versions   versions, newest first (administrators)
//	POST   /api/v1/reports/org-templates/{id}/use        the template fitted to the caller's access
//
// A template never widens access: the list hides administrator-only report
// families (security, credentials) from everyone else, and "use" returns a
// copy re-checked for the caller (scope, team and filters), which the
// builder then saves or runs through the usual checks.

func (s *Server) mountReportTemplateRoutes(r chi.Router) {
	r.Get("/reports/org-templates", s.reportTemplates)
	r.Post("/reports/org-templates", s.gateCreate("report template", s.reportTemplates))
	r.Put("/reports/org-templates/{id}", s.reportTemplates)
	r.Delete("/reports/org-templates/{id}", s.reportTemplates)
	r.Get("/reports/org-templates/{id}/versions", s.reportTemplateVersions)
	r.Post("/reports/org-templates/{id}/use", s.reportTemplateUse)
}

// reportTemplateView is a template as the gallery lists it. Definition is
// included for administrators only: other people get the fitted copy from
// /use, so team ids and filter values in the published copy stay private.
type reportTemplateView struct {
	ID            string                `json:"id"`
	Name          string                `json:"name"`
	Question      string                `json:"question"`
	Category      string                `json:"category"`
	Version       int                   `json:"version"`
	Template      string                `json:"template"`
	Sections      []string              `json:"sections"`
	Dimensions    []string              `json:"dimensions"`
	Metrics       []string              `json:"metrics"`
	Scope         string                `json:"scope"`
	UpdatedAt     time.Time             `json:"updated_at"`
	UpdatedByName string                `json:"updated_by_name,omitempty"`
	Definition    *reporting.Definition `json:"definition,omitempty"`
	SourceReport  string                `json:"source_report_id,omitempty"`
}

// reportTemplateVisible reports whether u may see and use t.
func (s *Server) reportTemplateVisible(u *store.User, t store.ReportOrgTemplate) bool {
	if t.Status != "published" {
		return false
	}
	if !u.IsAdmin() && reporting.AdminOnly(t.Definition) {
		return false
	}
	if s.Config != nil && s.Config.LocalOnly {
		// Finance reports show money only; with costs off they are not offered.
		for _, f := range reporting.Families(t.Definition) {
			if reporting.IsFinanceFamily(f) {
				return false
			}
		}
	}
	return true
}

func (s *Server) reportTemplateViewFor(u *store.User, t store.ReportOrgTemplate) reportTemplateView {
	d := t.Definition
	if s.Config != nil && s.Config.LocalOnly {
		d = reporting.RedactCosts(reporting.Result{Definition: d}).Definition
	}
	v := reportTemplateView{ID: t.ID, Name: t.Name, Question: t.Question, Category: t.Category, Version: t.Version,
		Template: d.Template, Sections: d.Sections, Dimensions: d.Dimensions, Metrics: d.Metrics, Scope: d.Scope,
		UpdatedAt: t.UpdatedAt}
	if v.Sections == nil {
		v.Sections = []string{}
	}
	if u.IsAdmin() {
		v.Definition = &d
		v.SourceReport = t.SourceReportID
		v.UpdatedByName = t.UpdatedByName
	}
	return v
}

func reportTemplateStoreError(w http.ResponseWriter, err error) {
	var ve *store.ValidationError
	switch {
	case errors.As(err, &ve):
		reportHTTPErrorCode(w, 400, "invalid_template", ve.Message+".", map[string]any{"field": ve.Field})
	case errors.Is(err, store.ErrReportTemplateNameTaken):
		reportHTTPErrorCode(w, 409, "name_taken", "Another organization template already has this name. Choose a different name.", nil)
	case errors.Is(err, store.ErrReportConflict):
		reportHTTPErrorCode(w, 409, "version_conflict", "Someone else updated this template. Reload and try again.", nil)
	default:
		reportStoreError(w, err)
	}
}

// reportTemplateSource reads the saved report an administrator publishes
// from, checked against the administrator's own access.
func (s *Server) reportTemplateSource(w http.ResponseWriter, r *http.Request, u *store.User, id string) (*store.ReportDefinition, bool) {
	saved, err := s.Store.ReportDefinitionByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		reportHTTPErrorCode(w, 404, "report_not_found", "The saved report was not found.", nil)
		return nil, false
	}
	if err != nil {
		reportStoreError(w, err)
		return nil, false
	}
	if !s.reportSavedScope(r, u, saved.Definition) {
		reportHTTPError(w, 403, "Report access denied")
		return nil, false
	}
	return saved, true
}

func (s *Server) reportTemplates(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet {
		all, err := s.Store.ListReportTemplates(ctx)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		out := []reportTemplateView{}
		for _, t := range all {
			if s.reportTemplateVisible(u, t) {
				out = append(out, s.reportTemplateViewFor(u, t))
			}
		}
		WriteJSON(w, 200, map[string]any{"templates": out, "categories": store.ReportTemplateCategories})
		return
	}
	if !u.IsAdmin() {
		reportHTTPErrorCode(w, 403, "admin_required", "Only administrators can publish organization templates.", nil)
		return
	}
	id := chi.URLParam(r, "id")
	if r.Method == http.MethodDelete {
		before, err := s.Store.ReportTemplateByID(ctx, id)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		after, err := s.Store.UnpublishReportTemplate(ctx, id, u.ID)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		s.audit(r, "report.template.unpublish", "report_template", id, reportTemplateAudit(*before), reportTemplateAudit(*after))
		w.WriteHeader(204)
		return
	}
	var body struct {
		ReportID string `json:"report_id"`
		Name     string `json:"name"`
		Question string `json:"question"`
		Category string `json:"category"`
		Version  int    `json:"version"`
	}
	if !reportDecode(w, r, &body) {
		return
	}
	in := store.ReportTemplateInput{Name: body.Name, Question: body.Question, Category: body.Category, SourceReportID: body.ReportID}
	if r.Method == http.MethodPost {
		if body.ReportID == "" {
			reportHTTPErrorCode(w, 400, "invalid_template", "Choose the saved report to publish.", map[string]any{"field": "report_id"})
			return
		}
		saved, ok := s.reportTemplateSource(w, r, u, body.ReportID)
		if !ok {
			return
		}
		in.Definition = saved.Definition
		t, err := s.Store.PublishReportTemplate(ctx, in, u.ID)
		if err != nil {
			reportTemplateStoreError(w, err)
			return
		}
		s.audit(r, "report.template.publish", "report_template", t.ID, nil, reportTemplateAudit(*t))
		WriteJSON(w, 201, map[string]any{"template": s.reportTemplateViewFor(u, *t)})
		return
	}
	before, err := s.Store.ReportTemplateByID(ctx, id)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if before.Status != "published" {
		reportHTTPErrorCode(w, 404, "not_published", "This template is no longer published.", nil)
		return
	}
	if body.Version < 1 {
		reportHTTPErrorCode(w, 400, "invalid_template", "Send the version you edited.", map[string]any{"field": "version"})
		return
	}
	// Without a report_id the published definition stays; with one, the
	// saved report's current definition becomes the new version.
	in.Definition = before.Definition
	if body.ReportID == "" {
		in.SourceReportID = before.SourceReportID
	} else {
		saved, ok := s.reportTemplateSource(w, r, u, body.ReportID)
		if !ok {
			return
		}
		in.Definition = saved.Definition
	}
	t, err := s.Store.UpdateReportTemplate(ctx, id, body.Version, in, u.ID)
	if err != nil {
		reportTemplateStoreError(w, err)
		return
	}
	s.audit(r, "report.template.update", "report_template", id, reportTemplateAudit(*before), reportTemplateAudit(*t))
	WriteJSON(w, 200, map[string]any{"template": s.reportTemplateViewFor(u, *t)})
}

// reportTemplateAudit is the audited shape of a template.
func reportTemplateAudit(t store.ReportOrgTemplate) map[string]any {
	return map[string]any{"name": t.Name, "question": t.Question, "category": t.Category, "version": t.Version,
		"status": t.Status, "source_report_id": t.SourceReportID, "definition": t.Definition}
}

func (s *Server) reportTemplateVersions(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	if !u.IsAdmin() {
		reportHTTPErrorCode(w, 403, "admin_required", "Only administrators can see template versions.", nil)
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := s.Store.ReportTemplateByID(r.Context(), id); err != nil {
		reportStoreError(w, err)
		return
	}
	versions, err := s.Store.ListReportTemplateVersions(r.Context(), id)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"versions": versions})
}

// reportTemplateUse returns the template's definition fitted to the caller:
// a scope the caller may not use becomes one they may, filters on people,
// teams, groups or credentials they cannot see are removed, and every
// change is listed in adjustments. The result is validated like a saved
// definition; the builder's save and run check it again.
func (s *Server) reportTemplateUse(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var b struct{}
	if !reportDecodeOptional(w, r, &b) {
		return
	}
	t, err := s.Store.ReportTemplateByID(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if !s.reportTemplateVisible(u, *t) {
		// Hidden templates are indistinguishable from missing ones.
		reportStoreError(w, store.ErrNotFound)
		return
	}
	d, adjustments, err := s.reportTemplateFit(r, u, t.Definition)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	d.Name = t.Name
	if s.Config != nil && s.Config.LocalOnly {
		d = reporting.RedactCosts(reporting.Result{Definition: d}).Definition
	}
	if reporting.Validate(d) != nil || !s.reportSavedScope(r, u, d) {
		reportHTTPErrorCode(w, 422, "template_unavailable", "This template cannot be used with your access.", nil)
		return
	}
	WriteJSON(w, 200, map[string]any{"definition": d, "adjustments": adjustments, "template_id": t.ID, "version": t.Version})
}

// Identity dimensions whose filter values name people, teams, groups or
// credentials; reportTemplateFit keeps only the ones the caller may see.
var reportTemplateIdentityFilters = []string{"user", "team", "group", "service_token"}

func (s *Server) reportTemplateFit(r *http.Request, u *store.User, in reporting.Definition) (reporting.Definition, []string, error) {
	d := in
	d.SourcePeriod = ""
	d.Filters = map[string][]string{}
	for k, v := range in.Filters {
		d.Filters[k] = append([]string(nil), v...)
	}
	d.Parameters = append([]string(nil), in.Parameters...)
	adjustments := []string{}
	if !s.reportSavedScope(r, u, d) {
		teams, err := s.Store.TeamsForUser(r.Context(), u.ID)
		if err != nil {
			return d, nil, err
		}
		fitted := false
		for _, team := range teams {
			check := d
			check.Scope, check.TeamID = "team", team.ID
			if s.reportScope(r, u, check) {
				d.Scope, d.TeamID = "team", team.ID
				adjustments = append(adjustments, "This template covers more than you can report on. It now covers "+team.Name+", a team you lead.")
				fitted = true
				break
			}
		}
		if !fitted {
			d.Scope, d.TeamID = "self", ""
			adjustments = append(adjustments, "This template covers more than you can report on. It now covers only your own activity.")
		}
		if d.Scope != "team" {
			d.Parameters = slices.DeleteFunc(d.Parameters, func(p string) bool { return p == reporting.ParameterTeam })
		}
	}
	if !u.IsAdmin() {
		member := map[string]bool{}
		if len(d.Filters["team"]) > 0 {
			teams, err := s.Store.TeamsForUser(r.Context(), u.ID)
			if err != nil {
				return d, nil, err
			}
			for _, team := range teams {
				member[team.ID] = true
			}
		}
		removed := 0
		for _, dim := range reportTemplateIdentityFilters {
			values := d.Filters[dim]
			kept := []string{}
			for _, v := range values {
				if (dim == "user" && v == u.ID) || (dim == "team" && member[v]) {
					kept = append(kept, v)
				}
			}
			removed += len(values) - len(kept)
			if len(kept) > 0 {
				d.Filters[dim] = kept
			} else {
				delete(d.Filters, dim)
			}
		}
		if removed > 0 {
			adjustments = append(adjustments, "Filters on people, teams, groups or credentials outside your access were removed.")
		}
	}
	return d, adjustments, nil
}
