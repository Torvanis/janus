package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// P0-8: on SQLite a long reporting read holds a read-pool connection, never
// the single writer connection, so metering inserts are not blocked.
func TestSQLiteReportingReadDoesNotBlockWriter(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if s.ro == nil {
		t.Fatal("file-backed SQLite store has no read pool")
	}
	for i := 0; i < 50; i++ {
		if err := s.InsertUsageEvent(ctx, &UsageEvent{UserID: "seed", CreatedAt: time.Now().Add(-time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	insert := func() error {
		c, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		start := time.Now()
		err := s.InsertUsageEvent(c, &UsageEvent{UserID: "writer", CreatedAt: time.Now()})
		if err == nil && time.Since(start) > time.Second {
			err = errors.New("insert took over 1s")
		}
		return err
	}
	// A report scan in progress: an open cursor keeps its read transaction
	// (and its connection) for as long as the stream is consumed.
	hold := func(q func(context.Context, string, ...any) (*sql.Rows, error)) func() {
		rows, err := q(ctx, `SELECT id FROM usage_event ORDER BY created_at`)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatal("no rows")
		}
		return func() { _ = rows.Close() }
	}
	release := hold(s.reader().query)
	if err := insert(); err != nil {
		t.Fatalf("insert blocked behind a reporting read on the read pool: %v", err)
	}
	release()
	// Control: the same open cursor on the writer pool does block metering,
	// which is the bug this pool fixes.
	release = hold(s.query)
	if err := insert(); err == nil {
		t.Fatal("control: expected the single writer connection to be held")
	}
	release()
	// The read pool is read-only.
	if _, err := s.ro.ExecContext(ctx, `DELETE FROM usage_event`); err == nil {
		t.Fatal("read pool accepted a write")
	}
	// Postgres and in-memory stores read through the normal pool.
	mem := &Store{db: s.db, dialect: s.dialect}
	if mem.reader() != mem || mem.readDB(ctx) != mem.db {
		t.Fatal("no read pool must fall back to the primary pool")
	}
}
