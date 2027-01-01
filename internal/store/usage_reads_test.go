package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sort"
	"testing"
	"time"
)

// Retention removes the reporting snapshot of exactly the requests it
// removes.
func TestPurgeRemovesTheSnapshotsOfPurgedRequests(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		cutoff := time.Now().UTC().AddDate(0, 0, -30)
		keep := map[string]bool{}
		for i, off := range []time.Duration{-48 * time.Hour, -time.Nanosecond, 0, time.Nanosecond, 48 * time.Hour} {
			id := fmt.Sprintf("e%d", i)
			insertUsage(t, s, &UsageEvent{ID: id, CreatedAt: cutoff.Add(off), UserID: "u", HTTPStatus: 200})
			keep[id] = off >= 0
		}
		if n, err := s.PurgeUsageEvents(ctx, cutoff); err != nil || n != 2 {
			t.Fatalf("purged %d, %v", n, err)
		}
		for _, table := range []string{"SELECT id FROM usage_event", "SELECT usage_id FROM reporting_usage_snapshot"} {
			got := map[string]bool{}
			if err := s.scanAll(ctx, func(scan func(...any) error) error {
				var id string
				err := scan(&id)
				got[id] = true
				return err
			}, table); err != nil {
				t.Fatal(err)
			}
			for id, want := range keep {
				if got[id] != want {
					t.Errorf("%s: %s kept = %v, want %v", table, id, got[id], want)
				}
			}
		}
	})
}

// The retention job runs on one replica at a time.
func TestRunExclusiveLetsOneReplicaRun(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		inner := true
		ran, err := s.RunExclusive(ctx, PurgeLockKey, func() {
			if s.dialect == DialectPostgres {
				inner, _ = s.RunExclusive(ctx, PurgeLockKey, func() { t.Error("ran twice at once") })
			} else {
				inner = false // one process: nobody else to keep out
			}
		})
		if err != nil || !ran || inner {
			t.Errorf("ran %v, second %v, %v", ran, inner, err)
		}
		if again, err := s.RunExclusive(ctx, PurgeLockKey, func() {}); err != nil || !again {
			t.Errorf("the lock was not released: %v %v", again, err)
		}
	})
}

// Usage by modality is the same from the hourly tables as from the request
// log, for whole and ragged ranges, for one person, and after retention.
func TestModalityBreakdownMatchesTheRequestLog(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		now := time.Now().UTC()
		rng := rand.New(rand.NewPCG(1, 2))
		events := []*UsageEvent{}
		for range 600 {
			events = append(events, &UsageEvent{CreatedAt: now.Add(-time.Duration(rng.Int64N(int64(10 * 24 * time.Hour)))), UserID: fmt.Sprintf("u%d", rng.IntN(3)), TeamIDs: []string{"", "a", "a,b"}[rng.IntN(3)],
				Modality: []string{"chat", "image", "audio", ""}[rng.IntN(4)], HTTPStatus: []int{200, 200, 429, 499, 502}[rng.IntN(5)],
				TokensIn: rng.Int64N(500), TokensOut: rng.Int64N(500), TokensCached: rng.Int64N(50), CostNano: rng.Int64N(1e9)})
		}
		insertUsage(t, s, events...)
		scopes := map[string]UsageScope{
			"ragged":     {Start: now.AddDate(0, 0, -7), End: now},
			"whole":      {Start: floorHour(now).AddDate(0, 0, -5), End: floorHour(now).AddDate(0, 0, -2)},
			"one person": {UserID: "u1", Start: now.AddDate(0, 0, -7), End: now},
			"team":       {TeamIDs: []string{"b"}, Start: now.AddDate(0, 0, -7), End: now},
			"everything": {},
			"short":      {Start: now.Add(-20 * time.Minute), End: now},
		}
		read := func(t *testing.T) map[string][]Breakdown {
			t.Helper()
			out := map[string][]Breakdown{}
			for name, scope := range scopes {
				rows, err := s.BreakdownUsage(ctx, scope, "modality", BreakdownMetricCost)
				if err != nil {
					t.Fatal(err)
				}
				out[name] = rows
			}
			return out
		}
		// Before the first roll there are no hourly tables: the request log.
		raw := read(t)
		cubeRollAll(t, s, now, 24)
		if rolled := read(t); !reflect.DeepEqual(raw, rolled) {
			t.Errorf("hourly %+v\n   log %+v", rolled, raw)
		}
		// Settled hours are not read from the log: with the log's rows out of
		// the way the answer stays.
		day := UsageScope{Start: floorHour(now).AddDate(0, 0, -5), End: floorHour(now).AddDate(0, 0, -4)}
		full, err := s.BreakdownUsage(ctx, day, "modality")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.exec(ctx, `UPDATE usage_event SET modality = 'moved-' || modality`); err != nil {
			t.Fatal(err)
		}
		if again, err := s.BreakdownUsage(ctx, day, "modality"); err != nil || !reflect.DeepEqual(full, again) {
			t.Errorf("a settled day was read from the request log: %+v %v", again, err)
		}
		if err := s.exec(ctx, `UPDATE usage_event SET modality = substr(modality, 7)`); err != nil {
			t.Fatal(err)
		}
		// After retention the hourly tables still hold purged hours.
		if _, err := s.PurgeUsageEvents(ctx, now.AddDate(0, 0, -3).Add(17*time.Minute)); err != nil {
			t.Fatal(err)
		}
		kept := read(t)
		if err := s.exec(ctx, `DELETE FROM report_cube_state`); err != nil {
			t.Fatal(err)
		}
		if raw := read(t); !reflect.DeepEqual(raw, kept) {
			t.Errorf("after retention, hourly %+v\n   log %+v", kept, raw)
		}
	})
}

// The minute's roll-up may commit between the two statements of a dashboard
// read: every request still counts once.
func TestDashboardReadDuringARollupCountsRequestsOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		base := floorHour(nowUTC()).Add(-3 * time.Hour)
		for _, m := range []int{5, 20, 40, 55} {
			insertUsage(t, s, &UsageEvent{CreatedAt: base.Add(time.Duration(m) * time.Minute), UserID: "u", HTTPStatus: 200, ModelName: "m"})
		}
		for minutes, want := range map[int]int64{120: 4, 45: 3, 25: 2} {
			if err := s.exec(ctx, `DELETE FROM usage_rollup`); err != nil {
				t.Fatal(err)
			}
			if err := s.exec(ctx, `DELETE FROM usage_rollup_state`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.RollupUsage(ctx, base.Add(22*time.Minute+rollupGrace)); err != nil {
				t.Fatal(err)
			}
			src, args, err := s.usageSource(ctx, UsageScope{UserID: "u", Start: base, End: base.Add(time.Duration(minutes) * time.Minute)}, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.RollupUsage(ctx, base.Add(50*time.Minute+rollupGrace)); err != nil {
				t.Fatal(err)
			}
			var n int64
			if err := s.queryRow(ctx, `SELECT COALESCE(SUM(request_count),0) FROM `+src, args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != want {
				t.Errorf("range of %d minutes: %d requests, want %d", minutes, n, want)
			}
		}
	})
}

// The System page's metering health reads the request log once.
func TestAccountingSummaryIsOneRead(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		up, err := s.CreateUpstream(ctx, "prov", "openai_compatible", "https://api.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		add := func(n int, method, model, upstream string, status int) {
			for i := range n {
				insertUsage(t, s, &UsageEvent{CreatedAt: now.Add(-time.Duration(i+1) * time.Minute), ModelName: model, UpstreamID: upstream, Modality: "image", AccountingMode: method, HTTPStatus: status})
			}
		}
		add(3, "upstream_reported", "a", up.ID, 200)
		add(1, "upstream_reported", "b", up.ID, 200)
		add(2, "request_measured", "a", up.ID, 200)
		add(2, "unmetered_modality", "x", up.ID, 200)
		add(3, "unmetered_modality", "y", "gone", 200)
		add(1, "measured_unpriced", "z", up.ID, 200)
		add(5, "unmetered_modality", "x", up.ID, 500)
		var got AccountingSummary
		if n := s.CountStatements(func() { got, err = s.AccountingSummarySince(ctx, now.AddDate(0, 0, -30)) }); err != nil || n != 1 {
			t.Fatalf("%d statements, %v", n, err)
		}
		if got.UpstreamReported != 4 || got.Measured != 2 || got.Unmetered != 5 || got.MeasuredUnpriced != 1 {
			t.Errorf("%+v", got)
		}
		names := []string{}
		for _, g := range got.Gaps {
			names = append(names, fmt.Sprintf("%s %s %q %d", g.ModelName, g.Accounting, g.UpstreamName, g.Requests))
			if g.LastSeenAt.Unix() != now.Add(-time.Minute).Unix() || g.Modality != "image" {
				t.Errorf("gap %+v", g)
			}
		}
		want := []string{`y unmetered_modality "" 3`, `x unmetered_modality "prov" 2`, `z measured_unpriced "prov" 1`}
		if !reflect.DeepEqual(names, want) {
			t.Errorf("gaps %q, want %q", names, want)
		}
	})
}

// The People and Teams pages read group names and rosters for the whole page.
func TestGroupedAdminReadsMatchSingleReads(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		users := []string{}
		for i := range 4 {
			u, _, err := s.UpsertUserFromIdentity(ctx, fmt.Sprintf("s%d", i), fmt.Sprintf("s%d@example.test", i), "", false, false)
			if err != nil {
				t.Fatal(err)
			}
			users = append(users, u.ID)
		}
		for i, name := range []string{"zeta", "alpha", "mid"} {
			g, err := s.CreateGroup(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			team, err := s.CreateTeam(ctx, name, users[0])
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetGroupMembers(ctx, g.ID, users[:i+1]); err != nil {
				t.Fatal(err)
			}
			for _, u := range users[:i+1] {
				if err := s.AddTeamMember(ctx, team.ID, u, "member", "manual", ""); err != nil {
					t.Fatal(err)
				}
			}
		}
		groups, err := s.GroupNamesByUser(ctx, users)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range users {
			one, err := s.GroupNamesForUser(ctx, u)
			if err != nil {
				t.Fatal(err)
			}
			if len(one)+len(groups[u]) > 0 && !reflect.DeepEqual(one, groups[u]) {
				t.Errorf("groups %v, one by one %v", groups[u], one)
			}
		}
		members, err := s.AllTeamMemberIDs(ctx)
		if err != nil {
			t.Fatal(err)
		}
		teams, err := s.ListTeams(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, team := range teams {
			one, err := s.TeamMemberIDs(ctx, team.ID)
			if err != nil {
				t.Fatal(err)
			}
			got := members[team.ID]
			sort.Strings(one)
			sort.Strings(got)
			if !reflect.DeepEqual(one, got) {
				t.Errorf("members %v, one by one %v", got, one)
			}
		}
	})
}
