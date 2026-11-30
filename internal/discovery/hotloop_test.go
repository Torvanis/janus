package discovery_test

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/discovery"
	"github.com/torvanis/janus/internal/store"
)

// countingHandler counts log records whose message contains match.
type countingHandler struct {
	match string
	n     *atomic.Int64
}

func (h countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h countingHandler) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.match) {
		h.n.Add(1)
	}
	return nil
}
func (h countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h countingHandler) WithGroup(string) slog.Handler      { return h }

// TestDiscoverySchedulerBacksOffWhenUpstreamsCannotBeListed is the failover-test
// hot loop: a run that cannot list the upstreams (database unreachable)
// returned without moving LastRun, and the scheduler, which waits until
// LastRun + interval, ran again at once. While connection attempts failed
// fast (the connect pause) one replica logged about 110,000 lines a second.
// A failed run must wait out a backoff before the next attempt.
func TestDiscoverySchedulerBacksOffWhenUpstreamsCannotBeListed(t *testing.T) {
	db, err := store.OpenMigratedSQLite(context.Background(), filepath.Join(t.TempDir(), "janus.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close() // every query now fails: "sql: database is closed"

	var runs atomic.Int64
	logger := slog.New(countingHandler{match: "list upstreams for discovery", n: &runs})
	svc := discovery.New(db, nil, nil, nil, nil, logger, time.Hour)
	svc.SetFailedRunBackoff(150 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	svc.Start(ctx, &wg)
	time.Sleep(400 * time.Millisecond)
	cancel()
	wg.Wait()

	// The first run at start, then one retry per backoff: 2-4 in 400 ms.
	// Without the backoff this was tens of thousands.
	if n := runs.Load(); n < 2 || n > 4 {
		t.Fatalf("discovery ran %d times in 400 ms with a 150 ms backoff after failures; want 2-4", n)
	}
	if !svc.LastRun().IsZero() {
		t.Fatalf("a failed run must not count as the last discovery run (LastRun = %v)", svc.LastRun())
	}
}

// TestDiscoveryFailedRunBackoffDefault: the production backoff is long
// enough that a database outage costs one log line per replica per 30 s.
func TestDiscoveryFailedRunBackoffDefault(t *testing.T) {
	if discovery.DefaultFailedRunBackoff < 10*time.Second {
		t.Fatalf("DefaultFailedRunBackoff = %v; too short to stop a log flood", discovery.DefaultFailedRunBackoff)
	}
}
