package store

import (
	"context"
	"testing"
	"time"
)

// Whatever the request IDs are, a person's requests, the runs on them and the
// runs without a request add up to what the person is charged.
func TestChargedRunsAddUp(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		day := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
		seedClassifierRuns(t, s, day, true)
		seedClassifierRuns(t, s, day.AddDate(0, 0, 1), false)
		at := day.Add(time.Hour)
		run := func(user, request string) *UsageEvent {
			return &UsageEvent{CreatedAt: at.Add(time.Second), UserID: user, TokenID: "tok", TeamIDs: "team-1", ModelID: "m-chat", ModelName: "chat-model", RunModelID: "m-guard", ClientApp: InternalClientApp,
				EndpointPath: "/internal/secgw/classify", RequestID: request, HTTPStatus: 200, CostNano: 1_000_000}
		}
		chat := func(user, request string, after time.Duration) *UsageEvent {
			return &UsageEvent{CreatedAt: at.Add(after), UserID: user, TokenID: "tok", TeamIDs: "team-1", ModelID: "m-chat", ModelName: "chat-model", RequestID: request, HTTPStatus: 200, CostNano: 5_000_000}
		}
		insertUsage(t, s,
			// Two requests with one ID, a run without a request, one without
			// an ID, and one on another person's request ID.
			chat("alice", "twice", 0), chat("alice", "twice", time.Minute), run("alice", "twice"),
			run("alice", "tool"), run("alice", ""), chat("bob", "bobs", 0), run("alice", "bobs"),
			// A measurement of a personal plan is no classifier run.
			&UsageEvent{CreatedAt: at, UserID: "alice", ModelName: "plan", ClientApp: InternalClientApp, HTTPStatus: 200, RequestID: "probe"})

		f := RequestFilter{UserID: "alice", Start: day.Truncate(24 * time.Hour), End: day.Truncate(24*time.Hour).AddDate(0, 0, 2), Limit: 100}
		runs, err := s.ChargedRuns(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		if want := (ChargedRuns{Runs: 34, CostNano: 34_000_000, UnlistedRuns: 3, UnlistedCostNano: 3_000_000}); runs != want {
			t.Errorf("%+v, want %+v", runs, want)
		}
		events, _, err := s.ListRequests(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AttachClassifierCost(ctx, f, events); err != nil {
			t.Fatal(err)
		}
		sum := runs.UnlistedCostNano
		twice := 0
		for _, e := range events {
			sum += e.CostNano + e.ClassifierCostNano
			if e.RequestID == "twice" && e.ClassifierRuns > 0 {
				twice++
			}
		}
		totals, err := s.AggregateUsage(ctx, UsageScope{UserID: "alice", Start: f.Start, End: f.End})
		if err != nil {
			t.Fatal(err)
		}
		if sum != totals.CostNano || twice != 1 {
			t.Errorf("the list adds up to %d, the total is %d; the runs of an ID used twice stand on %d requests", sum, totals.CostNano, twice)
		}
		if n, err := s.PlanProbes(ctx, f); err != nil || n != 1 || totals.ClassifierRuns-n != runs.Runs {
			t.Errorf("%d measurements (%v) among %d", n, err, totals.ClassifierRuns)
		}
		f.Model = "chat-model"
		if runs, err = s.ChargedRuns(ctx, f); err != nil || runs.Runs != 34 || runs.UnlistedRuns != 0 {
			t.Errorf("a narrowed list: %+v (%v)", runs, err)
		}
	})
}
