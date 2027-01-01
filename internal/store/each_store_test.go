package store

import (
	"context"
	"testing"
	"time"
)

// eachStore runs fn on SQLite and, when JANUS_ROLLUP_TEST_DATABASE_URL is set,
// on PostgreSQL.
func eachStore(t *testing.T, fn func(t *testing.T, s *Store)) {
	t.Helper()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) { fn(t, s) })
	}
}

func insertUsage(t *testing.T, s *Store, events ...*UsageEvent) {
	t.Helper()
	if err := s.InsertUsageEvents(context.Background(), events, false); err != nil {
		t.Fatal(err)
	}
}

func rollUsageAll(t *testing.T, s *Store, now time.Time) {
	t.Helper()
	for range 5000 {
		done, err := s.RollupUsage(context.Background(), now)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return
		}
	}
	t.Fatal("rollup never finished")
}
