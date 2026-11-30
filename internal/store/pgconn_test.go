package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresConnConfigConnectTimeout(t *testing.T) {
	t.Setenv("PGCONNECT_TIMEOUT", "")
	const url = "postgres://janus:secret-pw@db.example:5432/janus?sslmode=disable"
	for _, tc := range []struct {
		name string
		url  string
		opts PoolOptions
		want time.Duration
	}{
		{"default", url, PoolOptions{}, DefaultConnectTimeout},
		{"configured", url, PoolOptions{ConnectTimeout: 9 * time.Second}, 9 * time.Second},
		{"url wins", url + "&connect_timeout=2", PoolOptions{ConnectTimeout: 9 * time.Second}, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := postgresConnConfig(tc.url, tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ConnectTimeout != tc.want {
				t.Fatalf("ConnectTimeout = %v, want %v", cfg.ConnectTimeout, tc.want)
			}
			if cfg.DialFunc == nil {
				t.Fatal("DialFunc must be the keepalive dialer")
			}
		})
	}
	t.Run("PGCONNECT_TIMEOUT wins", func(t *testing.T) {
		t.Setenv("PGCONNECT_TIMEOUT", "3")
		cfg, err := postgresConnConfig(url, PoolOptions{ConnectTimeout: 9 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ConnectTimeout != 3*time.Second {
			t.Fatalf("ConnectTimeout = %v, want 3s", cfg.ConnectTimeout)
		}
	})
	t.Run("parse error hides the password", func(t *testing.T) {
		_, err := postgresConnConfig("postgres://janus:secret-pw@db.example:notaport/janus", PoolOptions{})
		if err == nil {
			t.Fatal("want a parse error")
		}
		if strings.Contains(err.Error(), "secret-pw") {
			t.Fatalf("parse error leaks the password: %v", err)
		}
	})
}

func TestPostgresDialerKeepAlive(t *testing.T) {
	d := newPostgresDialer(5 * time.Second)
	ka := d.KeepAliveConfig
	if !ka.Enable || ka.Idle != tcpKeepAliveIdle || ka.Interval != tcpKeepAliveInterval || ka.Count != tcpKeepAliveCount {
		t.Fatalf("keepalive = %+v", ka)
	}
	if d.Timeout != 5*time.Second {
		t.Fatalf("dial timeout = %v", d.Timeout)
	}
}

// TestOpenPostgresConnectTimeout: a server that accepts TCP but never
// answers (a wedged or half-dead primary; the client side of a SYN that is
// never answered behaves the same for the caller) must fail the connection
// attempt after the connect timeout, not hang until the caller gives up.
func TestOpenPostgresConnectTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held <- c // accept and stay silent
		}
	}()
	t.Cleanup(func() {
		for {
			select {
			case c := <-held:
				_ = c.Close()
			default:
				return
			}
		}
	})

	db, err := openPostgres("postgres://janus:pw@"+ln.Addr().String()+"/janus?sslmode=disable",
		PoolOptions{ConnectTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// The caller's own deadline is far away: only the connect timeout can
	// end this quickly.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	err = db.PingContext(ctx)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("ping against a silent server must fail")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("ping took %v; the 300ms connect timeout was not applied", elapsed)
	}
	if ctx.Err() != nil {
		t.Fatalf("the caller deadline fired, not the connect timeout: %v", err)
	}
	// The error pgx produces here is a ConnectError wrapping
	// context.DeadlineExceeded. It is the database not answering, so it
	// must be retryable (the usage-write retry gave up on it before).
	var connectErr *pgconn.ConnectError
	if !errors.As(err, &connectErr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a ConnectError wrapping context.DeadlineExceeded, got %T: %v", err, err)
	}
	if !IsTransientWriteError(err) || !IsUnavailableError(err) {
		t.Fatalf("a connect timeout must be transient: %v", err)
	}

	// Within connectPause the next attempt fails at once instead of waiting
	// out the connect timeout again.
	started = time.Now()
	err = db.PingContext(ctx)
	if !errors.Is(err, ErrConnectPaused) {
		t.Fatalf("second ping = %v, want ErrConnectPaused", err)
	}
	if elapsed := time.Since(started); elapsed > 150*time.Millisecond {
		t.Fatalf("paused attempt took %v", elapsed)
	}
	if !IsTransientWriteError(err) {
		t.Fatalf("ErrConnectPaused must be transient: %v", err)
	}
}

// fakeConnector scripts connection attempts for pausingConnector.
type fakeConnector struct {
	calls int
	next  func(ctx context.Context) error
}

func (f *fakeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	f.calls++
	if err := f.next(ctx); err != nil {
		return nil, err
	}
	return nil, nil
}

func (f *fakeConnector) Driver() driver.Driver { return nil }

func TestPausingConnector(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	timedOut := fmt.Errorf("failed to connect: %w", context.DeadlineExceeded)
	newConnector := func(next func(context.Context) error) (*pausingConnector, *fakeConnector) {
		inner := &fakeConnector{next: next}
		c := newPausingConnector(inner, 2*time.Second)
		c.now = func() time.Time { return now }
		return c, inner
	}
	ctx := context.Background()

	t.Run("a timeout pauses attempts until the pause ends", func(t *testing.T) {
		result := timedOut
		c, inner := newConnector(func(context.Context) error { return result })
		if _, err := c.Connect(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first attempt = %v", err)
		}
		now = now.Add(1900 * time.Millisecond)
		if _, err := c.Connect(ctx); !errors.Is(err, ErrConnectPaused) || inner.calls != 1 {
			t.Fatalf("within the pause: err=%v calls=%d", err, inner.calls)
		}
		now = now.Add(200 * time.Millisecond)
		result = nil
		if _, err := c.Connect(ctx); err != nil || inner.calls != 2 {
			t.Fatalf("after the pause: err=%v calls=%d", err, inner.calls)
		}
		if c.pausedUntil.Load() != 0 {
			t.Fatal("a successful attempt must lift the pause")
		}
	})

	t.Run("a net timeout pauses too", func(t *testing.T) {
		c, inner := newConnector(func(context.Context) error {
			return &net.OpError{Op: "dial", Net: "tcp", Err: timeoutError{}}
		})
		_, _ = c.Connect(ctx)
		if _, err := c.Connect(ctx); !errors.Is(err, ErrConnectPaused) || inner.calls != 1 {
			t.Fatalf("err=%v calls=%d", err, inner.calls)
		}
	})

	t.Run("a refused connection does not pause", func(t *testing.T) {
		c, inner := newConnector(func(context.Context) error {
			return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		})
		_, _ = c.Connect(ctx)
		_, _ = c.Connect(ctx)
		if inner.calls != 2 {
			t.Fatalf("calls = %d, want every attempt to dial", inner.calls)
		}
	})

	t.Run("the caller's own deadline does not pause", func(t *testing.T) {
		c, inner := newConnector(func(ctx context.Context) error { return ctx.Err() })
		expired, cancel := context.WithDeadline(ctx, now.Add(-time.Second))
		defer cancel()
		_, _ = c.Connect(expired)
		_, _ = c.Connect(ctx)
		if inner.calls != 2 {
			t.Fatalf("calls = %d; an attempt that ended on the caller's deadline must not pause others", inner.calls)
		}
	})
}
