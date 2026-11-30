package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/torvanis/janus/internal/store"
)

// TestUsageWritesSurviveBackendTerminationOnPostgres is the database-backed
// check for the usage-write retry: while events are being written, every
// other session on the database is terminated over and over (what a
// PostgreSQL fast shutdown or switchover does to the old primary's clients).
// Every event must still land exactly once. Runs only with
// JANUS_ROLLUP_TEST_DATABASE_URL pointing at a disposable loopback database.
func TestUsageWritesSurviveBackendTerminationOnPostgres(t *testing.T) {
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("JANUS_ROLLUP_TEST_DATABASE_URL not set")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin.SetMaxOpenConns(1)
	schema := "usage_retry_" + strings.ReplaceAll(strings.ToLower(store.NewID()), "-", "")[:16]
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	ctx := context.Background()
	st, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	old := usageRetryBackoff
	usageRetryBackoff = []time.Duration{20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond}
	t.Cleanup(func() { usageRetryBackoff = old })

	// Terminate every session but the killer's own, every 15 ms.
	var killed atomic.Int64
	stop := make(chan struct{})
	var killer sync.WaitGroup
	killer.Add(1)
	go func() {
		defer killer.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(15 * time.Millisecond):
			}
			var n int64
			if err := admin.QueryRow(`SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid() AND backend_type = 'client backend'`).Scan(&n); err == nil {
				killed.Add(n)
			}
		}
	}()

	const events = 60
	var failed atomic.Int64
	var writers sync.WaitGroup
	for i := 0; i < events; i++ {
		writers.Add(1)
		go func(i int) {
			defer writers.Done()
			time.Sleep(time.Duration(i%20) * 10 * time.Millisecond)
			e := &store.UsageEvent{RequestID: "retry-proof", ModelName: "m", HTTPStatus: 200, TokensIn: 1, TokensOut: 1}
			wctx, cancel := context.WithTimeout(ctx, usageWriteTimeout)
			defer cancel()
			if err := insertUsageWithRetry(wctx, st, e, nil, false); err != nil {
				failed.Add(1)
				t.Errorf("event %d: %v", i, err)
			}
		}(i)
	}
	writers.Wait()
	close(stop)
	killer.Wait()

	if killed.Load() == 0 {
		t.Fatal("no session was terminated; the test proved nothing")
	}
	var rows, snaps int
	if err := admin.QueryRow(`SELECT count(*) FROM ` + schema + `.usage_event WHERE request_id = 'retry-proof'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(`SELECT count(*) FROM ` + schema + `.reporting_usage_snapshot`).Scan(&snaps); err != nil {
		t.Fatal(err)
	}
	if rows != events || snaps != events || failed.Load() != 0 {
		t.Fatalf("usage rows=%d snapshots=%d failed=%d, want %d rows, %d snapshots, 0 failures", rows, snaps, failed.Load(), events, events)
	}
	t.Logf("%d events written exactly once while %d sessions were terminated", events, killed.Load())
}

// crashableForwarder is a TCP forwarder in front of a real PostgreSQL that
// can "crash the primary": every forwarded connection is cut, and new
// connections are accepted but never answered (what a client sees while a
// Service address still routes to a primary that is gone), until restore.
type crashableForwarder struct {
	ln      net.Listener
	target  string
	mu      sync.Mutex
	crashed bool
	conns   map[net.Conn]struct{}
}

func newCrashableForwarder(t *testing.T, target string) *crashableForwarder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &crashableForwarder{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.cutAll()
	})
	return f
}

func (f *crashableForwarder) track(c net.Conn) {
	f.mu.Lock()
	f.conns[c] = struct{}{}
	f.mu.Unlock()
}

func (f *crashableForwarder) cutAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.conns {
		_ = c.Close()
		delete(f.conns, c)
	}
}

func (f *crashableForwarder) serve() {
	for {
		client, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.track(client)
		f.mu.Lock()
		crashed := f.crashed
		f.mu.Unlock()
		if crashed {
			continue // accept and stay silent
		}
		server, err := net.Dial("tcp", f.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		f.track(server)
		go func() { _, _ = io.Copy(server, client); _ = server.Close() }()
		go func() { _, _ = io.Copy(client, server); _ = client.Close() }()
	}
}

func (f *crashableForwarder) crash() {
	f.mu.Lock()
	f.crashed = true
	f.mu.Unlock()
	f.cutAll()
}

func (f *crashableForwarder) restore() {
	f.mu.Lock()
	f.crashed = false
	f.mu.Unlock()
	f.cutAll() // the held, silent connections
}

// recordingInserter remembers every error the store returned.
type recordingInserter struct {
	usageInserter
	mu   sync.Mutex
	errs []error
}

func (r *recordingInserter) note(err error) {
	if err != nil {
		r.mu.Lock()
		r.errs = append(r.errs, err)
		r.mu.Unlock()
	}
}

func (r *recordingInserter) InsertUsageEvent(ctx context.Context, e *store.UsageEvent) error {
	err := r.usageInserter.InsertUsageEvent(ctx, e)
	r.note(err)
	return err
}

func (r *recordingInserter) InsertUsageEventIfAbsent(ctx context.Context, e *store.UsageEvent) (bool, error) {
	ok, err := r.usageInserter.InsertUsageEventIfAbsent(ctx, e)
	r.note(err)
	return ok, err
}

// TestUsageWriteSurvivesPrimaryCrashOnPostgres reproduces the failover-test row
// loss on a real server: the primary vanishes, connection attempts run into
// the connect timeout (a pgx ConnectError wrapping DeadlineExceeded) for a
// while, then a primary answers again. The usage write must ride the whole
// outage out and land exactly once. Before the fix it gave up on the first
// connect timeout. Runs only with JANUS_ROLLUP_TEST_DATABASE_URL pointing at
// a disposable loopback database.
func TestUsageWriteSurvivesPrimaryCrashOnPostgres(t *testing.T) {
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("JANUS_ROLLUP_TEST_DATABASE_URL not set")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "usage_crash_" + strings.ReplaceAll(strings.ToLower(store.NewID()), "-", "")[:16]
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = admin.Close()
	})

	fwd := newCrashableForwarder(t, u.Host)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	u.Host = fwd.ln.Addr().String()
	ctx := context.Background()
	st, err := store.OpenWithOptions(ctx, u.String(), store.PoolOptions{MaxConns: 4, ConnectTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	old := usageRetryBackoff
	usageRetryBackoff = []time.Duration{50 * time.Millisecond, 100 * time.Millisecond}
	t.Cleanup(func() { usageRetryBackoff = old })

	fwd.crash()
	restored := time.AfterFunc(2500*time.Millisecond, fwd.restore)
	defer restored.Stop()

	rec := &recordingInserter{usageInserter: st}
	e := &store.UsageEvent{RequestID: "crash-proof", ModelName: "m", HTTPStatus: 200, TokensIn: 1, TokensOut: 1}
	wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	started := time.Now()
	if err := insertUsageWithRetry(wctx, rec, e, nil, false); err != nil {
		t.Fatalf("usage write across the outage: %v", err)
	}
	elapsed := time.Since(started)

	var rows int
	if err := admin.QueryRow(`SELECT count(*) FROM ` + schema + `.usage_event WHERE request_id = 'crash-proof'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("rows = %d, want exactly 1", rows)
	}
	timeouts, paused := 0, 0
	for _, err := range rec.errs {
		var connectErr *pgconn.ConnectError
		if errors.As(err, &connectErr) && errors.Is(err, context.DeadlineExceeded) {
			timeouts++
		}
		if errors.Is(err, store.ErrConnectPaused) {
			paused++
		}
	}
	if timeouts == 0 || elapsed < 2*time.Second {
		t.Fatalf("the outage was not exercised: %d connect timeouts, elapsed %v, errors %v", timeouts, elapsed, rec.errs)
	}
	t.Logf("written after %v and %d failed attempts (%d connect timeouts, %d paused attempts)", elapsed.Round(time.Millisecond), len(rec.errs), timeouts, paused)
}
