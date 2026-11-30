package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// usageInserter is the slice of *store.Store the usage writers need; tests
// substitute a fake that fails the way a database failover does.
type usageInserter interface {
	InsertUsageEvent(ctx context.Context, e *store.UsageEvent) error
	InsertUsageEventIfAbsent(ctx context.Context, e *store.UsageEvent) (bool, error)
}

// usageRetryBackoff is the wait before each retry of a usage write that failed
// on a lost connection; the last entry repeats. A PostgreSQL switchover
// (CloudNativePG, Patroni) typically leaves the service without a writable
// primary for a few seconds, which this rides out well inside the
// usageWriteTimeout budget. A variable only so tests can shorten it.
var usageRetryBackoff = []time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
}

func usageRetryWait(retry int) time.Duration {
	if retry >= len(usageRetryBackoff) {
		return usageRetryBackoff[len(usageRetryBackoff)-1]
	}
	return usageRetryBackoff[retry]
}

// insertUsageWithRetry writes one usage event, retrying with short backoff
// while the error is connection- or failover-class
// (store.IsTransientWriteError) and the context still has time for another
// attempt. Constraint and data errors are returned at once: retrying cannot
// fix them.
//
// No double counting: the event's ID is fixed before the first attempt and
// every retry uses InsertUsageEventIfAbsent, so a first attempt whose COMMIT
// reached the database before the connection dropped is recognised instead
// of written again. ambiguous says an earlier write of this event (a failed
// performance-mode batch) may already have committed, so even the first
// attempt here must be the idempotent form.
func insertUsageWithRetry(ctx context.Context, st usageInserter, e *store.UsageEvent, log *slog.Logger, ambiguous bool) error {
	if e.ID == "" {
		e.ID = store.NewID()
	}
	idempotent := ambiguous
	for attempt := 1; ; attempt++ {
		var err error
		existed := false
		if idempotent {
			var inserted bool
			inserted, err = st.InsertUsageEventIfAbsent(ctx, e)
			existed = err == nil && !inserted
		} else {
			err = st.InsertUsageEvent(ctx, e)
		}
		if err == nil {
			if attempt > 1 && log != nil {
				log.InfoContext(ctx, "usage event written after retry",
					"request_id", e.RequestID, "attempts", attempt, "already_recorded", existed)
			}
			return nil
		}
		// Whether to give up is decided by this write's own budget, never
		// by the error chain: pgx reports its connect timeout as a
		// ConnectError wrapping context.DeadlineExceeded, which looks like
		// a spent budget but is only the database not answering yet.
		if ctx.Err() != nil {
			return fmt.Errorf("gave up after %d attempts (write budget spent): %w", attempt, err)
		}
		if !store.IsTransientWriteError(err) {
			if attempt > 1 {
				return fmt.Errorf("after %d attempts: %w", attempt, err)
			}
			return err
		}
		// From here on the previous attempt may have committed.
		idempotent = true
		wait := usageRetryWait(attempt - 1)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
			return fmt.Errorf("gave up after %d attempts (write budget spent): %w", attempt, err)
		}
		if log != nil {
			log.WarnContext(ctx, "usage write hit a database connection error; retrying",
				"request_id", e.RequestID, "attempt", attempt, "retry_in_ms", wait.Milliseconds(), "error", err.Error())
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("gave up after %d attempts: %w", attempt, err)
		case <-timer.C:
		}
	}
}
