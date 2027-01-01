package store

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// TestReportingPreviousTotalsCoverEveryComparedMetric: a compare-on report
// carries a previous-period value for every metric a reader compares —
// the definition's metrics and, for the executive summary, its headline
// metrics (errors and success_rate were missing, so their KPI cards said
// "No prior-period value"). Each value equals a direct computation over
// the previous period: hand-written SQL over usage_event for the counted
// measures, and the row engine for every metric.
func TestReportingPreviousTotalsCoverEveryComparedMetric(t *testing.T) {
	all := strings.Fields("requests tokens_in tokens_out tokens_cached cost_usd errors success_rate latency_p50_ms latency_p95_ms ttfb_p95_ms cache_hit_rate active_users quota_denials security_blocks fallbacks estimated_requests unpriced_requests")
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			start, end := time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC)
			ps, pe := start.Add(-end.Sub(start)), start

			// Direct computation: the documented definitions, in SQL over
			// the raw table, independent of the report engine. Janus's own classifier runs
			// (janus-...) have a cost and tokens but are no requests.
			var requests, errs, complete, success, users int64
			var costNano, in, out, cached float64
			if err := s.queryRow(ctx, `SELECT COUNT(CASE WHEN client_app NOT LIKE 'janus-%' THEN 1 END),
 COUNT(CASE WHEN client_app NOT LIKE 'janus-%' AND http_status >= 400 AND http_status <> 499 THEN 1 END),
 COUNT(CASE WHEN client_app NOT LIKE 'janus-%' AND http_status > 0 AND http_status <> 499 THEN 1 END),
 COUNT(CASE WHEN client_app NOT LIKE 'janus-%' AND http_status > 0 AND http_status <> 499 AND http_status < 400 THEN 1 END),
 COUNT(DISTINCT CASE WHEN client_app NOT LIKE 'janus-%' AND user_id <> '' THEN user_id END),
 CAST(COALESCE(SUM(cost_nanousd), 0) AS DOUBLE PRECISION), CAST(COALESCE(SUM(tokens_in), 0) AS DOUBLE PRECISION),
 CAST(COALESCE(SUM(tokens_out), 0) AS DOUBLE PRECISION), CAST(COALESCE(SUM(tokens_cached), 0) AS DOUBLE PRECISION)
 FROM usage_event WHERE created_at >= ? AND created_at < ?`, FormatTime(ps), FormatTime(pe)).
				Scan(&requests, &errs, &complete, &success, &users, &costNano, &in, &out, &cached); err != nil {
				t.Fatal(err)
			}
			if requests == 0 || errs == 0 || complete == 0 {
				t.Fatalf("fixture has no previous-period traffic: %d requests, %d errors, %d complete", requests, errs, complete)
			}
			direct := map[string]float64{
				"requests": float64(requests), "errors": float64(errs), "success_rate": float64(success) / float64(complete),
				"active_users": float64(users), "cost_usd": costNano / 1e9, "tokens_in": in, "tokens_out": out, "tokens_cached": cached,
			}
			prevFacts, err := s.reportFacts(ctx, ps, pe, reporting.Scope{Admin: true}, reportDefinition())
			if err != nil {
				t.Fatal(err)
			}
			rowTotals := reportMetrics(prevFacts, all)

			for _, tc := range []struct {
				label            string
				template         string
				sections, metric []string
				want             []string
			}{
				// The live dev report: three definition metrics, executive section.
				{"executive", "executive", []string{"executive"}, []string{"requests", "cost_usd", "active_users"}, []string{"active_users", "cost_usd", "errors", "requests", "success_rate"}},
				{"executive by template", "executive", nil, []string{"requests", "cost_usd", "active_users"}, []string{"active_users", "cost_usd", "errors", "requests", "success_rate"}},
				{"team usage", "team_usage", []string{"usage"}, []string{"requests", "tokens_in", "tokens_out", "cost_usd"}, []string{"cost_usd", "requests", "tokens_in", "tokens_out"}},
				{"every metric", "executive", []string{"executive", "reliability"}, all, append([]string{}, all...)},
			} {
				d := reportDefinition()
				d.Template, d.Sections, d.Metrics, d.Dimensions = tc.template, tc.sections, tc.metric, []string{"day"}
				d.Start, d.End, d.Compare = FormatTime(start), FormatTime(end), true
				r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
				if err != nil {
					t.Fatalf("%s: %v", tc.label, err)
				}
				got := []string{}
				for k := range r.PreviousTotals {
					got = append(got, k)
				}
				sort.Strings(got)
				sort.Strings(tc.want)
				if strings.Join(got, " ") != strings.Join(tc.want, " ") {
					t.Fatalf("%s: previous totals cover %v, want %v", tc.label, got, tc.want)
				}
				for _, m := range tc.want {
					v := r.PreviousTotals[m]
					if v == nil {
						t.Fatalf("%s: previous %s is null", tc.label, m)
					}
					if want, ok := direct[m]; ok && math.Abs(*v-want) > 1e-9*math.Max(1, math.Abs(want)) {
						t.Fatalf("%s: previous %s = %v, direct SQL gives %v", tc.label, m, *v, want)
					}
					if want := rowTotals[m]; want == nil || *v != *want {
						t.Fatalf("%s: previous %s = %v, row engine gives %v", tc.label, m, *v, want)
					}
				}
				// The rule-based comparison section covers the same metrics.
				for _, sec := range r.Sections {
					if sec.ID != "comparison" {
						continue
					}
					for _, m := range tc.want {
						if _, ok := sec.Rows[0].Values[m+"_relative_change"]; !ok {
							t.Fatalf("%s: comparison section lacks %s", tc.label, m)
						}
					}
				}
				// The previous totals survive the stored JSON round trip.
				raw, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				var back struct {
					Previous map[string]*float64 `json:"previous_totals"`
				}
				if err := json.Unmarshal(raw, &back); err != nil {
					t.Fatal(err)
				}
				for _, m := range tc.want {
					if back.Previous[m] == nil || *back.Previous[m] != *r.PreviousTotals[m] {
						t.Fatalf("%s: stored previous %s = %v, want %v", tc.label, m, back.Previous[m], *r.PreviousTotals[m])
					}
				}
			}
		})
	}
}
