package discovery_test

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/discovery"
	"github.com/torvanis/janus/internal/store"
)

// timingHandler notes when a log record whose message contains match came.
type timingHandler struct {
	match string
	came  chan time.Time
}

func (h timingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h timingHandler) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.match) {
		select {
		case h.came <- time.Now():
		default: // the test has seen enough
		}
	}
	return nil
}
func (h timingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h timingHandler) WithGroup(string) slog.Handler      { return h }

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

	const backoff = 150 * time.Millisecond
	came := make(chan time.Time, 4)
	logger := slog.New(timingHandler{match: "list upstreams for discovery", came: came})
	svc := discovery.New(db, nil, nil, nil, nil, logger, time.Hour)
	svc.SetFailedRunBackoff(backoff)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	svc.Start(ctx, &wg)
	// The first run at start, then one retry per backoff, however slow the
	// machine is: it goes on trying, and never sooner than that. Without the
	// backoff the runs were microseconds apart.
	var last time.Time
	for run := range cap(came) {
		select {
		case at := <-came:
			if wait := at.Sub(last); run > 0 && wait < backoff {
				t.Errorf("run %d came %v after the failed one before it, want at least %v", run+1, wait, backoff)
			}
			last = at
		case <-time.After(time.Minute):
			t.Fatalf("no run %d after a failed one", run+1)
		}
	}
	cancel()
	wg.Wait()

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
