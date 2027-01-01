package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// A person who was moved or renamed in the directory keeps the account: found
// by the directory's permanent id, or by its email when it has none.
func TestDirectoryPersonKeepsTheAccountAfterAMove(t *testing.T) {
	dir := fixtureDirectory(ldapURL(t))
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	ctx := context.Background()
	signIn := func(cn string) *store.User {
		t.Helper()
		dir["user_filter"] = "(&(objectClass=posixAccount)(cn=" + cn + ")(|(mail={login})(cn=*)))"
		if rec := h.do(http.MethodPut, "/api/v1/admin/directory", dir); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
		rec := h.jsonPost("/auth/local/login", map[string]any{"email": cn + "@example.com", "password": "pw-ada"}, nil)
		if rec.Code != http.StatusOK {
			t.Fatal(cn, rec.Code, rec.Body)
		}
		id := decodeBody(t, h.withSession(http.MethodGet, "/api/v1/me", nil, rec.Result().Cookies()))["id"].(string)
		u, err := h.store.UserByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	const uuid = "ldap:id:0d7f3c5a-1111-4222-8333-444455556666"
	for _, person := range []string{"grace", "hedy"} {
		first, moved := signIn(person), signIn(person+"-moved")
		if first.ID != moved.ID {
			t.Errorf("%s has a second account after the move: %s, then %s", person, first.AuthID, moved.AuthID)
		}
		if (person == "hedy") != (moved.AuthID == uuid) {
			t.Errorf("%s is known as %q", person, moved.AuthID)
		}
	}
	// An account from before the update is still tied to the DN.
	hedy, err := h.store.UserByAuthID(ctx, uuid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`UPDATE app_user SET auth_provider_id = 'ldap:cn=hedy,ou=staff,dc=example,dc=com', email = 'hedy@example.com' WHERE id = ?`, hedy.ID); err != nil {
		t.Fatal(err)
	}
	if u := signIn("hedy"); u.ID != hedy.ID || u.AuthID != uuid {
		t.Errorf("the account from before the update became %s %q", u.ID, u.AuthID)
	}
	// Somebody else who gets an old address is not that person.
	other, err := h.store.DirectorySubject(ctx, "another-id", "cn=new,dc=example,dc=com", "hedy@example.com")
	if err != nil || other != "ldap:id:another-id" {
		t.Errorf("%q %v", other, err)
	}
	if u, err := h.store.UserByID(ctx, hedy.ID); err != nil || u.AuthID != uuid {
		t.Errorf("a new person with an old address took the account: %+v %v", u, err)
	}
}
