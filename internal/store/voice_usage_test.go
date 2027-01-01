package store

import (
	"context"
	"testing"
	"time"
)

// On SQLite, and on PostgreSQL when JANUS_ROLLUP_TEST_DATABASE_URL is set.

// An event dated hours behind the roller reaches the dashboards' totals, once.
func TestLateUsageEventReachesTheDashboards(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			now := nowUTC()
			scope := UsageScope{UserID: "late", Start: now.Add(-24 * time.Hour), End: now}
			total := func() (int64, int64) {
				t.Helper()
				got, err := s.AggregateUsage(ctx, scope)
				if err != nil {
					t.Fatal(err)
				}
				return got.Requests, got.CostNano
			}
			put := func(at time.Time) *UsageEvent {
				t.Helper()
				e := &UsageEvent{CreatedAt: at, UserID: "late", HTTPStatus: 101, ModelName: "m", CostNano: 5}
				if ok, err := s.InsertLateUsageEvent(ctx, e); err != nil || !ok {
					t.Fatal(ok, err)
				}
				return e
			}
			put(now.Add(-10 * time.Hour)) // before the roller ever ran
			for done := false; !done; {
				var err error
				if done, err = s.RollupUsage(ctx, now); err != nil {
					t.Fatal(err)
				}
			}
			late := put(now.Add(-7 * time.Hour))
			put(now.Add(-time.Minute)) // ahead of the roller: from the log
			if n, cost := total(); n != 3 || cost != 15 {
				t.Errorf("dashboards show %d requests, %d; want 3, 15", n, cost)
			}
			if ok, err := s.InsertLateUsageEvent(ctx, late); ok || err != nil {
				t.Errorf("written twice: %v %v", ok, err)
			}
			if _, err := s.RollupUsage(ctx, now.Add(10*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if n, _ := total(); n != 3 {
				t.Errorf("%d requests after the next roll, want 3", n)
			}
		})
	}
}

// A call billed by time reports no tokens: no output size, instead of 0.
func TestVoiceCallsBilledByTimeHaveNoOutputSize(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			now := nowUTC()
			for model, e := range map[string]*UsageEvent{
				"live":     {AccountingMode: "request_measured"},
				"unpriced": {AccountingMode: "measured_unpriced"},
				"realtime": {AccountingMode: "upstream_reported", TokensIn: 10, TokensOut: 90},
			} {
				e.CreatedAt, e.UserID, e.ModelID, e.ModelName, e.HTTPStatus, e.Streaming = now.Add(-time.Hour), "u", model, model, 101, true
				if err := s.InsertUsageEvent(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			p, err := s.ModelPerformanceSeriesFor(ctx, UsageScope{UserID: "u", Start: now.AddDate(0, 0, -1), End: now}, 30*time.Minute, 48, PerfSelect{Top: 5})
			if err != nil || len(p.Models) != 3 {
				t.Fatal(len(p.Models), err)
			}
			for _, m := range p.Models {
				if got := m.AvgOutputTokens; (got != nil) != (m.ModelName == "realtime") || got != nil && *got != 90 {
					t.Errorf("%s: output size %v", m.ModelName, got)
				}
			}
		})
	}
}
