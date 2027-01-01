package quota

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// A quota counted from the log is not summed for every request: within
// counterTTL a replica answers from its last sum plus what it recorded since,
// and other replicas' usage shows with the next sum.
func TestLogCountedQuotasAreSummedOncePerInterval(t *testing.T) {
	for _, window := range []string{store.WindowMonthly, store.WindowRolling24} {
		s := newEngineStore(t)
		ctx := context.Background()
		user, _, err := s.UpsertUserFromIdentity(ctx, "u", "u@example.com", "U", false, false)
		if err != nil {
			t.Fatal(err)
		}
		team, err := s.CreateTeam(ctx, "T", user.ID)
		if err != nil {
			t.Fatal(err)
		}
		q := &store.Quota{SubjectType: "team", SubjectID: team.ID, Metric: store.MetricTokensIn, Window: window, Limit: 100, BreachBehavior: store.BreachLetFinish}
		if err := s.CreateQuota(ctx, q); err != nil {
			t.Fatal(err)
		}
		e := NewEngine(s)
		subject := UserSubject(user.ID, []string{team.ID})
		use := func(tokens int64) {
			t.Helper()
			if err := s.InsertUsageEvent(ctx, &store.UsageEvent{UserID: user.ID, TeamIDs: team.ID, TokensIn: tokens}); err != nil {
				t.Fatal(err)
			}
		}
		value := func(want int64, when string) {
			t.Helper()
			st, err := e.StatusFor(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if st.Current != want {
				t.Errorf("%s, %s: %d, want %d", window, when, st.Current, want)
			}
		}
		use(10)
		value(10, "first sum")
		use(20) // written by another replica
		value(10, "another replica's usage within the interval")
		use(30)
		if err := e.Recorded(ctx, subject, "", Delta{TokensIn: 30}, nil); err != nil {
			t.Fatal(err)
		}
		value(40, "this replica's own usage")
		e.logs[q.ID].entry.loadedAt = time.Now().Add(-counterTTL)
		value(60, "after the interval")
		use(40)
		if err := e.Recorded(ctx, subject, "", Delta{TokensIn: 40}, nil); err != nil {
			t.Fatal(err)
		}
		if d, err := e.Check(ctx, subject, ""); err != nil || d.Allowed {
			t.Errorf("%s: the limit is reached and requests are still let in (%+v, %v)", window, d, err)
		}
	}
}

// Many requests at once on an expired counter read the log once and agree.
func TestLogCounterUnderParallelTraffic(t *testing.T) {
	s := newEngineStore(t)
	ctx := context.Background()
	user, _, err := s.UpsertUserFromIdentity(ctx, "u", "u@example.com", "U", false, false)
	if err != nil {
		t.Fatal(err)
	}
	q := &store.Quota{SubjectType: "user", SubjectID: user.ID, Metric: store.MetricTokensIn, Window: store.WindowRolling24, Limit: 1 << 40, BreachBehavior: store.BreachLetFinish}
	if err := s.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(s)
	subject := UserSubject(user.ID, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 10 {
				if _, err := e.Check(ctx, subject, ""); err != nil {
					t.Error(err)
				}
				if err := s.InsertUsageEvent(ctx, &store.UsageEvent{UserID: user.ID, TokensIn: 1}); err != nil {
					t.Error(err)
				}
				if err := e.Recorded(ctx, subject, "", Delta{TokensIn: 1}, nil); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	st, err := e.StatusFor(ctx, q)
	if err != nil || st.Current < 80 {
		t.Errorf("kept counter %d after 80 recorded requests (%v)", st.Current, err)
	}
	e.ForgetCounters()
	if st, err := e.StatusFor(ctx, q); err != nil || st.Current != 80 {
		t.Errorf("summed counter %d, want 80 (%v)", st.Current, err)
	}
}

// The kept sum bridges counterTTL and no more: after it, a quota that cannot
// be read refuses the request.
func TestLogCounterDoesNotOutliveItsInterval(t *testing.T) {
	s := newEngineStore(t)
	ctx := context.Background()
	user, _, err := s.UpsertUserFromIdentity(ctx, "u", "u@example.com", "U", false, false)
	if err != nil {
		t.Fatal(err)
	}
	q := &store.Quota{SubjectType: "user", SubjectID: user.ID, Metric: store.MetricRequests, Window: store.WindowRolling24, Limit: 100, BreachBehavior: store.BreachLetFinish}
	if err := s.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(s)
	e.SetRuleCacheTTL(time.Minute)
	if _, err := e.Check(ctx, UserSubject(user.ID, nil), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DB().Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Check(ctx, UserSubject(user.ID, nil), ""); err != nil {
		t.Errorf("within the interval the kept sum answers: %v", err)
	}
	e.logs[q.ID].entry.loadedAt = time.Now().Add(-counterTTL)
	if d, err := e.Check(ctx, UserSubject(user.ID, nil), ""); err == nil {
		t.Errorf("a counter older than the interval was used (%+v)", d)
	}
}
