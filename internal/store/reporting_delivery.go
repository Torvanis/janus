package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Scheduled report delivery and run sharing (0101).
//
// A schedule carries a delivery plan (ReportScheduleDelivery): the people,
// teams and groups to tell, and the channels (in-app, email, approved
// webhook destinations). When a scheduled run completes, the plan is
// expanded in the same transaction that publishes the result into one
// report_delivery row per person and channel, plus one per webhook
// destination. Teams and groups are expanded to their current members at
// that moment. The delivery worker (jobs.ReportDeliveryWorker) sends each
// row and checks, at send time, that the person's own access still covers
// the run's data; a person whose access is narrower gets a notice instead of
// the data (status no_access). Failed sends are retried with backoff; when a
// run's deliveries all fail, or the run itself fails, the schedule counts a
// failed run, and after PauseAfterFailures in a row it is paused with a
// visible reason until its owner resumes it.
var reportDeliveryMigration = migration{name: "0101_report_delivery_sharing", stmt: []string{
	`ALTER TABLE report_schedule ADD COLUMN delivery_json TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_schedule ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE report_schedule ADD COLUMN paused_at TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE report_schedule ADD COLUMN paused_reason TEXT NOT NULL DEFAULT ''`,
	// '' (nothing to deliver), pending, sent, partial or failed.
	`ALTER TABLE report_run ADD COLUMN delivery_status TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE IF NOT EXISTS report_delivery (
		id TEXT PRIMARY KEY,
		schedule_id TEXT NOT NULL,
		run_id TEXT NOT NULL,
		channel TEXT NOT NULL,
		recipient_type TEXT NOT NULL,
		recipient_id TEXT NOT NULL,
		recipient_label TEXT NOT NULL DEFAULT '',
		email_format TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		next_attempt_at TEXT NOT NULL,
		lease_token TEXT NOT NULL DEFAULT '',
		lease_until TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT '',
		sent_at TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_report_delivery_due ON report_delivery(status,next_attempt_at)`,
	`CREATE INDEX IF NOT EXISTS idx_report_delivery_run ON report_delivery(run_id)`,
	`CREATE INDEX IF NOT EXISTS idx_report_delivery_schedule ON report_delivery(schedule_id,created_at)`,
	`CREATE TABLE IF NOT EXISTS report_webhook_destination (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		kind TEXT NOT NULL,
		url_enc TEXT NOT NULL,
		url_hint TEXT NOT NULL DEFAULT '',
		created_by TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		last_test_at TEXT NOT NULL DEFAULT '',
		last_test_error TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS report_share (
		id TEXT PRIMARY KEY,
		run_id TEXT NOT NULL,
		created_by TEXT NOT NULL,
		target_type TEXT NOT NULL,
		target_id TEXT NOT NULL DEFAULT '',
		snapshot INTEGER NOT NULL DEFAULT 0,
		expires_at TEXT NOT NULL,
		created_at TEXT NOT NULL,
		revoked_at TEXT NOT NULL DEFAULT '',
		revoked_by TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_report_share_run ON report_share(run_id)`,
	`CREATE INDEX IF NOT EXISTS idx_report_share_target ON report_share(target_type,target_id)`,
}, down: []string{
	`DROP TABLE IF EXISTS report_share`,
	`DROP TABLE IF EXISTS report_webhook_destination`,
	`DROP TABLE IF EXISTS report_delivery`,
}}

// --- settings ------------------------------------------------------------------

// SettingReportDelivery stores ReportDeliverySettings.
const SettingReportDelivery = "report_delivery"

// ReportDeliverySettings are the administrator's delivery and sharing limits.
type ReportDeliverySettings struct {
	// PauseAfterFailures pauses a schedule after this many failed runs in a
	// row (a run fails, or none of its deliveries could be sent).
	PauseAfterFailures int `json:"pause_after_failures"`
	// MaxAttempts bounds the sends of one delivery (first try included).
	MaxAttempts int `json:"max_attempts"`
	// AttachmentMaxMB: larger files are linked instead of attached.
	AttachmentMaxMB int `json:"attachment_max_mb"`
	// ShareDefaultDays and ShareMaxDays bound share link expiry.
	ShareDefaultDays int `json:"share_default_days"`
	ShareMaxDays     int `json:"share_max_days"`
	// WebhookAllowPrivate lets webhook destinations on private networks
	// (RFC 1918, carrier-grade NAT, IPv6 unique-local) be used. This host
	// itself, link-local and cloud metadata addresses are always refused.
	WebhookAllowPrivate bool `json:"webhook_allow_private"`
}

// Delivery defaults and bounds.
const (
	DefaultReportPauseAfterFailures = 3
	DefaultReportDeliveryAttempts   = 5
	DefaultReportAttachmentMaxMB    = 10
	MaxReportAttachmentMB           = 25
	DefaultReportShareDays          = 7
	DefaultReportShareMaxDays       = 30
	maxReportShareDays              = 365
)

// DefaultReportDeliverySettings is in force until an admin changes it.
func DefaultReportDeliverySettings() ReportDeliverySettings {
	return ReportDeliverySettings{PauseAfterFailures: DefaultReportPauseAfterFailures, MaxAttempts: DefaultReportDeliveryAttempts,
		AttachmentMaxMB: DefaultReportAttachmentMaxMB, ShareDefaultDays: DefaultReportShareDays, ShareMaxDays: DefaultReportShareMaxDays}
}

func (v ReportDeliverySettings) withDefaults() ReportDeliverySettings {
	d := DefaultReportDeliverySettings()
	if v.PauseAfterFailures <= 0 {
		v.PauseAfterFailures = d.PauseAfterFailures
	}
	if v.MaxAttempts <= 0 {
		v.MaxAttempts = d.MaxAttempts
	}
	if v.AttachmentMaxMB <= 0 {
		v.AttachmentMaxMB = d.AttachmentMaxMB
	}
	if v.ShareMaxDays <= 0 {
		v.ShareMaxDays = d.ShareMaxDays
	}
	if v.ShareDefaultDays <= 0 {
		v.ShareDefaultDays = d.ShareDefaultDays
	}
	if v.ShareDefaultDays > v.ShareMaxDays {
		v.ShareDefaultDays = v.ShareMaxDays
	}
	return v
}

// Validate checks an admin's change. Messages have no trailing period.
func (v ReportDeliverySettings) Validate() error {
	switch {
	case v.PauseAfterFailures < 1 || v.PauseAfterFailures > 20:
		return &ValidationError{Message: "Pause a schedule after 1 to 20 failed runs in a row"}
	case v.MaxAttempts < 1 || v.MaxAttempts > 10:
		return &ValidationError{Message: "Try each delivery 1 to 10 times"}
	case v.AttachmentMaxMB < 1 || v.AttachmentMaxMB > MaxReportAttachmentMB:
		return &ValidationError{Message: fmt.Sprintf("Attach files of 1 to %d MB", MaxReportAttachmentMB)}
	case v.ShareMaxDays < 1 || v.ShareMaxDays > maxReportShareDays:
		return &ValidationError{Message: fmt.Sprintf("Shares can last at most 1 to %d days", maxReportShareDays)}
	case v.ShareDefaultDays < 1 || v.ShareDefaultDays > v.ShareMaxDays:
		return &ValidationError{Message: "The default share length must be between 1 day and the longest allowed"}
	}
	return nil
}

// ReportDelivery returns the stored settings with defaults filled in.
func (s *Store) ReportDelivery(ctx context.Context) (ReportDeliverySettings, error) {
	var v ReportDeliverySettings
	if _, err := s.readJSONSetting(ctx, SettingReportDelivery, &v); err != nil {
		return DefaultReportDeliverySettings(), err
	}
	return v.withDefaults(), nil
}

// SetReportDelivery validates and stores the settings.
func (s *Store) SetReportDelivery(ctx context.Context, v ReportDeliverySettings) error {
	if err := v.Validate(); err != nil {
		return err
	}
	return s.writeJSONSetting(ctx, SettingReportDelivery, v)
}

// ReportDeliveryLimits returns the settings, or the defaults when they
// cannot be read (senders must keep working).
func (s *Store) ReportDeliveryLimits(ctx context.Context) ReportDeliverySettings {
	return s.reportDeliveryOrDefault(ctx)
}

func (s *Store) reportDeliveryOrDefault(ctx context.Context) ReportDeliverySettings {
	v, err := s.ReportDelivery(ctx)
	if err != nil {
		return DefaultReportDeliverySettings()
	}
	return v
}

// --- schedule delivery plan -------------------------------------------------------

// Delivery channels and statuses.
const (
	ReportChannelInApp   = "in_app"
	ReportChannelEmail   = "email"
	ReportChannelWebhook = "webhook"

	ReportDeliveryPending  = "pending"
	ReportDeliverySending  = "sending"
	ReportDeliverySent     = "sent"
	ReportDeliveryNoAccess = "no_access"
	ReportDeliveryFailed   = "failed"
)

// Email formats: a link only, or a link plus an attached file.
var reportEmailFormats = []string{"link", "pdf", "xlsx", "csv"}

// ReportRecipient is one person, team or group a schedule tells.
type ReportRecipient struct {
	Type string `json:"type"` // user, team or group
	ID   string `json:"id"`
	// Name is filled in on read (the current name), never trusted on write.
	Name string `json:"name,omitempty"`
}

// ReportScheduleDelivery is a schedule's delivery plan. The zero value is
// the behavior before 0101: the owner's in-app notice only.
type ReportScheduleDelivery struct {
	Recipients []ReportRecipient `json:"recipients"`
	// InApp tells each recipient person in the app (the owner always gets
	// the run's own notice).
	InApp bool `json:"in_app"`
	// Email sends each recipient person an email with a link, plus the file
	// in EmailFormat when it is not "link" and fits the attachment limit.
	Email       bool   `json:"email"`
	EmailFormat string `json:"email_format"`
	// Webhooks are approved destination IDs (Slack, Teams or JSON).
	Webhooks []string `json:"webhooks"`
}

// maxReportRecipients bounds the entries in one plan (teams and groups
// count once each, however many people they hold).
const maxReportRecipients = 50

// normalize fills defaults and drops duplicates.
func (d ReportScheduleDelivery) normalize() ReportScheduleDelivery {
	seen := map[string]bool{}
	out := []ReportRecipient{}
	for _, r := range d.Recipients {
		r.Type, r.ID, r.Name = strings.TrimSpace(r.Type), strings.TrimSpace(r.ID), ""
		k := r.Type + "\x00" + r.ID
		if r.ID == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	d.Recipients = out
	if d.EmailFormat == "" {
		d.EmailFormat = "link"
	}
	hooks := []string{}
	seenHook := map[string]bool{}
	for _, h := range d.Webhooks {
		h = strings.TrimSpace(h)
		if h != "" && !seenHook[h] {
			seenHook[h] = true
			hooks = append(hooks, h)
		}
	}
	d.Webhooks = hooks
	return d
}

// validateReportDelivery checks a plan against current people, teams,
// groups and destinations. Messages have no trailing period.
func (s *Store) validateReportDelivery(ctx context.Context, d ReportScheduleDelivery) error {
	if len(d.Recipients) > maxReportRecipients {
		return &ValidationError{Message: fmt.Sprintf("Choose at most %d people, teams or groups", maxReportRecipients)}
	}
	if !contains(reportEmailFormats, d.EmailFormat) {
		return &ValidationError{Message: "Choose link, PDF, Excel or CSV for email"}
	}
	if d.Email && d.EmailFormat == "pdf" && !reporting.PDFAvailable {
		return &ValidationError{Message: "PDF files are not available on this server; choose Excel or CSV"}
	}
	for _, r := range d.Recipients {
		var err error
		switch r.Type {
		case "user":
			var u *User
			u, err = s.UserByID(ctx, r.ID)
			if err == nil && !u.IsActive {
				err = ErrNotFound
			}
		case "team":
			var t *Team
			t, err = s.TeamByID(ctx, r.ID)
			if err == nil && !t.ArchivedAt.IsZero() {
				err = ErrNotFound
			}
		case "group":
			var n int
			err = s.queryRow(ctx, `SELECT COUNT(*) FROM user_group WHERE id=?`, r.ID).Scan(&n)
			if err == nil && n == 0 {
				err = ErrNotFound
			}
		default:
			return &ValidationError{Message: "Recipients must be people, teams or groups"}
		}
		if err != nil {
			return &ValidationError{Message: "A chosen recipient no longer exists; remove it and try again"}
		}
	}
	for _, id := range d.Webhooks {
		if _, err := s.ReportWebhookDestinationByID(ctx, id); err != nil {
			return &ValidationError{Message: "A chosen webhook destination was removed; choose another"}
		}
	}
	return nil
}

func decodeReportDelivery(raw string) ReportScheduleDelivery {
	var d ReportScheduleDelivery
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &d)
	}
	return d.normalize()
}

// fillReportRecipientNames sets each recipient's current display name.
func (s *Store) fillReportRecipientNames(ctx context.Context, d *ReportScheduleDelivery) {
	for i, r := range d.Recipients {
		var name string
		switch r.Type {
		case "user":
			if u, err := s.UserByID(ctx, r.ID); err == nil {
				name = u.Name
				if name == "" {
					name = u.Email
				}
			}
		case "team":
			if t, err := s.TeamByID(ctx, r.ID); err == nil {
				name = t.Name
			}
		case "group":
			_ = s.queryRow(ctx, `SELECT name FROM user_group WHERE id=?`, r.ID).Scan(&name)
		}
		if name == "" {
			name = "Removed"
		}
		d.Recipients[i].Name = name
	}
}

// SetReportScheduleDelivery validates and stores a schedule's delivery plan.
func (s *Store) SetReportScheduleDelivery(ctx context.Context, scheduleID string, d ReportScheduleDelivery) error {
	d = d.normalize()
	if err := s.validateReportDelivery(ctx, d); err != nil {
		return err
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	var got string
	err = s.queryRow(ctx, `UPDATE report_schedule SET delivery_json=? WHERE id=? RETURNING id`, string(b), scheduleID).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ValidateReportScheduleDelivery checks a plan without saving it.
func (s *Store) ValidateReportScheduleDelivery(ctx context.Context, d ReportScheduleDelivery) error {
	return s.validateReportDelivery(ctx, d.normalize())
}

// reportRecipientUserIDs expands a plan's recipients to active people,
// sorted, without duplicates. Team and group members are read now.
func (s *Store) reportRecipientUserIDs(ctx context.Context, d ReportScheduleDelivery) ([]string, error) {
	set := map[string]bool{}
	for _, r := range d.Recipients {
		var q string
		switch r.Type {
		case "user":
			q = `SELECT id FROM app_user WHERE id=? AND is_active=1`
		case "team":
			q = `SELECT m.user_id FROM team_member m JOIN team t ON t.id=m.team_id JOIN app_user u ON u.id=m.user_id WHERE m.team_id=? AND t.archived_at='' AND u.is_active=1`
		case "group":
			q = `SELECT m.user_id FROM group_member m JOIN app_user u ON u.id=m.user_id WHERE m.group_id=? AND u.is_active=1`
		default:
			continue
		}
		rows, err := s.query(ctx, q, r.ID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			set[id] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// --- run completion: fan-out and failure counting ---------------------------------

// reportScheduleOnRunFinished runs in the transaction that finishes a
// scheduled run. A failed run counts towards the pause; a completed run
// queues its deliveries (or, with nothing to deliver, clears the count).
func (s *Store) reportScheduleOnRunFinished(ctx context.Context, run *ReportRun, status string, f ReportFailure) error {
	if run.ScheduleID == "" {
		return nil
	}
	var raw string
	err := s.queryRow(ctx, `SELECT delivery_json FROM report_schedule WHERE id=?`, run.ScheduleID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // schedule deleted while the run was going
	}
	if err != nil {
		return err
	}
	if status != "complete" {
		return s.countReportScheduleFailure(ctx, run.ScheduleID, run.OwnerUserID, "the report could not run: "+strings.TrimSuffix(f.Message, "."))
	}
	plan := decodeReportDelivery(raw)
	now := time.Now().UTC()
	created := 0
	add := func(channel, rtype, rid, label, format string) error {
		created++
		return s.exec(ctx, `INSERT INTO report_delivery(id,schedule_id,run_id,channel,recipient_type,recipient_id,recipient_label,email_format,status,attempts,next_attempt_at,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,0,?,?,?)`,
			NewID(), run.ScheduleID, run.ID, channel, rtype, rid, label, format, ReportDeliveryPending, FormatTime(now), FormatTime(now), FormatTime(now))
	}
	if plan.InApp || plan.Email {
		people, err := s.reportRecipientUserIDs(ctx, plan)
		if err != nil {
			return err
		}
		for _, id := range people {
			label := id
			if u, err := s.UserByID(ctx, id); err == nil {
				label = u.Email
				if label == "" {
					label = u.Name
				}
			}
			// The owner already gets the run's own in-app notice.
			if plan.InApp && id != run.OwnerUserID {
				if err := add(ReportChannelInApp, "user", id, label, ""); err != nil {
					return err
				}
			}
			if plan.Email {
				if err := add(ReportChannelEmail, "user", id, label, plan.EmailFormat); err != nil {
					return err
				}
			}
		}
	}
	for _, hook := range plan.Webhooks {
		label := hook
		if d, err := s.ReportWebhookDestinationByID(ctx, hook); err == nil {
			label = d.Name
		}
		if err := add(ReportChannelWebhook, "destination", hook, label, ""); err != nil {
			return err
		}
	}
	if created == 0 {
		return s.exec(ctx, `UPDATE report_schedule SET consecutive_failures=0 WHERE id=?`, run.ScheduleID)
	}
	return s.exec(ctx, `UPDATE report_run SET delivery_status=? WHERE id=?`, ReportDeliveryPending, run.ID)
}

// countReportScheduleFailure records one failed run and pauses the
// schedule once the limit is reached (telling its owner why).
func (s *Store) countReportScheduleFailure(ctx context.Context, scheduleID, ownerID, why string) error {
	limit := s.reportDeliveryOrDefault(ctx).PauseAfterFailures
	var n int
	var paused string
	err := s.queryRow(ctx, `UPDATE report_schedule SET consecutive_failures=consecutive_failures+1 WHERE id=? RETURNING consecutive_failures,paused_at`, scheduleID).Scan(&n, &paused)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || n < limit || paused != "" {
		return err
	}
	reason := fmt.Sprintf("Paused after %d failed runs in a row. Last problem: %s.", n, why)
	now := FormatTime(time.Now().UTC())
	if err := s.exec(ctx, `UPDATE report_schedule SET paused_at=?,paused_reason=?,updated_at=? WHERE id=?`, now, reason, now, scheduleID); err != nil {
		return err
	}
	if err := s.AppendAudit(ctx, &AuditEntry{ActorLabel: "report scheduler", Action: "report.schedule.pause", ResourceType: "report_schedule", ResourceID: scheduleID, NewValue: mustJSON(map[string]any{"reason": reason, "failures": n})}); err != nil {
		return err
	}
	return s.CreateNotification(ctx, &Notification{UserID: ownerID, Severity: "warning", Title: "Report schedule paused",
		Body: reason + " Fix the problem, then choose Resume in Reports → Schedules: /reports?tab=Schedules"})
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ResumeReportSchedule clears a pause (either reason) and the failure count
// and plans the next run from now. It refuses (*ReportParameterError or
// ErrReportScopeDenied) while the schedule's parameter answers are not allowed.
func (s *Store) ResumeReportSchedule(ctx context.Context, id string) (*ReportSchedule, error) {
	var out *ReportSchedule
	err := s.writeTx(ctx, func(tx *Store) error {
		if err := tx.lockReportWorker(ctx); err != nil {
			return err
		}
		v, err := tx.ReportScheduleByID(ctx, id)
		if err != nil {
			return err
		}
		// A schedule only resumes with answers its report still allows.
		if _, err := tx.ReportScheduleRunDefinition(ctx, *v); err != nil {
			return err
		}
		now := time.Now().UTC()
		next, err := NextReportSchedule(*v, now)
		if err != nil {
			return err
		}
		if err := tx.exec(ctx, `UPDATE report_schedule SET paused_at='',paused_reason='',consecutive_failures=0,enabled=1,next_run_at=?,updated_at=? WHERE id=?`, FormatTime(next), FormatTime(now), id); err != nil {
			return err
		}
		out, err = tx.ReportScheduleByID(ctx, id)
		return err
	})
	return out, reportError(err)
}

// ReportScheduleByID reads one schedule (with its delivery plan and pause).
func (s *Store) ReportScheduleByID(ctx context.Context, id string) (*ReportSchedule, error) {
	list, err := s.listReportSchedules(ctx, ` WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	if err := s.fillReportScheduleLastRuns(ctx, list); err != nil {
		return nil, err
	}
	s.fillReportRecipientNames(ctx, &list[0].Delivery)
	return &list[0], nil
}

// --- deliveries --------------------------------------------------------------

// ReportDeliveryRow is one send of a scheduled run to one person (per
// channel) or one webhook destination.
type ReportDeliveryRow struct {
	ID             string     `json:"id"`
	ScheduleID     string     `json:"schedule_id"`
	RunID          string     `json:"run_id"`
	Channel        string     `json:"channel"`
	RecipientType  string     `json:"recipient_type"`
	RecipientID    string     `json:"recipient_id"`
	RecipientLabel string     `json:"recipient_label"`
	EmailFormat    string     `json:"email_format,omitempty"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
	Error          string     `json:"error"`
	// Detail notes how it went (for example "Linked: the file was larger
	// than 10 MB").
	Detail     string     `json:"detail"`
	SentAt     *time.Time `json:"sent_at"`
	CreatedAt  time.Time  `json:"created_at"`
	LeaseToken string     `json:"-"`
}

const reportDeliveryColumns = `id,schedule_id,run_id,channel,recipient_type,recipient_id,recipient_label,email_format,status,attempts,next_attempt_at,error,detail,sent_at,created_at,lease_token`

func scanReportDelivery(scan func(...any) error) (*ReportDeliveryRow, error) {
	var v ReportDeliveryRow
	var next, sent, created string
	if err := scan(&v.ID, &v.ScheduleID, &v.RunID, &v.Channel, &v.RecipientType, &v.RecipientID, &v.RecipientLabel, &v.EmailFormat, &v.Status, &v.Attempts, &next, &v.Error, &v.Detail, &sent, &created, &v.LeaseToken); err != nil {
		return nil, err
	}
	if v.Status == ReportDeliveryPending {
		v.NextAttemptAt = optionalTime(next)
	}
	v.SentAt = optionalTime(sent)
	v.CreatedAt = ParseTime(created)
	return &v, nil
}

// ReportDeliveryByID reads one delivery.
func (s *Store) ReportDeliveryByID(ctx context.Context, id string) (*ReportDeliveryRow, error) {
	v, err := scanReportDelivery(s.queryRow(ctx, `SELECT `+reportDeliveryColumns+` FROM report_delivery WHERE id=?`, id).Scan)
	return v, reportError(err)
}

// ClaimReportDelivery leases the next due delivery (or one whose sender's
// lease lapsed). ErrNotFound means nothing is due.
func (s *Store) ClaimReportDelivery(ctx context.Context, now time.Time, lease time.Duration) (*ReportDeliveryRow, error) {
	var out *ReportDeliveryRow
	err := s.writeTx(ctx, func(tx *Store) error {
		var id string
		err := tx.queryRow(ctx, `SELECT id FROM report_delivery WHERE (status='pending' AND next_attempt_at<=?) OR (status='sending' AND lease_until<?) ORDER BY next_attempt_at,id LIMIT 1`+tx.skipLocked("report_delivery"), FormatTime(now), FormatTime(now)).Scan(&id)
		if err != nil {
			return err
		}
		token := NewID()
		if err := tx.exec(ctx, `UPDATE report_delivery SET status='sending',lease_token=?,lease_until=?,attempts=attempts+1,updated_at=? WHERE id=?`, token, FormatTime(now.Add(lease)), FormatTime(now), id); err != nil {
			return err
		}
		out, err = scanReportDelivery(tx.queryRow(ctx, `SELECT `+reportDeliveryColumns+` FROM report_delivery WHERE id=?`, id).Scan)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, reportError(err)
	}
	return out, nil
}

// ReportDeliveryBackoff is the wait before the next try after attempt n
// (1-based): 1, 2, 4, 8 … minutes, at most 1 hour.
func ReportDeliveryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Minute
	for i := 1; i < attempt && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

// CompleteReportDelivery records a send. status is sent or no_access (the
// person got the access notice instead of the data).
func (s *Store) CompleteReportDelivery(ctx context.Context, id, token, status, detail string) error {
	if status != ReportDeliverySent && status != ReportDeliveryNoAccess {
		return errReportInvalid
	}
	now := FormatTime(time.Now().UTC())
	return s.finishReportDelivery(ctx, id, token, `status=?,detail=?,error='',sent_at=?,lease_token='',lease_until='',updated_at=?`, status, detail, now, now)
}

// FailReportDelivery records a failed send: retried after the backoff
// while attempts remain and retry is true, else failed for good.
func (s *Store) FailReportDelivery(ctx context.Context, id, token, message string, retry bool) error {
	d, err := s.ReportDeliveryByID(ctx, id)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	max := s.reportDeliveryOrDefault(ctx).MaxAttempts
	if retry && d.Attempts < max {
		return s.finishReportDelivery(ctx, id, token, `status='pending',error=?,next_attempt_at=?,lease_token='',lease_until='',updated_at=?`, message, FormatTime(now.Add(ReportDeliveryBackoff(d.Attempts))), FormatTime(now))
	}
	return s.finishReportDelivery(ctx, id, token, `status='failed',error=?,lease_token='',lease_until='',updated_at=?`, message, FormatTime(now))
}

func (s *Store) finishReportDelivery(ctx context.Context, id, token, set string, args ...any) error {
	if token == "" {
		return ErrReportConflict
	}
	return reportError(s.writeTx(ctx, func(tx *Store) error {
		var runID string
		err := tx.queryRow(ctx, `UPDATE report_delivery SET `+set+` WHERE id=? AND status='sending' AND lease_token=? RETURNING run_id`, append(args, id, token)...).Scan(&runID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReportConflict
		}
		if err != nil {
			return err
		}
		return tx.settleReportRunDelivery(ctx, runID)
	}))
}

// settleReportRunDelivery records a run's delivery outcome once every
// delivery is final, and counts a run nobody could be told about as a
// failed run of its schedule.
func (s *Store) settleReportRunDelivery(ctx context.Context, runID string) error {
	var open, total, failed int
	if err := s.queryRow(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN status IN ('pending','sending') THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN status='failed' THEN 1 ELSE 0 END),0) FROM report_delivery WHERE run_id=?`, runID).Scan(&total, &open, &failed); err != nil {
		return err
	}
	if open > 0 || total == 0 {
		return nil
	}
	outcome := ReportDeliverySent
	switch {
	case failed == total:
		outcome = ReportDeliveryFailed
	case failed > 0:
		outcome = "partial"
	}
	var scheduleID, owner string
	err := s.queryRow(ctx, `UPDATE report_run SET delivery_status=? WHERE id=? AND delivery_status=? RETURNING schedule_id,owner_user_id`, outcome, runID, ReportDeliveryPending).Scan(&scheduleID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // already settled (a later "Send again" does not recount)
	}
	if err != nil || scheduleID == "" {
		return err
	}
	if outcome == ReportDeliveryFailed {
		var last string
		_ = s.queryRow(ctx, `SELECT error FROM report_delivery WHERE run_id=? AND status='failed' ORDER BY updated_at DESC,id LIMIT 1`, runID).Scan(&last)
		return s.countReportScheduleFailure(ctx, scheduleID, owner, "no delivery could be sent ("+strings.TrimSuffix(last, ".")+")")
	}
	return s.exec(ctx, `UPDATE report_schedule SET consecutive_failures=0 WHERE id=?`, scheduleID)
}

// RetryReportDelivery queues a failed delivery again ("Send again").
func (s *Store) RetryReportDelivery(ctx context.Context, id string) (*ReportDeliveryRow, error) {
	now := FormatTime(time.Now().UTC())
	var got string
	err := s.queryRow(ctx, `UPDATE report_delivery SET status='pending',attempts=0,error='',next_attempt_at=?,updated_at=? WHERE id=? AND status='failed' RETURNING id`, now, now, id).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		if _, e := s.ReportDeliveryByID(ctx, id); e != nil {
			return nil, e
		}
		return nil, ErrReportConflict
	}
	if err != nil {
		return nil, reportError(err)
	}
	return s.ReportDeliveryByID(ctx, id)
}

// ReportScheduleRunHistory is one run of a schedule with its deliveries.
type ReportScheduleRunHistory struct {
	RunID          string              `json:"run_id"`
	Status         string              `json:"status"`
	Error          string              `json:"error"`
	CreatedAt      time.Time           `json:"created_at"`
	CompletedAt    *time.Time          `json:"completed_at"`
	DeliveryStatus string              `json:"delivery_status"`
	Deliveries     []ReportDeliveryRow `json:"deliveries"`
}

// ReportScheduleHistory returns a schedule's latest runs (newest first)
// with every delivery of each.
func (s *Store) ReportScheduleHistory(ctx context.Context, scheduleID string, limit int) ([]ReportScheduleRunHistory, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.query(ctx, `SELECT id,status,error,created_at,completed_at,delivery_status FROM report_run WHERE schedule_id=? ORDER BY created_at DESC,id DESC LIMIT ?`, scheduleID, limit)
	if err != nil {
		return nil, reportError(err)
	}
	out := []ReportScheduleRunHistory{}
	index := map[string]int{}
	for rows.Next() {
		var h ReportScheduleRunHistory
		var created, completed string
		if err := rows.Scan(&h.RunID, &h.Status, &h.Error, &created, &completed, &h.DeliveryStatus); err != nil {
			rows.Close()
			return nil, reportError(err)
		}
		h.CreatedAt = ParseTime(created)
		h.CompletedAt = optionalTime(completed)
		h.Deliveries = []ReportDeliveryRow{}
		index[h.RunID] = len(out)
		out = append(out, h)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(out) == 0 {
		return out, reportError(err)
	}
	ids := make([]string, 0, len(out))
	for _, h := range out {
		ids = append(ids, h.RunID)
	}
	drows, err := s.query(ctx, `SELECT `+reportDeliveryColumns+` FROM report_delivery WHERE run_id IN (`+placeholders(len(ids))+`) ORDER BY created_at,channel,recipient_label,id`, toArgs(ids)...)
	if err != nil {
		return nil, reportError(err)
	}
	defer drows.Close()
	for drows.Next() {
		d, err := scanReportDelivery(drows.Scan)
		if err != nil {
			return nil, reportError(err)
		}
		i := index[d.RunID]
		out[i].Deliveries = append(out[i].Deliveries, *d)
	}
	return out, reportError(drows.Err())
}

// --- webhook destinations --------------------------------------------------------

// Webhook destination kinds.
const (
	ReportWebhookSlack = "slack"
	ReportWebhookTeams = "teams"
	ReportWebhookJSON  = "json"
)

// ReportWebhookDestination is an administrator-approved webhook. URLEnc is
// a Cipher envelope; the address is never returned, only URLHint (scheme
// and host).
type ReportWebhookDestination struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Kind          string     `json:"kind"`
	URLEnc        string     `json:"-"`
	URLHint       string     `json:"url_hint"`
	CreatedBy     string     `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	LastTestAt    *time.Time `json:"last_test_at"`
	LastTestError string     `json:"last_test_error"`
}

const reportWebhookColumns = `id,name,kind,url_enc,url_hint,created_by,created_at,updated_at,last_test_at,last_test_error`

func scanReportWebhook(scan func(...any) error) (*ReportWebhookDestination, error) {
	var v ReportWebhookDestination
	var c, u, t string
	if err := scan(&v.ID, &v.Name, &v.Kind, &v.URLEnc, &v.URLHint, &v.CreatedBy, &c, &u, &t, &v.LastTestError); err != nil {
		return nil, err
	}
	v.CreatedAt, v.UpdatedAt, v.LastTestAt = ParseTime(c), ParseTime(u), optionalTime(t)
	return &v, nil
}

// CreateReportWebhookDestination stores a destination (URL already encrypted).
func (s *Store) CreateReportWebhookDestination(ctx context.Context, v *ReportWebhookDestination) error {
	v.Name = strings.TrimSpace(v.Name)
	if v.Name == "" || len(v.Name) > 100 {
		return &ValidationError{Message: "Give the destination a name of up to 100 characters"}
	}
	if !contains([]string{ReportWebhookSlack, ReportWebhookTeams, ReportWebhookJSON}, v.Kind) {
		return &ValidationError{Message: "Choose Slack, Microsoft Teams or JSON"}
	}
	if v.URLEnc == "" {
		return &ValidationError{Message: "Enter the webhook address"}
	}
	now := time.Now().UTC()
	v.ID, v.CreatedAt, v.UpdatedAt = NewID(), now, now
	return s.exec(ctx, `INSERT INTO report_webhook_destination(`+reportWebhookColumns+`) VALUES (?,?,?,?,?,?,?,?,'','')`, v.ID, v.Name, v.Kind, v.URLEnc, v.URLHint, v.CreatedBy, FormatTime(now), FormatTime(now))
}

// ReportWebhookDestinationByID reads one destination.
func (s *Store) ReportWebhookDestinationByID(ctx context.Context, id string) (*ReportWebhookDestination, error) {
	v, err := scanReportWebhook(s.queryRow(ctx, `SELECT `+reportWebhookColumns+` FROM report_webhook_destination WHERE id=?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

// ListReportWebhookDestinations lists destinations by name.
func (s *Store) ListReportWebhookDestinations(ctx context.Context) ([]ReportWebhookDestination, error) {
	rows, err := s.query(ctx, `SELECT `+reportWebhookColumns+` FROM report_webhook_destination ORDER BY name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportWebhookDestination{}
	for rows.Next() {
		v, err := scanReportWebhook(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

// DeleteReportWebhookDestination removes a destination. Schedules that
// named it skip it from then on (their pending sends fail with a reason).
func (s *Store) DeleteReportWebhookDestination(ctx context.Context, id string) error {
	var got string
	err := s.queryRow(ctx, `DELETE FROM report_webhook_destination WHERE id=? RETURNING id`, id).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// RecordReportWebhookTest stores the outcome of a test send.
func (s *Store) RecordReportWebhookTest(ctx context.Context, id, errMsg string) error {
	return s.exec(ctx, `UPDATE report_webhook_destination SET last_test_at=?,last_test_error=? WHERE id=?`, FormatTime(time.Now().UTC()), errMsg, id)
}

// --- access -----------------------------------------------------------------------

// ReportScopeCovers reports whether viewerID's own current access covers
// all of a run's data: administrators see everything; a "self" run covers
// only its owner; a team run needs the viewer to lead the team (what the
// viewer could run themselves); an organization run needs an
// administrator.
func (s *Store) ReportScopeCovers(ctx context.Context, viewerID string, run *ReportRun) bool {
	ok, _ := s.ReportScopeCheck(ctx, viewerID, run)
	return ok
}

// ReportScopeCheck is ReportScopeCovers for callers that act on a "no":
// when the answer could not be read because the database is unreachable
// (IsUnavailableError) it returns that error instead of false, so a report
// delivery retries later rather than telling a recipient they have no access.
func (s *Store) ReportScopeCheck(ctx context.Context, viewerID string, run *ReportRun) (bool, error) {
	u, err := s.UserByID(ctx, viewerID)
	if IsUnavailableError(err) {
		return false, err
	}
	if err != nil || !u.IsActive {
		return false, nil
	}
	if u.IsAdmin() {
		return true, nil
	}
	if _, err := s.ResolveReportScope(ctx, viewerID, run.Definition); err != nil {
		if IsUnavailableError(err) {
			return false, err
		}
		return false, nil
	}
	return run.Definition.Scope != "self" || viewerID == run.OwnerUserID, nil
}

// ReportRecipientCandidate is one person, team or group a viewer may pick
// as a schedule recipient or share target.
type ReportRecipientCandidate struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
}

// ReportRecipientCandidates searches what viewer may pick: administrators
// see every active person, team and group; everyone else sees the people
// in their own teams (and themselves), their own teams and their own
// groups. q matches names and email addresses (case-insensitive).
func (s *Store) ReportRecipientCandidates(ctx context.Context, viewer *User, kind, q string, limit int) ([]ReportRecipientCandidate, error) {
	if limit <= 0 || limit > 50 {
		limit = 12
	}
	like := "%" + strings.ToLower(strings.TrimSpace(q)) + "%"
	admin := viewer.IsAdmin()
	var query string
	args := []any{}
	switch kind {
	case "user":
		query = `SELECT u.id,u.name,u.email FROM app_user u WHERE u.is_active=1 AND (LOWER(u.name) LIKE ? OR LOWER(u.email) LIKE ?)`
		args = append(args, like, like)
		if !admin {
			query += ` AND (u.id=? OR u.id IN (SELECT m.user_id FROM team_member m JOIN team t ON t.id=m.team_id WHERE t.archived_at='' AND m.team_id IN (SELECT team_id FROM team_member WHERE user_id=?)))`
			args = append(args, viewer.ID, viewer.ID)
		}
		query += ` ORDER BY u.name,u.email,u.id LIMIT ?`
	case "team":
		query = `SELECT t.id,t.name,'' FROM team t WHERE t.archived_at='' AND LOWER(t.name) LIKE ?`
		args = append(args, like)
		if !admin {
			query += ` AND t.id IN (SELECT team_id FROM team_member WHERE user_id=?)`
			args = append(args, viewer.ID)
		}
		query += ` ORDER BY t.name,t.id LIMIT ?`
	case "group":
		query = `SELECT g.id,g.name,'' FROM user_group g WHERE LOWER(g.name) LIKE ?`
		args = append(args, like)
		if !admin {
			query += ` AND g.id IN (SELECT group_id FROM group_member WHERE user_id=?)`
			args = append(args, viewer.ID)
		}
		query += ` ORDER BY g.name,g.id LIMIT ?`
	default:
		return nil, &ValidationError{Message: "Choose people, teams or groups"}
	}
	args = append(args, limit)
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportRecipientCandidate{}
	for rows.Next() {
		var c ReportRecipientCandidate
		var detail string
		if err := rows.Scan(&c.ID, &c.Name, &detail); err != nil {
			return nil, err
		}
		c.Type = kind
		if kind == "user" {
			if c.Name == "" {
				c.Name = detail
			} else {
				c.Detail = detail
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
