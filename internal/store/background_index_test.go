package store

import (
	"context"
	"testing"
	"time"
)

// PostgreSQL builds the large indexes outside the migration, without blocking
// usage writes, and starts over when a build was cut short.
func TestBackgroundIndexIsBuiltAndRecovered(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		const name = "idx_usage_user_time_app"
		if s.dialect != DialectPostgres {
			var n int
			if err := s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&n); err != nil || n != 1 {
				t.Fatalf("index with the migration: %d %v", n, err)
			}
			return
		}
		state := func() string {
			var valid *bool
			if err := s.queryRow(ctx, `SELECT (SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass(?))`, name).Scan(&valid); err != nil {
				t.Fatal(err)
			}
			if valid == nil {
				return "missing"
			}
			return map[bool]string{true: "valid", false: "unfinished"}[*valid]
		}
		if got := state(); got != "missing" {
			t.Fatalf("after migrating: %s; start-up must not wait for it", got)
		}
		insertUsage(t, s, &UsageEvent{UserID: "u", HTTPStatus: 200})

		// A transaction that has written usage and is still open makes the
		// build wait. Usage writes go on meanwhile, and stopping the build
		// leaves an unfinished index.
		open, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := open.ExecContext(ctx, `UPDATE usage_event SET user_id = user_id`); err != nil {
			t.Fatal(err)
		}
		cut, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := s.BuildIndexes(cut)
			done <- err
		}()
		for deadline := time.Now().Add(20 * time.Second); state() != "unfinished"; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the build never began")
			}
		}
		write, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := s.InsertUsageEvent(write, &UsageEvent{UserID: "u", HTTPStatus: 200}); err != nil {
			t.Errorf("a usage write waited for the index build: %v", err)
		}
		cancel()
		stop()
		if err := <-done; err == nil {
			t.Error("a build that was stopped reported success")
		}
		if err := open.Rollback(); err != nil {
			t.Fatal(err)
		}
		if got := state(); got != "unfinished" {
			t.Fatalf("after the interruption: %s", got)
		}
		for i, want := range []int{2, 0} {
			if n, err := s.BuildIndexes(ctx); err != nil || n != want || state() != "valid" {
				t.Errorf("run %d built %d (%v), index %s", i+1, n, err, state())
			}
		}
		if err := s.RollbackMigration(ctx, usageCountIndexMigration.name); err != nil || state() != "missing" {
			t.Errorf("rollback: %v, index %s", err, state())
		}
	})
}
