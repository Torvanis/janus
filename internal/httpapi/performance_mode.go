package httpapi

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/license"
	"github.com/torvanis/janus/internal/store"
)

// Performance mode (JANUS_PERFORMANCE_MODE, Business edition).
//
// Normal mode writes each usage event in its own transaction and waits for the
// WAL flush before reporting success. Performance mode trades a small, bounded
// metering-loss window for throughput:
//
//   - usage events are queued and written by one writer per replica as
//     multi-row INSERTs every flush interval (or when a batch fills), and
//   - those transactions commit without waiting for the WAL flush
//     (synchronous_commit=off on that transaction only).
//
// Loss window: a PostgreSQL crash can lose about the last 0.5 s of committed
// usage rows; a replica killed without a graceful shutdown (OOM, SIGKILL) can
// lose the events still queued, at most one flush interval. A graceful
// shutdown drains the queue first. Quota counters and thresholds are applied
// after each flush, so they trail the request by at most one interval.
//
// Gating: the mode is decided once at startup. It needs a valid Business or
// Enterprise license; without one the request is logged and ignored. A
// license that later lapses does not switch it off (expiry never disrupts
// running work), and a license installed later takes effect at the next start.

const (
	usageFlushInterval = 100 * time.Millisecond
	usageBatchMax      = 500
	usageQueueDepth    = 20000
)

// PerformanceMode is the startup decision, reported on Admin → System.
type PerformanceMode struct {
	Requested bool   `json:"requested"`
	Active    bool   `json:"active"`
	Reason    string `json:"reason,omitempty"`
}

// DecidePerformanceMode applies the edition gate to the operator's request.
func DecidePerformanceMode(requested bool, st license.State) PerformanceMode {
	m := PerformanceMode{Requested: requested}
	if !requested {
		return m
	}
	switch {
	case st.Edition != license.EditionBusiness && st.Edition != license.EditionEnterprise:
		m.Reason = "Performance mode requires a Business license; running in normal mode."
	case st.Restricted():
		m.Reason = "Performance mode requires a valid license; the installed key is expired or invalid, so the gateway runs in normal mode."
	default:
		m.Active = true
	}
	return m
}

// usageWriteTimeout bounds each database step for one event (insert, then the
// follow-up work). The insert's retries on connection errors
// (insertUsageWithRetry) all fit inside it, so it must outlast a PostgreSQL
// failover: CloudNativePG needs about 20 s to promote a replica after the
// primary crashes, and an insert that started just before the crash can
// first spend up to the TCP user timeout (15 s) on the dead connection.
// Derived when the step runs, not when the event is queued.
//
// During a graceful shutdown the writers get only what is left of
// JANUS_SHUTDOWN_GRACE, and at least drainMinimum (cmd/janus), not this
// whole budget; see the shutdown notes in the README.
const usageWriteTimeout = 45 * time.Second

type usageItem struct {
	ctx   context.Context // uncancelled request context (values only)
	event *store.UsageEvent
	after func(context.Context)
	done  func()
}

// usageBatcher is the single per-replica writer behind performance mode.
type usageBatcher struct {
	store *store.Store
	log   *slog.Logger
	queue chan usageItem
	stop  chan struct{}
	wg    sync.WaitGroup
	// timeout is usageWriteTimeout. A field only so a test that floods the
	// writer on purpose can give a slow machine more room.
	timeout time.Duration

	// mu orders enqueue against close: once stopped is set nothing new
	// enters the queue, so the final drain in run cannot miss an event.
	mu      sync.RWMutex
	stopped bool
}

func newUsageBatcher(st *store.Store, log *slog.Logger) *usageBatcher {
	b := &usageBatcher{store: st, log: log, queue: make(chan usageItem, usageQueueDepth), stop: make(chan struct{}), timeout: usageWriteTimeout}
	b.wg.Add(1)
	go b.run()
	return b
}

// enqueue hands an event to the writer. When the queue is full, or the writer
// has already stopped (a stream outliving shutdown), the event is written
// directly instead, so backpressure and shutdown cost throughput, never data.
func (b *usageBatcher) enqueue(it usageItem) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.stopped {
		select {
		case b.queue <- it:
			return
		default:
		}
	}
	go b.writeOne(it)
}

func (b *usageBatcher) run() {
	defer b.wg.Done()
	tick := time.NewTicker(usageFlushInterval)
	defer tick.Stop()
	batch := make([]usageItem, 0, usageBatchMax)
	for {
		select {
		case it := <-b.queue:
			batch = append(batch, it)
			if len(batch) >= usageBatchMax {
				b.flush(batch)
				batch = batch[:0]
			}
		case <-tick.C:
			if len(batch) > 0 {
				b.flush(batch)
				batch = batch[:0]
			}
		case <-b.stop:
			for {
				select {
				case it := <-b.queue:
					batch = append(batch, it)
				default:
					if len(batch) > 0 {
						b.flush(batch)
					}
					return
				}
			}
		}
	}
}

func (b *usageBatcher) flush(batch []usageItem) {
	events := make([]*store.UsageEvent, len(batch))
	for i, it := range batch {
		events[i] = it.event
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err := b.store.InsertUsageEvents(ctx, events, true)
	cancel()
	if err != nil {
		// The batch is all-or-nothing; retry row by row so one bad event
		// cannot take the rest of the batch with it.
		// A batch lost with its connection may still have committed, so the
		// individual writes must not insert a row that is already there.
		b.log.Warn("batched usage write failed; retrying individually", "events", len(batch), "error", err.Error())
		for _, it := range batch {
			b.writeOneAfterBatch(it)
		}
		return
	}
	for _, it := range batch {
		go b.finish(it)
	}
}

func (b *usageBatcher) writeOne(it usageItem) {
	b.write(it, false)
}

// writeOneAfterBatch writes an event whose batch failed: the batch may have
// committed before its connection dropped, so every attempt is idempotent.
func (b *usageBatcher) writeOneAfterBatch(it usageItem) {
	b.write(it, true)
}

func (b *usageBatcher) write(it usageItem, ambiguous bool) {
	ctx, cancel := context.WithTimeout(it.ctx, b.timeout)
	err := insertUsageWithRetry(ctx, b.store, it.event, b.log, ambiguous)
	cancel()
	if err != nil {
		b.log.ErrorContext(it.ctx, "write usage event", "error", err.Error(), "request_id", it.event.RequestID)
	}
	b.finish(it)
}

func (b *usageBatcher) finish(it usageItem) {
	defer it.done()
	if it.after != nil {
		ctx, cancel := context.WithTimeout(it.ctx, b.timeout)
		defer cancel()
		it.after(ctx)
	}
}

// close flushes everything queued and stops the writer.
func (b *usageBatcher) close() {
	b.mu.Lock()
	if !b.stopped {
		b.stopped = true
		close(b.stop)
	}
	b.mu.Unlock()
	b.wg.Wait()
}

// StartPerformanceMode records the startup decision and, when active, starts
// the batched usage writer. Call once, before serving.
func (s *Server) StartPerformanceMode(m PerformanceMode) {
	s.Performance = m
	if m.Active {
		s.batcher = newUsageBatcher(s.Store, s.Logger)
	}
}

// StopPerformanceMode flushes and stops the batched writer. Call after Drain.
func (s *Server) StopPerformanceMode() {
	if s.batcher != nil {
		s.batcher.close()
	}
}

// writeUsage persists one usage event and then runs after (quota consumption,
// security violations, captures). Normal mode writes inline on a tracked
// goroutine; performance mode queues it for the batched writer. Either way the
// work is tracked by s.pending, so Drain waits for it.
func (s *Server) writeUsage(parent context.Context, event *store.UsageEvent, logMsg string, after func(context.Context)) {
	s.writeUsageWith(parent, event, logMsg, nil, after)
}

// writeUsageWith is writeUsage with a step before the write: before fills in
// what is written along with the event (its quota counters). It may read the
// database, so it never runs on the request's own goroutine.
func (s *Server) writeUsageWith(parent context.Context, event *store.UsageEvent, logMsg string, before, after func(context.Context)) {
	base := context.WithoutCancel(parent)
	event.WriteQueued = true
	event.PromptBytes = nil // do not keep the request body while the row waits
	s.pending.Add(1)
	prepare := func() {
		if before != nil {
			ctx, cancel := context.WithTimeout(base, usageWriteTimeout)
			defer cancel()
			before(ctx)
		}
	}
	if s.batcher != nil {
		it := usageItem{ctx: base, event: event, after: after, done: s.pending.Done}
		if before == nil {
			s.batcher.enqueue(it)
			return
		}
		go func() {
			prepare()
			s.batcher.enqueue(it)
		}()
		return
	}
	go func() {
		defer s.pending.Done()
		prepare()
		// Connection-class failures (a PostgreSQL switchover) are retried
		// within the same budget; see insertUsageWithRetry.
		ctx, cancel := context.WithTimeout(base, usageWriteTimeout)
		if err := insertUsageWithRetry(ctx, s.Store, event, s.Logger, false); err != nil {
			s.Logger.ErrorContext(ctx, logMsg, "error", err.Error(), "request_id", event.RequestID)
		}
		cancel()
		if after != nil {
			// The follow-up work gets its own budget, as in performance
			// mode, so retries above cannot starve quota accounting.
			afterCtx, cancelAfter := context.WithTimeout(base, usageWriteTimeout)
			defer cancelAfter()
			after(afterCtx)
		}
	}()
}
