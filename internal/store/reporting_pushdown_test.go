package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// TestReportingCapCountsOnlyMatchingRows: scope and filters are applied in
// SQL, so a narrow report over a busy organization reads only its own rows
// and stays under the row cap, and the comparison period is aggregated in
// SQL without reading rows at all.
func TestReportingCapCountsOnlyMatchingRows(t *testing.T) {
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			saved := reportMaxRows
			reportMaxRows = 20
			t.Cleanup(func() { reportMaxRows = saved })
			ctx := context.Background()
			events := []*UsageEvent{}
			add := func(n int, month time.Month, year int, user, team, model string) {
				for i := 0; i < n; i++ {
					events = append(events, &UsageEvent{CreatedAt: time.Date(year, month, 1+i%27, 12, 0, i, 0, time.UTC), UserID: user, TeamIDs: team, ModelID: model, HTTPStatus: 200, TokensIn: 10, CostNano: 1000, GroupIDs: []string{}})
				}
			}
			add(60, time.January, 2026, "busy", "team-big", "model-busy")
			add(8, time.January, 2026, "small", "team-small", "model-narrow")
			add(60, time.December, 2025, "busy", "team-big", "model-busy")
			add(45, time.December, 2025, "small", "team-small", "model-narrow")
			if err := s.InsertUsageEvents(ctx, events, false); err != nil {
				t.Fatal(err)
			}
			d := reportDefinition()
			if _, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true}); err == nil || !strings.Contains(err.Error(), "exceeds 20 source rows") {
				t.Fatalf("unfiltered busy report: want the cap error, got %v", err)
			}
			check := func(label string, d reporting.Definition, scope reporting.Scope, rows, previous float64) {
				t.Helper()
				r, err := s.QueryReport(ctx, d, scope)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				if float64(r.SourceRows) != rows || *r.Totals["requests"] != rows {
					t.Fatalf("%s: rows=%d totals=%v, want %v", label, r.SourceRows, *r.Totals["requests"], rows)
				}
				if d.Compare && (r.PreviousTotals["requests"] == nil || *r.PreviousTotals["requests"] != previous) {
					t.Fatalf("%s: previous=%v, want %v", label, r.PreviousTotals["requests"], previous)
				}
			}
			narrow := reportDefinition()
			narrow.Filters = map[string][]string{"model": {"model-narrow"}}
			check("model filter", narrow, reporting.Scope{Admin: true}, 8, 0)
			check("user scope", reportDefinition(), reporting.Scope{UserID: "small"}, 8, 0)
			check("team scope", reportDefinition(), reporting.Scope{TeamIDs: []string{"team-small"}}, 8, 0)
			// The previous period holds 45 matching rows, over the cap of
			// 20: an ungrouped comparison totals it with one SQL aggregate,
			// not rows.
			ungrouped := func(d reporting.Definition) reporting.Definition {
				d.Template, d.Dimensions, d.Sections = "", nil, nil
				d.Compare = true
				return d
			}
			check("model filter with compare", ungrouped(narrow), reporting.Scope{Admin: true}, 8, 45)
			check("team scope with compare", ungrouped(reportDefinition()), reporting.Scope{TeamIDs: []string{"team-small"}}, 8, 45)
			// Grouped tables compare row by row; on the raw engine the
			// baseline's requests are read and count against the same cap
			// (reporting_rowcompare.go), so 45 baseline rows refuse plainly.
			narrow.Compare = true
			if _, err := s.QueryReport(ctx, narrow, reporting.Scope{Admin: true}); err == nil || !strings.Contains(err.Error(), "exceeds 20 source rows") {
				t.Fatalf("grouped compare over a busy baseline: want the cap error, got %v", err)
			}
		})
	}
}

// TestReportingPreviousTotalsMatchRows: the SQL comparison aggregate gives
// exactly the totals and warnings reportMetrics and reportFactWarnings give
// over the same period's rows, for every metric, scope and filter kind.
func TestReportingPreviousTotalsMatchRows(t *testing.T) {
	if raceEnabled {
		// Pure query-equivalence matrix with no concurrency: under -race it takes
		// 7+ minutes. The FIPS CI job (no -race) runs it in full.
		t.Skip("equivalence matrix runs in the non-race (FIPS) job")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			domain := reportEquivalenceDomain(t, s)
			start, end := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 17, 6, 0, 0, 0, time.UTC)
			checked := 0
			for _, groupMode := range []string{"historical", "current"} {
				for _, dim := range strings.Fields("user team group model upstream requested_model modality model_family provider hosting client_app billing_source project cost_center service_token status error endpoint") {
					values := domain[dim]
					for _, wanted := range [][]string{nil, values[:1], values[len(values)/2:], {"(unknown)"}, {"(none)", values[0]}} {
						for _, scope := range []reporting.Scope{{Admin: true}, {UserID: "carol"}, {TeamIDs: []string{"team-1"}}} {
							d := reportDefinition()
							d.GroupMode = groupMode
							d.Metrics = strings.Fields("requests tokens_in tokens_out tokens_cached cost_usd errors success_rate latency_p50_ms latency_p95_ms ttfb_p95_ms cache_hit_rate active_users quota_denials security_blocks fallbacks estimated_requests unpriced_requests")
							if wanted != nil {
								d.Filters = map[string][]string{dim: wanted}
							}
							facts, err := s.reportFacts(ctx, start, end, scope, d)
							if err != nil {
								t.Fatal(err)
							}
							totals, warnings, ok, err := s.reportPreviousTotals(ctx, start, end, scope, d, d.Metrics)
							if err != nil || !ok {
								t.Fatalf("%s %v: ok=%v err=%v", dim, wanted, ok, err)
							}
							want, _ := json.Marshal([]any{reportMetrics(facts, d.Metrics), reportFactWarnings(facts)})
							got, _ := json.Marshal([]any{totals, warnings})
							if string(want) != string(got) {
								t.Fatalf("%s %s %v %+v:\nrows: %s\nsql:  %s", groupMode, dim, wanted, scope, want, got)
							}
							checked++
						}
					}
				}
			}
			if checked < 500 {
				t.Fatalf("checked only %d", checked)
			}
			t.Logf("%s: %d previous-total cases checked", name, checked)
		})
	}
}
