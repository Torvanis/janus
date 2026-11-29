package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Saved report exports (0099): an export is generated once, asynchronously,
// by the report export worker (internal/jobs/report_exports.go), stored as
// an encrypted file-storage object (database or S3, blobstore.Manager) and
// downloaded as many times as needed until it expires.
//
// Lifecycle: queued -> running -> complete | failed; complete and failed
// exports become expired at expires_at (the run's own retention bounds it).
// The worker deletes an expired or failed export's object and clears
// storage_key; the row stays for the audit trail until the run is deleted.

// Export statuses.
const (
	ReportExportQueued   = "queued"
	ReportExportRunning  = "running"
	ReportExportComplete = "complete"
	ReportExportFailed   = "failed"
	ReportExportExpired  = "expired"
)

// ReportExportTTL is how long a saved export is kept (JANUS_REPORT_EXPORT_TTL,
// default 30 days). An export never outlives its run's result.
var ReportExportTTL = 30 * 24 * time.Hour

// reportExportMaxAttempts bounds claims of one export (crashed workers).
const reportExportMaxAttempts = 3

// ErrReportExportFormat is an unknown export format.
var ErrReportExportFormat = errors.New("unsupported report export format")

// ReportExport is one saved export artifact of a run.
type ReportExport struct {
	ID          string     `json:"id"`
	RunID       string     `json:"run_id"`
	OwnerUserID string     `json:"owner_user_id"`
	Format      string     `json:"format"`
	Status      string     `json:"status"`
	Size        int64      `json:"size"`
	SHA256      string     `json:"sha256"`
	FileName    string     `json:"file_name"`
	CreatedBy   string     `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	Error       string     `json:"error"`
	Attempts    int        `json:"attempts"`
	// StorageKey is the blobstore reference (kind:key); never sent to clients.
	StorageKey string `json:"-"`
	LeaseToken string `json:"-"`
}

const reportExportColumns = `id,run_id,owner_user_id,format,status,size,sha256,storage_key,file_name,created_by,created_at,started_at,completed_at,expires_at,error,attempts,lease_token`

func scanReportExport(scan func(...any) error) (*ReportExport, error) {
	e := new(ReportExport)
	var c, st, co, ex string
	if err := scan(&e.ID, &e.RunID, &e.OwnerUserID, &e.Format, &e.Status, &e.Size, &e.SHA256, &e.StorageKey, &e.FileName, &e.CreatedBy, &c, &st, &co, &ex, &e.Error, &e.Attempts, &e.LeaseToken); err != nil {
		return nil, reportError(err)
	}
	e.CreatedAt = ParseTime(c)
	e.StartedAt = optionalTime(st)
	e.CompletedAt = optionalTime(co)
	e.ExpiresAt = ParseTime(ex)
	if !e.ExpiresAt.After(time.Now()) && e.Status != ReportExportExpired {
		// Retention applies at read time, before the expiry pass runs.
		e.Status = ReportExportExpired
	}
	return e, nil
}

// CreateReportExport queues an export of a completed run, or returns the
// existing live (queued, running or complete, unexpired) export of the same
// run and format: an artifact is generated once. created reports whether a
// new export was queued.
func (s *Store) CreateReportExport(ctx context.Context, run *ReportRun, format, createdBy string) (out *ReportExport, created bool, err error) {
	if run == nil || run.Status != "complete" || run.Result == nil {
		return nil, false, ErrReportConflict
	}
	now := time.Now().UTC()
	expires := now.Add(ReportExportTTL)
	if run.ExpiresAt.Before(expires) {
		expires = run.ExpiresAt
	}
	if !expires.After(now) {
		return nil, false, ErrReportConflict
	}
	err = s.modelTx(ctx, func(tx *Store) error {
		if err := tx.lockReportOwner(ctx, run.OwnerUserID); err != nil {
			return err
		}
		existing, err := scanReportExport(tx.queryRow(ctx, `SELECT `+reportExportColumns+` FROM report_export WHERE run_id=? AND format=? AND status IN ('queued','running','complete') AND expires_at>? ORDER BY created_at DESC LIMIT 1`, run.ID, format, FormatTime(now)).Scan)
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		e := &ReportExport{ID: NewID(), RunID: run.ID, OwnerUserID: run.OwnerUserID, Format: format, Status: ReportExportQueued, CreatedBy: createdBy, CreatedAt: now, ExpiresAt: expires}
		if err := tx.exec(ctx, `INSERT INTO report_export(id,run_id,owner_user_id,format,status,created_by,created_at,expires_at) VALUES (?,?,?,?,?,?,?,?)`, e.ID, e.RunID, e.OwnerUserID, e.Format, e.Status, e.CreatedBy, FormatTime(e.CreatedAt), FormatTime(e.ExpiresAt)); err != nil {
			return err
		}
		out, created = e, true
		return nil
	})
	return out, created, reportError(err)
}

// ReportExportByID returns one export.
func (s *Store) ReportExportByID(ctx context.Context, id string) (*ReportExport, error) {
	return scanReportExport(s.queryRow(ctx, `SELECT `+reportExportColumns+` FROM report_export WHERE id=?`, id).Scan)
}

// ListReportExports returns a run's exports, newest first.
func (s *Store) ListReportExports(ctx context.Context, runID string) ([]ReportExport, error) {
	rows, err := s.query(ctx, `SELECT `+reportExportColumns+` FROM report_export WHERE run_id=? ORDER BY created_at DESC,id DESC`, runID)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportExport{}
	for rows.Next() {
		e, err := scanReportExport(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, reportError(rows.Err())
}

// ClaimReportExport leases the oldest queued export (or one whose worker's
// lease lapsed). ErrNotFound means nothing is waiting.
func (s *Store) ClaimReportExport(ctx context.Context, lease time.Duration) (*ReportExport, error) {
	var out *ReportExport
	err := s.modelTx(ctx, func(tx *Store) error {
		now := time.Now().UTC()
		var id string
		err := tx.queryRow(ctx, `SELECT id FROM report_export WHERE (status='queued' OR (status='running' AND lease_until<?)) AND expires_at>? ORDER BY created_at,id LIMIT 1`+tx.skipLocked("report_export"), FormatTime(now), FormatTime(now)).Scan(&id)
		if err != nil {
			return err
		}
		token := NewID()
		if err := tx.exec(ctx, `UPDATE report_export SET status=CASE WHEN attempts>=? THEN 'failed' ELSE 'running' END,error=CASE WHEN attempts>=? THEN 'Export generation stopped repeatedly; create the export again.' ELSE error END,lease_token=?,lease_until=?,started_at=?,attempts=attempts+1 WHERE id=?`,
			reportExportMaxAttempts, reportExportMaxAttempts, token, FormatTime(now.Add(lease)), FormatTime(now), id); err != nil {
			return err
		}
		e, err := scanReportExport(tx.queryRow(ctx, `SELECT `+reportExportColumns+` FROM report_export WHERE id=?`, id).Scan)
		if err != nil {
			return err
		}
		out = e
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, reportError(err)
	}
	return out, nil
}

// HeartbeatReportExport extends a claimed export's lease.
func (s *Store) HeartbeatReportExport(ctx context.Context, id, token string, lease time.Duration) error {
	return s.fenceReportExport(ctx, id, token, `lease_until=?`, FormatTime(time.Now().UTC().Add(lease)))
}

// CompleteReportExport records a stored artifact.
func (s *Store) CompleteReportExport(ctx context.Context, id, token string, size int64, sha, storageKey, fileName string) error {
	return s.fenceReportExport(ctx, id, token, `status='complete',size=?,sha256=?,storage_key=?,file_name=?,completed_at=?,error='',lease_token='',lease_until=''`,
		size, sha, storageKey, fileName, FormatTime(time.Now().UTC()))
}

// FailReportExport records a plain-language failure.
func (s *Store) FailReportExport(ctx context.Context, id, token, message string) error {
	return s.fenceReportExport(ctx, id, token, `status='failed',error=?,completed_at=?,lease_token='',lease_until=''`, message, FormatTime(time.Now().UTC()))
}

func (s *Store) fenceReportExport(ctx context.Context, id, token, set string, args ...any) error {
	if token == "" {
		return ErrReportConflict
	}
	var got string
	err := s.queryRow(ctx, `UPDATE report_export SET `+set+` WHERE id=? AND status='running' AND lease_token=? RETURNING id`, append(args, id, token)...).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrReportConflict
	}
	return reportError(err)
}

// ExpireReportExports marks exports past expires_at expired. Their objects
// are deleted by the export worker (ReportExportsToPurge).
func (s *Store) ExpireReportExports(ctx context.Context, now time.Time) error {
	return reportError(s.exec(ctx, `UPDATE report_export SET status='expired',lease_token='',lease_until='' WHERE expires_at<=? AND status<>'expired'`, FormatTime(now)))
}

// ReportExportsToPurge lists expired or failed exports that still hold a
// stored object.
func (s *Store) ReportExportsToPurge(ctx context.Context, limit int) ([]ReportExport, error) {
	rows, err := s.query(ctx, `SELECT `+reportExportColumns+` FROM report_export WHERE status IN ('expired','failed') AND storage_key<>'' ORDER BY expires_at LIMIT ?`, limit)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportExport{}
	for rows.Next() {
		e, err := scanReportExport(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, reportError(rows.Err())
}

// ClearReportExportStorage forgets a deleted export object.
func (s *Store) ClearReportExportStorage(ctx context.Context, id string) error {
	return reportError(s.exec(ctx, `UPDATE report_export SET storage_key='' WHERE id=?`, id))
}
