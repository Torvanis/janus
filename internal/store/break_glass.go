package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// BreakGlass is what directory sync is told about the administrators it must
// never lock out, and where it notes what it did not do to them. Such an
// account is one Listed names (JANUS_BOOTSTRAP_ADMIN_EMAILS), or the
// administrator made by first-run setup, which the store recognizes itself.
type BreakGlass struct {
	Listed func(*User) bool
	Kept   []BreakGlassKept
}

// BreakGlassKept is one account a sync request did not change as asked.
type BreakGlassKept struct {
	User   *User
	Asked  []string // SyncSwitchOff, SyncDelete, SyncNewAddress
	Reason string   // BreakGlassListed or BreakGlassFirstRun
}

// What directory sync asked for, and why the account is a break-glass one.
const (
	SyncSwitchOff  = "switch_off"
	SyncDelete     = "delete"
	SyncNewAddress = "change_address"

	BreakGlassListed   = "address on JANUS_BOOTSTRAP_ADMIN_EMAILS"
	BreakGlassFirstRun = "administrator created by first-run setup"
)

// reason says why the person is a break-glass administrator, "" for anybody
// else.
func (g *BreakGlass) reason(ctx context.Context, s *Store, u *User) (string, error) {
	if g != nil && g.Listed != nil && g.Listed(u) {
		return BreakGlassListed, nil
	}
	first, err := s.isFirstRunAdmin(ctx, u)
	if err != nil || !first {
		return "", err
	}
	return BreakGlassFirstRun, nil
}

func (g *BreakGlass) kept(u *User, reason string, asked ...string) {
	if g != nil && len(asked) > 0 {
		g.Kept = append(g.Kept, BreakGlassKept{User: u, Asked: asked, Reason: reason})
	}
}

// oneBreakGlass reads the optional last argument of the sync methods.
func oneBreakGlass(guard []*BreakGlass) *BreakGlass {
	if len(guard) == 0 {
		return nil
	}
	return guard[0]
}

// isFirstRunAdmin recognizes the administrator CreateFirstAdmin made; nothing
// on the account says so. Either of two facts proves it:
//
//   - It is a Janus account and no account is older. Only an administrator who
//     is already there can make any other Janus account, and account rows are
//     never removed, so the oldest one can only come from first-run setup.
//   - Setup's own audit entry. It covers a gateway where people had signed in
//     some other way before setup ran, for as long as the audit log is kept.
//
// Somebody an administrator has since made an ordinary user does not count.
func (s *Store) isFirstRunAdmin(ctx context.Context, u *User) (bool, error) {
	if u.Role != RoleAdmin || !strings.HasPrefix(u.AuthID, LocalAuthPrefix) {
		return false, nil
	}
	var older, audited int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM app_user WHERE created_at < (SELECT created_at FROM app_user WHERE id = ?)`, u.ID).Scan(&older); err != nil {
		return false, err
	}
	if older == 0 {
		return true, nil
	}
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE actor_user_id = ? AND resource_id = ? AND action = 'user_created' AND new_value LIKE '%"source":"local_setup"%'`, u.ID, u.ID).Scan(&audited)
	return audited > 0, err
}

// scimAskedOff marks a stored resource whose person the directory wants off
// but Janus kept. It never leaves the store. Without it a later change of,
// say, the name would be saved with the active=true that was reported, and
// would switch the account back on after an administrator switched it off.
const scimAskedOff = "janusAskedOff"

// scimReported turns a stored resource into the one the directory sees.
func (s *Store) scimReported(ctx context.Context, r map[string]any) error {
	if _, marked := r[scimAskedOff]; !marked {
		return nil
	}
	delete(r, scimAskedOff)
	u, err := s.UserByID(ctx, scimString(r, "id"))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	r["active"] = u.IsActive
	return nil
}

// keepFromSCIMDelete reports whether a directory DELETE leaves the person
// alone. The resource stays too, so that the directory still sees the account.
func (s *Store) keepFromSCIMDelete(ctx context.Context, guard *BreakGlass, id string) (bool, error) {
	u, err := s.UserByID(ctx, id)
	if err != nil {
		return false, err
	}
	reason, err := guard.reason(ctx, s, u)
	if err != nil || reason == "" {
		return false, err
	}
	r, err := s.scimStored(ctx, "Users", id)
	if err != nil {
		return false, err
	}
	r[scimAskedOff] = true
	body, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	guard.kept(u, reason, SyncDelete)
	return true, s.exec(ctx, `UPDATE scim_resource SET body_json=?,updated_at=? WHERE kind='Users' AND id=?`, string(body), FormatTime(nowUTC()), id)
}
