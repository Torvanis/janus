package quota

import (
	"context"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// testClock is an engine's clock that a test moves.
type testClock struct{ ns atomic.Int64 }

func (c *testClock) now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *testClock) forward(d time.Duration) { c.ns.Add(int64(d)) }

// waitForReread returns when no window is being read in the background.
func waitForReread(e *Engine) {
	e.rereading.Lock()
	defer e.rereading.Unlock()
}

func plainSum(ctx context.Context, s *store.Store, q *store.Quota, start time.Time) (int64, error) {
	return sumEventsIn(ctx, s, q, start)
}

// The month of a busy team is not added up again for every request, but the
// result must be what adding it up gives: with requests on two replicas, usage
// recorded late, keys that change team with their history, old usage deleted,
// a new month, and quotas that are edited.
func TestKeptSumsEqualThePlainSum(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(7))
	user, _, err := s.UpsertUserFromIdentity(ctx, "u", "u@example.test", "U", false, false)
	if err != nil {
		t.Fatal(err)
	}
	var teams, tokens []string
	for _, name := range []string{"A", "B"} {
		team, err := s.CreateTeam(ctx, name, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := s.CreateTeamToken(ctx, user.ID, name, team.ID)
		if err != nil {
			t.Fatal(err)
		}
		teams, tokens = append(teams, team.ID), append(tokens, tok.ID)
	}
	at := map[string]string{tokens[0]: teams[0], tokens[1]: teams[1]}
	metrics := []string{store.MetricTokensIn, store.MetricTokensOut, store.MetricCostUSD, store.MetricRequests}
	windows := []string{store.WindowDaily, store.WindowWeekly, store.WindowMonthly, store.WindowRolling24, store.WindowRolling7, store.WindowRolling30}
	models := []string{"", "m1", "m2"}
	var quotas []*store.Quota
	for i, w := range windows {
		quotas = append(quotas, &store.Quota{ID: "team" + w, SubjectType: "team", SubjectID: teams[i%2], Metric: metrics[i%4], Window: w, ModelID: models[i%3], Limit: 1 << 40})
		if IsRolling(w) {
			quotas = append(quotas, &store.Quota{ID: "user" + w, SubjectType: "user", SubjectID: user.ID, Metric: metrics[(i+1)%4], Window: w, Limit: 1 << 40})
		}
	}
	clock := &testClock{}
	clock.ns.Store(time.Date(2026, 3, 27, 9, 0, 0, 0, time.UTC).UnixNano())
	replicas := []*Engine{NewEngine(s), NewEngine(s)}
	for _, e := range replicas {
		e.clock = clock.now
	}
	event := func(when time.Time) *store.UsageEvent {
		tok := tokens[rng.Intn(2)]
		e := &store.UsageEvent{CreatedAt: when, UserID: user.ID, TokenID: tok, TeamIDs: at[tok], ModelID: models[1+rng.Intn(2)], HTTPStatus: 200,
			TokensIn: rng.Int63n(1000), TokensOut: rng.Int63n(1000), CostNano: rng.Int63n(1000), Refused: rng.Intn(9) == 0}
		if rng.Intn(6) == 0 {
			e.ClientApp = store.InternalClientApp
		}
		return e
	}
	did, wrong, compared, refused := "", 0, 0, 0
	for step := range 500 {
		clock.forward(counterTTL + time.Duration(rng.Int63n(int64(time.Minute))))
		did = "requests"
		switch p := rng.Intn(100); {
		case p < 10:
			did = "a pause"
			clock.forward(time.Duration(rng.Int63n(int64(30 * time.Hour))))
		case p < 20:
			did = "a late record"
			if _, err := s.InsertLateUsageEvent(ctx, event(clock.now().Add(-time.Duration(rng.Int63n(int64(35*24*time.Hour)))))); err != nil {
				t.Fatal(err)
			}
		case p < 26:
			did = "a key that changed team"
			i := rng.Intn(2)
			at[tokens[i]] = teams[rng.Intn(2)]
			if _, _, err := s.ChangeTokenTeam(ctx, tokens[i], user.ID, at[tokens[i]], rng.Intn(4) > 0); err != nil {
				t.Fatal(err)
			}
		case p < 32:
			did = "an edited quota"
			q := *quotas[rng.Intn(len(quotas))]
			q.Metric, q.ModelID = metrics[rng.Intn(4)], models[rng.Intn(3)]
			for i := range quotas {
				if quotas[i].ID == q.ID {
					quotas[i] = &q
				}
			}
		case p < 34:
			keep := 32
			if rng.Intn(3) == 0 {
				keep = 10
			}
			did = fmt.Sprintf("usage older than %d days deleted", keep)
			if _, err := s.PurgeUsageEvents(ctx, clock.now().AddDate(0, 0, -keep)); err != nil {
				t.Fatal(err)
			}
		}
		for range rng.Intn(4) {
			if err := s.InsertUsageEvent(ctx, event(clock.now().Add(-time.Duration(rng.Int63n(int64(3*time.Second)))))); err != nil {
				t.Fatal(err)
			}
		}
		e := replicas[rng.Intn(2)]
		for _, q := range quotas {
			start, _, err := WindowBounds(q.Window, clock.now())
			if err != nil {
				t.Fatal(err)
			}
			got, gotErr := e.currentValue(ctx, q, start, clock.now())
			want, wantErr := plainSum(ctx, s, q, start)
			if compared++; wantErr != nil {
				refused++
			}
			if (gotErr == nil) != (wantErr == nil) || (gotErr == nil && got != want) {
				t.Errorf("step %d, after %s: quota %s is %d (%v), the log adds up to %d (%v)", step, did, q.ID, got, gotErr, want, wantErr)
				if wrong++; wrong > 5 {
					t.FailNow()
				}
			}
		}
		// A window read whole in the background is there at the next step.
		waitForReread(e)
	}
	if refused == 0 || refused > compared/2 {
		t.Errorf("%d of %d comparisons were refused because usage had been deleted", refused, compared)
	}
}

// What a request pays for: while a team works, only the newest part of the
// month is read; the whole month is read in the background now and then.
func TestATeamsMonthIsNotReadForEveryRequest(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	q := &store.Quota{ID: "q", SubjectType: "team", SubjectID: "team", Metric: store.MetricTokensIn, Window: store.WindowMonthly, Limit: 1 << 40}
	clock := &testClock{}
	clock.ns.Store(time.Date(2026, 5, 20, 9, 0, 0, 0, time.UTC).UnixNano())
	e := NewEngine(s)
	e.clock = clock.now
	value := func() int64 {
		t.Helper()
		start, _, _ := WindowBounds(q.Window, clock.now())
		v, err := e.currentValue(ctx, q, start, clock.now())
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	use := func() {
		t.Helper()
		if err := s.InsertUsageEvent(ctx, &store.UsageEvent{CreatedAt: clock.now(), TeamIDs: "team", TokensIn: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InsertUsageEvent(ctx, &store.UsageEvent{ID: "old", CreatedAt: clock.now().Add(-24 * time.Hour), TeamIDs: "team", TokensIn: 1}); err != nil {
		t.Fatal(err)
	}
	use()
	value()
	first := e.logs[q.ID].settled.readAt
	want := int64(2)
	for clock.now().Sub(first) < rereadEvery-time.Minute {
		clock.forward(20 * time.Second)
		use()
		if want++; value() != want {
			t.Fatalf("%d used, the counter says %d", want, value())
		}
		if got := e.logs[q.ID].settled.readAt; !got.Equal(first) {
			t.Fatalf("the whole month was read again after %s", clock.now().Sub(first))
		}
	}
	// Usage that disappears without a word is noticed by the background read.
	if _, err := s.DB().Exec(`DELETE FROM usage_event WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	clock.forward(2 * time.Minute)
	value()
	waitForReread(e)
	clock.forward(counterTTL)
	if v := value(); v != want-1 {
		t.Errorf("after the background read the counter says %d, want %d", v, want-1)
	}
}

// Adding up a busy team's month took 7 seconds on 5 million requests. The sum
// that has just been read must serve the next request; with the time the
// request came in, it was too old when it arrived.
func TestASlowTeamSumIsReused(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	q := &store.Quota{SubjectType: "team", SubjectID: "team", Metric: store.MetricTokensIn, Window: store.WindowMonthly, Limit: 1 << 40, BreachBehavior: store.BreachLetFinish}
	if err := s.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(s)
	now := time.Now().UTC()
	start, _, _ := WindowBounds(q.Window, now)
	// A request that came 7 seconds ago and has its sum now.
	if _, err := e.currentValue(ctx, q, start, now.Add(-7*time.Second)); err != nil {
		t.Fatal(err)
	}
	if n := s.CountStatements(func() {
		if _, err := e.currentValue(ctx, q, start, now); err != nil {
			t.Error(err)
		}
	}); n != 0 {
		t.Errorf("the next request adds up the month again (%d statements)", n)
	}
}

// Older usage changed (a late record, a key that moved), so the kept part of a
// sum is of no use and the window is read whole after all. What was recorded
// between the two reads is in the second one and must not be added to it.
func TestUsageRecordedBeforeASecondReadCountsOnce(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	user := ledgerUser(t, s)
	q := ledgerQuota(t, s, user, store.MetricCostUSD, store.WindowRolling24, 100)
	e := NewEngine(s)
	spent := func(want int64) {
		t.Helper()
		if st, err := e.StatusFor(ctx, q); err != nil || st.Current != want {
			t.Fatalf("spent %d, the counter says %+v (%v)", want, st, err)
		}
	}
	if err := recordRequest(ctx, s, e, &store.UsageEvent{UserID: user, CostNano: 1}, nil); err != nil {
		t.Fatal(err)
	}
	spent(1)
	if _, err := s.InsertLateUsageEvent(ctx, &store.UsageEvent{UserID: user, CostNano: 10, CreatedAt: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	e.logCounter(q.ID).entry = nil // as after counterTTL
	reads := 0
	e.clock = func() time.Time {
		if reads++; reads == 2 {
			ev := &store.UsageEvent{UserID: user, CostNano: 5, CreatedAt: time.Now().UTC()}
			var err error
			if ev.Ledger, err = e.LedgerAdds(ctx, UserSubject(user, nil), "", Delta{CostNano: 5, Requests: 1}, ev.CreatedAt); err != nil {
				t.Error(err)
			}
			if err := s.InsertUsageEvent(ctx, ev); err != nil {
				t.Error(err)
			}
		}
		return time.Now()
	}
	spent(16)
	if reads < 2 {
		t.Fatal("the window was not read a second time")
	}
}
