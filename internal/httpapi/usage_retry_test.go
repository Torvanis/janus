package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/torvanis/janus/internal/store"
)

// failoverStore fakes the usage store through a PostgreSQL switchover: each
// call consumes the next scripted error (nil = success). commitThenFail
// makes the first failing call commit the row before reporting the lost
// connection, the ambiguous-commit case.
type failoverStore struct {
	mu             sync.Mutex
	script         []error
	commitThenFail bool
	rows           map[string]int
	plainCalls     int
	ifAbsentCalls  int
}

func (f *failoverStore) next() error {
	if len(f.script) == 0 {
		return nil
	}
	err := f.script[0]
	f.script = f.script[1:]
	return err
}

func (f *failoverStore) record(e *store.UsageEvent, err error) {
	if f.rows == nil {
		f.rows = map[string]int{}
	}
	if err == nil || f.commitThenFail {
		f.rows[e.ID]++
		if err != nil {
			f.commitThenFail = false
		}
	}
}

func (f *failoverStore) InsertUsageEvent(_ context.Context, e *store.UsageEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plainCalls++
	err := f.next()
	if f.rows[e.ID] > 0 && err == nil {
		return errors.New(`exec: ERROR: duplicate key value violates unique constraint "usage_event_pkey" (SQLSTATE 23505)`)
	}
	f.record(e, err)
	return err
}

func (f *failoverStore) InsertUsageEventIfAbsent(_ context.Context, e *store.UsageEvent) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ifAbsentCalls++
	err := f.next()
	if err != nil {
		f.record(e, err)
		return false, err
	}
	if f.rows[e.ID] > 0 {
		return false, nil
	}
	f.record(e, nil)
	return true, nil
}

func (f *failoverStore) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.rows {
		n += c
	}
	return n
}

func fastUsageRetry(t *testing.T) {
	t.Helper()
	old := usageRetryBackoff
	usageRetryBackoff = []time.Duration{time.Millisecond, 2 * time.Millisecond}
	t.Cleanup(func() { usageRetryBackoff = old })
}

func adminShutdown() error {
	return fmt.Errorf("exec: %w", &pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command"})
}

func TestInsertUsageWithRetryRidesOutFailover(t *testing.T) {
	fastUsageRetry(t)
	for name, failure := range map[string]error{
		"admin shutdown 57P01":       adminShutdown(),
		"cannot connect now 57P03":   &pgconn.PgError{Code: "57P03"},
		"read-only after demotion":   fmt.Errorf("exec: %w", &pgconn.PgError{Code: "25006", Message: "cannot execute INSERT in a read-only transaction"}),
		"connection refused":         fmt.Errorf("dial: %w", syscall.ECONNREFUSED),
		"connection reset":           fmt.Errorf("read: %w", syscall.ECONNRESET),
		"connection exception 08006": &pgconn.PgError{Code: "08006"},
	} {
		t.Run(name, func(t *testing.T) {
			st := &failoverStore{script: []error{failure, failure, nil}}
			e := &store.UsageEvent{RequestID: "req-1"}
			if err := insertUsageWithRetry(context.Background(), st, e, nil, false); err != nil {
				t.Fatalf("insert after %s: %v", name, err)
			}
			if st.total() != 1 {
				t.Fatalf("rows written = %d, want exactly 1", st.total())
			}
			if st.plainCalls != 1 || st.ifAbsentCalls != 2 {
				t.Fatalf("calls plain=%d ifAbsent=%d, want 1 plain then 2 idempotent retries", st.plainCalls, st.ifAbsentCalls)
			}
			if e.ID == "" {
				t.Fatal("event ID must be fixed before the first attempt")
			}
		})
	}
}

func TestInsertUsageWithRetryNeverDoubleInsertsAfterAmbiguousCommit(t *testing.T) {
	fastUsageRetry(t)
	// The first attempt's COMMIT lands, then the connection drops before the
	// acknowledgement: the retry must find the row, not add a second one.
	st := &failoverStore{script: []error{fmt.Errorf("commit: %w", syscall.ECONNRESET)}, commitThenFail: true}
	e := &store.UsageEvent{RequestID: "req-ambiguous"}
	if err := insertUsageWithRetry(context.Background(), st, e, nil, false); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if st.total() != 1 {
		t.Fatalf("rows written = %d, want exactly 1 (no double count)", st.total())
	}
	if st.ifAbsentCalls != 1 {
		t.Fatalf("retry must use the idempotent insert, ifAbsent calls = %d", st.ifAbsentCalls)
	}

	// A failed performance-mode batch is ambiguous from the start.
	st = &failoverStore{rows: map[string]int{"already": 1}}
	e = &store.UsageEvent{ID: "already", RequestID: "req-batch"}
	if err := insertUsageWithRetry(context.Background(), st, e, nil, true); err != nil {
		t.Fatalf("insert after batch: %v", err)
	}
	if st.plainCalls != 0 || st.total() != 1 {
		t.Fatalf("after a failed batch: plain=%d rows=%d, want 0 plain inserts and 1 row", st.plainCalls, st.total())
	}
}

func TestInsertUsageWithRetryDoesNotRetryDataErrors(t *testing.T) {
	fastUsageRetry(t)
	for name, failure := range map[string]error{
		"unique violation":     fmt.Errorf("exec: %w", &pgconn.PgError{Code: "23505"}),
		"not null violation":   fmt.Errorf("exec: %w", &pgconn.PgError{Code: "23502"}),
		"invalid text":         fmt.Errorf("exec: %w", &pgconn.PgError{Code: "22021"}),
		"undefined column":     &pgconn.PgError{Code: "42703"},
		"sqlite constraint":    errors.New("exec: constraint failed: UNIQUE constraint failed: usage_event.id (1555)"),
		"context deadline":     fmt.Errorf("exec: %w", context.DeadlineExceeded),
		"query canceled 57014": &pgconn.PgError{Code: "57014"},
	} {
		t.Run(name, func(t *testing.T) {
			st := &failoverStore{script: []error{failure, nil}}
			err := insertUsageWithRetry(context.Background(), st, &store.UsageEvent{}, nil, false)
			if !errors.Is(err, failure) {
				t.Fatalf("want the original error back, got %v", err)
			}
			if st.plainCalls+st.ifAbsentCalls != 1 {
				t.Fatalf("attempts = %d, want 1 (never retry %s)", st.plainCalls+st.ifAbsentCalls, name)
			}
		})
	}
}

func TestInsertUsageWithRetryStaysInsideBudget(t *testing.T) {
	old := usageRetryBackoff
	usageRetryBackoff = []time.Duration{20 * time.Millisecond}
	t.Cleanup(func() { usageRetryBackoff = old })

	script := make([]error, 1000)
	for i := range script {
		script[i] = adminShutdown()
	}
	st := &failoverStore{script: script}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := insertUsageWithRetry(ctx, st, &store.UsageEvent{}, nil, false)
	if err == nil || !strings.Contains(err.Error(), "57P01") {
		t.Fatalf("want the last database error once the budget is spent, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("retries ran %v, past the 150ms budget", elapsed)
	}
	if attempts := st.plainCalls + st.ifAbsentCalls; attempts < 3 || attempts > 9 {
		t.Fatalf("attempts = %d, want a handful within the budget", attempts)
	}
	if st.total() != 0 {
		t.Fatalf("rows = %d, want 0", st.total())
	}
}

func TestUsageRetryWaitCapsAtLastStep(t *testing.T) {
	if got := usageRetryWait(0); got != 100*time.Millisecond {
		t.Fatalf("first wait = %v", got)
	}
	if got := usageRetryWait(50); got != 2*time.Second {
		t.Fatalf("capped wait = %v, want 2s", got)
	}
	total := time.Duration(0)
	for i := 0; i < 8; i++ {
		total += usageRetryWait(i)
	}
	if total >= usageWriteTimeout {
		t.Fatalf("eight retries wait %v, must stay inside usageWriteTimeout %v", total, usageWriteTimeout)
	}
}

// pgxConnectTimeoutError returns the error pgx itself produces when a
// connection attempt runs into its connect timeout: a server that accepts
// TCP and then stays silent (as a crashed primary behind a Service address
// does for the client's purposes). It is a *pgconn.ConnectError wrapping
// context.DeadlineExceeded, the shape failover testing saw as "failed to connect
// to …: timeout: context deadline exceeded".
func pgxConnectTimeoutError(t *testing.T) error {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() }) // accept and stay silent
		}
	}()
	cfg, err := pgconn.ParseConfig("postgres://janus@" + ln.Addr().String() + "/janus?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnectTimeout = 100 * time.Millisecond
	conn, err := pgconn.ConnectConfig(context.Background(), cfg)
	if err == nil {
		_ = conn.Close(context.Background())
		t.Fatal("connecting to a silent server must fail")
	}
	var connectErr *pgconn.ConnectError
	if !errors.As(err, &connectErr) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a ConnectError wrapping context.DeadlineExceeded, got %T: %v", err, err)
	}
	return err
}

// TestInsertUsageWithRetryRidesOutPgxConnectTimeout is the row-loss
// regression from CloudNativePG failover testing: the retry gave up on the very
// first connect timeout because the error wraps context.DeadlineExceeded and
// was taken for a spent write budget. With the caller's budget intact it
// must keep retrying until the new primary answers.
func TestInsertUsageWithRetryRidesOutPgxConnectTimeout(t *testing.T) {
	fastUsageRetry(t)
	timeout := pgxConnectTimeoutError(t)
	st := &failoverStore{script: []error{fmt.Errorf("write usage event: %w", timeout), timeout, timeout, nil}}
	e := &store.UsageEvent{RequestID: "req-connect-timeout"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := insertUsageWithRetry(ctx, st, e, nil, false); err != nil {
		t.Fatalf("insert across connect timeouts: %v", err)
	}
	if st.total() != 1 || st.plainCalls+st.ifAbsentCalls != 4 {
		t.Fatalf("rows=%d attempts=%d, want 1 row after 4 attempts", st.total(), st.plainCalls+st.ifAbsentCalls)
	}
}

// TestInsertUsageWithRetryStopsOnOwnBudget: giving up is decided by the
// write's own context, whatever the error says.
func TestInsertUsageWithRetryStopsOnOwnBudget(t *testing.T) {
	fastUsageRetry(t)
	timeout := pgxConnectTimeoutError(t)
	st := &failoverStore{script: []error{timeout, nil}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := insertUsageWithRetry(ctx, st, &store.UsageEvent{}, nil, false)
	if err == nil || !strings.Contains(err.Error(), "write budget spent") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("spent budget: err = %v", err)
	}
	if st.plainCalls+st.ifAbsentCalls != 1 {
		t.Fatalf("attempts = %d, want 1", st.plainCalls+st.ifAbsentCalls)
	}
}

// TestUsageWriteBudgetOutlastsFailover: the budget must cover a crash
// failover (about 21 s measured on CloudNativePG) plus the TCP user timeout
// an insert in flight on the dead connection can spend first.
func TestUsageWriteBudgetOutlastsFailover(t *testing.T) {
	if usageWriteTimeout < 36*time.Second {
		t.Fatalf("usageWriteTimeout = %v, want at least 36s (21s failover + 15s TCP user timeout)", usageWriteTimeout)
	}
}
