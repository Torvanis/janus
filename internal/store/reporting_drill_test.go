package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// completeReportRunForDrill finishes run with a team table: Engineering
// (labelled), a team without a label and a TopN Other row.
func completeReportRunForDrill(t *testing.T, s *Store, run *ReportRun) {
	t.Helper()
	ctx := context.Background()
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil || claimed == nil || claimed.ID != run.ID {
		t.Fatalf("claim %v %v", claimed, err)
	}
	n := 4.0
	res := reporting.Result{Version: 1, Definition: claimed.Definition,
		Columns: []reporting.Column{{Key: "team", Label: "Team"}, {Key: "requests", Label: "Requests", Unit: "count"}},
		Rows: []reporting.Row{
			{Dimensions: map[string]string{"team": "t-eng", "team_label": "Engineering"}, Values: map[string]*float64{"requests": &n}},
			{Dimensions: map[string]string{"team": "t-ops"}, Values: map[string]*float64{"requests": &n}},
			{Dimensions: map[string]string{"team": "t-tail"}, Values: map[string]*float64{"requests": &n}, Other: true},
		},
		Sections: []reporting.Section{{ID: "executive_models", Columns: []reporting.Column{{Key: "model"}}, Rows: []reporting.Row{{Dimensions: map[string]string{"model": "gpt-x"}}}}},
		Totals:   map[string]*float64{"requests": &n}}
	if err := s.FinishReportRun(ctx, run.ID, claimed.LeaseToken, &res, ""); err != nil {
		t.Fatal(err)
	}
}

func TestReportDrillValueMustBeInResult(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	run, err := s.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	completeReportRunForDrill(t, s, run)
	run, err = s.ReportRunByID(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ table, dim, value, label string }{
		{reporting.MainTable, "team", "t-eng", "Engineering"},
		{reporting.MainTable, "team", "t-ops", "t-ops"},
		{"executive_models", "model", "gpt-x", "gpt-x"},
	} {
		label, err := s.ReportRunDrillLabel(ctx, run, c.table, c.dim, c.value)
		if err != nil || label != c.label {
			t.Fatalf("%s %s=%s: %q %v", c.table, c.dim, c.value, label, err)
		}
	}
	for _, c := range []struct{ table, dim, value string }{
		{reporting.MainTable, "team", "t-unknown"}, // never shown
		{reporting.MainTable, "team", "t-tail"},    // only inside the Other row
		{reporting.MainTable, "model", "gpt-x"},    // shown in another table
		{"nope", "team", "t-eng"},                  // no such table
	} {
		if _, err := s.ReportRunDrillLabel(ctx, run, c.table, c.dim, c.value); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s %s=%s accepted: %v", c.table, c.dim, c.value, err)
		}
	}
}

func TestReportDrillRunKeepsPathAndDepthLimit(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	d.Name = "Executive overview"
	root, err := s.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	if root.Drill != nil {
		t.Fatalf("ordinary run has a drill path: %+v", root.Drill)
	}
	completeReportRunForDrill(t, s, root)
	parent, err := s.ReportRunByID(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for level := 1; level <= reporting.DrillMaxDepth; level++ {
		step := ReportDrillStep{RunID: "ignored", Dimension: "team", Value: "t-eng", Label: "Engineering", NextDimension: "model"}
		drill, err := NextReportDrill(parent, step)
		if err != nil {
			t.Fatalf("level %d: %v", level, err)
		}
		next := reporting.DrillDefinition(parent.Definition, "team", "t-eng", "model")
		run, err := s.EnqueueReportDrill(ctx, owner, "", next, 0, drill)
		if err != nil {
			t.Fatalf("level %d: %v", level, err)
		}
		ids = append(ids, run.ID)
		got, err := s.ReportRunByID(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Drill == nil || got.Drill.ParentRunID != parent.ID || got.Drill.RootRunID != root.ID || got.Drill.RootName != "Executive overview" || len(got.Drill.Path) != level {
			t.Fatalf("level %d path: %+v", level, got.Drill)
		}
		for i, step := range got.Drill.Path {
			if step.RunID != ids[i] || step.Label != "Engineering" {
				t.Fatalf("level %d step %d: %+v (runs %v)", level, i, step, ids)
			}
		}
		if f := got.Definition.Filters["team"]; len(f) != 1 || f[0] != "t-eng" || len(got.Definition.Dimensions) != 1 || got.Definition.Dimensions[0] != "model" {
			t.Fatalf("level %d definition: %+v", level, got.Definition)
		}
		completeReportRunForDrill(t, s, got)
		if parent, err = s.ReportRunByID(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NextReportDrill(parent, ReportDrillStep{Dimension: "team", Value: "t-eng", NextDimension: "user"}); !errors.Is(err, ErrReportDrillDepth) {
		t.Fatalf("depth %d accepted: %v", reporting.DrillMaxDepth+1, err)
	}
	// The run list reads the path too (breadcrumbs in history).
	page, _, err := s.ListReportRunsPage(ctx, ReportRunQuery{OwnerUserID: owner, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	drilled := 0
	for _, r := range page {
		if r.Drill != nil {
			drilled++
		}
	}
	if drilled != reporting.DrillMaxDepth {
		t.Fatalf("listed drill runs: %d", drilled)
	}
	// The active-run limit applies to drill runs as to any run.
	drill, _ := NextReportDrill(&ReportRun{ID: root.ID, Definition: d}, ReportDrillStep{Dimension: "team", Value: "t-eng", NextDimension: "user"})
	if _, err := s.EnqueueReportDrill(ctx, owner, "", reporting.DrillDefinition(d, "team", "t-eng", "user"), 1, drill); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueReportDrill(ctx, owner, "", reporting.DrillDefinition(d, "team", "t-eng", "user"), 1, drill); !errors.Is(err, ErrReportActiveLimit) {
		t.Fatalf("active limit: %v", err)
	}
}

// The request log's model_id and team filters match what the report's
// model and team dimensions count, so a drill-through lists the same rows.
func TestReportRequestLogFiltersMatchReportDimensions(t *testing.T) {
	s, owner, _ := reportRunsFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, e := range []*UsageEvent{
		{ID: NewID(), CreatedAt: now, UserID: owner, ModelID: "m-1", ModelName: "gpt-x", TeamIDs: "t-eng", HTTPStatus: 200},
		{ID: NewID(), CreatedAt: now, UserID: owner, ModelID: "", ModelName: "m-1", TeamIDs: "t-eng,t-ops", HTTPStatus: 200},
		{ID: NewID(), CreatedAt: now, UserID: owner, ModelID: "m-2", ModelName: "m-1", TeamIDs: "t-ops", HTTPStatus: 200},
	} {
		e.RequestID = e.ID
		if err := s.InsertUsageEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	count := func(f RequestFilter) int {
		f.Limit = 50
		_, total, err := s.ListRequests(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return total
	}
	if n := count(RequestFilter{ModelKey: "m-1"}); n != 2 {
		t.Fatalf("model_id m-1: %d", n)
	}
	if n := count(RequestFilter{TeamIDs: []string{"t-eng"}}); n != 2 {
		t.Fatalf("team t-eng: %d", n)
	}
	if n := count(RequestFilter{TeamIDs: []string{"t-ops"}, ModelKey: "m-2"}); n != 1 {
		t.Fatalf("team t-ops and model m-2: %d", n)
	}
}
