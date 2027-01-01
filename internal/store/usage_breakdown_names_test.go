package store

import (
	"context"
	"testing"
	"time"
)

// Usage recorded before a model was renamed, or before its provider was
// removed, stays in the model breakdowns; made-up names still do not appear.
func TestModelBreakdownKeepsUsageOfRenamedAndRemovedModels(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		now := time.Now().UTC()
		up, err := s.CreateUpstream(ctx, "prov", "openai_compatible", "https://api.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		gone, err := s.CreateUpstream(ctx, "gone", "openai_compatible", "https://gone.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		m, old := seedEnabledModel(t, s, up.ID, "vendor/raw-name"), seedEnabledModel(t, s, gone.ID, "old-model")
		if err := s.SetModelDisplayName(ctx, m.ID, "fable-5-new"); err != nil {
			t.Fatal(err)
		}
		if err := s.SoftDeleteUpstream(ctx, gone.ID); err != nil {
			t.Fatal(err)
		}
		event := func(age time.Duration, id, name string, cost int64) *UsageEvent {
			return &UsageEvent{CreatedAt: now.Add(-age), UserID: "u", ServiceTokenID: "svc", TokenID: "tok", ModelID: id, ModelName: name, HTTPStatus: 200, TokensOut: cost, CostNano: cost}
		}
		insertUsage(t, s,
			event(48*time.Hour, m.ID, "fable-5", 5),
			event(47*time.Hour, m.ID, "fable-4", 4),
			event(time.Hour, m.ID, "fable-5-new", 1),
			event(46*time.Hour, old.ID, "old-model", 7),
			event(2*time.Hour, "", "made-up", 100))
		check := func(t *testing.T, stage string) {
			t.Helper()
			want := map[string]int64{"fable-5-new": 10, "old-model": 7}
			scope := UsageScope{Start: now.AddDate(0, 0, -7), End: now}
			rows, err := s.BreakdownUsage(ctx, scope, "model", BreakdownMetricCost)
			if err != nil {
				t.Fatal(err)
			}
			byToken, err := s.BreakdownUsageBy(ctx, scope, "service_token", "model")
			if err != nil {
				t.Fatal(err)
			}
			for name, rows := range map[string][]Breakdown{"BreakdownUsage": rows, "BreakdownUsageBy": byToken["svc"]} {
				if len(rows) != len(want) || rows[0].Key != "fable-5-new" {
					t.Errorf("%s, %s: %+v, want %v, most used first", stage, name, rows, want)
				}
				for _, r := range rows {
					if r.Totals.CostNano != want[r.Key] || r.Label != r.Key {
						t.Errorf("%s, %s: %s (%q) costs %d, want %d", stage, name, r.Key, r.Label, r.Totals.CostNano, want[r.Key])
					}
				}
			}
		}
		check(t, "request log")
		rollUsageAll(t, s, now)
		cubeRollAll(t, s, now, 24)
		s.servedNames = &servedNameCache{}
		check(t, "hourly tables")
	})
}

func TestBreakdownUsageAllReturnsEveryRow(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		now := time.Now().UTC()
		events := []*UsageEvent{}
		for range 60 {
			events = append(events, &UsageEvent{CreatedAt: now.Add(-time.Hour), UserID: NewID(), TeamIDs: "team", ModelName: "m", HTTPStatus: 200})
		}
		insertUsage(t, s, events...)
		scope := UsageScope{TeamIDs: []string{"team"}, Start: now.AddDate(0, 0, -7), End: now}
		var rows []Breakdown
		queries := s.CountStatements(func() {
			var err error
			if rows, err = s.BreakdownUsageAll(ctx, scope, "user", BreakdownMetricCost); err != nil {
				t.Fatal(err)
			}
		})
		if len(rows) != 60 {
			t.Errorf("%d people used the team, got %d", 60, len(rows))
		}
		if queries > 5 {
			t.Errorf("%d statements to list 60 people", queries)
		}
	})
}
