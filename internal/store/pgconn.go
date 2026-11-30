package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// PoolOptions tunes the PostgreSQL connection pool. SQLite ignores it.
type PoolOptions struct {
	// MaxConns caps open connections (<= 0 uses DefaultMaxConns).
	MaxConns int
	// ConnectTimeout bounds each new connection attempt: TCP connect, TLS
	// and the startup exchange (<= 0 uses DefaultConnectTimeout). A
	// connect_timeout in the URL or PGCONNECT_TIMEOUT takes precedence.
	ConnectTimeout time.Duration
}

// DefaultConnectTimeout is the PostgreSQL connect timeout when neither
// JANUS_DB_CONNECT_TIMEOUT nor the URL sets one.
const DefaultConnectTimeout = 5 * time.Second

// TCP settings for PostgreSQL connections. They make a connection to a
// primary that vanished without closing its sockets (a crashed pod, a lost
// node, a CloudNativePG failover) fail in seconds instead of minutes:
//
//   - keepalive probes find an idle pooled connection whose peer is gone
//     after about tcpKeepAliveIdle + tcpKeepAliveCount*tcpKeepAliveInterval
//     (25 s) instead of the kernel default of over two hours;
//   - TCP_USER_TIMEOUT (Linux) ends a connection whose sent data stays
//     unacknowledged for tcpUserTimeout, instead of retransmitting for about
//     15 minutes (tcp_retries2). A slow query is not affected: the server
//     acknowledges the query at once and computes in silence.
const (
	tcpKeepAliveIdle     = 10 * time.Second
	tcpKeepAliveInterval = 5 * time.Second
	tcpKeepAliveCount    = 3
	tcpUserTimeout       = 15 * time.Second
	// connMaxIdleTime retires pooled connections nobody used for a while,
	// so a burst after a quiet period does not start on connections that
	// may point at a former primary.
	connMaxIdleTime = 5 * time.Minute
)

// postgresConnConfig parses url and applies the pool's connect timeout and
// TCP settings.
func postgresConnConfig(url string, opts PoolOptions) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		// pgx redacts the password in parse errors.
		return nil, fmt.Errorf("parse JANUS_DATABASE_URL: %w", err)
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = opts.ConnectTimeout
		if cfg.ConnectTimeout <= 0 {
			cfg.ConnectTimeout = DefaultConnectTimeout
		}
	}
	cfg.DialFunc = newPostgresDialer(cfg.ConnectTimeout).DialContext
	return cfg, nil
}

// newPostgresDialer returns the dialer used for PostgreSQL connections.
func newPostgresDialer(connectTimeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout: connectTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     tcpKeepAliveIdle,
			Interval: tcpKeepAliveInterval,
			Count:    tcpKeepAliveCount,
		},
		Control: setTCPUserTimeout(tcpUserTimeout),
	}
}

// openPostgres opens the database/sql pool over pgx with the connect
// timeout, TCP settings and connect pause applied.
func openPostgres(url string, opts PoolOptions) (*sql.DB, error) {
	cfg, err := postgresConnConfig(url, opts)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(newPausingConnector(stdlib.GetConnector(*cfg), connectPause)), nil
}

// connectPause is how long new PostgreSQL connection attempts fail at once
// after one ran into its connect timeout (see pausingConnector).
const connectPause = 2 * time.Second

// ErrConnectPaused is returned, instead of dialing, for a new PostgreSQL
// connection attempt made within connectPause of an attempt that timed out.
// IsTransientWriteError and IsUnavailableError treat it like the timeout.
var ErrConnectPaused = errors.New("database connection attempts paused: the previous attempt timed out")

// pausingConnector fails new connection attempts fast for a short while
// after one timed out. While the primary is gone without a trace (a crashed
// pod whose Service address still routes to it, a lost node), every
// connection attempt waits out the whole connect timeout, and every request
// that needs a new connection waits with it, several times over when it
// makes several database calls. After a timeout the next attempts within
// pause return ErrConnectPaused at once instead, so callers fall back to
// what they have (a recently verified credential, cached configuration) or
// answer a retryable 503 in milliseconds. A successful attempt lifts the
// pause, and the first attempt after it expires dials normally, so a new
// primary is picked up at most pause later than it otherwise would be.
//
// Only a timeout pauses: a refused connection or an error from the server
// already comes back quickly. Nor does an attempt whose caller's own context
// ended, since that says nothing about the database.
//
// The pause applies to every caller, request paths included, on purpose.
// While the primary's address routes nowhere every dial times out until the
// Service points at the new primary, so dialing through the pause would turn
// a 0 ms 503 into a 5 s one and stack with the timeout a request may already
// have waited out, while the 503's Retry-After (2 s) equals the pause, so a
// retrying client's next attempt lands when dialing resumes. Requests from a
// recently seen caller for a recently used model need no connection at all
// during the pause: the credential, membership and configuration they need
// fall back to what the database confirmed within the last 30 seconds.
// A planned switchover that closes connections and refuses new ones never
// arms the pause.
type pausingConnector struct {
	inner       driver.Connector
	pause       time.Duration
	now         func() time.Time
	pausedUntil atomic.Int64 // unix nanoseconds; 0 = not paused
}

func newPausingConnector(inner driver.Connector, pause time.Duration) *pausingConnector {
	return &pausingConnector{inner: inner, pause: pause, now: time.Now}
}

// Connect implements driver.Connector.
func (c *pausingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if until := c.pausedUntil.Load(); until != 0 && c.now().UnixNano() < until {
		return nil, ErrConnectPaused
	}
	conn, err := c.inner.Connect(ctx)
	switch {
	case err == nil:
		c.pausedUntil.Store(0)
	case ctx.Err() == nil && isConnectTimeout(err):
		c.pausedUntil.Store(c.now().Add(c.pause).UnixNano())
	}
	return conn, err
}

// Driver implements driver.Connector.
func (c *pausingConnector) Driver() driver.Driver { return c.inner.Driver() }

// isConnectTimeout reports whether a failed connection attempt ran out of
// time (pgx's connect timeout, or the dialer's) rather than being refused.
func isConnectTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
