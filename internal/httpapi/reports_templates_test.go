package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

type reportTemplateList struct {
	Templates []struct {
		ID         string                `json:"id"`
		Name       string                `json:"name"`
		Question   string                `json:"question"`
		Category   string                `json:"category"`
		Version    int                   `json:"version"`
		Template   string                `json:"template"`
		Sections   []string              `json:"sections"`
		Definition *reporting.Definition `json:"definition"`
	} `json:"templates"`
}

func reportTemplateSaved(t *testing.T, h *harness, owner string, d reporting.Definition) string {
	t.Helper()
	v := store.ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := h.store.SaveReportDefinition(context.Background(), &v); err != nil {
		t.Fatal(err)
	}
	return v.ID
}

func reportTemplateIDOf(t *testing.T, body []byte) string {
	t.Helper()
	var b struct {
		Template struct {
			ID      string `json:"id"`
			Version int    `json:"version"`
		} `json:"template"`
	}
	if err := json.Unmarshal(body, &b); err != nil || b.Template.ID == "" {
		t.Fatalf("template response: %s %v", body, err)
	}
	return b.Template.ID
}

func TestReportOrgTemplatesHTTP(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin := h.user
	member, _, err := h.store.UpsertUserFromIdentity(ctx, "tpl-member", "member@example.test", "Member", false, false)
	if err != nil {
		t.Fatal(err)
	}
	lead, _, err := h.store.UpsertUserFromIdentity(ctx, "tpl-lead", "lead@example.test", "Lead", false, false)
	if err != nil {
		t.Fatal(err)
	}
	led, err := h.store.CreateTeam(ctx, "Platform", lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.store.CreateTeam(ctx, "Research", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.AddTeamMember(ctx, other.ID, member.ID, "member", "manual", ""); err != nil {
		t.Fatal(err)
	}

	// An organization-wide usage report filtered to two people and a team.
	usage := reportDefinitionHTTP()
	usage.Name = "Org usage"
	usage.Scope = "organization"
	usage.Filters = map[string][]string{"user": {member.ID, admin.ID}, "team": {other.ID, led.ID}, "model": {"gpt-x"}}
	usageID := reportTemplateSaved(t, h, admin.ID, usage)
	var security reporting.Definition
	for _, d := range reporting.GetCatalog().Templates {
		if d.Template == reporting.FamilySecurity {
			security = d
		}
	}
	securityID := reportTemplateSaved(t, h, admin.ID, security)

	// Non-administrators cannot publish, update, unpublish or list versions.
	body := map[string]any{"report_id": usageID, "name": "Usage by person", "question": "Who uses what?", "category": "usage"}
	if rr := reportingRequest(t, h, member, "POST", "/reports/org-templates", body); rr.Code != 403 || !strings.Contains(rr.Body.String(), "admin_required") {
		t.Fatalf("member publish: %d %s", rr.Code, rr.Body)
	}
	rr := reportingRequest(t, h, admin, "POST", "/reports/org-templates", body)
	if rr.Code != 201 {
		t.Fatalf("publish: %d %s", rr.Code, rr.Body)
	}
	usageTpl := reportTemplateIDOf(t, rr.Body.Bytes())
	rr = reportingRequest(t, h, admin, "POST", "/reports/org-templates", map[string]any{"report_id": securityID, "name": "Weekly safety", "question": "What did checks stop?", "category": "security"})
	if rr.Code != 201 {
		t.Fatalf("publish security: %d %s", rr.Code, rr.Body)
	}
	securityTpl := reportTemplateIDOf(t, rr.Body.Bytes())
	for _, c := range []struct{ method, path string }{{"PUT", "/reports/org-templates/" + usageTpl}, {"DELETE", "/reports/org-templates/" + usageTpl}, {"GET", "/reports/org-templates/" + usageTpl + "/versions"}} {
		if rr := reportingRequest(t, h, member, c.method, c.path, map[string]any{"name": "x", "category": "usage", "version": 1}); rr.Code != 403 {
			t.Fatalf("member %s %s: %d", c.method, c.path, rr.Code)
		}
	}
	// Validation and name clashes.
	if rr := reportingRequest(t, h, admin, "POST", "/reports/org-templates", map[string]any{"report_id": usageID, "name": "x", "category": "money"}); rr.Code != 400 || !strings.Contains(rr.Body.String(), `"field":"category"`) {
		t.Fatalf("bad category: %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, admin, "POST", "/reports/org-templates", map[string]any{"name": "x", "category": "usage"}); rr.Code != 400 {
		t.Fatalf("missing report: %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, admin, "POST", "/reports/org-templates", map[string]any{"report_id": "nope", "name": "x", "category": "usage"}); rr.Code != 404 {
		t.Fatalf("unknown report: %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, admin, "POST", "/reports/org-templates", body); rr.Code != 409 || !strings.Contains(rr.Body.String(), "name_taken") {
		t.Fatalf("same name: %d %s", rr.Code, rr.Body)
	}

	// Everyone sees published templates; admin-only families stay hidden
	// from non-administrators, and only administrators get the definition.
	list := func(u *store.User) reportTemplateList {
		t.Helper()
		rr := reportingRequest(t, h, u, "GET", "/reports/org-templates", nil)
		if rr.Code != 200 {
			t.Fatalf("list: %d %s", rr.Code, rr.Body)
		}
		var l reportTemplateList
		if err := json.Unmarshal(rr.Body.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	if l := list(admin); len(l.Templates) != 2 || l.Templates[0].Definition == nil {
		t.Fatalf("admin list: %+v", l)
	}
	l := list(member)
	if len(l.Templates) != 1 || l.Templates[0].ID != usageTpl || l.Templates[0].Definition != nil || l.Templates[0].Question != "Who uses what?" || len(l.Templates[0].Sections) == 0 {
		t.Fatalf("member list: %+v", l)
	}
	if rr := reportingRequest(t, h, member, "POST", "/reports/org-templates/"+securityTpl+"/use", map[string]any{}); rr.Code != 404 {
		t.Fatalf("member uses security template: %d %s", rr.Code, rr.Body)
	}

	// Using a template re-checks scope, team and filters for the caller.
	use := func(u *store.User, id string) (reporting.Definition, []string) {
		t.Helper()
		rr := reportingRequest(t, h, u, "POST", "/reports/org-templates/"+id+"/use", map[string]any{})
		if rr.Code != 200 {
			t.Fatalf("use: %d %s", rr.Code, rr.Body)
		}
		var b struct {
			Definition  reporting.Definition `json:"definition"`
			Adjustments []string             `json:"adjustments"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		return b.Definition, b.Adjustments
	}
	d, adj := use(member, usageTpl)
	if d.Scope != "self" || d.TeamID != "" || d.Name != "Usage by person" || len(adj) != 2 {
		t.Fatalf("member fit: %+v %v", d, adj)
	}
	if f := d.Filters; len(f["user"]) != 1 || f["user"][0] != member.ID || len(f["team"]) != 1 || f["team"][0] != other.ID || len(f["model"]) != 1 {
		t.Fatalf("member filters: %+v", f)
	}
	d, adj = use(lead, usageTpl)
	// The lead keeps the team filter on the team they belong to.
	if d.Scope != "team" || d.TeamID != led.ID || len(d.Filters["user"]) != 0 || len(d.Filters["team"]) != 1 || d.Filters["team"][0] != led.ID || !strings.Contains(strings.Join(adj, " "), "Platform") {
		t.Fatalf("lead fit: %+v %v", d, adj)
	}
	d, adj = use(admin, usageTpl)
	if d.Scope != "organization" || len(adj) != 0 || len(d.Filters["user"]) != 2 {
		t.Fatalf("admin fit: %+v %v", d, adj)
	}
	// The body is optional: no body at all means {}; malformed JSON and
	// unknown fields are still refused.
	rawUse := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/reports/org-templates/"+usageTpl+"/use", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), ctxUser, member))
		rec := httptest.NewRecorder()
		router := chi.NewRouter()
		h.server.mountReportRoutes(router)
		router.ServeHTTP(rec, req)
		return rec
	}
	if rr := rawUse(""); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"definition"`) {
		t.Fatalf("use with an empty body: %d %s", rr.Code, rr.Body)
	}
	for _, bad := range []string{"{", `{"x":1}`, "{} {}"} {
		if rr := rawUse(bad); rr.Code != 400 {
			t.Fatalf("use with body %q: %d %s", bad, rr.Code, rr.Body)
		}
	}
	// The fitted copy passes the normal save check for the caller.
	if rr := reportingRequest(t, h, member, "POST", "/reports", map[string]any{"definition": func() reporting.Definition { d, _ := use(member, usageTpl); return d }()}); rr.Code != 201 {
		t.Fatalf("member saves the fitted copy: %d %s", rr.Code, rr.Body)
	}

	// Update writes a new version; a stale version is refused.
	upd := map[string]any{"name": "Usage by person", "question": "Who uses which models?", "category": "organization", "version": 1}
	if rr := reportingRequest(t, h, admin, "PUT", "/reports/org-templates/"+usageTpl, upd); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"version":2`) {
		t.Fatalf("update: %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, admin, "PUT", "/reports/org-templates/"+usageTpl, upd); rr.Code != 409 || !strings.Contains(rr.Body.String(), "version_conflict") {
		t.Fatalf("stale update: %d %s", rr.Code, rr.Body)
	}
	rr = reportingRequest(t, h, admin, "GET", "/reports/org-templates/"+usageTpl+"/versions", nil)
	if rr.Code != 200 || strings.Count(rr.Body.String(), `"template_id"`) != 2 {
		t.Fatalf("versions: %d %s", rr.Code, rr.Body)
	}
	// Unpublish hides it from everyone.
	if rr := reportingRequest(t, h, admin, "DELETE", "/reports/org-templates/"+usageTpl, nil); rr.Code != 204 {
		t.Fatalf("unpublish: %d %s", rr.Code, rr.Body)
	}
	if l := list(member); len(l.Templates) != 0 {
		t.Fatalf("after unpublish: %+v", l)
	}
	if rr := reportingRequest(t, h, member, "POST", "/reports/org-templates/"+usageTpl+"/use", map[string]any{}); rr.Code != 404 {
		t.Fatalf("use unpublished: %d", rr.Code)
	}

	// Every publish, update and unpublish is audited.
	for action, want := range map[string]int{"report.template.publish": 2, "report.template.update": 1, "report.template.unpublish": 1} {
		entries, _, err := h.store.ListAudit(ctx, store.AuditFilter{Action: action})
		if err != nil || len(entries) != want {
			t.Fatalf("%s audit: %d %v", action, len(entries), err)
		}
		if entries[0].ActorUserID != admin.ID || entries[0].ResourceType != "report_template" {
			t.Fatalf("%s audit entry: %+v", action, entries[0])
		}
	}
}
