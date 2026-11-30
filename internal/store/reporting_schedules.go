package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"
	_ "time/tzdata" // Scheduled reports also work in minimal deployment images.

	"github.com/torvanis/janus/internal/reporting"
)

type ReportSchedule struct {
	ID          string    `json:"id"`
	ReportID    string    `json:"report_id"`
	OwnerUserID string    `json:"owner_user_id"`
	Frequency   string    `json:"frequency"`
	Timezone    string    `json:"timezone"`
	At          string    `json:"at"`
	Weekday     int       `json:"weekday"`
	Monthday    int       `json:"monthday"`
	Enabled     bool      `json:"enabled"`
	NextRunAt   time.Time `json:"next_run_at"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// Latest run the schedule created: when it was queued, its status, its
	// failure message and cause. All null/empty before the first run.
	LastRunID     string     `json:"last_run_id"`
	LastRunAt     *time.Time `json:"last_run_at"`
	LastStatus    string     `json:"last_status"`
	LastError     string     `json:"last_error"`
	LastErrorCode string     `json:"last_error_code"`
	// Delivery is who is told and how (0101). The zero plan is the owner's
	// in-app notice only.
	Delivery ReportScheduleDelivery `json:"delivery"`
	// ConsecutiveFailures counts failed runs in a row (a run that failed or
	// could not be delivered to anyone). At the delivery setting's limit the
	// schedule is paused: PausedAt and PausedReason say when and why, and
	// no run starts until the owner resumes it. A schedule whose parameter
	// answers stop being allowed is paused the same way, with its own
	// reason (reportSchedulePauseParameters).
	ConsecutiveFailures int        `json:"consecutive_failures"`
	PausedAt            *time.Time `json:"paused_at"`
	PausedReason        string     `json:"paused_reason"`
	// Parameters are the values the schedule answers its report's
	// run-time parameters with (0102, reporting_views.go).
	Parameters *reporting.ParameterValues `json:"parameters,omitempty"`
}

var errReportSchedule = errors.New("invalid report schedule; use daily, weekly or monthly with an IANA timezone and HH:MM")

func reportScheduleClock(s ReportSchedule) (*time.Location, int, int, error) {
	if s.Timezone == "" || s.Timezone == "Local" || len(s.At) != 5 || s.At[2] != ':' {
		return nil, 0, 0, errReportSchedule
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s.At[i] < '0' || s.At[i] > '9' {
			return nil, 0, 0, errReportSchedule
		}
	}
	h, _ := strconv.Atoi(s.At[:2])
	m, _ := strconv.Atoi(s.At[3:])
	loc, e := time.LoadLocation(s.Timezone)
	if e != nil || h > 23 || m > 59 {
		return nil, 0, 0, errReportSchedule
	}
	if s.Weekday < 0 || s.Weekday > 6 {
		return nil, 0, 0, errReportSchedule
	}
	switch s.Frequency {
	case "daily", "weekly":
	case "monthly":
		if s.Monthday < 1 || s.Monthday > 28 {
			return nil, 0, 0, errReportSchedule
		}
	default:
		return nil, 0, 0, errReportSchedule
	}
	return loc, h, m, nil
}

// reportScheduleOnDate chooses the earliest physical instant for an ambiguous
// wall clock, and skips nonexistent wall clocks. This means one run per local
// calendar day during a fall-back, and no run during a spring-forward gap.
func reportScheduleOnDate(s ReportSchedule, date time.Time, loc *time.Location, h, m int) time.Time {
	if s.Frequency == "weekly" && int(date.Weekday()) != s.Weekday {
		return time.Time{}
	}
	if s.Frequency == "monthly" && date.Day() != s.Monthday {
		return time.Time{}
	}
	wall := time.Date(date.Year(), date.Month(), date.Day(), h, m, 0, 0, time.UTC)
	// Collect both sides of any nearby transition, including half-hour shifts.
	offsets := map[int]bool{}
	for i := -48; i <= 48; i++ {
		_, offset := wall.Add(time.Duration(i) * time.Hour).In(loc).Zone()
		offsets[offset] = true
	}
	var best time.Time
	for offset := range offsets {
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		local := candidate.In(loc)
		if local.Year() == date.Year() && local.Month() == date.Month() && local.Day() == date.Day() && local.Hour() == h && local.Minute() == m && (best.IsZero() || candidate.Before(best)) {
			best = candidate
		}
	}
	return best
}

// NextReportSchedule returns the first scheduled instant strictly after after.
func NextReportSchedule(s ReportSchedule, after time.Time) (time.Time, error) {
	loc, h, m, err := reportScheduleClock(s)
	if err != nil {
		return time.Time{}, err
	}
	local := after.In(loc)
	// Iterate dates in UTC, so a timezone skipping an entire date cannot trap or
	// duplicate iteration. Only date components are passed to the wall clock map.
	date := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 0, time.UTC)
	for i := 0; i < 370; i++ {
		candidate := reportScheduleOnDate(s, date.AddDate(0, 0, i), loc, h, m)
		if !candidate.IsZero() && candidate.After(after) {
			return candidate, nil
		}
	}
	return time.Time{}, errReportSchedule
}

// latestReportSchedule coalesces all missed occurrences into the latest one.
// Reverse calendar search is bounded (monthly schedules are restricted to 28),
// regardless of how long a worker was offline. Historic runs are never flooded.
func latestReportSchedule(s ReportSchedule, now time.Time) (time.Time, error) {
	loc, h, m, err := reportScheduleClock(s)
	if err != nil {
		return time.Time{}, err
	}
	local := now.In(loc)
	date := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 0, time.UTC)
	for i := 0; i < 370; i++ {
		candidate := reportScheduleOnDate(s, date.AddDate(0, 0, -i), loc, h, m)
		if !candidate.IsZero() && !candidate.After(now) {
			return candidate, nil
		}
	}
	return time.Time{}, errReportSchedule
}
func (s *Store) SaveReportSchedule(ctx context.Context, v *ReportSchedule) error {
	if v == nil || v.ReportID == "" || v.OwnerUserID == "" {
		return errReportSchedule
	}
	now := time.Now().UTC()
	next, err := NextReportSchedule(*v, now)
	if err != nil {
		return err
	}
	candidate := *v
	candidate.Delivery = v.Delivery.normalize()
	if err := s.validateReportDelivery(ctx, candidate.Delivery); err != nil {
		return err
	}
	deliveryJSON, err := json.Marshal(candidate.Delivery)
	if err != nil {
		return err
	}
	err = s.writeTx(ctx, func(tx *Store) error {
		if err := tx.lockReportWorker(ctx); err != nil {
			return err
		}
		def, err := tx.ReportDefinitionByID(ctx, v.ReportID)
		if err != nil {
			return err
		}
		if def.OwnerUserID != v.OwnerUserID {
			return errReportInvalid
		}
		runDef, err := tx.reportScheduleDefinition(ctx, *v, def.Definition)
		if err != nil {
			return err
		}
		if _, err := tx.ResolveReportScope(ctx, v.OwnerUserID, runDef); err != nil {
			return errReportInvalid
		}
		candidate.NextRunAt = next
		candidate.UpdatedAt = now
		if v.ID == "" {
			candidate.ID = NewID()
			candidate.CreatedAt = now
			if err := tx.exec(ctx, `INSERT INTO report_schedule(id,report_id,owner_user_id,frequency,timezone,at_time,weekday,monthday,enabled,next_run_at,created_at,updated_at,delivery_json) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, candidate.ID, v.ReportID, v.OwnerUserID, v.Frequency, v.Timezone, v.At, v.Weekday, v.Monthday, boolInt(v.Enabled), FormatTime(next), FormatTime(now), FormatTime(now), string(deliveryJSON)); err != nil {
				return err
			}
			return tx.saveReportScheduleParams(ctx, candidate.ID, v.Parameters)
		}
		var created, paused string
		err = tx.queryRow(ctx, `UPDATE report_schedule SET frequency=?,timezone=?,at_time=?,weekday=?,monthday=?,enabled=?,next_run_at=?,updated_at=?,delivery_json=? WHERE id=? AND owner_user_id=? AND report_id=? RETURNING created_at,consecutive_failures,paused_at,paused_reason`, v.Frequency, v.Timezone, v.At, v.Weekday, v.Monthday, boolInt(v.Enabled), FormatTime(next), FormatTime(now), string(deliveryJSON), v.ID, v.OwnerUserID, v.ReportID).Scan(&created, &candidate.ConsecutiveFailures, &paused, &candidate.PausedReason)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReportConflict
		}
		candidate.CreatedAt = ParseTime(created)
		candidate.PausedAt = optionalTime(paused)
		if err != nil {
			return err
		}
		return tx.saveReportScheduleParams(ctx, v.ID, v.Parameters)
	})
	if err == nil {
		*v = candidate
	}
	return reportError(err)
}

const reportScheduleColumns = `id,report_id,owner_user_id,frequency,timezone,at_time,weekday,monthday,enabled,next_run_at,created_at,updated_at,delivery_json,consecutive_failures,paused_at,paused_reason`

func (s *Store) ListReportSchedules(ctx context.Context) ([]ReportSchedule, error) {
	list, err := s.listReportSchedules(ctx, ` ORDER BY next_run_at,id`)
	if err != nil || len(list) == 0 {
		return list, err
	}
	for i := range list {
		s.fillReportRecipientNames(ctx, &list[i].Delivery)
	}
	return list, s.fillReportScheduleLastRuns(ctx, list)
}

// fillReportScheduleLastRuns adds each schedule's latest run in one query.
func (s *Store) fillReportScheduleLastRuns(ctx context.Context, list []ReportSchedule) error {
	rows, err := s.query(ctx, `SELECT `+reportRunListColumns+` FROM report_run r WHERE r.schedule_id<>'' AND r.id=(SELECT r2.id FROM report_run r2 WHERE r2.schedule_id=r.schedule_id ORDER BY r2.created_at DESC,r2.id DESC LIMIT 1)`)
	if err != nil {
		return reportError(err)
	}
	defer rows.Close()
	latest := map[string]*ReportRun{}
	for rows.Next() {
		r, e := scanReportRun(rows.Scan)
		if e != nil {
			return e
		}
		latest[r.ScheduleID] = r
	}
	if err := rows.Err(); err != nil {
		return reportError(err)
	}
	for i := range list {
		r := latest[list[i].ID]
		if r == nil {
			continue
		}
		at := r.CreatedAt
		list[i].LastRunID = r.ID
		list[i].LastRunAt = &at
		list[i].LastStatus = r.Status
		list[i].LastError = r.Error
		list[i].LastErrorCode = r.ErrorCode
	}
	return nil
}
func (s *Store) listReportSchedules(ctx context.Context, where string, args ...any) ([]ReportSchedule, error) {
	rows, err := s.query(ctx, `SELECT `+reportScheduleColumns+` FROM report_schedule`+where, args...)
	if err != nil {
		return nil, reportError(err)
	}
	defer rows.Close()
	out := []ReportSchedule{}
	for rows.Next() {
		var v ReportSchedule
		var enabled int
		var n, c, u, delivery, paused string
		if err := rows.Scan(&v.ID, &v.ReportID, &v.OwnerUserID, &v.Frequency, &v.Timezone, &v.At, &v.Weekday, &v.Monthday, &enabled, &n, &c, &u, &delivery, &v.ConsecutiveFailures, &paused, &v.PausedReason); err != nil {
			return nil, reportError(err)
		}
		v.Delivery = decodeReportDelivery(delivery)
		v.PausedAt = optionalTime(paused)
		v.Enabled = enabled != 0
		v.NextRunAt = ParseTime(n)
		v.CreatedAt = ParseTime(c)
		v.UpdatedAt = ParseTime(u)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, reportError(err)
	}
	rows.Close()
	return out, s.fillReportScheduleParams(ctx, out)
}
func (s *Store) DeleteReportSchedule(ctx context.Context, id string) error {
	return reportError(s.writeTx(ctx, func(tx *Store) error {
		if err := tx.lockReportWorker(ctx); err != nil {
			return err
		}
		// Unsent deliveries stop with the schedule; history goes with it.
		if err := tx.exec(ctx, `DELETE FROM report_delivery WHERE schedule_id=?`, id); err != nil {
			return err
		}
		return tx.exec(ctx, `DELETE FROM report_schedule WHERE id=?`, id)
	}))
}

// EnqueueDueReports serializes scheduler replicas with claims, then atomically
// freezes definitions and advances next_run_at. One latest missed run is queued.
func (s *Store) EnqueueDueReports(ctx context.Context, now time.Time) (int, error) {
	count := 0
	err := s.writeTx(ctx, func(tx *Store) error {
		if err := tx.lockReportWorker(ctx); err != nil {
			return err
		}
		list, err := tx.listReportSchedules(ctx, ` WHERE enabled=1 AND paused_at='' AND next_run_at<=? ORDER BY next_run_at,id`, FormatTime(now))
		if err != nil {
			return err
		}
		for _, v := range list {
			def, err := tx.ReportDefinitionByID(ctx, v.ReportID)
			authorized := err == nil && def.OwnerUserID == v.OwnerUserID
			var runDef reporting.Definition
			if authorized {
				// Parameter values are re-checked against the owner's
				// access at every run, like the scope. Answers that are no
				// longer allowed pause the schedule (with their own reason)
				// instead of running something else.
				runDef, err = tx.reportScheduleDefinition(ctx, v, def.Definition)
				if reportScheduleParametersStale(err) {
					if err := tx.pauseReportScheduleForParameters(ctx, v, err, now); err != nil {
						return err
					}
					continue
				}
				authorized = err == nil
			}
			if authorized {
				_, err = tx.ResolveReportScope(ctx, v.OwnerUserID, runDef)
				authorized = err == nil
			}
			if !authorized {
				if err := tx.exec(ctx, `UPDATE report_schedule SET enabled=0,updated_at=? WHERE id=?`, FormatTime(now), v.ID); err != nil {
					return err
				}
				if err := tx.CreateNotification(ctx, &Notification{UserID: v.OwnerUserID, Severity: "warning", Title: "Report schedule disabled", Body: "Report access changed. Review your report scope and enable the schedule again in /reports."}); err != nil {
					return err
				}
				continue
			}
			at, err := latestReportSchedule(v, now)
			if err != nil {
				return err
			}
			next, err := NextReportSchedule(v, now)
			if err != nil {
				return err
			}
			if !at.Before(v.NextRunAt) {
				key := v.ID + ":" + FormatTime(at)
				run, err := tx.enqueueReportAt(ctx, v.OwnerUserID, v.ReportID, runDef, at, v.ID, key)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return err
				}
				if err == nil {
					count++
					if err := tx.auditReportScheduleFire(ctx, v, run); err != nil {
						return err
					}
				}
			}
			if err := tx.exec(ctx, `UPDATE report_schedule SET next_run_at=?,updated_at=? WHERE id=?`, FormatTime(next), FormatTime(now), v.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, reportError(err)
	}
	return count, nil
}

// reportScheduleParametersStale reports whether err says a schedule's
// parameter answers are no longer allowed (rather than a failed lookup).
func reportScheduleParametersStale(err error) bool {
	var pe *ReportParameterError
	return errors.As(err, &pe) || errors.Is(err, ErrReportScopeDenied)
}

// reportScheduleParametersReason is the paused_reason (and resume refusal)
// for answers that stopped being allowed; it reads differently from the
// "Paused after N failed runs" reason of countReportScheduleFailure.
func reportScheduleParametersReason(err error) string {
	why := "the chosen team is not one the owner may report on."
	var pe *ReportParameterError
	if errors.As(err, &pe) {
		why = pe.Message
	}
	return "Paused because a question's answer is no longer allowed: " + why + " Change the schedule's answers, then resume."
}

// pauseReportScheduleForParameters pauses a due schedule whose stored
// parameter answers no longer apply and tells its owner why. The failure
// count is untouched: nothing ran.
func (s *Store) pauseReportScheduleForParameters(ctx context.Context, v ReportSchedule, cause error, now time.Time) error {
	reason := reportScheduleParametersReason(cause)
	at := FormatTime(now)
	if err := s.exec(ctx, `UPDATE report_schedule SET paused_at=?,paused_reason=?,updated_at=? WHERE id=? AND paused_at=''`, at, reason, at, v.ID); err != nil {
		return err
	}
	if err := s.AppendAudit(ctx, &AuditEntry{ActorLabel: "report scheduler", Action: "report.schedule.pause", ResourceType: "report_schedule", ResourceID: v.ID, NewValue: mustJSON(map[string]any{"reason": reason, "cause": "parameters"})}); err != nil {
		return err
	}
	return s.CreateNotification(ctx, &Notification{UserID: v.OwnerUserID, Severity: "warning", Title: "Report schedule paused",
		Body: reason + " Reports → Schedules: /reports?tab=Schedules"})
}

// ReportScheduleRunDefinition is the definition the schedule would run
// now: its saved report with the schedule's parameter answers applied and
// checked against the owner's access. A *ReportParameterError or
// ErrReportScopeDenied means the answers are no longer allowed.
func (s *Store) ReportScheduleRunDefinition(ctx context.Context, v ReportSchedule) (reporting.Definition, error) {
	def, err := s.ReportDefinitionByID(ctx, v.ReportID)
	if err != nil {
		return reporting.Definition{}, err
	}
	return s.reportScheduleDefinition(ctx, v, def.Definition)
}
