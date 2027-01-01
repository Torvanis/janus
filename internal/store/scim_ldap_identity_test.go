package store

import (
	"errors"
	"testing"
)

// "Synced people sign in with: LDAP". Sync may name a person by the entry's
// permanent id or by its DN, written in any case; both are the person who signs
// in through the directory. On SQLite, and on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestLDAPPersonIsTheSyncedPerson(t *testing.T) {
	const guid, dn = "0d7f3c5a-1111-4222-8333-444455556666", "cn=ada,ou=staff,dc=example,dc=com"
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		if err := s.SetSCIMSignInProvider(ctx, SCIMProviderLDAP); err != nil {
			t.Fatal(err)
		}
		sync := func(name, external string) (string, error) {
			saved, err := s.SaveSCIMResource(ctx, "Users", "", map[string]any{"userName": name, "externalId": external, "active": true})
			if err != nil {
				return "", err
			}
			return saved["id"].(string), nil
		}
		reset := func() {
			for _, q := range []string{`DELETE FROM scim_resource`, `DELETE FROM app_user`} {
				if err := s.exec(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
		}
		for name, c := range map[string]struct{ id, external string }{
			"DN, no permanent id":    {"", dn},
			"DN as Windows shows it": {"", "CN=Ada,OU=Staff,DC=example,DC=com"},
			"permanent id":           {guid, guid},
			"permanent id, capitals": {guid, "0D7F3C5A-1111-4222-8333-444455556666"},
			"permanent id, sync: DN": {guid, "CN=Ada,OU=Staff,DC=example,DC=com"},
		} {
			// The directory added the person first.
			synced, err := sync("ada", c.external)
			if err != nil {
				t.Fatal(name, err)
			}
			subject, err := s.DirectorySubject(ctx, c.id, dn, "ada@example.com")
			if err != nil {
				t.Fatal(name, err)
			}
			if u, err := s.ClaimSCIMIdentity(ctx, SCIMProviderLDAP, subject, "ada@example.com", true, dn); err != nil || u.ID != synced || u.AuthID != subject {
				t.Errorf("%s: signed in as %+v, %v; the synced account is %s", name, u, err, synced)
			}
			reset()
		}
		for name, external := range map[string]string{"by permanent id": "0D7F3C5A-1111-4222-8333-444455556666", "by the prefixed id": "ldap:id:" + guid} {
			// The person signed in before the directory added them.
			u, _, err := s.UpsertUserFromIdentity(ctx, "ldap:id:"+guid, "ada@example.com", "Ada", false, false)
			if err != nil {
				t.Fatal(err)
			}
			if synced, err := sync("ada", external); err != nil || synced != u.ID {
				t.Errorf("%s: sync made %s (%v) beside the account %s", name, synced, err, u.ID)
			}
			reset()
		}
		// Two synced people for one entry: no telling which.
		for person, external := range map[string]string{"ada": guid, "ada2": dn} {
			if _, err := sync(person, external); err != nil {
				t.Fatal(err)
			}
		}
		var refused *SCIMStoreError
		if u, err := s.ClaimSCIMIdentity(ctx, SCIMProviderLDAP, "ldap:id:"+guid, "ada@example.com", true, dn); !errors.As(err, &refused) {
			t.Errorf("one entry, two synced people: %+v, %v", u, err)
		}
		// Nobody else's sign-in reads those names.
		if u, err := s.ClaimSCIMIdentity(ctx, "", guid, "eve@example.com", true, dn); err == nil {
			t.Errorf("a person of the main provider got %+v", u)
		}
	})
}
