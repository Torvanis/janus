package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestIsTransientWriteError(t *testing.T) {
	transient := map[string]error{
		"admin shutdown 57P01":      fmt.Errorf("exec: %w", &pgconn.PgError{Code: "57P01"}),
		"crash shutdown 57P02":      &pgconn.PgError{Code: "57P02"},
		"cannot connect now 57P03":  &pgconn.PgError{Code: "57P03"},
		"read-only 25006":           fmt.Errorf("exec: %w", &pgconn.PgError{Code: "25006"}),
		"too many connections":      &pgconn.PgError{Code: "53300"},
		"connection failure 08006":  &pgconn.PgError{Code: "08006"},
		"connection does not exist": &pgconn.PgError{Code: "08003"},
		"bad conn":                  fmt.Errorf("exec: %w", driver.ErrBadConn),
		"refused":                   &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		"reset":                     fmt.Errorf("read: %w", syscall.ECONNRESET),
		"broken pipe":               fmt.Errorf("write: %w", syscall.EPIPE),
		"unexpected EOF":            fmt.Errorf("exec: %w", io.ErrUnexpectedEOF),
		"pgx conn closed":           errors.New("exec: conn closed"),
		"dial timeout":              &net.OpError{Op: "dial", Net: "tcp", Err: timeoutError{}},
		"connect paused":            fmt.Errorf("exec: %w", ErrConnectPaused),
	}
	for name, err := range transient {
		if !IsTransientWriteError(err) {
			t.Errorf("%s: want transient", name)
		}
	}
	permanent := map[string]error{
		"nil":                nil,
		"unique 23505":       fmt.Errorf("exec: %w", &pgconn.PgError{Code: "23505"}),
		"foreign key 23503":  &pgconn.PgError{Code: "23503"},
		"not null 23502":     &pgconn.PgError{Code: "23502"},
		"bad encoding 22021": &pgconn.PgError{Code: "22021"},
		"syntax 42601":       &pgconn.PgError{Code: "42601"},
		"query canceled":     &pgconn.PgError{Code: "57014"},
		"deadline":           fmt.Errorf("exec: %w", context.DeadlineExceeded),
		"canceled":           context.Canceled,
		"store closed":       sql.ErrConnDone,
		"db closed":          errors.New("sql: database is closed"),
		"sqlite unique":      errors.New("constraint failed: UNIQUE constraint failed: usage_event.id (1555)"),
	}
	for name, err := range permanent {
		if IsTransientWriteError(err) {
			t.Errorf("%s: must not be retried", name)
		}
	}
}

// TestInsertUsageEventIfAbsent runs on SQLite, and on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL points at a disposable loopback database.
func TestInsertUsageEventIfAbsent(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	e := &UsageEvent{RequestID: "req-retry", ModelName: "m", HTTPStatus: 200, TokensIn: 3, TokensOut: 4}
	if err := s.InsertUsageEvent(ctx, e); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	// The retry of a write whose COMMIT landed: nothing new, no error.
	inserted, err := s.InsertUsageEventIfAbsent(ctx, e)
	if err != nil || inserted {
		t.Fatalf("retry of a committed event = (%v, %v), want (false, nil)", inserted, err)
	}
	// A plain insert of the same event still refuses the duplicate.
	if err := s.InsertUsageEvent(ctx, e); err == nil || IsTransientWriteError(err) {
		t.Fatalf("duplicate plain insert = %v, want a non-retryable constraint error", err)
	}
	fresh := &UsageEvent{RequestID: "req-fresh", ModelName: "m", HTTPStatus: 200}
	inserted, err = s.InsertUsageEventIfAbsent(ctx, fresh)
	if err != nil || !inserted || fresh.ID == "" {
		t.Fatalf("new event = (%v, %v, id %q), want (true, nil) with an ID", inserted, err, fresh.ID)
	}
	for _, tc := range []struct{ table, col string }{{"usage_event", "id"}, {"reporting_usage_snapshot", "usage_id"}} {
		var n int
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM `+tc.table+` WHERE `+tc.col+` IN (?, ?)`), e.ID, fresh.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 2 {
			t.Fatalf("%s rows = %d, want exactly 2 (one per event)", tc.table, n)
		}
	}
}

// TestTransientErrorsFromRealPostgres provokes the errors a switchover
// produces on a real server: a backend terminated by the administrator
// (57P01, what a fast/smart shutdown or pg_terminate_backend sends) and a
// write in a read-only transaction (25006, what a demoted primary answers).
// Runs only with JANUS_ROLLUP_TEST_DATABASE_URL set.
func TestTransientErrorsFromRealPostgres(t *testing.T) {
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") == "" {
		t.Skip("JANUS_ROLLUP_TEST_DATABASE_URL not set")
	}
	s := newRollupStore(t)
	ctx := context.Background()

	t.Run("read-only transaction", func(t *testing.T) {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `INSERT INTO usage_event (id, created_at) VALUES ('ro-'||md5(random()::text), now()::text)`)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
			t.Fatalf("insert in read-only tx = %v, want SQLSTATE 25006", err)
		}
		if !IsTransientWriteError(err) {
			t.Fatalf("25006 must be retryable: %v", err)
		}
	})

	t.Run("terminated backend", func(t *testing.T) {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		var pid int
		if err := conn.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
			t.Fatal(err)
		}
		_, err = conn.ExecContext(ctx, `SELECT 1`)
		if err == nil {
			t.Fatal("query on a terminated backend succeeded")
		}
		if !IsTransientWriteError(err) {
			t.Fatalf("error on a terminated backend must be retryable, got %T: %v", err, err)
		}
		t.Logf("terminated backend surfaced as: %v", err)
	})
}

// timeoutError is a net.Error timeout, as the dialer reports one.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestIsUnavailableError(t *testing.T) {
	for name, err := range map[string]error{
		"connection refused": &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		"admin shutdown":     &pgconn.PgError{Code: "57P01"},
		"connect paused":     ErrConnectPaused,
		"store closed":       sql.ErrConnDone,
		"db closed":          errors.New("sql: database is closed"),
	} {
		if !IsUnavailableError(err) {
			t.Errorf("%s: want unavailable", name)
		}
	}
	for name, err := range map[string]error{
		"nil":          nil,
		"not found":    ErrNotFound,
		"unique 23505": &pgconn.PgError{Code: "23505"},
		"validation":   &ValidationError{Message: "bad"},
		"deadline":     fmt.Errorf("exec: %w", context.DeadlineExceeded),
		"canceled":     context.Canceled,
	} {
		if IsUnavailableError(err) {
			t.Errorf("%s: must not read as an unreachable database", name)
		}
	}
}
