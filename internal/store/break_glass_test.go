package store

import (
	"context"
	"strings"
	"testing"
)

// listedAddress is a guard for one address, as the server builds it.
func listedAddress(email string) *BreakGlass {
	return &BreakGlass{Listed: func(u *User) bool { return strings.EqualFold(u.Email, email) }}
}

func mustUser(t *testing.T, s *Store, id string) *User {
	t.Helper()
	u, err := s.UserByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// syncUser saves a person as the directory sends them.
func syncUser(t *testing.T, s *Store, guard *BreakGlass, id, name string, active bool) map[string]any {
	t.Helper()
	r, err := s.SaveSCIMResource(t.Context(), "Users", id, map[string]any{"userName": name, "active": active}, guard)
	if err != nil {
		t.Fatalf("sync %s active=%v: %v", name, active, err)
	}
	if _, leaked := r[scimAskedOff]; leaked {
		t.Fatalf("the internal mark reaches the directory: %v", r)
	}
	return r
}

func liveTokens(t *testing.T, s *Store, userID string) int {
	t.Helper()
	var n int
	if err := s.queryRow(t.Context(), `SELECT COUNT(*) FROM api_token WHERE user_id=? AND revoked_at=''`, userID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Whatever the directory sends, in whatever order, the break-glass
// administrator keeps account, address, role and tokens. Another administrator
// loses all of it, as somebody who leaves must. On SQLite, and on PostgreSQL
// when JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestDirectorySyncKeepsTheBreakGlassAdministrator(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		firstRun, err := s.CreateFirstAdmin(ctx, "setup@example.com", "Setup", "first-admin-password")
		if err != nil {
			t.Fatal(err)
		}
		listed, _, err := s.UpsertUserFromIdentity(ctx, "sub-listed", "owner@example.com", "Owner", true, false)
		if err != nil {
			t.Fatal(err)
		}
		other, _, err := s.UpsertUserFromIdentity(ctx, "sub-other", "other@example.com", "Other", true, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			u    *User
			kept string
		}{{firstRun, BreakGlassFirstRun}, {listed, BreakGlassListed}, {other, ""}} {
			if _, _, err := s.CreateToken(ctx, c.u.ID, "key"); err != nil {
				t.Fatal(err)
			}
			guard := listedAddress("owner@example.com")
			check := func(step string, r map[string]any, asked string) {
				t.Helper()
				u := mustUser(t, s, c.u.ID)
				if c.kept == "" {
					if u.IsActive || liveTokens(t, s, u.ID) != 0 || r["active"] != false || len(guard.Kept) != 0 {
						t.Errorf("%s: %s keeps access: active=%v reported=%v kept=%+v", step, c.u.Email, u.IsActive, r["active"], guard.Kept)
					}
					return
				}
				if !u.IsActive || u.Email != c.u.Email || !u.IsAdmin() || u.DeletedAt != nil || liveTokens(t, s, u.ID) != 1 {
					t.Errorf("%s: %s: active=%v email=%s role=%s tokens=%d", step, c.u.Email, u.IsActive, u.Email, u.Role, liveTokens(t, s, u.ID))
				}
				if r["active"] != true {
					t.Errorf("%s: the directory is told active=%v", step, r["active"])
				}
				if len(guard.Kept) != 1 || guard.Kept[0].Reason != c.kept || strings.Join(guard.Kept[0].Asked, ",") != asked {
					t.Errorf("%s: noted %+v, want %s because of %s", step, guard.Kept, asked, c.kept)
				}
				guard.Kept = nil
			}
			r := syncUser(t, s, guard, "", c.u.Email, false)
			if r["id"] != c.u.ID {
				t.Fatalf("sync made another account: %v", r)
			}
			check("added as inactive", r, SyncSwitchOff)
			if c.kept == "" {
				continue
			}
			check("switched off", syncUser(t, s, guard, c.u.ID, c.u.Email, false), SyncSwitchOff)
			check("renamed", syncUser(t, s, guard, c.u.ID, "elsewhere-"+c.u.Email, true), SyncNewAddress)
			check("switched off after the rename", syncUser(t, s, guard, c.u.ID, "elsewhere-"+c.u.Email, false), SyncNewAddress+","+SyncSwitchOff)
			if err := s.DeleteSCIMResource(ctx, "Users", c.u.ID, guard); err != nil {
				t.Fatal(err)
			}
			seen, err := s.SCIMResource(ctx, "Users", c.u.ID)
			if err != nil {
				t.Fatalf("after the delete the directory no longer sees the account: %v", err)
			}
			check("deleted", seen, SyncDelete)
		}
		all, err := s.ListSCIMResources(ctx, "Users")
		if err != nil || len(all) != 3 {
			t.Fatal(len(all), err)
		}
		for _, r := range all {
			if _, leaked := r[scimAskedOff]; leaked || r["active"] != (r["id"] != other.ID) {
				t.Errorf("listed as %v", r)
			}
		}
	})
}

// A listed address the directory adds as inactive, before its owner ever
// signed in, would refuse the owner at the door.
func TestListedAddressIsNotProvisionedSwitchedOff(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		guard := listedAddress("owner@example.com")
		r := syncUser(t, s, guard, "", "owner@example.com", false)
		if id := r["id"].(string); !mustUser(t, s, id).IsActive || len(guard.Kept) != 1 {
			t.Errorf("added switched off: %v, noted %+v", r, guard.Kept)
		}
		if r := syncUser(t, s, guard, "", "leaver@example.com", false); mustUser(t, s, r["id"].(string)).IsActive {
			t.Error("somebody else was added switched on")
		}
		// Not used yet, so the directory may rename it; from then on it is an
		// account like any other.
		id := r["id"].(string)
		syncUser(t, s, guard, id, "renamed@example.com", false)
		if u := mustUser(t, s, id); u.Email != "renamed@example.com" || u.IsActive {
			t.Errorf("an unused account after the rename: %s active=%v", u.Email, u.IsActive)
		}
	})
}

// An administrator's own switch wins. What Janus kept on must not come back on
// through a later, unrelated change, and a delete does not start the purge.
func TestSyncDoesNotUndoSwitchingTheBreakGlassAdministratorOffByHand(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		owner, _, err := s.UpsertUserFromIdentity(ctx, "sub-owner", "owner@example.com", "Owner", true, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.UpsertUserFromIdentity(ctx, "sub-second", "second@example.com", "Second", true, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.CreateToken(ctx, owner.ID, "key"); err != nil {
			t.Fatal(err)
		}
		guard := listedAddress("owner@example.com")
		syncUser(t, s, guard, "", "owner@example.com", false)
		if err := s.UpdateUserAndTeams(ctx, owner.ID, RoleAdmin, false, nil); err != nil {
			t.Fatal(err)
		}
		if seen, err := s.SCIMResource(ctx, "Users", owner.ID); err != nil || seen["active"] != false {
			t.Errorf("the directory sees %v, %v; the account is off", seen["active"], err)
		}
		rename := func(m map[string]any) (map[string]any, error) { m["displayName"] = "New Name"; return m, nil }
		if _, err := s.UpdateSCIMResource(ctx, "Users", owner.ID, rename, guard); err != nil {
			t.Fatal(err)
		}
		if u := mustUser(t, s, owner.ID); u.IsActive || u.Name != "New Name" {
			t.Errorf("after a change of name: active=%v name=%q", u.IsActive, u.Name)
		}
		if err := s.DeleteSCIMResource(ctx, "Users", owner.ID, guard); err != nil {
			t.Fatal(err)
		}
		if u := mustUser(t, s, owner.ID); u.IsActive || u.DeletedAt != nil || liveTokens(t, s, owner.ID) != 1 {
			t.Errorf("after a delete: active=%v deleted=%v tokens=%d", u.IsActive, u.DeletedAt, liveTokens(t, s, owner.ID))
		}
	})
}

// Nothing on the account says that first-run setup made it.
func TestFirstRunAdministratorIsRecognized(t *testing.T) {
	const password = "first-admin-password"
	for name, c := range map[string]struct {
		want  bool
		setup func(ctx context.Context, s *Store) (*User, error)
	}{
		"setup on an empty gateway": {true, func(ctx context.Context, s *Store) (*User, error) {
			u, err := s.CreateFirstAdmin(ctx, "a@example.com", "", password)
			if err != nil {
				return nil, err
			}
			_, err = s.CreateLocalUser(ctx, "b@example.com", "", password, true)
			return u, err
		}},
		"setup after people had signed in": {true, func(ctx context.Context, s *Store) (*User, error) {
			if _, _, err := s.UpsertUserFromIdentity(ctx, "sub", "sso@example.com", "", false, false); err != nil {
				return nil, err
			}
			u, err := s.CreateFirstAdmin(ctx, "a@example.com", "", password)
			if err != nil {
				return nil, err
			}
			return u, s.AppendAudit(ctx, &AuditEntry{ActorUserID: u.ID, ActorLabel: u.Email, Action: "user_created", ResourceType: "user", ResourceID: u.ID,
				NewValue: `{"email":"a@example.com","role":"admin","source":"local_setup"}`})
		}},
		"made an ordinary user since": {false, func(ctx context.Context, s *Store) (*User, error) {
			u, err := s.CreateFirstAdmin(ctx, "a@example.com", "", password)
			if err != nil {
				return nil, err
			}
			return u, s.UpdateUser(ctx, u.ID, RoleUser, true)
		}},
		"the first Janus account, made by an administrator": {false, func(ctx context.Context, s *Store) (*User, error) {
			if _, _, err := s.UpsertUserFromIdentity(ctx, "sub", "sso@example.com", "", true, false); err != nil {
				return nil, err
			}
			return s.CreateLocalUser(ctx, "a@example.com", "", password, true)
		}},
		"the oldest account, from a sign-in provider": {false, func(ctx context.Context, s *Store) (*User, error) {
			u, _, err := s.UpsertUserFromIdentity(ctx, "sub", "sso@example.com", "", true, false)
			return u, err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s *Store) {
				u, err := c.setup(t.Context(), s)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := s.isFirstRunAdmin(t.Context(), mustUser(t, s, u.ID)); err != nil || got != c.want {
					t.Errorf("recognized = %v, %v; want %v", got, err, c.want)
				}
			})
		})
	}
}

// What a new issuer behind a slug would touch.
func TestAccountsFromProviderCountsWhoeverIsTiedToTheSlug(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		for _, sub := range []string{"gitlab:1", "gitlab:2", "gitlab-eu:1", "1"} {
			if _, _, err := s.UpsertUserFromIdentity(ctx, sub, NewID()+"@example.com", "", false, false); err != nil {
				t.Fatal(err)
			}
		}
		for name, external := range map[string]string{"synced@example.com": "3", "no-id@example.com": ""} {
			if _, err := s.SaveSCIMResource(ctx, "Users", "", map[string]any{"userName": name, "externalId": external}); err != nil {
				t.Fatal(err)
			}
		}
		count := func(want int) {
			t.Helper()
			if n, err := s.AccountsFromProvider(ctx, "gitlab"); err != nil || n != want {
				t.Errorf("accounts = %d, %v; want %d", n, err, want)
			}
		}
		count(2)
		if err := s.putSystemSetting(ctx, SettingSCIMSignInProvider, "gitlab"); err != nil {
			t.Fatal(err)
		}
		count(3)
	})
}
