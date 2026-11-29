package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/blobstore"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// ReportExportWorker generates saved report exports (store.ReportExport):
// it claims a queued export under a lease, streams the run's result into a
// temporary file (CSV row by row, XLSX sheet by sheet, JSON, or the PDF
// layout) while hashing it, stores the file as an encrypted file-storage
// object (database or S3, the deployment's blobstore.Manager) and records
// size, SHA-256 and storage key. It also deletes the objects of expired
// exports. Runs wherever the report worker runs (JANUS_REPORT_WORKERS > 0).
type ReportExportWorker struct {
	Store     *store.Store
	Blobs     *blobstore.Manager
	LocalOnly bool
	Logger    *slog.Logger
	// Every is the idle poll interval (default 2 s).
	Every time.Duration
	// Lease is how long a claim stays valid without a heartbeat (default 2 min).
	Lease time.Duration
	// PurgeEvery bounds how often expired objects are deleted (default 1 min).
	PurgeEvery time.Duration
	// TempDir holds files while they are generated ("" = os.TempDir()).
	TempDir string

	mu        sync.Mutex
	lastPurge time.Time
}

// NewReportExportWorker returns a worker with default settings.
func NewReportExportWorker(s *store.Store, blobs *blobstore.Manager, localOnly bool, logger *slog.Logger) *ReportExportWorker {
	if logger == nil {
		logger = slog.Default()
	}
	return &ReportExportWorker{Store: s, Blobs: blobs, LocalOnly: localOnly, Logger: logger}
}

func (w *ReportExportWorker) lease() time.Duration {
	if w.Lease > 0 {
		return w.Lease
	}
	return DefaultReportLease
}

// RunOnce deletes due expired objects and generates at most one export.
func (w *ReportExportWorker) RunOnce(ctx context.Context) (bool, error) {
	if now := time.Now(); w.purgeDue(now) {
		if err := w.Purge(ctx); err != nil {
			w.Logger.Warn("report export purge", "error", err)
		}
	}
	e, err := w.Store.ClaimReportExport(ctx, w.lease())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if e.Status != store.ReportExportRunning {
		return true, nil // attempts exhausted: the claim failed it
	}
	return true, w.generate(ctx, e)
}

func (w *ReportExportWorker) purgeDue(now time.Time) bool {
	every := w.PurgeEvery
	if every <= 0 {
		every = DefaultReportExpireEvery
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.lastPurge.IsZero() && now.Sub(w.lastPurge) < every {
		return false
	}
	w.lastPurge = now
	return true
}

// Purge marks exports past their expiry and deletes the stored objects of
// expired exports.
func (w *ReportExportWorker) Purge(ctx context.Context) error {
	if err := w.Store.ExpireReportExports(ctx, time.Now().UTC()); err != nil {
		return err
	}
	list, err := w.Store.ReportExportsToPurge(ctx, 200)
	if err != nil {
		return err
	}
	for _, e := range list {
		if err := w.deleteObject(ctx, e.StorageKey); err != nil {
			w.Logger.Warn("report export object not deleted; retrying later", "export_id", e.ID, "error", err)
			continue
		}
		if err := w.Store.ClearReportExportStorage(ctx, e.ID); err != nil {
			return err
		}
	}
	return nil
}

func (w *ReportExportWorker) deleteObject(ctx context.Context, ref string) error {
	kind, key, ok := blobstore.ParseRef(ref)
	if !ok || w.Blobs == nil {
		return nil
	}
	st, err := w.Blobs.For(ctx, kind)
	if err != nil {
		return err
	}
	if err := st.Delete(ctx, key); err != nil && !errors.Is(err, blobstore.ErrNotFound) {
		return err
	}
	return nil
}

// Export failure messages (shown to the user).
const (
	reportExportGone     = "The report result is no longer available (it expired or was removed). Run the report again."
	reportExportTooLarge = "The export is larger than the file storage limit (JANUS_STORAGE_MAX_OBJECT_BYTES). Narrow the report (filters, a shorter period or top_n) or ask an administrator to raise the limit."
	reportExportFailed   = "The export could not be generated. Try again; if it keeps failing, contact an administrator."
	reportExportStorage  = "The export could not be stored. Check the file storage settings, then try again."
)

func (w *ReportExportWorker) generate(ctx context.Context, e *store.ReportExport) error {
	lease := w.lease()
	genCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(lease / 4)
		defer t.Stop()
		for {
			select {
			case <-genCtx.Done():
				return
			case <-t.C:
				if err := w.Store.HeartbeatReportExport(genCtx, e.ID, e.LeaseToken, lease); errors.Is(err, store.ErrReportConflict) {
					cancel()
					return
				}
			}
		}
	}()
	stop := func() { cancel(); <-done }
	fail := func(msg string, cause error) error {
		stop()
		if cause != nil {
			w.Logger.Error("report export failed", "export_id", e.ID, "run_id", e.RunID, "format", e.Format, "error", cause)
		}
		fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer fcancel()
		if err := w.Store.FailReportExport(fctx, e.ID, e.LeaseToken, msg); err != nil && !errors.Is(err, store.ErrReportConflict) {
			return err
		}
		return nil
	}
	run, err := w.Store.ReportRunByID(genCtx, e.RunID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (run.Status != "complete" || run.Result == nil)) {
		return fail(reportExportGone, nil)
	}
	if err != nil {
		return fail(reportExportFailed, err)
	}
	summary := *run.Result
	rows := reporting.RowSource(func(table string, fn func(reporting.Row) error) error {
		return w.Store.ReportRunTableRows(genCtx, run, table, fn)
	})
	if w.LocalOnly {
		// Cost redaction works on whole results; local-only installs are
		// small, so read every row once.
		full, err := w.Store.ReportRunFullResult(genCtx, run)
		if err != nil {
			return fail(reportExportGone, err)
		}
		summary = reporting.RedactCosts(*full)
		rows = reporting.InlineRows(summary)
	}
	f, err := os.CreateTemp(w.TempDir, "janus-report-export-*")
	if err != nil {
		return fail(reportExportFailed, err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := sha256.New()
	if err := reporting.ExportArtifact(io.MultiWriter(f, h), summary, rows, e.Format); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fail(reportExportGone, err)
		}
		return fail(reportExportFailed, err)
	}
	info, err := f.Stat()
	if err != nil {
		return fail(reportExportFailed, err)
	}
	if w.Blobs == nil {
		return fail(reportExportStorage, errors.New("no file storage configured"))
	}
	if max := w.Blobs.MaxObjectBytes(); max > 0 && info.Size() > max {
		return fail(reportExportTooLarge, nil)
	}
	data, err := os.ReadFile(f.Name())
	if err != nil {
		return fail(reportExportFailed, err)
	}
	st, err := w.Blobs.Active(genCtx)
	if err != nil {
		return fail(reportExportStorage, err)
	}
	key := "reports/exports/" + e.RunID + "/" + e.ID + reporting.Extension(e.Format)
	if err := st.Put(genCtx, key, data, reporting.ContentType(e.Format)); err != nil {
		if errors.Is(err, blobstore.ErrTooLarge) {
			return fail(reportExportTooLarge, nil)
		}
		return fail(reportExportStorage, err)
	}
	ref := blobstore.Ref(st.Kind(), key)
	stop()
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer ccancel()
	err = w.Store.CompleteReportExport(cctx, e.ID, e.LeaseToken, info.Size(), hex.EncodeToString(h.Sum(nil)), ref, reporting.DownloadName(summary, e.Format))
	if err != nil {
		// Lost the claim (expired or taken over): do not leave the object.
		_ = w.deleteObject(cctx, ref)
		if errors.Is(err, store.ErrReportConflict) {
			return nil
		}
		return err
	}
	return nil
}

// Start runs one export loop.
func (w *ReportExportWorker) Start(ctx context.Context, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		every := w.Every
		if every <= 0 {
			every = 2 * time.Second
		}
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			worked, err := w.RunOnce(ctx)
			if err != nil && ctx.Err() == nil {
				w.Logger.Error("report export worker", "error", err)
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
