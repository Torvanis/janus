package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Report analysis (P2b): saved result views and schedule parameter values.
var reportAnalysisMigration = migration{name: "0102_report_views_params", stmt: []string{
	// One person's saved view of one saved report's results: per table,
	// hidden columns, sort and search (ReportView). Removed with the
	// report or the person.
	`CREATE TABLE IF NOT EXISTS report_view_pref (
		user_id TEXT NOT NULL,
		report_id TEXT NOT NULL,
		view_json TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (user_id, report_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_report_view_pref_report ON report_view_pref(report_id)`,
	// The run-time parameter values a schedule runs its report with.
	`CREATE TABLE IF NOT EXISTS report_schedule_param (
		schedule_id TEXT PRIMARY KEY,
		values_json TEXT NOT NULL
	)`,
}, down: []string{
	`DROP TABLE IF EXISTS report_schedule_param`,
	`DROP TABLE IF EXISTS report_view_pref`,
}}

// --- saved views ----------------------------------------------------------------

// ReportTableView is one table's saved presentation.
type ReportTableView struct {
	// Hidden lists column keys not shown.
	Hidden []string `json:"hidden,omitempty"`
	// Sort is a column key; Dir is "asc" or "desc".
	Sort string `json:"sort,omitempty"`
	Dir  string `json:"dir,omitempty"`
	// Q filters rows (the table search).
	Q string `json:"q,omitempty"`
}

// ReportView is one person's saved view of a saved report's results, per
// table key (reporting.MainTable, a section id, or the "~2" repeat form).
type ReportView struct {
	Tables    map[string]ReportTableView `json:"tables"`
	UpdatedAt time.Time                  `json:"updated_at"`
}

// Saved view bounds.
const (
	reportViewMaxTables  = 64
	reportViewMaxHidden  = 200
	reportViewMaxKey     = 128
	reportViewMaxQuery   = 200
	reportViewMaxEncoded = 32 << 10
)

// ErrReportViewInvalid: a view outside the bounds above.
var ErrReportViewInvalid = errors.New("invalid report view")

func reportViewKeyOK(k string) bool {
	if k == "" || len(k) > reportViewMaxKey {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '~' || c == '-') {
			return false
		}
	}
	return true
}

// NormalizeReportView validates v and drops empty table entries.
func NormalizeReportView(v ReportView) (ReportView, error) {
	out := ReportView{Tables: map[string]ReportTableView{}}
	if len(v.Tables) > reportViewMaxTables {
		return out, fmt.Errorf("%w: at most %d tables", ErrReportViewInvalid, reportViewMaxTables)
	}
	for k, t := range v.Tables {
		if !reportViewKeyOK(k) {
			return out, fmt.Errorf("%w: table %q", ErrReportViewInvalid, k)
		}
		if len(t.Hidden) > reportViewMaxHidden {
			return out, fmt.Errorf("%w: at most %d hidden columns", ErrReportViewInvalid, reportViewMaxHidden)
		}
		seen := map[string]bool{}
		hidden := []string{}
		for _, h := range t.Hidden {
			if !reportViewKeyOK(h) {
				return out, fmt.Errorf("%w: column %q", ErrReportViewInvalid, h)
			}
			if !seen[h] {
				seen[h] = true
				hidden = append(hidden, h)
			}
		}
		t.Hidden = hidden
		if t.Sort != "" && !reportViewKeyOK(t.Sort) {
			return out, fmt.Errorf("%w: sort %q", ErrReportViewInvalid, t.Sort)
		}
		switch t.Dir {
		case "":
			if t.Sort != "" {
				t.Dir = "asc"
			}
		case "asc", "desc":
			if t.Sort == "" {
				t.Dir = ""
			}
		default:
			return out, fmt.Errorf("%w: dir must be asc or desc", ErrReportViewInvalid)
		}
		t.Q = strings.TrimSpace(t.Q)
		if len(t.Q) > reportViewMaxQuery || strings.ContainsRune(t.Q, 0) {
			return out, fmt.Errorf("%w: search too long", ErrReportViewInvalid)
		}
		if len(t.Hidden) == 0 && t.Sort == "" && t.Q == "" {
			continue
		}
		out.Tables[k] = t
	}
	return out, nil
}

// ReportViewFor returns userID's saved view of report reportID (nil: none).
func (s *Store) ReportViewFor(ctx context.Context, userID, reportID string) (*ReportView, error) {
	var raw, at string
	err := s.queryRow(ctx, `SELECT view_json, updated_at FROM report_view_pref WHERE user_id=? AND report_id=?`, userID, reportID).Scan(&raw, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, reportError(err)
	}
	v := &ReportView{}
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		return nil, nil // an unreadable view is treated as none
	}
	v.UpdatedAt = ParseTime(at)
	if v.Tables == nil {
		v.Tables = map[string]ReportTableView{}
	}
	return v, nil
}

// SaveReportView stores userID's view of reportID (validated); an empty
// view removes it.
func (s *Store) SaveReportView(ctx context.Context, userID, reportID string, v ReportView) (*ReportView, error) {
	v, err := NormalizeReportView(v)
	if err != nil {
		return nil, err
	}
	if len(v.Tables) == 0 {
		return nil, s.DeleteReportView(ctx, userID, reportID)
	}
	b, err := json.Marshal(ReportView{Tables: v.Tables})
	if err != nil {
		return nil, err
	}
	if len(b) > reportViewMaxEncoded {
		return nil, fmt.Errorf("%w: too large", ErrReportViewInvalid)
	}
	now := time.Now().UTC()
	err = s.exec(ctx, `INSERT INTO report_view_pref(user_id,report_id,view_json,updated_at) VALUES(?,?,?,?)
		ON CONFLICT(user_id,report_id) DO UPDATE SET view_json=excluded.view_json, updated_at=excluded.updated_at`, userID, reportID, string(b), FormatTime(now))
	if err != nil {
		return nil, reportError(err)
	}
	v.UpdatedAt = now
	return &v, nil
}

// DeleteReportView removes userID's view of reportID ("Reset view").
func (s *Store) DeleteReportView(ctx context.Context, userID, reportID string) error {
	return reportError(s.exec(ctx, `DELETE FROM report_view_pref WHERE user_id=? AND report_id=?`, userID, reportID))
}

// --- schedule parameter values -----------------------------------------------------

// saveReportScheduleParams stores (or clears) a schedule's values.
func (s *Store) saveReportScheduleParams(ctx context.Context, scheduleID string, v *reporting.ParameterValues) error {
	if v == nil || v.Empty() {
		return s.exec(ctx, `DELETE FROM report_schedule_param WHERE schedule_id=?`, scheduleID)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.exec(ctx, `INSERT INTO report_schedule_param(schedule_id,values_json) VALUES(?,?)
		ON CONFLICT(schedule_id) DO UPDATE SET values_json=excluded.values_json`, scheduleID, string(b))
}

// fillReportScheduleParams adds each schedule's parameter values.
func (s *Store) fillReportScheduleParams(ctx context.Context, list []ReportSchedule) error {
	if len(list) == 0 {
		return nil
	}
	rows, err := s.query(ctx, `SELECT schedule_id, values_json FROM report_schedule_param`)
	if err != nil {
		return reportError(err)
	}
	defer rows.Close()
	vals := map[string]*reporting.ParameterValues{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return reportError(err)
		}
		v := &reporting.ParameterValues{}
		if json.Unmarshal([]byte(raw), v) == nil {
			vals[id] = v
		}
	}
	if err := rows.Err(); err != nil {
		return reportError(err)
	}
	for i := range list {
		list[i].Parameters = vals[list[i].ID]
	}
	return nil
}

// reportScheduleDefinition is the definition a schedule runs: the saved
// one with the schedule's parameter values applied (checked against the
// owner's access like a person's run).
func (s *Store) reportScheduleDefinition(ctx context.Context, v ReportSchedule, saved reporting.Definition) (reporting.Definition, error) {
	if len(saved.Parameters) == 0 {
		return saved, nil
	}
	if v.Parameters == nil {
		return saved, &ReportParameterError{Message: "This schedule has no values for the report's parameters."}
	}
	return s.ResolveReportParameters(ctx, v.OwnerUserID, saved, *v.Parameters)
}
