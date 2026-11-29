package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reportdelivery"
	"github.com/torvanis/janus/internal/store"
)

// ReportDeliveryWorker sends scheduled report deliveries
// (store.ReportDeliveryRow): it leases the next due delivery, sends it
// through the Sender (which checks the recipient's access at send time),
// and records the outcome. A failed send is retried with backoff
// (store.ReportDeliveryBackoff) until the delivery setting's attempt limit.
// Runs wherever the report worker runs (JANUS_REPORT_WORKERS > 0); the
// lease keeps two replicas from sending the same delivery.
type ReportDeliveryWorker struct {
	Store  *store.Store
	Sender *reportdelivery.Sender
	Logger *slog.Logger
	// Every is the idle poll interval (default 5 s).
	Every time.Duration
	// Lease is how long a claim stays valid (default 2 min); a send is
	// bounded well below it (SMTP 15 s, webhooks 15 s).
	Lease time.Duration
	// Now is the clock (tests).
	Now func() time.Time
}

// NewReportDeliveryWorker returns a worker with default settings.
func NewReportDeliveryWorker(s *store.Store, sender *reportdelivery.Sender, logger *slog.Logger) *ReportDeliveryWorker {
	if logger == nil {
		logger = slog.Default()
	}
	return &ReportDeliveryWorker{Store: s, Sender: sender, Logger: logger}
}

func (w *ReportDeliveryWorker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

// RunOnce sends at most one due delivery.
func (w *ReportDeliveryWorker) RunOnce(ctx context.Context) (bool, error) {
	lease := w.Lease
	if lease <= 0 {
		lease = DefaultReportLease
	}
	d, err := w.Store.ClaimReportDelivery(ctx, w.now(), lease)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sendCtx, cancel := context.WithTimeout(ctx, lease/2)
	res := w.Sender.Deliver(sendCtx, d)
	cancel()
	if res.Err != nil {
		w.Logger.Warn("report delivery failed", "delivery_id", d.ID, "channel", d.Channel, "attempt", d.Attempts, "retry", res.Retry, "error", res.Err.Error())
		return true, w.Store.FailReportDelivery(ctx, d.ID, d.LeaseToken, res.Err.Error(), res.Retry)
	}
	return true, w.Store.CompleteReportDelivery(ctx, d.ID, d.LeaseToken, res.Status, res.Detail)
}

// Start runs the worker until ctx ends.
func (w *ReportDeliveryWorker) Start(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		every := w.Every
		if every <= 0 {
			every = 5 * time.Second
		}
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			worked, err := w.RunOnce(ctx)
			if err != nil && ctx.Err() == nil {
				w.Logger.Error("report delivery worker", "error", err)
			}
			if worked && err == nil {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}
