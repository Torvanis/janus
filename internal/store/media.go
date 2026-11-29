package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Generated media: files Janus keeps for the person (or service token) who
// generated them, and the media jobs Janus runs for engines whose work
// finishes after the create call returns.
//
// The bytes live in the encrypted file store (internal/blobstore, the same
// store Chat uses); media_file only records whose they are, how big, and
// where (storage_ref). media_job is the durable record of a job Janus
// follows up, so a restart resumes it.

var mediaMigration = migration{name: "0092_media_file_and_job", stmt: []string{
	`CREATE TABLE IF NOT EXISTS media_file (
		id TEXT PRIMARY KEY,
		owner_type TEXT NOT NULL,
		owner_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		content_type TEXT NOT NULL DEFAULT '',
		size_bytes BIGINT NOT NULL DEFAULT 0,
		storage_ref TEXT NOT NULL,
		source TEXT NOT NULL DEFAULT '',
		model_name TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_media_file_owner ON media_file(owner_type, owner_id, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_media_file_created ON media_file(created_at)`,
	`CREATE TABLE IF NOT EXISTS media_job (
		id TEXT PRIMARY KEY,
		owner_type TEXT NOT NULL,
		owner_id TEXT NOT NULL,
		kind TEXT NOT NULL,
		adapter TEXT NOT NULL,
		upstream_id TEXT NOT NULL,
		model_id TEXT NOT NULL,
		access_id TEXT NOT NULL DEFAULT '',
		requested_model TEXT NOT NULL DEFAULT '',
		upstream_job_id TEXT NOT NULL,
		status TEXT NOT NULL,
		progress INTEGER NOT NULL DEFAULT 0,
		error_code TEXT NOT NULL DEFAULT '',
		error_message TEXT NOT NULL DEFAULT '',
		measured TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT '',
		object TEXT NOT NULL DEFAULT '',
		file_id TEXT NOT NULL DEFAULT '',
		billed INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		completed_at TEXT NOT NULL DEFAULT '',
		claimed_until TEXT NOT NULL DEFAULT '',
		deleted_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_media_job_open ON media_job(status, claimed_until)`,
	`CREATE INDEX IF NOT EXISTS idx_media_job_owner ON media_job(owner_type, owner_id, created_at)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_media_job_owner`,
	`DROP INDEX IF EXISTS idx_media_job_open`,
	`DROP TABLE IF EXISTS media_job`,
	`DROP INDEX IF EXISTS idx_media_file_created`,
	`DROP INDEX IF EXISTS idx_media_file_owner`,
	`DROP TABLE IF EXISTS media_file`,
}}

// --- settings ----------------------------------------------------------------

// SettingMediaStorage holds MediaStorageSetting as JSON.
const SettingMediaStorage = "media_storage"

// Defaults the owner set for generated media (2026-11-21).
const (
	DefaultMediaRetentionDays = 90
	DefaultMediaOwnerCapBytes = int64(2) << 30 // 2 GiB per person
	DefaultMediaLinkTTLMins   = 60
	// MaxMediaLinkTTLMins bounds how long a signed link may live (7 days).
	MaxMediaLinkTTLMins = 7 * 24 * 60
)

// MediaStorageSetting is the admin's generated-media policy.
type MediaStorageSetting struct {
	// StoreFiles keeps generated media in the file store and answers with
	// Janus links (images that ask for response_format=url, finished
	// video jobs). Off: images stay inline and video content is relayed
	// from the engine.
	StoreFiles bool `json:"store_files"`
	// RetentionDays deletes a file this many days after it was made.
	RetentionDays int `json:"retention_days"`
	// OwnerCapBytes is how much one person (or service token) may keep.
	// A new file that would go over it removes that owner's oldest files
	// first.
	OwnerCapBytes int64 `json:"owner_cap_bytes"`
	// LinkTTLMinutes is how long a signed link works.
	LinkTTLMinutes int `json:"link_ttl_minutes"`
	// VideoJobs lets Janus run self-hosted video jobs itself (bill on
	// completion, keep the result). Off: they are relayed like a cloud
	// provider's.
	VideoJobs bool `json:"video_jobs"`
}

// DefaultMediaStorageSetting is the policy with nothing saved.
func DefaultMediaStorageSetting() MediaStorageSetting {
	return MediaStorageSetting{StoreFiles: true, RetentionDays: DefaultMediaRetentionDays,
		OwnerCapBytes: DefaultMediaOwnerCapBytes, LinkTTLMinutes: DefaultMediaLinkTTLMins, VideoJobs: true}
}

// Normalized fills unset values with the defaults and clamps the link TTL.
func (m MediaStorageSetting) Normalized() MediaStorageSetting {
	if m.RetentionDays <= 0 {
		m.RetentionDays = DefaultMediaRetentionDays
	}
	if m.OwnerCapBytes <= 0 {
		m.OwnerCapBytes = DefaultMediaOwnerCapBytes
	}
	if m.LinkTTLMinutes <= 0 {
		m.LinkTTLMinutes = DefaultMediaLinkTTLMins
	}
	if m.LinkTTLMinutes > MaxMediaLinkTTLMins {
		m.LinkTTLMinutes = MaxMediaLinkTTLMins
	}
	return m
}

// Validate refuses values an admin cannot mean.
func (m MediaStorageSetting) Validate() error {
	switch {
	case m.RetentionDays < 1 || m.RetentionDays > 3650:
		return &ValidationError{Field: "retention_days", Message: "Keep files between 1 and 3650 days"}
	case m.OwnerCapBytes < 1<<20:
		return &ValidationError{Field: "owner_cap_bytes", Message: "The per-person limit must be at least 1 MB"}
	case m.LinkTTLMinutes < 1 || m.LinkTTLMinutes > MaxMediaLinkTTLMins:
		return &ValidationError{Field: "link_ttl_minutes", Message: "Links must last between 1 minute and 7 days"}
	}
	return nil
}

// MediaStorageSetting reads the policy (defaults when nothing is saved).
func (s *Store) MediaStorageSetting(ctx context.Context) (MediaStorageSetting, time.Time, error) {
	raw, updated, err := s.systemSetting(ctx, SettingMediaStorage)
	if errors.Is(err, ErrNotFound) {
		return DefaultMediaStorageSetting(), time.Time{}, nil
	}
	if err != nil {
		return MediaStorageSetting{}, time.Time{}, err
	}
	out := DefaultMediaStorageSetting()
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return MediaStorageSetting{}, time.Time{}, fmt.Errorf("decode media storage setting: %w", err)
	}
	return out.Normalized(), updated, nil
}

// PutMediaStorageSetting saves the policy.
func (s *Store) PutMediaStorageSetting(ctx context.Context, v MediaStorageSetting) error {
	if err := v.Validate(); err != nil {
		return err
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.putSystemSetting(ctx, SettingMediaStorage, string(encoded))
}

// --- files -------------------------------------------------------------------

// Kinds of generated media.
const (
	MediaKindImage = "image"
	MediaKindVideo = "video"
	MediaKindAudio = "audio"
)

// MediaFile is one generated file Janus keeps.
type MediaFile struct {
	ID          string    `json:"id"`
	OwnerType   string    `json:"owner_type"`
	OwnerID     string    `json:"owner_id"`
	Kind        string    `json:"kind"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	StorageRef  string    `json:"-"`
	Source      string    `json:"source"`
	ModelName   string    `json:"model_name"`
	CreatedAt   time.Time `json:"created_at"`
}

const mediaFileColumns = `id, owner_type, owner_id, kind, content_type, size_bytes, storage_ref, source, model_name, created_at`

func scanMediaFile(scan func(...any) error) (*MediaFile, error) {
	var f MediaFile
	var created string
	if err := scan(&f.ID, &f.OwnerType, &f.OwnerID, &f.Kind, &f.ContentType, &f.SizeBytes, &f.StorageRef, &f.Source, &f.ModelName, &created); err != nil {
		return nil, err
	}
	f.CreatedAt = ParseTime(created)
	return &f, nil
}

func (s *Store) listMediaFiles(ctx context.Context, where string, args ...any) ([]*MediaFile, error) {
	rows, err := s.query(ctx, `SELECT `+mediaFileColumns+` FROM media_file `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*MediaFile
	for rows.Next() {
		f, err := scanMediaFile(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// InsertMediaFile records a stored file. CreatedAt defaults to now.
func (s *Store) InsertMediaFile(ctx context.Context, f *MediaFile) error {
	if f.ID == "" || f.OwnerType == "" || f.OwnerID == "" || f.StorageRef == "" {
		return errors.New("media file: id, owner and storage ref are required")
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = nowUTC()
	}
	return s.exec(ctx, `INSERT INTO media_file (`+mediaFileColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		f.ID, f.OwnerType, f.OwnerID, f.Kind, f.ContentType, f.SizeBytes, f.StorageRef, f.Source, f.ModelName, FormatTime(f.CreatedAt))
}

// MediaFileByID reads one file; ErrNotFound when absent.
func (s *Store) MediaFileByID(ctx context.Context, id string) (*MediaFile, error) {
	f, err := scanMediaFile(s.queryRow(ctx, `SELECT `+mediaFileColumns+` FROM media_file WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return f, err
}

// OwnedMediaFile reads a file only when it belongs to the owner.
func (s *Store) OwnedMediaFile(ctx context.Context, ownerType, ownerID, id string) (*MediaFile, error) {
	f, err := s.MediaFileByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if f.OwnerType != ownerType || f.OwnerID != ownerID {
		return nil, ErrNotFound
	}
	return f, nil
}

// MediaFilesForOwner lists an owner's files, newest first.
func (s *Store) MediaFilesForOwner(ctx context.Context, ownerType, ownerID string, limit int) ([]*MediaFile, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	return s.listMediaFiles(ctx, `WHERE owner_type = ? AND owner_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`, ownerType, ownerID, limit)
}

// OldestMediaFilesForOwner lists an owner's files, oldest first (eviction order).
func (s *Store) OldestMediaFilesForOwner(ctx context.Context, ownerType, ownerID string, limit int) ([]*MediaFile, error) {
	return s.listMediaFiles(ctx, `WHERE owner_type = ? AND owner_id = ? ORDER BY created_at, id LIMIT ?`, ownerType, ownerID, limit)
}

// MediaFilesBefore lists files made before t, oldest first (retention).
func (s *Store) MediaFilesBefore(ctx context.Context, t time.Time, limit int) ([]*MediaFile, error) {
	return s.listMediaFiles(ctx, `WHERE created_at < ? ORDER BY created_at LIMIT ?`, FormatTime(t), limit)
}

// MediaFilesOfPurgedUsers lists files whose owner is a deleted person whose
// content has been purged.
func (s *Store) MediaFilesOfPurgedUsers(ctx context.Context, limit int) ([]*MediaFile, error) {
	return s.listMediaFiles(ctx, `WHERE owner_type = ? AND owner_id IN
		(SELECT id FROM app_user WHERE content_purged_at <> '') ORDER BY created_at LIMIT ?`, ObjectOwnerUser, limit)
}

// DeleteMediaFile removes a file row (the caller removes the bytes).
func (s *Store) DeleteMediaFile(ctx context.Context, id string) error {
	return s.exec(ctx, `DELETE FROM media_file WHERE id = ?`, id)
}

// MediaUsage is what one owner keeps.
type MediaUsage struct {
	OwnerType string    `json:"owner_type"`
	OwnerID   string    `json:"owner_id"`
	Files     int64     `json:"files"`
	Bytes     int64     `json:"bytes"`
	Oldest    time.Time `json:"oldest"`
	Newest    time.Time `json:"newest"`
}

// MediaUsageForOwner sums one owner's files.
func (s *Store) MediaUsageForOwner(ctx context.Context, ownerType, ownerID string) (MediaUsage, error) {
	out := MediaUsage{OwnerType: ownerType, OwnerID: ownerID}
	var total sql.NullInt64
	var oldest, newest sql.NullString
	err := s.queryRow(ctx, `SELECT COUNT(*), SUM(size_bytes), MIN(created_at), MAX(created_at) FROM media_file WHERE owner_type = ? AND owner_id = ?`,
		ownerType, ownerID).Scan(&out.Files, &total, &oldest, &newest)
	if err != nil {
		return out, fmt.Errorf("media usage: %w", err)
	}
	out.Bytes = total.Int64
	out.Oldest, out.Newest = ParseTime(oldest.String), ParseTime(newest.String)
	return out, nil
}

// MediaUsageByOwner sums every owner's files, largest first.
func (s *Store) MediaUsageByOwner(ctx context.Context, limit int) ([]MediaUsage, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.query(ctx, `SELECT owner_type, owner_id, COUNT(*), SUM(size_bytes), MIN(created_at), MAX(created_at)
		FROM media_file GROUP BY owner_type, owner_id ORDER BY SUM(size_bytes) DESC, owner_id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []MediaUsage
	for rows.Next() {
		var u MediaUsage
		var total sql.NullInt64
		var oldest, newest sql.NullString
		if err := rows.Scan(&u.OwnerType, &u.OwnerID, &u.Files, &total, &oldest, &newest); err != nil {
			return nil, err
		}
		u.Bytes = total.Int64
		u.Oldest, u.Newest = ParseTime(oldest.String), ParseTime(newest.String)
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- jobs --------------------------------------------------------------------

// Media job states. They follow the OpenAI video object's status values.
const (
	MediaJobQueued     = "queued"
	MediaJobInProgress = "in_progress"
	MediaJobCompleted  = "completed"
	MediaJobFailed     = "failed"
	MediaJobCancelled  = "cancelled"
)

// MediaJobTerminal reports a state the job never leaves.
func MediaJobTerminal(status string) bool {
	return status == MediaJobCompleted || status == MediaJobFailed || status == MediaJobCancelled
}

// MediaJob is one job Janus follows up.
type MediaJob struct {
	ID             string
	OwnerType      string
	OwnerID        string
	Kind           string
	Adapter        string
	UpstreamID     string
	ModelID        string
	AccessID       string
	RequestedModel string
	UpstreamJobID  string
	Status         string
	Progress       int
	ErrorCode      string
	ErrorMessage   string
	// Measured is the usage.UnitUse the job is billed by, as JSON.
	Measured string
	// Detail is who to bill, as JSON.
	Detail string
	// Object is the engine's last job object (OpenAI video shape), as JSON.
	Object      string
	FileID      string
	Billed      bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
	CompletedAt time.Time
	DeletedAt   time.Time
}

const mediaJobColumns = `id, owner_type, owner_id, kind, adapter, upstream_id, model_id, access_id, requested_model, upstream_job_id,
	status, progress, error_code, error_message, measured, detail, object, file_id, billed, created_at, updated_at, completed_at, deleted_at`

func scanMediaJob(scan func(...any) error) (*MediaJob, error) {
	var j MediaJob
	var billed int
	var created, updated, completed, deleted string
	if err := scan(&j.ID, &j.OwnerType, &j.OwnerID, &j.Kind, &j.Adapter, &j.UpstreamID, &j.ModelID, &j.AccessID, &j.RequestedModel, &j.UpstreamJobID,
		&j.Status, &j.Progress, &j.ErrorCode, &j.ErrorMessage, &j.Measured, &j.Detail, &j.Object, &j.FileID, &billed,
		&created, &updated, &completed, &deleted); err != nil {
		return nil, err
	}
	j.Billed = billed == 1
	j.CreatedAt, j.UpdatedAt, j.CompletedAt, j.DeletedAt = ParseTime(created), ParseTime(updated), ParseTime(completed), ParseTime(deleted)
	return &j, nil
}

func (s *Store) listMediaJobs(ctx context.Context, where string, args ...any) ([]*MediaJob, error) {
	rows, err := s.query(ctx, `SELECT `+mediaJobColumns+` FROM media_job `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*MediaJob
	for rows.Next() {
		j, err := scanMediaJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// InsertMediaJob records a new job.
func (s *Store) InsertMediaJob(ctx context.Context, j *MediaJob) error {
	if j.ID == "" || j.OwnerType == "" || j.OwnerID == "" || j.UpstreamJobID == "" || j.Adapter == "" {
		return errors.New("media job: id, owner, adapter and upstream job id are required")
	}
	now := nowUTC()
	if j.CreatedAt.IsZero() {
		j.CreatedAt = now
	}
	j.UpdatedAt = now
	if j.Status == "" {
		j.Status = MediaJobQueued
	}
	return s.exec(ctx, `INSERT INTO media_job (id, owner_type, owner_id, kind, adapter, upstream_id, model_id, access_id, requested_model,
		upstream_job_id, status, progress, measured, detail, object, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.OwnerType, j.OwnerID, j.Kind, j.Adapter, j.UpstreamID, j.ModelID, j.AccessID, j.RequestedModel,
		j.UpstreamJobID, j.Status, j.Progress, j.Measured, j.Detail, j.Object, FormatTime(j.CreatedAt), FormatTime(j.UpdatedAt))
}

// MediaJobByID reads one job (deleted ones included); ErrNotFound when absent.
func (s *Store) MediaJobByID(ctx context.Context, id string) (*MediaJob, error) {
	j, err := scanMediaJob(s.queryRow(ctx, `SELECT `+mediaJobColumns+` FROM media_job WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

// OwnedMediaJob reads a job only when the owner created it and has not
// deleted it.
func (s *Store) OwnedMediaJob(ctx context.Context, ownerType, ownerID, id string) (*MediaJob, error) {
	j, err := s.MediaJobByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.OwnerType != ownerType || j.OwnerID != ownerID || !j.DeletedAt.IsZero() {
		return nil, ErrNotFound
	}
	return j, nil
}

// MediaJobsForOwner lists an owner's live jobs of a kind, newest first.
// modelIDs narrows the list to jobs on those models when non-empty.
func (s *Store) MediaJobsForOwner(ctx context.Context, ownerType, ownerID, kind string, modelIDs []string, limit int) ([]*MediaJob, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	where := `WHERE owner_type = ? AND owner_id = ? AND kind = ? AND deleted_at = ''`
	args := []any{ownerType, ownerID, kind}
	if len(modelIDs) > 0 {
		where += ` AND model_id IN (?` + strings.Repeat(",?", len(modelIDs)-1) + `)`
		for _, id := range modelIDs {
			args = append(args, id)
		}
	}
	args = append(args, limit)
	return s.listMediaJobs(ctx, where+` ORDER BY created_at DESC, id DESC LIMIT ?`, args...)
}

// CountMediaJobsForOwner counts an owner's live jobs of a kind.
func (s *Store) CountMediaJobsForOwner(ctx context.Context, ownerType, ownerID, kind string) (int64, error) {
	var n int64
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM media_job WHERE owner_type = ? AND owner_id = ? AND kind = ? AND deleted_at = ''`,
		ownerType, ownerID, kind).Scan(&n)
	return n, err
}

// ClaimMediaJobs hands out unfinished jobs nobody is following, holding each
// for hold so another replica does not poll the same job at the same time.
// A job claimed by a process that died is handed out again once its hold
// passes: that is how a restart resumes.
func (s *Store) ClaimMediaJobs(ctx context.Context, limit int, hold time.Duration) ([]*MediaJob, error) {
	now := nowUTC()
	candidates, err := s.listMediaJobs(ctx, `WHERE status IN (?, ?) AND deleted_at = '' AND claimed_until < ? ORDER BY claimed_until, created_at LIMIT ?`,
		MediaJobQueued, MediaJobInProgress, FormatTime(now), limit)
	if err != nil {
		return nil, err
	}
	var claimed []*MediaJob
	for _, j := range candidates {
		n, err := s.execCount(ctx, `UPDATE media_job SET claimed_until = ? WHERE id = ? AND status IN (?, ?) AND claimed_until < ?`,
			FormatTime(now.Add(hold)), j.ID, MediaJobQueued, MediaJobInProgress, FormatTime(now))
		if err != nil {
			return nil, err
		}
		if n == 1 {
			claimed = append(claimed, j)
		}
	}
	return claimed, nil
}

// ClaimMediaJob claims one unfinished job for hold (a caller's poll
// following it up at once). It reports whether this call got it.
func (s *Store) ClaimMediaJob(ctx context.Context, id string, hold time.Duration) (bool, error) {
	now := nowUTC()
	n, err := s.execCount(ctx, `UPDATE media_job SET claimed_until = ? WHERE id = ? AND status IN (?, ?) AND deleted_at = '' AND claimed_until < ?`,
		FormatTime(now.Add(hold)), id, MediaJobQueued, MediaJobInProgress, FormatTime(now))
	return n == 1, err
}

// ReleaseMediaJob lets the next round pick the job up again.
func (s *Store) ReleaseMediaJob(ctx context.Context, id string) error {
	return s.exec(ctx, `UPDATE media_job SET claimed_until = '' WHERE id = ?`, id)
}

// UpdateMediaJobProgress records how an unfinished job is going.
func (s *Store) UpdateMediaJobProgress(ctx context.Context, id, status string, progress int, object string) error {
	if MediaJobTerminal(status) {
		return errors.New("media job: use FinishMediaJob for a final state")
	}
	return s.exec(ctx, `UPDATE media_job SET status = ?, progress = ?, object = CASE WHEN ? = '' THEN object ELSE ? END, updated_at = ?
		WHERE id = ? AND status IN (?, ?)`, status, progress, object, object, FormatTime(nowUTC()), id, MediaJobQueued, MediaJobInProgress)
}

// MediaJobOutcome is how a job ended.
type MediaJobOutcome struct {
	Status       string
	ErrorCode    string
	ErrorMessage string
	Object       string
	FileID       string
	// Measured replaces the billed measurement (the engine's final length).
	Measured string
	// Bill marks the job billed in the same update.
	Bill bool
}

// FinishMediaJob moves an unfinished job to its final state. Only one caller
// wins (false for every other), so a job is billed at most once even when
// two replicas finish it together.
func (s *Store) FinishMediaJob(ctx context.Context, id string, o MediaJobOutcome) (bool, error) {
	if !MediaJobTerminal(o.Status) {
		return false, errors.New("media job: not a final state")
	}
	now := FormatTime(nowUTC())
	billed := 0
	if o.Bill {
		billed = 1
	}
	n, err := s.execCount(ctx, `UPDATE media_job SET status = ?, progress = CASE WHEN ? = 'completed' THEN 100 ELSE progress END,
		error_code = ?, error_message = ?, object = CASE WHEN ? = '' THEN object ELSE ? END, file_id = ?,
		measured = CASE WHEN ? = '' THEN measured ELSE ? END, billed = ?, completed_at = ?, updated_at = ?, claimed_until = ''
		WHERE id = ? AND status IN (?, ?)`,
		o.Status, o.Status, o.ErrorCode, o.ErrorMessage, o.Object, o.Object, o.FileID, o.Measured, o.Measured, billed, now, now,
		id, MediaJobQueued, MediaJobInProgress)
	if err == nil && n == 1 && o.Status != MediaJobCompleted {
		// A job that failed or was cancelled made nothing and is not
		// billed: what it held of the media quotas is given back. A
		// completed job's holds are released once its usage is written.
		if rerr := s.ReleaseQuotaHolds(ctx, id); rerr != nil {
			return true, fmt.Errorf("release media quota holds: %w", rerr)
		}
	}
	return n == 1, err
}

// MarkMediaJobDeleted hides a job from its owner (the row stays for audit
// until retention removes it).
func (s *Store) MarkMediaJobDeleted(ctx context.Context, id string) error {
	return s.exec(ctx, `UPDATE media_job SET deleted_at = ?, updated_at = ? WHERE id = ? AND deleted_at = ''`,
		FormatTime(nowUTC()), FormatTime(nowUTC()), id)
}

// PurgeMediaJobsBefore removes finished jobs created before t.
func (s *Store) PurgeMediaJobsBefore(ctx context.Context, t time.Time) (int64, error) {
	return s.execCount(ctx, `DELETE FROM media_job WHERE created_at < ? AND status IN (?, ?, ?)`,
		FormatTime(t), MediaJobCompleted, MediaJobFailed, MediaJobCancelled)
}
