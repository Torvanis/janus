package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// A schedule runs its report with the values it binds; values that stop
// being valid pause it like lost access does.
func TestReportScheduleParameterValues(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	d.Parameters = []string{reporting.ParameterPeriod}
	def := &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	// No values: refused at save.
	sched := &ReportSchedule{ReportID: def.ID, OwnerUserID: owner, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true}
	if err := s.SaveReportSchedule(ctx, sched); err == nil {
		t.Fatal("schedule without values saved")
	}
	sched.Parameters = &reporting.ParameterValues{Period: "previous_month"}
	if err := s.SaveReportSchedule(ctx, sched); err != nil {
		t.Fatal(err)
	}
	if n, err := s.EnqueueDueReports(ctx, sched.NextRunAt.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("enqueue due: %d %v", n, err)
	}
	claimed, err := s.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Named periods are frozen at enqueue (custom + source_period).
	if claimed.Definition.SourcePeriod != "previous_month" || claimed.Definition.Period != "custom" {
		t.Fatalf("scheduled run definition %+v", claimed.Definition)
	}
	// Stored values that no longer apply (the report stopped asking for a
	// period) pause the schedule instead of running something else.
	def.Definition.Parameters = []string{reporting.ParameterModel}
	def.Definition.Filters = map[string][]string{"model": {"x"}}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListReportSchedules(ctx)
	if err != nil || len(list) != 1 {
		t.Fatal(err)
	}
	if n, err := s.EnqueueDueReports(ctx, list[0].NextRunAt.Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("enqueue with stale values: %d %v", n, err)
	}
	list, _ = s.ListReportSchedules(ctx)
	if list[0].PausedAt == nil || !strings.Contains(list[0].PausedReason, "no longer allowed") || strings.Contains(list[0].PausedReason, "failed runs") {
		t.Fatalf("schedule with stale values not paused for its answers: %+v", list[0])
	}
	if list[0].ConsecutiveFailures != 0 {
		t.Fatalf("a parameter pause counted a failure: %d", list[0].ConsecutiveFailures)
	}
	// Paused schedules do not fire.
	if n, err := s.EnqueueDueReports(ctx, list[0].NextRunAt.Add(48*time.Hour)); err != nil || n != 0 {
		t.Fatalf("paused schedule fired: %d %v", n, err)
	}
	// Resume refuses while the answers are still not allowed.
	var pe *ReportParameterError
	if _, err := s.ResumeReportSchedule(ctx, list[0].ID); !errors.As(err, &pe) {
		t.Fatalf("resume with stale answers: %v", err)
	}
	// Once the report asks for the period again, resume clears the pause
	// and the failure count together.
	def.Definition.Parameters = []string{reporting.ParameterPeriod}
	def.Definition.Filters = nil
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `UPDATE report_schedule SET consecutive_failures=2 WHERE id=?`, list[0].ID); err != nil {
		t.Fatal(err)
	}
	after, err := s.ResumeReportSchedule(ctx, list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.PausedAt != nil || after.PausedReason != "" || after.ConsecutiveFailures != 0 || !after.Enabled || after.Parameters == nil || after.Parameters.Period != "previous_month" {
		t.Fatalf("resumed schedule %+v", after)
	}
}

func TestReportViewNormalize(t *testing.T) {
	v, err := NormalizeReportView(ReportView{Tables: map[string]ReportTableView{
		"main":            {Hidden: []string{"a", "a", "b_label"}, Sort: "requests"},
		"executive_users": {},
		"usage~2":         {Q: "  x  ", Sort: "", Dir: "desc"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Tables) != 2 || len(v.Tables["main"].Hidden) != 2 || v.Tables["main"].Dir != "asc" || v.Tables["usage~2"].Q != "x" || v.Tables["usage~2"].Dir != "" {
		t.Fatalf("normalized %+v", v)
	}
	many := ReportView{Tables: map[string]ReportTableView{}}
	for i := 0; i < reportViewMaxTables+1; i++ {
		many.Tables["t"+itoa(i)] = ReportTableView{Sort: "a"}
	}
	if _, err := NormalizeReportView(many); !errors.Is(err, ErrReportViewInvalid) {
		t.Fatalf("too many tables: %v", err)
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := s.SaveReportView(ctx, "u1", "r1", ReportView{Tables: map[string]ReportTableView{"main": {Sort: "requests", Dir: "desc"}}}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SaveReportView(ctx, "u1", "r1", ReportView{Tables: map[string]ReportTableView{"main": {Sort: "cost_usd"}}}); err != nil {
				t.Fatal(err)
			}
			got, err := s.ReportViewFor(ctx, "u1", "r1")
			if err != nil || got == nil || got.Tables["main"].Sort != "cost_usd" {
				t.Fatalf("upsert: %+v %v", got, err)
			}
			// An empty view is a reset.
			if _, err := s.SaveReportView(ctx, "u1", "r1", ReportView{}); err != nil {
				t.Fatal(err)
			}
			if got, _ := s.ReportViewFor(ctx, "u1", "r1"); got != nil {
				t.Fatalf("empty view kept: %+v", got)
			}
			// Schedule values upsert too.
			for _, period := range []string{"today", "yesterday"} {
				if err := s.saveReportScheduleParams(ctx, "s1", &reporting.ParameterValues{Period: period}); err != nil {
					t.Fatal(err)
				}
			}
			list := []ReportSchedule{{ID: "s1"}}
			if err := s.fillReportScheduleParams(ctx, list); err != nil || list[0].Parameters == nil || list[0].Parameters.Period != "yesterday" {
				t.Fatalf("schedule values: %+v %v", list[0].Parameters, err)
			}
		})
	}
}
