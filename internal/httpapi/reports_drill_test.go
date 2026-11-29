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

// finishDrillRun completes the next queued run with one row that carries a
// value for every dimension the drill tests use, plus a TopN Other row.
func finishDrillRun(t *testing.T, h *harness, id string) {
	t.Helper()
	ctx := context.Background()
	claimed, err := h.store.ClaimReportRun(ctx, time.Minute)
	if err != nil || claimed == nil || claimed.ID != id {
		t.Fatalf("claim %s: %+v %v", id, claimed, err)
	}
	n := 2.0
	res := reporting.Result{Version: 1, Definition: claimed.Definition,
		Columns: []reporting.Column{{Key: "team", Label: "Team"}, {Key: "requests", Label: "Requests", Unit: "count"}},
		Rows: []reporting.Row{
			{Dimensions: map[string]string{"team": "t-eng", "team_label": "Engineering", "model": "gpt-x", "user": "u-1", "day": "2026-11-20", "modality": "chat"}, Values: map[string]*float64{"requests": &n}},
			{Dimensions: map[string]string{"team": "t-tail"}, Values: map[string]*float64{"requests": &n}, Other: true},
		},
		Totals: map[string]*float64{"requests": &n}}
	if err := h.store.FinishReportRun(ctx, id, claimed.LeaseToken, &res, ""); err != nil {
		t.Fatal(err)
	}
}

func drillRun(t *testing.T, h *harness, u *store.User, parent, dim, value, next string) (int, store.ReportRun, string) {
	t.Helper()
	rr := reportingRequest(t, h, u, "POST", "/reports/runs/"+parent+"/drill", map[string]any{"dimension": dim, "value": value, "next_dimension": next})
	var b struct {
		Run store.ReportRun `json:"run"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &b)
	return rr.Code, b.Run, rr.Body.String()
}

func TestReportDrillHTTPDerivedRunsAndBreadcrumbs(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	ctx := context.Background()
	d := reportDefinitionHTTP()
	d.Name = "Executive overview"
	root, err := h.store.EnqueueReport(ctx, g.owner.ID, "", d)
	if err != nil {
		t.Fatal(err)
	}
	// Not finished yet: nothing to drill into.
	if code, _, body := drillRun(t, h, g.owner, root.ID, "team", "t-eng", "model"); code != 409 || !strings.Contains(body, "drill_not_ready") {
		t.Fatalf("queued parent: %d %s", code, body)
	}
	finishDrillRun(t, h, root.ID)

	// Refusals: value not shown, the Other row, bad dimensions, extra fields.
	for _, c := range []struct {
		body any
		code int
		want string
	}{
		{map[string]any{"dimension": "team", "value": "t-nope", "next_dimension": "model"}, 422, "drill_value_not_in_result"},
		{map[string]any{"dimension": "team", "value": "t-tail", "next_dimension": "model"}, 422, "drill_value_not_in_result"},
		{map[string]any{"dimension": "team", "value": reporting.OtherValue, "next_dimension": "model"}, 400, "invalid_drill"},
		{map[string]any{"dimension": "team", "value": "t-eng", "next_dimension": "team"}, 400, "invalid_drill"},
		{map[string]any{"dimension": "prompt", "value": "t-eng", "next_dimension": "model"}, 400, "invalid_drill"},
		{map[string]any{"dimension": "team", "value": "t-eng", "next_dimension": "salary"}, 400, "invalid_drill"},
		{map[string]any{"dimension": "team", "value": "t-eng", "next_dimension": "model", "table": "missing"}, 422, "drill_value_not_in_result"},
		{map[string]any{"dimension": "team", "value": "t-eng", "next_dimension": "model", "sql": "1"}, 400, "Invalid report request"},
	} {
		rr := reportingRequest(t, h, g.owner, "POST", "/reports/runs/"+root.ID+"/drill", c.body)
		if rr.Code != c.code || !strings.Contains(rr.Body.String(), c.want) {
			t.Fatalf("%v: %d %s", c.body, rr.Code, rr.Body)
		}
	}

	// Five levels, each a new run of the parent's frozen definition plus one filter.
	steps := []struct{ dim, value, next string }{
		{"team", "t-eng", "model"}, {"model", "gpt-x", "user"}, {"user", "u-1", "day"}, {"day", "2026-11-20", "modality"}, {"modality", "chat", "status"},
	}
	parent := root.ID
	ids := []string{}
	for i, step := range steps {
		code, run, body := drillRun(t, h, g.owner, parent, step.dim, step.value, step.next)
		if code != 202 {
			t.Fatalf("level %d: %d %s", i+1, code, body)
		}
		if run.OwnerUserID != g.owner.ID || run.ReportID != "" || run.Drill == nil || len(run.Drill.Path) != i+1 || run.Drill.RootRunID != root.ID || run.Drill.RootName != "Executive overview" || run.Drill.ParentRunID != parent {
			t.Fatalf("level %d run: %+v", i+1, run.Drill)
		}
		if run.Definition.Period != "custom" || run.Definition.Start != root.Definition.Start || run.Definition.End != root.Definition.End {
			t.Fatalf("level %d period changed: %s..%s vs %s..%s", i+1, run.Definition.Start, run.Definition.End, root.Definition.Start, root.Definition.End)
		}
		for _, prev := range steps[:i+1] {
			if f := run.Definition.Filters[prev.dim]; len(f) != 1 || f[0] != prev.value {
				t.Fatalf("level %d filters: %v", i+1, run.Definition.Filters)
			}
		}
		if len(run.Definition.Dimensions) != 1 || run.Definition.Dimensions[0] != step.next {
			t.Fatalf("level %d grouping: %v", i+1, run.Definition.Dimensions)
		}
		ids = append(ids, run.ID)
		finishDrillRun(t, h, run.ID)
		parent = run.ID
	}
	// Reload: the run read carries every crumb.
	rr := reportingRequest(t, h, g.owner, "GET", "/reports/runs/"+parent, nil)
	var got struct {
		Run store.ReportRun `json:"run"`
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.Run.Drill == nil {
		t.Fatalf("read: %d %s", rr.Code, rr.Body)
	}
	for i, step := range got.Run.Drill.Path {
		if step.RunID != ids[i] || step.Dimension != steps[i].dim || step.Value != steps[i].value || step.NextDimension != steps[i].next {
			t.Fatalf("crumb %d: %+v", i, step)
		}
	}
	if got.Run.Drill.Path[0].Label != "Engineering" {
		t.Fatalf("crumb label: %+v", got.Run.Drill.Path[0])
	}
	// Depth limit.
	if code, _, body := drillRun(t, h, g.owner, parent, "team", "t-eng", "model"); code != 422 || !strings.Contains(body, "drill_too_deep") {
		t.Fatalf("sixth level: %d %s", code, body)
	}
	if audits := reportAudits(t, h, "report.drill"); len(audits) != len(steps) {
		t.Fatalf("report.drill audits: %d", len(audits))
	}

	// A retried drill run keeps its crumbs.
	code, run, body := drillRun(t, h, g.owner, root.ID, "team", "t-eng", "user")
	if code != 202 {
		t.Fatalf("drill: %d %s", code, body)
	}
	if rr := reportingRequest(t, h, g.owner, "POST", "/reports/runs/"+run.ID+"/cancel", map[string]any{}); rr.Code != 200 {
		t.Fatalf("cancel: %d %s", rr.Code, rr.Body)
	}
	rr = reportingRequest(t, h, g.owner, "POST", "/reports/runs/"+run.ID+"/retry", map[string]any{})
	var retried struct {
		Run store.ReportRun `json:"run"`
	}
	if rr.Code != 202 || json.Unmarshal(rr.Body.Bytes(), &retried) != nil || retried.Run.Drill == nil ||
		retried.Run.Drill.Path[0].RunID != retried.Run.ID || retried.Run.Drill.ParentRunID != root.ID {
		t.Fatalf("retry: %d %s", rr.Code, rr.Body)
	}
}

func TestReportDrillHTTPScopeIsRechecked(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	ctx := context.Background()
	personal, err := h.store.EnqueueReport(ctx, g.owner.ID, "", reportDefinitionHTTP())
	if err != nil {
		t.Fatal(err)
	}
	finishDrillRun(t, h, personal.ID)
	// Someone else's personal report: not readable for a person, and an
	// administrator's drill would show their own usage instead.
	if code, _, body := drillRun(t, h, g.viewer, personal.ID, "team", "t-eng", "model"); code != 403 {
		t.Fatalf("viewer: %d %s", code, body)
	}
	if code, _, body := drillRun(t, h, g.admin, personal.ID, "team", "t-eng", "model"); code != 403 || !strings.Contains(body, "drill_not_available") {
		t.Fatalf("admin on a personal report: %d %s", code, body)
	}

	// An organization report drilled by an administrator, then by the same
	// person after losing the administrator role.
	org := reportDefinitionHTTP()
	org.Scope = "organization"
	orgRun, err := h.store.EnqueueReport(ctx, g.admin.ID, "", org)
	if err != nil {
		t.Fatal(err)
	}
	finishDrillRun(t, h, orgRun.ID)
	code, run, body := drillRun(t, h, g.admin, orgRun.ID, "team", "t-eng", "model")
	if code != 202 || run.Definition.Scope != "organization" || run.OwnerUserID != g.admin.ID {
		t.Fatalf("admin org drill: %d %s", code, body)
	}
	if err := h.store.UpdateUser(ctx, g.admin.ID, "user", true); err != nil {
		t.Fatal(err)
	}
	demoted := *g.admin
	demoted.Role = "user"
	if code, _, body := drillRun(t, h, &demoted, orgRun.ID, "team", "t-eng", "model"); code != 403 {
		t.Fatalf("demoted drill: %d %s", code, body)
	}
}
