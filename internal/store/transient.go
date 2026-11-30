package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
)

// transientPgCodes are the PostgreSQL SQLSTATEs a write may meet while the
// primary restarts or a switchover/failover moves it (CloudNativePG, Patroni,
// a managed database's maintenance). None of them says anything about the
// row itself, so the same write can succeed a moment later.
var transientPgCodes = map[string]bool{
	"57P01": true, // admin_shutdown: the server (or a switchover) ended this session
	"57P02": true, // crash_shutdown
	"57P03": true, // cannot_connect_now: the server is starting or shutting down
	"25006": true, // read_only_sql_transaction: the old primary was demoted under us
	"53300": true, // too_many_connections: the new primary is filling its slots
}

// IsTransientWriteError reports whether a failed write is worth retrying
// because the database connection or the primary went away, as opposed to
// the statement itself being wrong. It is true for connection-class errors
// (a failed connection attempt, SQLSTATE class 08, refused/reset/broken
// connections, network timeouts, EOF mid-protocol, driver.ErrBadConn), a
// connection attempt skipped by the connect pause (ErrConnectPaused), and the
// failover SQLSTATEs in transientPgCodes. It is false for everything else:
// constraint violations, data errors, a closed store, and a bare context
// cancellation or deadline.
//
// Order matters. pgx reports a connection attempt that ran into its connect
// timeout as a *pgconn.ConnectError wrapping context.DeadlineExceeded
// ("failed to connect to …: timeout: context deadline exceeded"). That is the
// database not answering, not the caller's time running out, so the
// connection-class checks come before the context check. Whether the
// caller's own budget is spent is for the caller's ctx.Err() to say
// (insertUsageWithRetry checks it before classifying); the error chain
// cannot tell the two deadlines apart.
//
// A transient error does not prove the write was rolled back: a connection
// lost while COMMIT was in flight leaves it unknown. Callers that retry must
// therefore make the retry idempotent (InsertUsageEventIfAbsent).
func IsTransientWriteError(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "08") || transientPgCodes[pgErr.Code]
	}
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		return true
	}
	if errors.Is(err, ErrConnectPaused) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	// context.DeadlineExceeded itself satisfies net.Error; only a real
	// network error counts here.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != context.DeadlineExceeded {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if pgconn.SafeToRetry(err) {
		return true
	}
	// pgx reports a connection it already closed after a fatal error as a
	// plain "conn closed"; nothing else in the stack uses that wording.
	return strings.Contains(strings.ToLower(err.Error()), "conn closed")
}

// IsUnavailableError reports whether err means the database could not be
// reached or used right now, as opposed to it answering: every
// IsTransientWriteError case, plus a store whose pool is already closed (a
// replica shutting down). Request handlers answer these with a retryable 503
// instead of a 500, and hot-path caches may fall back to a value they loaded
// recently. Not found, validation and constraint errors are answers and
// return false, as does a bare context cancellation or deadline.
func IsUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if IsTransientWriteError(err) || errors.Is(err, sql.ErrConnDone) {
		return true
	}
	// database/sql's errDBClosed is unexported.
	return strings.Contains(err.Error(), "sql: database is closed")
}
