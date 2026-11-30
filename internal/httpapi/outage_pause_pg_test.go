package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/jobs"
	"github.com/torvanis/janus/internal/store"
)

// silenceableProxy forwards TCP to a PostgreSQL server until silenced. Then
// it closes every open connection and accepts new ones without ever
// answering, which is what Janus sees while a crashed or drained primary's
// address still routes nowhere: connection attempts run into the connect
// timeout and arm the connect pause.
type silenceableProxy struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	silent bool
	conns  map[net.Conn]struct{}
}

func newSilenceableProxy(t *testing.T, target string) *silenceableProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &silenceableProxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.closeAll()
	})
	return p
}

func (p *silenceableProxy) addr() string { return p.ln.Addr().String() }

func (p *silenceableProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.mu.Unlock()
}

func (p *silenceableProxy) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.conns = map[net.Conn]struct{}{}
}

func (p *silenceableProxy) setSilent(silent bool) {
	p.mu.Lock()
	p.silent = silent
	p.mu.Unlock()
	if silent {
		p.closeAll()
	}
}

func (p *silenceableProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.track(c)
		p.mu.Lock()
		silent := p.silent
		p.mu.Unlock()
		if silent {
			go func() { _, _ = io.Copy(io.Discard, c) }() // never answers
			continue
		}
		up, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = c.Close()
			continue
		}
		p.track(up)
		go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
		go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
	}
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestProxyRidesOutConnectPauseOnPostgres reproduces the failover-test 503s end
// to end on a real database: a caller and model seen seconds ago, a report
// worker pass (as every replica runs every 2 s), then the primary's address
// goes silent. The first request's connection attempt times out and arms the
// connect pause, so every later lookup fails at once with
// store.ErrConnectPaused; each must be answered from the recently verified
// credential, membership and model resolution, not with a 503 from the
// model lookup. Runs only with JANUS_ROLLUP_TEST_DATABASE_URL pointing at a
// disposable loopback database.
func TestProxyRidesOutConnectPauseOnPostgres(t *testing.T) {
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
	schema := "pause_" + strings.ReplaceAll(strings.ToLower(store.NewID()), "-", "")[:16]
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = admin.Close()
	})

	proxy := newSilenceableProxy(t, u.Host)
	pu := *u
	pu.Host = proxy.addr()
	q := pu.Query()
	q.Set("search_path", schema)
	pu.RawQuery = q.Encode()
	ctx := context.Background()
	st, err := store.OpenWithOptions(ctx, pu.String(), store.PoolOptions{ConnectTimeout: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	h := newHarnessOn(t, st)
	logs := &syncBuffer{}
	h.server.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	h.server.Quota.SetRuleCacheTTL(defaultConfigCacheTTL)
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("warm up", false)); rec.Code != http.StatusOK {
		t.Fatalf("warm-up: %d %s", rec.Code, rec.Body.String())
	}
	h.waitForUsageEvents(1)
	worker := jobs.NewReportWorker(st, false, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if _, err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("report worker: %v", err)
	}

	proxy.setSilent(true)
	for i := 0; i < 4; i++ {
		started := time.Now()
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("during the outage", false))
		if rec.Code != http.StatusOK {
			t.Errorf("request %d during the outage: %d %s", i, rec.Code, rec.Body.String())
		}
		if i > 0 && time.Since(started) > 400*time.Millisecond {
			t.Errorf("request %d took %v; during the connect pause the fallbacks answer at once", i, time.Since(started))
		}
	}
	if t.Failed() {
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "request refused") {
				t.Log(line)
			}
		}
	}
	if !strings.Contains(logs.String(), store.ErrConnectPaused.Error()) {
		t.Fatalf("the connect pause never engaged; the test proved nothing\nlogs:\n%s", logs.String())
	}

	// The primary is back: the next attempt after the pause reconnects.
	proxy.setSilent(false)
	time.Sleep(2100 * time.Millisecond)
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("after the outage", false)); rec.Code != http.StatusOK {
		t.Fatalf("after the outage: %d %s", rec.Code, rec.Body.String())
	}
}
