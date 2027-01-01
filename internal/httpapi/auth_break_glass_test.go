package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// An administrator through an SSO group signs in with the break-glass
// password: they are still an administrator, and still in their groups.
func TestPasswordSignInKeepsSSOGroupsAndGroupAdmin(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.server.Config.AdminGroups = []string{"janus-admins"}
	u := signIn(t, h, &auth.Identity{Subject: "sso-1", Email: "ada@example.com", Name: "Ada", EmailVerified: true, Groups: []string{"janus-admins", "eng"}})
	if _, err := h.store.DB().Exec(`DELETE FROM model_grant`); err != nil {
		t.Fatal(err)
	}
	eng, err := h.store.EnsureGroup(ctx, "eng", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, h.model.ID, store.ModelKindModel, store.GranteeGroup, eng.ID); err != nil {
		t.Fatal(err)
	}
	_, key, err := h.store.CreateToken(ctx, u.ID, "agent")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetPassword(ctx, u.ID, "break-glass-pass-1", false); err != nil {
		t.Fatal(err)
	}
	rec := h.jsonPost("/auth/local/login", map[string]any{"email": "ada@example.com", "password": "break-glass-pass-1"}, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	if r := h.withSession(http.MethodGet, "/api/v1/admin/users", nil, rec.Result().Cookies()); r.Code != 200 {
		t.Errorf("administration after the password sign-in = %d %s, want 200", r.Code, r.Body)
	}
	after, err := h.store.GroupIDsForUser(ctx, u.ID)
	if err != nil || len(after) != 2 {
		t.Errorf("groups after the password sign-in = %d (%v), want 2", len(after), err)
	}
	chat := map[string]any{"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}}}
	if r := h.doWithToken(key, http.MethodPost, "/v1/chat/completions", chat); r.Code != 200 {
		t.Errorf("their API key lost its model: %d %s", r.Code, r.Body)
	}

	// The provider still decides at the next SSO sign-in.
	u = signIn(t, h, &auth.Identity{Subject: "sso-1", Email: "ada@example.com", Name: "Ada", EmailVerified: true})
	after, _ = h.store.GroupIDsForUser(ctx, u.ID)
	if u.IsAdmin() || len(after) != 0 {
		t.Errorf("an SSO sign-in without groups left admin=%v groups=%d, want neither", u.IsAdmin(), len(after))
	}
}

// signInLocal signs in with a password and returns the cookies.
func signInLocal(t *testing.T, h *harness, email, password string) []*http.Cookie {
	t.Helper()
	rec := h.jsonPost("/auth/local/login", map[string]any{"email": email, "password": password}, nil)
	if rec.Code != 200 {
		t.Fatalf("sign in as %s = %d %s", email, rec.Code, rec.Body)
	}
	return rec.Result().Cookies()
}

// A temporary password opens a session that can only replace it.
func TestTemporaryPasswordMustBeReplacedFirst(t *testing.T) {
	h := newHarness(t)
	h.server.Sessions = auth.NewDBSessionStore(h.store, time.Hour, time.Hour)
	ctx := context.Background()
	u, err := h.store.CreateLocalUser(ctx, "new@example.com", "New", "temporary-pass-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`UPDATE local_credential SET must_change = 1 WHERE user_id = ?`, u.ID); err != nil {
		t.Fatal(err)
	}
	var ck []*http.Cookie
	for i := 0; i < 2; i++ { // the second sign-in is no way round it either
		ck = signInLocal(t, h, "new@example.com", "temporary-pass-1")
		for _, c := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/admin/users"}, {http.MethodPost, "/api/v1/tokens"}, {http.MethodGet, "/api/v1/tokens"},
			{http.MethodPatch, "/api/v1/me/preferences"}, {http.MethodPost, "/api/v1/me/local/totp/start"}, {http.MethodGet, "/v1/models"},
		} {
			r := h.withSession(c.method, c.path, map[string]any{"description": "x"}, ck)
			if r.Code != http.StatusForbidden || decode(t, r)["error"].(map[string]any)["code"] != "password_change_required" {
				t.Errorf("sign-in %d: %s %s = %d %s, want 403 password_change_required", i+1, c.method, c.path, r.Code, r.Body)
			}
		}
		if r := h.withSession(http.MethodGet, "/api/v1/me", nil, ck); r.Code != 200 || decode(t, r)["password_change_required"] != true {
			t.Fatalf("/me = %d %s, want password_change_required", r.Code, r.Body)
		}
	}
	change := func(password string) (int, []*http.Cookie) {
		r := h.withSession(http.MethodPut, "/api/v1/me/local/password", map[string]any{"new_password": password}, ck)
		return r.Code, r.Result().Cookies()
	}
	if code, _ := change("temporary-pass-1"); code != http.StatusBadRequest {
		t.Fatalf("keeping the temporary password = %d, want 400", code)
	}
	code, fresh := change("my-own-password-1")
	if code != 200 {
		t.Fatalf("choosing a new password = %d", code)
	}
	if r := h.withSession(http.MethodGet, "/api/v1/admin/users", nil, fresh); r.Code != 200 {
		t.Fatalf("administration after the change = %d %s", r.Code, r.Body)
	}
	if r := h.withSession(http.MethodGet, "/api/v1/me", nil, fresh); decode(t, r)["password_change_required"] != false {
		t.Fatalf("/me still asks for a new password: %s", r.Body)
	}
	if r := h.withSession(http.MethodGet, "/api/v1/me", nil, ck); r.Code != http.StatusUnauthorized {
		t.Fatalf("the first session after the change = %d, want 401", r.Code)
	}
}

// A password past the policy's maximum age opens the same kind of session;
// signing out of it works.
func TestExpiredPasswordMustBeReplacedFirst(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	u, err := h.store.CreateLocalUser(ctx, "old@example.com", "Old", "years-old-pass-1", false)
	if err != nil {
		t.Fatal(err)
	}
	pol := h.store.SecurityPolicy(ctx)
	pol.Passwords.MaxAgeDays = 60
	if err := h.store.PutSecurityPolicy(ctx, pol); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`UPDATE local_credential SET password_changed_at = ? WHERE user_id = ?`, store.FormatTime(time.Now().Add(-90*24*time.Hour)), u.ID); err != nil {
		t.Fatal(err)
	}
	ck := signInLocal(t, h, "old@example.com", "years-old-pass-1")
	if r := h.withSession(http.MethodGet, "/api/v1/tokens", nil, ck); r.Code != http.StatusForbidden {
		t.Fatalf("keys page with an expired password = %d %s, want 403", r.Code, r.Body)
	}
	if r := h.withSession(http.MethodPost, "/auth/logout", nil, ck); r.Code != 200 {
		t.Fatalf("sign out = %d %s", r.Code, r.Body)
	}
	if r := h.withSession(http.MethodGet, "/api/v1/me", nil, ck); r.Code != http.StatusUnauthorized {
		t.Fatalf("/me after signing out = %d, want 401", r.Code)
	}
}

// Somebody who signs in through SSO is not held up by a break-glass password
// an administrator just gave them.
func TestTemporaryPasswordDoesNotLimitAnSSOSession(t *testing.T) {
	h := newHarness(t)
	u := signIn(t, h, &auth.Identity{Subject: "sso-2", Email: "bo@example.com", Name: "Bo", EmailVerified: true})
	if err := h.store.SetPassword(t.Context(), u.ID, "break-glass-pass-1", true); err != nil {
		t.Fatal(err)
	}
	s, err := h.server.Sessions.Create(t.Context(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r := h.doAsSession(s, http.MethodGet, "/api/v1/tokens", nil); r.Code != 200 {
		t.Fatalf("SSO session = %d %s, want 200", r.Code, r.Body)
	}
}
