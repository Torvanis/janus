package store

import (
	"context"
	"regexp"
	"slices"
	"testing"
	"time"
)

// storeBefore is a PostgreSQL store with the migrations before the named one,
// and the function that applies the rest.
func storeBefore(t *testing.T, name string) (*Store, func(context.Context) error) {
	t.Helper()
	all := migrations
	t.Cleanup(func() { migrations = all })
	at := slices.IndexFunc(all, func(m migration) bool { return m.name == name })
	if at < 0 {
		t.Fatal(name + " is gone")
	}
	migrations = slices.Clone(all[:at])
	s := newRollupStore(t)
	if s.dialect != DialectPostgres {
		t.Skip("PostgreSQL only: SQLite has one connection")
	}
	migrations = all
	return s, s.Migrate
}

// waitForMigration returns once a migration waits for its lock on a table.
func waitForMigration(t *testing.T, s *Store, table string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var n int
		if err := s.queryRow(context.Background(), `SELECT COUNT(*) FROM pg_locks WHERE relation = to_regclass(?) AND mode = 'AccessExclusiveLock' AND NOT granted`, table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the migration never waited for " + table)
		}
	}
}

// The previous release serves while a new replica upgrades the database. A
// long report query makes the upgrade wait, and nothing else may wait with it:
// a usage record that waits too long is lost.
func TestUpgradeBehindALongQueryLetsRequestsPass(t *testing.T) {
	s, migrate := storeBefore(t, "0109_voice_session")
	ctx := context.Background()
	long, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = long.Rollback() }()
	if _, err := long.ExecContext(ctx, `SELECT COUNT(*) FROM usage_event`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- migrate(ctx) }()
	// Long enough for a patient try as well.
	for i := range 3 * migrationPatientEvery / 2 {
		waitForMigration(t, s, "usage_event")
		write, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := s.db.ExecContext(write, `INSERT INTO usage_event (id, created_at) VALUES ($1, $2)`, NewID(), FormatTime(nowUTC()))
		cancel()
		if err != nil {
			t.Fatalf("usage record %d waited for the upgrade: %v", i, err)
		}
	}
	select {
	case err := <-done:
		t.Fatalf("the upgrade ended before the query did: %v", err)
	default:
	}
	if err := long.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("upgrade: %v", err)
	}
}

// A dashboard reads the hourly sums and then the request log in one
// statement. The upgrade must never hold one of them and wait for the other.
func TestUpgradeDoesNotDeadlockWithADashboard(t *testing.T) {
	s, migrate := storeBefore(t, "0109_voice_session")
	ctx := context.Background()
	dashboard, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dashboard.Rollback() }()
	if _, err := dashboard.ExecContext(ctx, `SELECT COUNT(*) FROM usage_rollup`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- migrate(ctx) }()
	waitForMigration(t, s, "usage_rollup")
	if _, err := dashboard.ExecContext(ctx, `SELECT COUNT(*) FROM usage_event`); err != nil {
		t.Errorf("the dashboard: %v", err)
	}
	if err := dashboard.Commit(); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Errorf("the upgrade: %v", err)
	}
}

// Tables that grow with traffic are used by every request of the replicas
// that still serve. A migration may lock one of them for an instant, not build
// an index on it, rewrite its rows under that lock, or lock a second one.
func TestMigrationsKeepBusyTablesFree(t *testing.T) {
	busy := []string{"usage_event", "usage_rollup", "reporting_usage_snapshot", "report_cube_hourly", "chat_message", "audit_log", "secgw_violation"}
	alter := regexp.MustCompile(`(?i)^\s*ALTER TABLE (\w+)`)
	index := regexp.MustCompile(`(?i)^\s*CREATE (?:UNIQUE )?INDEX (?:IF NOT EXISTS )?\w+ ON (\w+)`)
	rewrite := regexp.MustCompile(`(?i)^\s*(?:UPDATE|DELETE FROM) (\w+)`)
	for _, m := range migrations {
		if m.name < "0109" { // released
			continue
		}
		var altered []string
		var rewritten bool
		for _, stmt := range append(slices.Clone(m.pgStmt), m.stmt...) {
			if g := index.FindStringSubmatch(stmt); g != nil && slices.Contains(busy, g[1]) {
				t.Errorf("%s builds an index on %s during the upgrade; use migration.indexes", m.name, g[1])
			}
			if g := alter.FindStringSubmatch(stmt); g != nil && slices.Contains(busy, g[1]) && !slices.Contains(altered, g[1]) {
				altered = append(altered, g[1])
			}
			if g := rewrite.FindStringSubmatch(stmt); g != nil && slices.Contains(busy, g[1]) {
				rewritten = true
			}
		}
		if len(altered) > 1 || (len(altered) > 0 && rewritten) {
			t.Errorf("%s locks %v and keeps the lock while it does more; make it several migrations", m.name, altered)
		}
	}
}
