package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// seedClassifierRuns writes ten failed chats of one person on day, each with
// three classifier runs that succeeded: on nobody, or on the request.
func seedClassifierRuns(t *testing.T, s *Store, day time.Time, onRequest bool) {
	t.Helper()
	for i := range 10 {
		at := day.Add(time.Duration(i) * time.Minute)
		chat := &UsageEvent{CreatedAt: at, UserID: "alice", TokenID: "tok", TeamIDs: "team-1", ModelID: "m-chat", ModelName: "chat-model", ModelFamily: "f", ModelProvider: "p", ModelHosting: "cloud",
			Modality: "chat", EndpointPath: "/v1/chat/completions", RequestID: fmt.Sprintf("%s-%d", day.Format("0102"), i),
			HTTPStatus: 500, LatencyMs: 9000, TTFBMs: 4000, TokensIn: 100, CostNano: 5_000_000, CostStatus: "priced"}
		insertUsage(t, s, chat)
		for range 3 {
			run := &UsageEvent{CreatedAt: at.Add(time.Second), ModelID: "m-guard", ModelName: "guard", ModelFamily: "f", ModelProvider: "p", ModelHosting: "cloud",
				Modality: "classification", EndpointPath: "/internal/secgw/classify", ClientApp: InternalClientApp, RequestID: chat.RequestID,
				HTTPStatus: 200, LatencyMs: 40, TTFBMs: 40, TokensIn: 7, CostNano: 1_000_000, CostStatus: "priced"}
			if onRequest {
				run.UserID, run.TokenID, run.TeamIDs = chat.UserID, chat.TokenID, chat.TeamIDs
				run.ModelID, run.ModelName, run.RunModelID, run.RunModelName = chat.ModelID, chat.ModelName, run.ModelID, run.ModelName
			}
			insertUsage(t, s, run)
		}
	}
}

// Classifier runs are never requests: ten failed chats with three runs each
// are ten requests, 0% success and the speed of the chats, whoever pays, from
// the raw log and from the hourly sums. The organization's cost is the same
// in both modes; the person's holds the runs only in "request".
func TestClassifierRunsAreNotRequests(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		days := map[string]time.Time{
			ClassifierCostSeparate: time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC),
			ClassifierCostRequest:  time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC),
		}
		seedClassifierRuns(t, s, days[ClassifierCostSeparate], false)
		seedClassifierRuns(t, s, days[ClassifierCostRequest], true)

		check := func(from string) {
			t.Helper()
			for mode, day := range days {
				label := from + ", " + mode
				personCost := 0.05
				if mode == ClassifierCostRequest {
					personCost = 0.08
				}
				start, end := day.Truncate(24*time.Hour), day.Truncate(24*time.Hour).Add(24*time.Hour)
				def := reporting.Definition{Version: 1, Template: "usage", Scope: "organization", Period: "custom", Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339), Timezone: "UTC", GroupMode: "historical",
					Metrics: []string{"requests", "errors", "success_rate", "latency_p50_ms", "latency_p95_ms", "ttfb_p95_ms", "cost_usd", "tokens_in", "classifier_runs", "classifier_cost_usd"}, Dimensions: []string{"user"}}
				res, err := s.QueryReport(ctx, def, reporting.Scope{Admin: true})
				if err != nil {
					t.Fatal(err)
				}
				value := func(m map[string]*float64, k string) float64 {
					if m[k] == nil {
						t.Errorf("%s: %s is missing", label, k)
						return -1
					}
					return *m[k]
				}
				near := func(what string, got, want float64) {
					t.Helper()
					if d := got - want; d > want*0.06+1e-9 || -d > want*0.06+1e-9 {
						t.Errorf("%s: %s = %v, want %v", label, what, got, want)
					}
				}
				for k, want := range map[string]float64{"requests": 10, "errors": 10, "success_rate": 0, "latency_p50_ms": 9000, "latency_p95_ms": 9000, "ttfb_p95_ms": 4000, "cost_usd": 0.08, "tokens_in": 1210, "classifier_runs": 30, "classifier_cost_usd": 0.03} {
					near(k, value(res.Totals, k), want)
				}
				if res.SourceRows != 10 {
					t.Errorf("%s: the report is made of %d requests, want 10", label, res.SourceRows)
				}
				for _, row := range res.Rows {
					if row.Dimensions["user"] == "alice" {
						near("alice's cost", value(row.Values, "cost_usd"), personCost)
						near("alice's requests", value(row.Values, "requests"), 10)
					} else if n := value(row.Values, "requests"); n != 0 {
						t.Errorf("%s: %v has %v requests", label, row.Dimensions, n)
					}
				}
				line := false
				for _, sec := range res.Sections {
					line = line || sec.ID == "classifier_runs"
				}
				if !line {
					t.Errorf("%s: the report has no line for the runs", label)
				}
				// Whoever may not see costs sees the count alone.
				hidden, err := s.QueryReport(ctx, def, reporting.Scope{Admin: true, HideCosts: true})
				if err != nil {
					t.Fatal(err)
				}
				for _, sec := range hidden.Sections {
					if sec.ID == "classifier_runs" && (len(sec.Rows) != 1 || sec.Rows[0].Values["classifier_cost_usd"] != nil || value(sec.Rows[0].Values, "classifier_runs") != 30) {
						t.Errorf("%s: with costs hidden the line reads %+v", label, sec.Rows)
					}
				}
				if hidden.Totals["classifier_cost_usd"] != nil {
					t.Errorf("%s: the cost of runs is shown to someone who may not see costs", label)
				}
				// The dashboards.
				org, err := s.AggregateUsage(ctx, UsageScope{Start: start, End: end})
				if err != nil {
					t.Fatal(err)
				}
				if org.Requests != 10 || org.ErrorCount != 10 || org.CostNano != 80_000_000 || org.ClassifierRuns != 30 || org.ClassifierCostNano != 30_000_000 {
					t.Errorf("%s: organization totals %+v", label, org)
				}
				person, err := s.AggregateUsage(ctx, UsageScope{UserID: "alice", Start: start, End: end})
				if err != nil {
					t.Fatal(err)
				}
				if person.Requests != 10 || person.ErrorCount != 10 {
					t.Errorf("%s: alice's totals %+v", label, person)
				}
				near("alice's cost on her page", float64(person.CostNano)/1e9, personCost)
				series, err := s.UsageSeries(ctx, UsageScope{Start: start, End: end}, 24*time.Hour, 1)
				if err != nil {
					t.Fatal(err)
				}
				var n, runs int64
				for _, p := range series {
					n, runs = n+p.Totals.Requests, runs+p.Totals.ClassifierRuns
				}
				if n != 10 || runs != 30 {
					t.Errorf("%s: the graph shows %d requests and %d runs", label, n, runs)
				}
			}
		}
		check("raw log")
		now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		rollUsageAll(t, s, now)
		cubeRollAll(t, s, now, 50)
		check("hourly sums")
	})
}

// A request shows what its runs cost, in both modes.
func TestClassifierCostOfARequest(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		day := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
		seedClassifierRuns(t, s, day, false)
		seedClassifierRuns(t, s, day.Add(24*time.Hour), true)
		for id, onRequest := range map[string]int64{"1103-4": 0, "1104-4": 3_000_000} {
			c, err := s.ClassifierCostOfRequest(ctx, id)
			if err != nil || c.Runs != 3 || c.CostNano != 3_000_000 || c.OnRequestNano != onRequest {
				t.Errorf("%s: %+v %v", id, c, err)
			}
			runs, err := s.SecgwClassifierRunsForRequest(ctx, id)
			if err != nil || len(runs) != 3 || runs[0].ModelName != "guard" || runs[0].CostNano != 1_000_000 {
				t.Errorf("%s: runs %+v %v", id, runs, err)
			}
		}
		if _, err := s.ClassifierCostMode(ctx); err != nil {
			t.Fatal(err)
		}
		if mode, _ := s.ClassifierCostMode(ctx); mode != ClassifierCostSeparate {
			t.Errorf("the default is %q", mode)
		}
		if err := s.SetClassifierCostMode(ctx, "both"); err == nil {
			t.Error("an unknown choice was stored")
		}
	})
}
