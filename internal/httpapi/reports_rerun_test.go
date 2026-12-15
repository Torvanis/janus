package httpapi

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// rerunReply is POST /reports/runs/{id}/rerun's answer.
type rerunReply struct {
	Run   store.ReportRun `json:"run"`
	Rerun struct {
		Source       string `json:"source"`
		DrillDropped bool   `json:"drill_dropped"`
	} `json:"rerun"`
}

func rerunRun(t *testing.T, h *harness, u *store.User, id string) (int, rerunReply, string) {
	t.Helper()
	rr := reportingRequest(t, h, u, "POST", "/reports/runs/"+id+"/rerun", map[string]any{})
	var b rerunReply
	_ = json.Unmarshal(rr.Body.Bytes(), &b)
	return rr.Code, b, rr.Body.String()
}

// saveReportHTTP saves (id "") or updates a report and returns it.
func saveReportHTTP(t *testing.T, h *harness, u *store.User, id string, d reporting.Definition, shared bool, revision int) store.ReportDefinition {
	t.Helper()
	method, path, want := "POST", "/reports", 201
	if id != "" {
		method, path, want = "PUT", "/reports/"+id, 200
	}
	rr := reportingRequest(t, h, u, method, path, map[string]any{"definition": d, "shared": shared, "revision": revision})
	var b struct {
		Report store.ReportDefinition `json:"report"`
	}
	if rr.Code != want || json.Unmarshal(rr.Body.Bytes(), &b) != nil {
		t.Fatalf("save report: %d %s", rr.Code, rr.Body)
	}
	return b.Report
}

// runSavedHTTP runs a saved report the way the SPA's Run does.
func runSavedHTTP(t *testing.T, h *harness, u *store.User, saved store.ReportDefinition, params map[string]any) store.ReportRun {
	t.Helper()
	body := map[string]any{"report_id": saved.ID, "definition": saved.Definition}
	if params != nil {
		body["parameters"] = params
	}
	rr := reportingRequest(t, h, u, "POST", "/reports/runs", body)
	var b struct {
		Run store.ReportRun `json:"run"`
	}
	if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &b) != nil {
		t.Fatalf("run saved report: %d %s", rr.Code, rr.Body)
	}
	return b.Run
}

// TestReportRerunHTTPUsesSavedReportCurrentSettings: Run again on a run of
// a saved report runs the report as it is saved now, not the old run's
// frozen definition; a drill level keeps its breadcrumbs on top of the
// current settings, or falls back to the whole report when they rule the
// drill-down out.
func TestReportRerunHTTPUsesSavedReportCurrentSettings(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	d := reportDefinitionHTTP()
	d.Name = "Usage by team"
	d.Dimensions = []string{"team"}
	saved := saveReportHTTP(t, h, g.owner, "", d, false, 0)
	root := runSavedHTTP(t, h, g.owner, saved, nil)
	finishDrillRun(t, h, root.ID)
	code, first, body := drillRun(t, h, g.owner, root.ID, "team", "t-eng", "model")
	if code != 202 {
		t.Fatalf("first level: %d %s", code, body)
	}
	finishDrillRun(t, h, first.ID)
	code, second, body := drillRun(t, h, g.owner, first.ID, "model", "gpt-x", "user")
	if code != 202 {
		t.Fatalf("second level: %d %s", code, body)
	}
	finishDrillRun(t, h, second.ID)

	// The owner edits the saved report after the run.
	edited := saved.Definition
	edited.Name = "Usage by team (chat)"
	edited.Period = "last_7_days"
	edited.Filters = map[string][]string{"modality": {"chat"}}
	edited.Metrics = []string{"requests"}
	saved = saveReportHTTP(t, h, g.owner, saved.ID, edited, false, saved.Revision)

	// Top level: the saved report's current settings, period resolved now.
	code, again, body := rerunRun(t, h, g.owner, root.ID)
	if code != 202 || again.Rerun.Source != "saved_report" || again.Rerun.DrillDropped {
		t.Fatalf("rerun: %d %s", code, body)
	}
	nd := again.Run.Definition
	if again.Run.ReportID != saved.ID || again.Run.Drill != nil || nd.Name != "Usage by team (chat)" || nd.SourcePeriod != "last_7_days" ||
		!slices.Equal(nd.Filters["modality"], []string{"chat"}) || !slices.Equal(nd.Metrics, []string{"requests"}) || nd.Start == root.Definition.Start {
		t.Fatalf("rerun did not use the current settings: %+v", again.Run)
	}
	finishDrillRun(t, h, again.Run.ID)

	// Drill level: the breadcrumbs stay, re-applied on the current settings.
	code, again, body = rerunRun(t, h, g.owner, second.ID)
	if code != 202 || again.Rerun.Source != "saved_report" || again.Rerun.DrillDropped {
		t.Fatalf("drill rerun: %d %s", code, body)
	}
	run := again.Run
	if run.Drill == nil || run.Drill.RootRunID != root.ID || run.Drill.ParentRunID != first.ID || len(run.Drill.Path) != 2 ||
		run.Drill.Path[0].RunID != first.ID || run.Drill.Path[0].Label != "Engineering" || run.Drill.Path[1].RunID != run.ID {
		t.Fatalf("drill rerun path: %+v", run.Drill)
	}
	nd = run.Definition
	if nd.SourcePeriod != "last_7_days" || !slices.Equal(nd.Dimensions, []string{"user"}) || !slices.Equal(nd.Metrics, []string{"requests"}) ||
		!slices.Equal(nd.Filters["modality"], []string{"chat"}) || !slices.Equal(nd.Filters["team"], []string{"t-eng"}) ||
		!slices.Equal(nd.Filters["model"], []string{"gpt-x"}) {
		t.Fatalf("drill rerun definition: %+v", nd)
	}
	finishDrillRun(t, h, run.ID)

	// The owner removes the team grouping: the drill-down no longer applies,
	// so the whole report runs with the current settings and says so.
	edited = saved.Definition
	edited.Dimensions = []string{"model"}
	saved = saveReportHTTP(t, h, g.owner, saved.ID, edited, false, saved.Revision)
	code, again, body = rerunRun(t, h, g.owner, second.ID)
	if code != 202 || again.Rerun.Source != "saved_report" || !again.Rerun.DrillDropped {
		t.Fatalf("dropped drill rerun: %d %s", code, body)
	}
	if again.Run.Drill != nil || again.Run.ReportID != saved.ID || !slices.Equal(again.Run.Definition.Dimensions, []string{"model"}) ||
		len(again.Run.Definition.Filters["team"]) != 0 {
		t.Fatalf("dropped drill rerun run: %+v", again.Run)
	}
	finishDrillRun(t, h, again.Run.ID)

	// Refusals stay: an administrator would see their own usage in a
	// personal report; a viewer cannot reach the run at all.
	if code, _, body := rerunRun(t, h, g.admin, root.ID); code != 403 || !strings.Contains(body, "rerun_not_available") {
		t.Fatalf("admin rerun: %d %s", code, body)
	}
	if code, _, body := rerunRun(t, h, g.viewer, second.ID); code != 403 && code != 404 {
		t.Fatalf("viewer rerun: %d %s", code, body)
	}

	// Deleted saved report: the frozen definition runs again, as before.
	if rr := reportingRequest(t, h, g.owner, "DELETE", "/reports/"+saved.ID, nil); rr.Code != 204 {
		t.Fatalf("delete: %d %s", rr.Code, rr.Body)
	}
	code, again, body = rerunRun(t, h, g.owner, root.ID)
	if code != 202 || again.Rerun.Source != "run" || again.Run.Definition.Name != "Usage by team" ||
		again.Run.Definition.Start != root.Definition.Start || again.Run.Definition.End != root.Definition.End ||
		!slices.Equal(again.Run.Definition.Dimensions, []string{"team"}) {
		t.Fatalf("deleted report rerun: %d %s", code, body)
	}
	finishDrillRun(t, h, again.Run.ID)
	code, again, body = rerunRun(t, h, g.owner, second.ID)
	if code != 202 || again.Rerun.Source != "run" || again.Run.Drill == nil || len(again.Run.Drill.Path) != 2 ||
		again.Run.Definition.Start != second.Definition.Start || len(again.Run.Definition.Filters["modality"]) != 0 {
		t.Fatalf("deleted report drill rerun: %d %s", code, body)
	}
}

// TestReportRerunHTTPAdHocKeepsFrozenDefinition: a run without a saved
// report runs its frozen definition again.
func TestReportRerunHTTPAdHocKeepsFrozenDefinition(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	d := reportDefinitionHTTP()
	d.Dimensions = []string{"team"}
	rr := reportingRequest(t, h, g.owner, "POST", "/reports/runs", map[string]any{"definition": d})
	var b struct {
		Run store.ReportRun `json:"run"`
	}
	if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &b) != nil {
		t.Fatalf("ad hoc run: %d %s", rr.Code, rr.Body)
	}
	finishDrillRun(t, h, b.Run.ID)
	code, again, body := rerunRun(t, h, g.owner, b.Run.ID)
	if code != 202 || again.Rerun.Source != "run" || again.Run.ReportID != "" ||
		again.Run.Definition.Start != b.Run.Definition.Start || again.Run.Definition.End != b.Run.Definition.End {
		t.Fatalf("ad hoc rerun: %d %s", code, body)
	}
}

// TestReportRerunHTTPSavedReportAccess: a saved report the runner can no
// longer use is refused (403) instead of quietly running the old settings;
// run-time parameters keep the answers the run was given.
func TestReportRerunHTTPSavedReportAccess(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	d := reportDefinitionHTTP()
	d.Name = "Shared usage"
	d.Parameters = []string{reporting.ParameterPeriod}
	shared := saveReportHTTP(t, h, g.admin, "", d, true, 0)
	run := runSavedHTTP(t, h, g.owner, shared, map[string]any{"period": "last_90_days"})
	finishDrillRun(t, h, run.ID)

	// The admin edits the shared report: Run again uses the edit and keeps
	// the period the runner chose.
	edited := shared.Definition
	edited.Metrics = []string{"requests"}
	shared = saveReportHTTP(t, h, g.admin, shared.ID, edited, true, shared.Revision)
	code, again, body := rerunRun(t, h, g.owner, run.ID)
	if code != 202 || again.Rerun.Source != "saved_report" || again.Run.Definition.SourcePeriod != "last_90_days" ||
		!slices.Equal(again.Run.Definition.Metrics, []string{"requests"}) {
		t.Fatalf("parameter rerun: %d %s", code, body)
	}
	finishDrillRun(t, h, again.Run.ID)

	// No longer shared: the runner may not use it.
	saveReportHTTP(t, h, g.admin, shared.ID, edited, false, shared.Revision)
	if code, _, body := rerunRun(t, h, g.owner, run.ID); code != 403 || !strings.Contains(body, "report_access_denied") {
		t.Fatalf("unshared rerun: %d %s", code, body)
	}
}
