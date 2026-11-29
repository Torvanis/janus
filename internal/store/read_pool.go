package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Reporting read pool.
//
// SQLite runs the store on one writer connection (OpenWithPool) so proxy
// metering never sees SQLITE_BUSY. A long reporting read on that connection
// holds it for the whole scan and every metering INSERT, auth lookup and job
// heartbeat queues behind it. In WAL mode readers do not block the writer, so
// reporting reads go to a second, query_only pool instead.
//
// readDB is the accessor every reporting read should use:
//   - SQLite file database: the read-only pool;
//   - PostgreSQL, in-memory SQLite: the normal pool (unchanged behaviour);
//   - inside a store or request transaction: that transaction, so a read
//     issued mid-transaction still sees its own uncommitted writes.
//
// A WAL reader sees the last committed snapshot when its statement starts,
// which is what a report wants. Never write through readDB: query_only
// rejects it on SQLite.

// sqliteReadPoolConns bounds concurrent reporting readers on SQLite.
const sqliteReadPoolConns = 4

// openSQLiteReadPool opens the read-only pool for a SQLite DSN, or returns
// nil when the database cannot be shared across connections (in-memory).
func openSQLiteReadPool(ctx context.Context, dsn string) (*sql.DB, error) {
	if dsn == "" || strings.Contains(dsn, ":memory:") || strings.Contains(dsn, "mode=memory") {
		return nil, nil
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	// modernc applies each _pragma on every new connection. query_only makes
	// any write through this pool fail instead of contending for the writer.
	ro, err := sql.Open("sqlite", dsn+sep+"_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite read pool: %w", err)
	}
	ro.SetMaxOpenConns(sqliteReadPoolConns)
	ro.SetMaxIdleConns(sqliteReadPoolConns)
	ro.SetConnMaxIdleTime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ro.PingContext(pingCtx); err != nil {
		_ = ro.Close()
		return nil, fmt.Errorf("connect sqlite read pool: %w", err)
	}
	return ro, nil
}

// readDB picks where a reporting read runs; see the package comment above.
func (s *Store) readDB(ctx context.Context) rowRunner {
	if s.tx != nil {
		return s.tx
	}
	if rt := requestTxFrom(ctx); rt != nil {
		return rt
	}
	if s.ro != nil {
		return s.ro
	}
	return s.db
}

// reader returns a Store view whose query/queryRow helpers run on the read
// pool, so existing read code can move over unchanged:
//
//	rs := s.reader()
//	facts, err := rs.reportFacts(ctx, ...)
//
// It returns s itself on PostgreSQL, in-memory SQLite and inside a
// transaction-bound copy. Never call write helpers on the result.
func (s *Store) reader() *Store {
	if s.ro == nil || s.tx != nil {
		return s
	}
	return &Store{db: s.ro, dialect: s.dialect, log: s.log, modelRevision: s.modelRevision}
}
