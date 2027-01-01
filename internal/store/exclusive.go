package store

import (
	"context"
	"fmt"
)

// PurgeLockKey is the cluster-wide lock of the daily retention job
// ("janus_pu").
const PurgeLockKey int64 = 0x6a616e75735f7075

// RunExclusive runs fn unless another replica is running it under the same
// key now, and reports whether it ran. The lock is a PostgreSQL session lock
// on a connection of its own, so fn may use as many transactions as it likes
// and a replica that dies lets go of it. SQLite has one process.
func (s *Store) RunExclusive(ctx context.Context, key int64, fn func()) (bool, error) {
	if s.dialect != DialectPostgres {
		fn()
		return true, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("lock connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var ok bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&ok); err != nil {
		return false, fmt.Errorf("take exclusive lock: %w", err)
	}
	if !ok {
		return false, nil
	}
	defer func() {
		// On the same session, even when ctx is already done.
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, key)
	}()
	fn()
	return true, nil
}
