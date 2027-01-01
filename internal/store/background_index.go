package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// backgroundIndex is an index on a table too large, and too busy, to lock
// while it is built.
type backgroundIndex struct {
	name string
	on   string // "table(columns)", with a WHERE clause for a partial one
}

// usageCountIndexMigration lets PostgreSQL count one person's requests from
// the index alone: the Requests page leaves out Janus's own calls by
// client_app, which idx_usage_user_time does not hold.
var usageCountIndexMigration = migration{
	name:    "0111_usage_count_index",
	indexes: []backgroundIndex{{"idx_usage_user_time_app", "usage_event(user_id, created_at, client_app)"}},
	down:    []string{`DROP INDEX IF EXISTS idx_usage_user_time_app`},
}

// usageIndexesMigration finds the requests of a voice call with an index of
// those alone (almost no request belongs to a call), and drops the index
// that idx_usage_user_time_app begins with, as well as the full index on
// voice_call_id that development databases have.
var usageIndexesMigration = migration{
	name:        "0131_usage_indexes",
	indexes:     []backgroundIndex{{"idx_usage_in_voice_call", "usage_event(voice_call_id) WHERE voice_call_id <> ''"}},
	dropIndexes: []string{"idx_usage_voice_call", "idx_usage_user_time"},
	down: []string{
		`CREATE INDEX IF NOT EXISTS idx_usage_user_time ON usage_event(user_id, created_at)`,
		`DROP INDEX IF EXISTS idx_usage_in_voice_call`,
	},
}

// indexBuildLockKey elects the replica that builds ("janus_ix"). It is not
// the migration lock: CREATE INDEX CONCURRENTLY waits for every statement
// that was running when it began, and a replica starting up waits for the
// migration lock in one.
const indexBuildLockKey int64 = 0x6a616e75735f6978

// BuildIndexes creates the background indexes this PostgreSQL database does
// not have yet, without blocking writes. An index left unfinished by an
// interrupted build (PostgreSQL keeps it, marked invalid) is dropped and
// built again. Once all are there, the ones they replace are dropped, without
// blocking either. It reports how many it built; calling it again is free. A
// replica that finds another one building returns at once.
func (s *Store) BuildIndexes(ctx context.Context) (built int, err error) {
	if s.dialect != DialectPostgres {
		return 0, nil
	}
	_, lockErr := s.RunExclusive(ctx, indexBuildLockKey, func() {
		for _, m := range migrations {
			for _, ix := range m.indexes {
				var ok bool
				if ok, err = s.buildIndex(ctx, ix); err != nil {
					return
				}
				if ok {
					built++
				}
			}
		}
		for _, m := range migrations {
			for _, name := range m.dropIndexes {
				if err = s.dropIndex(ctx, name); err != nil {
					return
				}
			}
		}
	})
	return built, errors.Join(err, lockErr)
}

func (s *Store) buildIndex(ctx context.Context, ix backgroundIndex) (bool, error) {
	var valid bool
	err := s.db.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, ix.name).Scan(&valid)
	switch {
	case err == nil && valid:
		return false, nil
	case err == nil:
		if err := s.dropIndex(ctx, ix.name); err != nil {
			return false, err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return false, fmt.Errorf("look up index %s: %w", ix.name, err)
	}
	// Outside a transaction, as CONCURRENTLY requires.
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX CONCURRENTLY `+ix.name+` ON `+ix.on); err != nil {
		return false, fmt.Errorf("build index %s: %w", ix.name, err)
	}
	return true, nil
}

func (s *Store) dropIndex(ctx context.Context, name string) error {
	var there bool
	if err := s.db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&there); err != nil {
		return fmt.Errorf("look up index %s: %w", name, err)
	}
	if !there {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+name); err != nil {
		return fmt.Errorf("drop index %s: %w", name, err)
	}
	return nil
}
