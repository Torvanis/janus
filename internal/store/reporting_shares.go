package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Sharing a completed run (0101). A share names who may open the run: one
// person, a team's members, or everyone in the organization, until it
// expires or is revoked. A share never widens access: the viewer sees the
// run only when their own access covers its data (ReportScopeCovers). The
// exception is a snapshot share, which only an administrator can create:
// its viewers see the run as it is, regardless of their own access, and
// every such share is audited and labeled.

// Share targets.
const (
	ReportShareUser = "user"
	ReportShareTeam = "team"
	ReportShareOrg  = "organization"
)

// ReportShare is one share of a run.
type ReportShare struct {
	ID            string     `json:"id"`
	RunID         string     `json:"run_id"`
	CreatedBy     string     `json:"created_by"`
	CreatedByName string     `json:"created_by_name"`
	TargetType    string     `json:"target_type"`
	TargetID      string     `json:"target_id"`
	TargetName    string     `json:"target_name"`
	Snapshot      bool       `json:"snapshot"`
	ExpiresAt     time.Time  `json:"expires_at"`
	CreatedAt     time.Time  `json:"created_at"`
	RevokedAt     *time.Time `json:"revoked_at"`
	RevokedBy     string     `json:"revoked_by,omitempty"`
	// ReportName is the run's report name (for "shared with me" lists).
	ReportName string `json:"report_name,omitempty"`
}

// Active reports whether the share still grants viewing at now.
func (v ReportShare) Active(now time.Time) bool {
	return v.RevokedAt == nil && v.ExpiresAt.After(now)
}

const reportShareColumns = `id,run_id,created_by,target_type,target_id,snapshot,expires_at,created_at,revoked_at,revoked_by`

func scanReportShare(scan func(...any) error) (*ReportShare, error) {
	var v ReportShare
	var snap int
	var exp, created, revoked string
	if err := scan(&v.ID, &v.RunID, &v.CreatedBy, &v.TargetType, &v.TargetID, &snap, &exp, &created, &revoked, &v.RevokedBy); err != nil {
		return nil, err
	}
	v.Snapshot = snap != 0
	v.ExpiresAt, v.CreatedAt, v.RevokedAt = ParseTime(exp), ParseTime(created), optionalTime(revoked)
	return &v, nil
}

// CreateReportShare validates and stores a share. days is the lifetime
// (0 = the default); it may not exceed the configured maximum.
func (s *Store) CreateReportShare(ctx context.Context, v *ReportShare, days int) error {
	set := s.reportDeliveryOrDefault(ctx)
	if days == 0 {
		days = set.ShareDefaultDays
	}
	if days < 1 || days > set.ShareMaxDays {
		return &ValidationError{Message: "Choose 1 to " + strconv.Itoa(set.ShareMaxDays) + " days"}
	}
	v.TargetID = strings.TrimSpace(v.TargetID)
	switch v.TargetType {
	case ReportShareUser:
		u, err := s.UserByID(ctx, v.TargetID)
		if err != nil || !u.IsActive {
			return &ValidationError{Message: "Choose an active person"}
		}
	case ReportShareTeam:
		t, err := s.TeamByID(ctx, v.TargetID)
		if err != nil || !t.ArchivedAt.IsZero() {
			return &ValidationError{Message: "Choose an active team"}
		}
	case ReportShareOrg:
		v.TargetID = ""
	default:
		return &ValidationError{Message: "Share with a person, a team or the organization"}
	}
	run, err := s.ReportRunByID(ctx, v.RunID)
	if err != nil {
		return err
	}
	if run.Status != "complete" {
		return &ValidationError{Message: "Only a finished report can be shared"}
	}
	now := time.Now().UTC()
	v.ID, v.CreatedAt, v.ExpiresAt = NewID(), now, now.Add(time.Duration(days)*24*time.Hour)
	if run.ExpiresAt.Before(v.ExpiresAt) {
		// A share cannot outlive the result it points at.
		v.ExpiresAt = run.ExpiresAt
	}
	return s.exec(ctx, `INSERT INTO report_share(`+reportShareColumns+`) VALUES (?,?,?,?,?,?,?,?,'','')`, v.ID, v.RunID, v.CreatedBy, v.TargetType, v.TargetID, boolInt(v.Snapshot), FormatTime(v.ExpiresAt), FormatTime(now))
}

// ReportShareByID reads one share.
func (s *Store) ReportShareByID(ctx context.Context, id string) (*ReportShare, error) {
	v, err := scanReportShare(s.queryRow(ctx, `SELECT `+reportShareColumns+` FROM report_share WHERE id=?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.fillReportShareNames(ctx, v)
	return v, nil
}

func (s *Store) fillReportShareNames(ctx context.Context, v *ReportShare) {
	if u, err := s.UserByID(ctx, v.CreatedBy); err == nil {
		v.CreatedByName = firstNonBlank(u.Name, u.Email)
	}
	switch v.TargetType {
	case ReportShareUser:
		if u, err := s.UserByID(ctx, v.TargetID); err == nil {
			v.TargetName = firstNonBlank(u.Name, u.Email)
		}
	case ReportShareTeam:
		if t, err := s.TeamByID(ctx, v.TargetID); err == nil {
			v.TargetName = t.Name
		}
	case ReportShareOrg:
		v.TargetName = "Everyone in the organization"
	}
}

func firstNonBlank(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// ListReportShares lists a run's active shares (newest first).
func (s *Store) ListReportShares(ctx context.Context, runID string) ([]ReportShare, error) {
	return s.listReportShares(ctx, ` WHERE run_id=? AND revoked_at='' AND expires_at>? ORDER BY created_at DESC,id`, runID, FormatTime(time.Now().UTC()))
}

func (s *Store) listReportShares(ctx context.Context, where string, args ...any) ([]ReportShare, error) {
	rows, err := s.query(ctx, `SELECT `+reportShareColumns+` FROM report_share`+where, args...)
	if err != nil {
		return nil, err
	}
	out := []ReportShare{}
	for rows.Next() {
		v, err := scanReportShare(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, *v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for i := range out {
		s.fillReportShareNames(ctx, &out[i])
	}
	return out, nil
}

// RevokeReportShare ends a share now.
func (s *Store) RevokeReportShare(ctx context.Context, id, by string) error {
	var got string
	err := s.queryRow(ctx, `UPDATE report_share SET revoked_at=?,revoked_by=? WHERE id=? AND revoked_at='' RETURNING id`, FormatTime(time.Now().UTC()), by, id).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		if _, e := s.ReportShareByID(ctx, id); e != nil {
			return e
		}
		return ErrReportConflict
	}
	return err
}

// reportShareTargets reports whether a share names the viewer.
func (s *Store) reportShareTargets(ctx context.Context, v ReportShare, viewerID string) bool {
	switch v.TargetType {
	case ReportShareUser:
		return v.TargetID == viewerID
	case ReportShareTeam:
		_, err := s.TeamRole(ctx, v.TargetID, viewerID)
		return err == nil
	case ReportShareOrg:
		return true
	}
	return false
}

// ReportShareAccess is how a viewer may reach a run through its shares.
type ReportShareAccess struct {
	// Share is the share that grants viewing (snapshot shares first), or
	// the first share naming the viewer when none grants it.
	Share *ReportShare
	// Allowed: the viewer may see the run.
	Allowed bool
	// ScopeDenied: a share names the viewer, but their own access does not
	// cover the run's data and no snapshot share applies.
	ScopeDenied bool
}

// ReportShareAccessFor resolves a viewer's access to a run through active
// shares. A person who is not named by any active share gets the zero
// value.
func (s *Store) ReportShareAccessFor(ctx context.Context, run *ReportRun, viewerID string) (ReportShareAccess, error) {
	u, err := s.UserByID(ctx, viewerID)
	if err != nil || !u.IsActive {
		return ReportShareAccess{}, nil
	}
	shares, err := s.ListReportShares(ctx, run.ID)
	if err != nil {
		return ReportShareAccess{}, err
	}
	var named *ReportShare
	for i := range shares {
		v := shares[i]
		if !s.reportShareTargets(ctx, v, viewerID) {
			continue
		}
		if v.Snapshot {
			return ReportShareAccess{Share: &v, Allowed: true}, nil
		}
		if named == nil {
			named = &v
		}
	}
	if named == nil {
		return ReportShareAccess{}, nil
	}
	if s.ReportScopeCovers(ctx, viewerID, run) {
		return ReportShareAccess{Share: named, Allowed: true}, nil
	}
	return ReportShareAccess{Share: named, ScopeDenied: true}, nil
}

// ReportSharesForViewer lists active shares that name the viewer, newest
// first, with the report name.
func (s *Store) ReportSharesForViewer(ctx context.Context, viewerID string) ([]ReportShare, error) {
	all, err := s.listReportShares(ctx, ` WHERE revoked_at='' AND expires_at>? AND (target_type='organization' OR (target_type='user' AND target_id=?) OR (target_type='team' AND target_id IN (SELECT team_id FROM team_member WHERE user_id=?))) ORDER BY created_at DESC,id LIMIT 200`, FormatTime(time.Now().UTC()), viewerID, viewerID)
	if err != nil {
		return nil, err
	}
	out := make([]ReportShare, 0, len(all))
	for _, v := range all {
		if v.CreatedBy == viewerID {
			continue
		}
		if run, err := s.ReportRunByID(ctx, v.RunID); err == nil {
			v.ReportName = run.Definition.Name
		}
		out = append(out, v)
	}
	return out, nil
}
