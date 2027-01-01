package store

import (
	"context"
	"testing"
	"time"
)

// The previous release ran for ten hours after a roll back and counted the
// classifier runs as requests. The current one starts again on that database:
// its hourly totals must agree with the request log.
func TestRunsCountedByThePreviousReleaseAreRepaired(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		at := floorHour(nowUTC()).Add(-10 * time.Hour)
		for range 5 {
			insertUsage(t, s, &UsageEvent{CreatedAt: at.Add(time.Minute), UserID: "u", HTTPStatus: 200, ModelName: "m", CostNano: 3})
		}
		for range 10 {
			insertUsage(t, s, &UsageEvent{CreatedAt: at.Add(time.Minute), ClientApp: InternalClientApp, HTTPStatus: 502, ModelName: "guard", CostNano: 7})
		}
		rollUsageAll(t, s, nowUTC())
		check := func(when string) {
			t.Helper()
			got, err := s.AggregateUsage(ctx, UsageScope{Start: at, End: nowUTC()})
			if err != nil {
				t.Fatal(err)
			}
			if got.Requests != 5 || got.ErrorCount != 0 || got.ClassifierRuns != 10 || got.ClassifierCostNano != 70 || got.CostNano != 85 {
				t.Errorf("%s: %d requests, %d errors, %d runs, cost %d of which runs %d; the request log has 5, 0, 10, 85, 70",
					when, got.Requests, got.ErrorCount, got.ClassifierRuns, got.CostNano, got.ClassifierCostNano)
			}
		}
		check("before")
		// What 73d452c writes for a run: all of them, then some more of them
		// into a row that has runs already.
		for _, q := range []string{
			`UPDATE usage_rollup SET request_count = run_count, error_count = run_count, run_count = 0, run_cost_nanousd = 0 WHERE user_id = ''`,
			`UPDATE usage_rollup SET request_count = 4, error_count = 4, run_count = 6, run_cost_nanousd = 42 WHERE user_id = ''`,
		} {
			if err := s.exec(ctx, q); err != nil {
				t.Fatal(err)
			}
			for _, want := range []int64{1, 0} {
				if n, err := s.RepairRolledUpRuns(ctx); err != nil || n != want {
					t.Errorf("repaired %d sums, want %d (%v)", n, want, err)
				}
			}
			check("after the repair")
		}
	})
}
