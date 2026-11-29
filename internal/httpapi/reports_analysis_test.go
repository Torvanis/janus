package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// Run-time parameters: a saved team report asks for a team and models; each
// runner's values are checked against the runner's own access.
func TestReportingHTTPParameters(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	lead, _, err := h.store.UpsertUserFromIdentity(ctx, "lead-a", "lead-a@example.test", "Lead A", false, false)
	if err != nil {
		t.Fatal(err)
	}
	leadB, _, err := h.store.UpsertUserFromIdentity(ctx, "lead-b", "lead-b@example.test", "Lead B", false, false)
	if err != nil {
		t.Fatal(err)
	}
	teamA, err := h.store.CreateTeam(ctx, "Team A", lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	teamB, err := h.store.CreateTeam(ctx, "Team B", leadB.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := reportDefinitionHTTP()
	d.Scope, d.TeamID = "team", teamA.ID
	d.Parameters = []string{reporting.ParameterTeam, reporting.ParameterModel, reporting.ParameterPeriod}
	d.Filters = map[string][]string{"model": {h.model.ID}}
	// A team parameter needs a team-scoped report.
	bad := d
	bad.Scope, bad.TeamID = "self", ""
	if rr := reportingRequest(t, h, lead, "POST", "/reports", map[string]any{"definition": bad}); rr.Code != 400 {
		t.Fatalf("team parameter on a self report: %d %s", rr.Code, rr.Body)
	}
	rr := reportingRequest(t, h, lead, "POST", "/reports", map[string]any{"definition": d, "shared": true})
	if rr.Code != 201 {
		t.Fatalf("save: %d %s", rr.Code, rr.Body)
	}
	var saved struct {
		Report store.ReportDefinition `json:"report"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &saved)
	id := saved.Report.ID
	// Lead B sees the shared report (it asks for the team at run time).
	rr = reportingRequest(t, h, leadB, "GET", "/reports", nil)
	if !strings.Contains(rr.Body.String(), id) {
		t.Fatalf("parameterized shared report not listed for another team's leader: %s", rr.Body)
	}
	run := func(u *store.User, values any) (int, string, store.ReportRun) {
		body := map[string]any{"report_id": id, "definition": d}
		if values != nil {
			body["parameters"] = values
		}
		rr := reportingRequest(t, h, u, "POST", "/reports/runs", body)
		var b struct {
			Run store.ReportRun `json:"run"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &b)
		return rr.Code, rr.Body.String(), b.Run
	}
	if code, body, _ := run(leadB, nil); code != 400 || !strings.Contains(body, "parameters_required") {
		t.Fatalf("missing values: %d %s", code, body)
	}
	// Lead B may not pick team A.
	if code, body, _ := run(leadB, map[string]any{"team_id": teamA.ID, "models": []string{h.model.ID}, "period": "last_7_days"}); code != 403 {
		t.Fatalf("foreign team: %d %s", code, body)
	}
	// Unknown teams look the same as forbidden ones.
	if code, body, _ := run(leadB, map[string]any{"team_id": "no-such-team", "models": []string{h.model.ID}, "period": "last_7_days"}); code != 403 {
		t.Fatalf("unknown team: %d %s", code, body)
	}
	if code, body, _ := run(leadB, map[string]any{"team_id": teamB.ID, "models": []string{"not-a-model"}, "period": "last_7_days"}); code != 400 || !strings.Contains(body, "invalid_parameters") {
		t.Fatalf("unknown model: %d %s", code, body)
	}
	if code, body, _ := run(leadB, map[string]any{"team_id": teamB.ID, "models": []string{h.model.ID}, "period": "forever"}); code != 400 {
		t.Fatalf("bad period: %d %s", code, body)
	}
	if code, body, _ := run(leadB, map[string]any{"team_id": teamB.ID, "models": []string{h.model.ID}, "period": "custom", "start": "2026-01-02T00:00:00Z", "end": "2026-01-01T00:00:00Z"}); code != 400 {
		t.Fatalf("inverted custom period: %d %s", code, body)
	}
	code, body, got := run(leadB, map[string]any{"team_id": teamB.ID, "models": []string{h.model.Name}, "period": "custom", "start": "2026-01-01T00:00:00Z", "end": "2026-01-08T00:00:00Z"})
	if code != 202 {
		t.Fatalf("valid values: %d %s", code, body)
	}
	// The run executes the saved definition with the runner's values, not
	// the definition the client sent.
	if got.Definition.TeamID != teamB.ID || got.Definition.Period != "custom" || got.Definition.Start != "2026-01-01T00:00:00Z" || len(got.Definition.Filters["model"]) != 1 || got.Definition.Filters["model"][0] != h.model.Name {
		t.Fatalf("applied definition %+v", got.Definition)
	}
	// Values on a report without parameters, and on an ad-hoc run.
	plain := store.ReportDefinition{OwnerUserID: lead.ID, Definition: reportDefinitionHTTP()}
	if err := h.store.SaveReportDefinition(ctx, &plain); err != nil {
		t.Fatal(err)
	}
	rr = reportingRequest(t, h, lead, "POST", "/reports/runs", map[string]any{"report_id": plain.ID, "definition": plain.Definition, "parameters": map[string]any{"period": "today"}})
	if rr.Code != 400 {
		t.Fatalf("values for a plain report: %d %s", rr.Code, rr.Body)
	}
	rr = reportingRequest(t, h, lead, "POST", "/reports/runs", map[string]any{"definition": plain.Definition, "parameters": map[string]any{"period": "today"}})
	if rr.Code != 400 {
		t.Fatalf("values for an ad-hoc run: %d %s", rr.Code, rr.Body)
	}
}

// Schedules bind parameter values; they are required and validated against
// the owner's access.
func TestReportingHTTPScheduleParameters(t *testing.T) {
	h := newHarness(t)
	withBusinessLicense(t, h)
	ctx := context.Background()
	d := reportDefinitionHTTP()
	d.Parameters = []string{reporting.ParameterPeriod}
	rd := store.ReportDefinition{OwnerUserID: h.user.ID, Definition: d}
	if err := h.store.SaveReportDefinition(ctx, &rd); err != nil {
		t.Fatal(err)
	}
	b := map[string]any{"report_id": rd.ID, "frequency": "daily", "timezone": "UTC", "at": "09:00", "enabled": true}
	if rr := reportingRequest(t, h, h.user, "POST", "/reports/schedules", b); rr.Code != 400 || !strings.Contains(rr.Body.String(), "parameters_required") {
		t.Fatalf("schedule without values: %d %s", rr.Code, rr.Body)
	}
	b["parameters"] = map[string]any{"period": "nope"}
	if rr := reportingRequest(t, h, h.user, "POST", "/reports/schedules", b); rr.Code != 400 {
		t.Fatalf("schedule with a bad period: %d %s", rr.Code, rr.Body)
	}
	b["parameters"] = map[string]any{"period": "previous_month"}
	rr := reportingRequest(t, h, h.user, "POST", "/reports/schedules", b)
	if rr.Code != 201 {
		t.Fatalf("schedule: %d %s", rr.Code, rr.Body)
	}
	rr = reportingRequest(t, h, h.user, "GET", "/reports/schedules", nil)
	var list struct {
		Schedules []store.ReportSchedule `json:"schedules"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if len(list.Schedules) != 1 || list.Schedules[0].Parameters == nil || list.Schedules[0].Parameters.Period != "previous_month" {
		t.Fatalf("schedule parameters not returned: %s", rr.Body)
	}
	id := list.Schedules[0].ID
	// A schedule carries delivery and parameters together; an update that
	// omits parameters (e.g. turning it off) keeps the bound values.
	b["parameters"] = nil
	b["enabled"] = false
	b["delivery"] = map[string]any{"in_app": true}
	if rr := reportingRequest(t, h, h.user, "PUT", "/reports/schedules/"+id, b); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"period":"previous_month"`) {
		t.Fatalf("update without parameters: %d %s", rr.Code, rr.Body)
	}
	// When the report stops asking for a period the stored answer goes
	// stale: the scheduler pauses the schedule with its own reason, and
	// resume is refused until the answers are allowed again.
	b["enabled"] = true
	if rr := reportingRequest(t, h, h.user, "PUT", "/reports/schedules/"+id, b); rr.Code != 200 {
		t.Fatalf("enable: %d %s", rr.Code, rr.Body)
	}
	rd.Definition.Parameters = []string{reporting.ParameterModel}
	rd.Definition.Filters = map[string][]string{"model": {"x"}}
	if err := h.store.SaveReportDefinition(ctx, &rd); err != nil {
		t.Fatal(err)
	}
	sched, err := h.store.ReportScheduleByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.EnqueueDueReports(ctx, sched.NextRunAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if sched, _ = h.store.ReportScheduleByID(ctx, id); sched.PausedAt == nil || !strings.Contains(sched.PausedReason, "no longer allowed") {
		t.Fatalf("stale answers did not pause: %+v", sched)
	}
	if rr := reportingRequest(t, h, h.user, "POST", "/reports/schedules/"+id+"/resume", map[string]any{}); rr.Code != 409 || !strings.Contains(rr.Body.String(), "invalid_parameters") {
		t.Fatalf("resume with stale answers: %d %s", rr.Code, rr.Body)
	}
	rd.Definition.Parameters = []string{reporting.ParameterPeriod}
	rd.Definition.Filters = nil
	if err := h.store.SaveReportDefinition(ctx, &rd); err != nil {
		t.Fatal(err)
	}
	if rr := reportingRequest(t, h, h.user, "POST", "/reports/schedules/"+id+"/resume", map[string]any{}); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"paused_at":null`) || !strings.Contains(rr.Body.String(), `"consecutive_failures":0`) {
		t.Fatalf("resume: %d %s", rr.Code, rr.Body)
	}
}

// Saved views: only people who may open the saved report keep a view of it;
// each person's view is their own; reset removes it.
func TestReportingHTTPSavedViews(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	owner, _, err := h.store.UpsertUserFromIdentity(ctx, "view-owner", "view-owner@example.test", "Owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	viewer, _, err := h.store.UpsertUserFromIdentity(ctx, "view-viewer", "view-viewer@example.test", "Viewer", false, false)
	if err != nil {
		t.Fatal(err)
	}
	private := store.ReportDefinition{OwnerUserID: owner.ID, Definition: reportDefinitionHTTP()}
	if err := h.store.SaveReportDefinition(ctx, &private); err != nil {
		t.Fatal(err)
	}
	shared := store.ReportDefinition{OwnerUserID: owner.ID, Definition: reportDefinitionHTTP(), Shared: true}
	if err := h.store.SaveReportDefinition(ctx, &shared); err != nil {
		t.Fatal(err)
	}
	view := map[string]any{"tables": map[string]any{"main": map[string]any{"hidden": []string{"tokens_in", "tokens_in"}, "sort": "requests", "dir": "desc", "q": " gpt "}}}
	path := "/reports/" + private.ID + "/view"
	if rr := reportingRequest(t, h, nil, "GET", path, nil); rr.Code != 401 {
		t.Fatalf("anonymous: %d", rr.Code)
	}
	if rr := reportingRequest(t, h, viewer, "PUT", path, map[string]any{"view": view}); rr.Code != 403 {
		t.Fatalf("someone else's private report: %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, viewer, "GET", path, nil); rr.Code != 403 {
		t.Fatalf("read someone else's private report view: %d", rr.Code)
	}
	if rr := reportingRequest(t, h, owner, "GET", path, nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"view":null`) {
		t.Fatalf("no view yet: %d %s", rr.Code, rr.Body)
	}
	rr := reportingRequest(t, h, owner, "PUT", path, map[string]any{"view": view})
	if rr.Code != 200 {
		t.Fatalf("save: %d %s", rr.Code, rr.Body)
	}
	var got struct {
		View *store.ReportView `json:"view"`
	}
	_ = json.Unmarshal(reportingRequest(t, h, owner, "GET", path, nil).Body.Bytes(), &got)
	if got.View == nil || len(got.View.Tables["main"].Hidden) != 1 || got.View.Tables["main"].Sort != "requests" || got.View.Tables["main"].Dir != "desc" || got.View.Tables["main"].Q != "gpt" {
		t.Fatalf("saved view %+v", got.View)
	}
	// A shared report: the viewer keeps a separate view.
	spath := "/reports/" + shared.ID + "/view"
	if rr := reportingRequest(t, h, viewer, "PUT", spath, map[string]any{"view": map[string]any{"tables": map[string]any{"main": map[string]any{"sort": "cost_usd"}}}}); rr.Code != 200 {
		t.Fatalf("viewer save on shared: %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, owner, "GET", spath, nil); !strings.Contains(rr.Body.String(), `"view":null`) {
		t.Fatalf("views are per person: %s", rr.Body)
	}
	// Bounds.
	for _, v := range []map[string]any{
		{"tables": map[string]any{"Main Table": map[string]any{"sort": "x"}}},
		{"tables": map[string]any{"main": map[string]any{"dir": "sideways", "sort": "x"}}},
		{"tables": map[string]any{"main": map[string]any{"q": strings.Repeat("x", 201)}}},
		{"tables": map[string]any{"main": map[string]any{"hidden": []string{"a b"}}}},
	} {
		if rr := reportingRequest(t, h, owner, "PUT", path, map[string]any{"view": v}); rr.Code != 400 {
			t.Fatalf("invalid view %v: %d %s", v, rr.Code, rr.Body)
		}
	}
	// Reset.
	if rr := reportingRequest(t, h, owner, "DELETE", path, nil); rr.Code != 204 {
		t.Fatalf("reset: %d", rr.Code)
	}
	if rr := reportingRequest(t, h, owner, "GET", path, nil); !strings.Contains(rr.Body.String(), `"view":null`) {
		t.Fatalf("after reset: %s", rr.Body)
	}
	// Deleting the report removes every view of it.
	if rr := reportingRequest(t, h, viewer, "GET", spath, nil); strings.Contains(rr.Body.String(), `"view":null`) {
		t.Fatalf("viewer view missing before delete: %s", rr.Body)
	}
	if err := h.store.DeleteReportDefinition(ctx, shared.ID); err != nil {
		t.Fatal(err)
	}
	if v, err := h.store.ReportViewFor(ctx, viewer.ID, shared.ID); err != nil || v != nil {
		t.Fatalf("view survived the report: %+v %v", v, err)
	}
}
