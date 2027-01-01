package store

import (
	"context"
	"errors"
	"strings"
)

// ldapByID starts the sign-in id of a directory person known by the permanent
// id of their entry; without one it is "ldap:" and the DN.
const ldapByID = "ldap:id:"

// DirectorySubject returns the sign-in id (auth_provider_id) of a person the
// LDAP directory has just let in, and moves their account to it when it still
// has an older one: the DN from before Janus kept the directory's permanent
// id, or, after a rename or move, the previous DN. id is empty when the
// directory gives no permanent id; the person is then found by the directory's
// email. An account that already has a permanent id belongs to that entry only.
func (s *Store) DirectorySubject(ctx context.Context, id, dn, email string) (string, error) {
	byDN := "ldap:" + dn
	want := byDN
	if id != "" {
		want = ldapByID + id
	}
	err := s.modelTx(ctx, func(s *Store) error {
		if err := s.lockTeamMembership(ctx); err != nil {
			return err
		}
		if _, err := s.UserByAuthID(ctx, want); !errors.Is(err, ErrNotFound) {
			return err // found, or the database failed
		}
		u, err := s.UserByAuthID(ctx, byDN)
		if errors.Is(err, ErrNotFound) {
			var ids []string
			ids, err = s.teamStringIDs(ctx, `SELECT id FROM app_user WHERE LOWER(TRIM(email)) = ?
				AND auth_provider_id LIKE 'ldap:%' AND auth_provider_id NOT LIKE 'ldap:id:%' ORDER BY id`, strings.ToLower(strings.TrimSpace(email)))
			if err != nil || len(ids) != 1 {
				return err // none, or no telling which
			}
			u, err = s.UserByID(ctx, ids[0])
		}
		if err != nil {
			return err
		}
		return s.exec(ctx, `UPDATE app_user SET auth_provider_id = ? WHERE id = ?`, want, u.ID)
	})
	return want, err
}
