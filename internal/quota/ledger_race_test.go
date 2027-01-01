package quota

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// newLedgerStore is a fresh store: PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL names a disposable loopback database (a new
// schema per test), SQLite otherwise.
func newLedgerStore(t testing.TB) *store.Store {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		migrated, err := migratedSQLite()
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "quota.db")
		if err := os.WriteFile(path, migrated, 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := store.Open(ctx, "sqlite://"+path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "quota_" + strings.ReplaceAll(strings.ToLower(store.NewID()), "-", "")[:16]
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	s, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = admin.Close()
	})
	return s
}

// migratedSQLite is an empty database with the schema in place, made once:
// running every migration again for each test is most of the time they take.
var migratedSQLite = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "janus-quota-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "empty.db")
	s, err := store.Open(context.Background(), "sqlite://"+path)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB().Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return nil, err
	}
	if err := s.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

func ledgerUser(t testing.TB, s *store.Store) string {
	t.Helper()
	u, _, err := s.UpsertUserFromIdentity(context.Background(), "sub-ledger", "ledger@example.com", "Ledger", false, false)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func ledgerQuota(t testing.TB, s *store.Store, userID, metric, window string, limit int64) *store.Quota {
	t.Helper()
	q := &store.Quota{SubjectType: "user", SubjectID: userID, Metric: metric, Window: window, Limit: limit, BreachBehavior: store.BreachLetFinish}
	if err := s.CreateQuota(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	return q
}

// recordRequest does what the gateway does for a finished request. between
// runs after the event is written and before the engine hears of it.
func recordRequest(ctx context.Context, s *store.Store, e *Engine, ev *store.UsageEvent, between func()) error {
	subject := UserSubject(ev.UserID, nil)
	d := Delta{TokensIn: ev.TokensIn, TokensOut: ev.TokensOut, CostNano: ev.CostNano, Requests: 1}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}
	var err error
	if ev.Ledger, err = e.LedgerAdds(ctx, subject, ev.ModelID, d, ev.CreatedAt); err != nil {
		return err
	}
	if err := s.InsertUsageEvent(ctx, ev); err != nil {
		return err
	}
	if between != nil {
		between()
	}
	return e.Recorded(ctx, subject, ev.ModelID, d, ev.Ledger)
}

// checkLedgers compares every counter with the usage log.
func checkLedgers(t *testing.T, s *store.Store, quotas []*store.Quota) {
	t.Helper()
	ctx := context.Background()
	for _, q := range quotas {
		start, _, _ := WindowBounds(q.Window, time.Now().UTC())
		ledger, err := s.LedgerValue(ctx, q.ID, start)
		if err != nil {
			t.Fatal(err)
		}
		logged, err := s.SumMetricSince(ctx, q.SubjectType, q.SubjectID, q.ModelID, q.Metric, start)
		if err != nil {
			t.Fatal(err)
		}
		if ledger != logged {
			t.Errorf("%s %s: the counter says %d, the usage log %d (off by %d)", q.Window, q.Metric, ledger, logged, ledger-logged)
		}
	}
}

// Another request's check finds no counter yet and rebuilds it from the log,
// just after this request's event was written: it is counted once.
func TestCounterRebuiltWhileARequestIsRecordedCountsItOnce(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	user := ledgerUser(t, s)
	q := ledgerQuota(t, s, user, store.MetricCostUSD, store.WindowMonthly, 10)
	mine, other := NewEngine(s), NewEngine(s)
	if err := recordRequest(ctx, s, mine, &store.UsageEvent{UserID: user, CostNano: 6, HTTPStatus: 200}, func() {
		if _, err := other.Check(ctx, UserSubject(user, nil), ""); err != nil {
			t.Error(err)
		}
		if err := other.Reconcile(ctx); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []*Engine{mine, other, NewEngine(s)} {
		if st, err := e.StatusFor(ctx, q); err != nil || st.Current != 6 {
			t.Errorf("spent 6 of 10, the counter says %+v (%v)", st, err)
		}
	}
	if d, err := mine.Check(ctx, UserSubject(user, nil), ""); err != nil || !d.Allowed {
		t.Errorf("a request within the quota was refused (%v)", err)
	}
}

// A quota counted from the log, for a team or a rolling window: another
// request sums the log between the write of an event and the moment the engine
// hears of it. That sum has the event already.
func TestSumReadWhileAnEventIsWrittenCountsItOnce(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	user := ledgerUser(t, s)
	q := ledgerQuota(t, s, user, store.MetricCostUSD, store.WindowRolling24, 10)
	e := NewEngine(s)
	var alerts []int
	e.SetNotifier(func(_ context.Context, ev ThresholdEvent) { alerts = append(alerts, ev.Threshold) })
	spent := func(want int64, when string) {
		t.Helper()
		if st, err := e.StatusFor(ctx, q); err != nil || st.Current != want {
			t.Errorf("%s: spent %d of 10, the counter says %+v (%v)", when, want, st, err)
		}
	}
	event := func(cost int64) *store.UsageEvent { return &store.UsageEvent{UserID: user, CostNano: cost} }
	if err := recordRequest(ctx, s, e, event(6), func() { spent(6, "while the first event is recorded") }); err != nil {
		t.Fatal(err)
	}
	spent(6, "after it")
	if d, err := e.Check(ctx, UserSubject(user, nil), ""); err != nil || !d.Allowed {
		t.Errorf("a request within the quota was refused (%v)", err)
	}
	// The kept sum has an event from the moment its write begins.
	if err := recordRequest(ctx, s, e, event(1), func() { spent(7, "while the second event is recorded") }); err != nil {
		t.Fatal(err)
	}
	spent(7, "after it")
	if len(alerts) != 0 {
		t.Errorf("alerts at %v%% with 7 of 10 spent", alerts)
	}
	e.ForgetCounters()
	spent(7, "summed again")
}

// Two replicas record in parallel while both keep rebuilding the counters and
// others keep reading them. Nothing is lost and nothing counted twice, for
// events written one by one and in batches (performance mode). The rebuilding
// stops halfway through each round's traffic: a rebuild after the last request
// would hide a mistake made by an earlier one.
func TestCountersMatchTheLogUnderParallelTraffic(t *testing.T) {
	writers, each, rounds := 8, 20, 8
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") == "" {
		writers, each, rounds = 4, 6, 2 // SQLite has one writer; the race needs no volume
	}
	for _, batched := range []bool{false, true} {
		s := newLedgerStore(t)
		ctx := context.Background()
		user := ledgerUser(t, s)
		var quotas []*store.Quota
		for _, w := range []string{store.WindowDaily, store.WindowMonthly} {
			for _, m := range []string{store.MetricTokensIn, store.MetricCostUSD, store.MetricRequests} {
				quotas = append(quotas, ledgerQuota(t, s, user, m, w, 1<<40))
			}
		}
		replicas := []*Engine{NewEngine(s), NewEngine(s)}
		for range rounds {
			stop := make(chan struct{})
			var background, traffic sync.WaitGroup
			var sent atomic.Int64
			half := sync.OnceFunc(func() { close(stop) })
			for _, e := range replicas {
				background.Go(func() {
					for {
						select {
						case <-stop:
							return
						case <-time.After(time.Millisecond):
						}
						if err := e.Reconcile(ctx); err != nil {
							t.Error(err)
						}
						// A replica that has nothing cached.
						if _, err := NewEngine(s).Status(ctx, user, nil); err != nil {
							t.Error(err)
						}
					}
				})
			}
			for w := range writers {
				e := replicas[w%len(replicas)]
				traffic.Go(func() {
					for i := 0; i < each; i++ {
						if sent.Add(1) > int64(writers*each/2) {
							half()
						}
						ev := func() *store.UsageEvent {
							return &store.UsageEvent{UserID: user, TokensIn: 10, CostNano: 7, HTTPStatus: 200, CreatedAt: time.Now().UTC()}
						}
						if !batched {
							if err := recordRequest(ctx, s, e, ev(), nil); err != nil {
								t.Error(err)
							}
							continue
						}
						batch := []*store.UsageEvent{ev(), ev(), ev()}
						d := Delta{TokensIn: 10, CostNano: 7, Requests: 1}
						for _, b := range batch {
							b.Ledger, _ = e.LedgerAdds(ctx, UserSubject(user, nil), "", d, b.CreatedAt)
						}
						if err := s.InsertUsageEvents(ctx, batch, true); err != nil {
							t.Error(err)
						}
						for _, b := range batch {
							if err := e.Recorded(ctx, UserSubject(user, nil), "", d, b.Ledger); err != nil {
								t.Error(err)
							}
						}
					}
				})
			}
			traffic.Wait()
			background.Wait()
			checkLedgers(t, s, quotas)
		}
		if n, _ := s.SumMetricSince(ctx, "user", user, "", store.MetricRequests, time.Now().UTC().Add(-time.Hour)); n == 0 {
			t.Error("no traffic was recorded")
		}
	}
}

// Replicas that find the same wrong counter at the same moment correct it once.
func TestReplicasCorrectAWrongCounterOnce(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	user := ledgerUser(t, s)
	q := ledgerQuota(t, s, user, store.MetricTokensIn, store.WindowMonthly, 1<<40)
	start, _, _ := WindowBounds(q.Window, time.Now().UTC())
	if err := s.InsertUsageEvent(ctx, &store.UsageEvent{UserID: user, TokensIn: 500, HTTPStatus: 200}); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range []int64{0, 9000, 1} {
		if err := s.SetLedger(ctx, q.ID, start, wrong); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if err := NewEngine(s).Reconcile(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		checkLedgers(t, s, []*store.Quota{q})
	}
}

// A retried write that finds its event already there adds nothing again.
func TestRetriedUsageWriteCountsOnce(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	user := ledgerUser(t, s)
	q := ledgerQuota(t, s, user, store.MetricTokensIn, store.WindowDaily, 1<<40)
	e := NewEngine(s)
	ev := &store.UsageEvent{UserID: user, TokensIn: 10, HTTPStatus: 200}
	if err := recordRequest(ctx, s, e, ev, nil); err != nil {
		t.Fatal(err)
	}
	if inserted, err := s.InsertUsageEventIfAbsent(ctx, ev); err != nil || inserted {
		t.Fatalf("inserted %v, %v", inserted, err)
	}
	checkLedgers(t, s, []*store.Quota{q})
}

// When the retention job has deleted part of a window, the log no longer
// knows what was used: the counter keeps its value.
func TestRetentionPurgeKeepsUsedUpQuotas(t *testing.T) {
	s := newLedgerStore(t)
	ctx := context.Background()
	user := ledgerUser(t, s)
	e := NewEngine(s)
	now := time.Now().UTC()
	q := ledgerQuota(t, s, user, store.MetricCostUSD, store.WindowMonthly, 100)
	start, _, _ := WindowBounds(q.Window, now)
	if err := recordRequest(ctx, s, e, &store.UsageEvent{UserID: user, CreatedAt: start, CostNano: 100, HTTPStatus: 200}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PurgeUsageEvents(ctx, start.Add(time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	for _, e := range []*Engine{e, NewEngine(s)} {
		if err := e.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		d, err := e.Check(ctx, UserSubject(user, nil), "")
		if err != nil || d.Allowed || d.Breached.Current != 100 {
			t.Errorf("after the purge a used-up quota lets the person spend again: %+v (%v)", d, err)
		}
	}
	// What is recorded after the purge still counts.
	if err := recordRequest(ctx, s, e, &store.UsageEvent{UserID: user, CostNano: 5, HTTPStatus: 200}, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := e.StatusFor(ctx, q); err != nil || st.Current != 105 {
		t.Errorf("counter %+v (%v), want 105", st, err)
	}
}

// BenchmarkRecordRequest is the database work after each request: the event
// and six counters, 16 requests at a time per CPU, all from one person (the
// counters are then a queue) or spread over 64.
func BenchmarkRecordRequest(b *testing.B) {
	for _, people := range []int{1, 64} {
		b.Run(fmt.Sprintf("people=%d", people), func(b *testing.B) {
			s := newLedgerStore(b)
			ctx := context.Background()
			users := make([]string, people)
			for i := range users {
				u, _, err := s.UpsertUserFromIdentity(ctx, fmt.Sprintf("sub-%d", i), fmt.Sprintf("p%d@example.com", i), "Person", false, false)
				if err != nil {
					b.Fatal(err)
				}
				users[i] = u.ID
				for _, w := range []string{store.WindowDaily, store.WindowMonthly} {
					for _, m := range []string{store.MetricTokensIn, store.MetricCostUSD, store.MetricRequests} {
						ledgerQuota(b, s, u.ID, m, w, 1<<40)
					}
				}
			}
			e := NewEngine(s)
			e.SetRuleCacheTTL(time.Minute)
			var next atomic.Int64
			b.SetParallelism(16)
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					user := users[int(next.Add(1))%people]
					if err := recordRequest(ctx, s, e, &store.UsageEvent{UserID: user, TokensIn: 10, CostNano: 7, HTTPStatus: 200}, nil); err != nil {
						b.Error(err)
					}
				}
			})
		})
	}
}
