package httpapi

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// providerSignInRefused reports whether a provider sign-in ends on the error page.
func providerSignInRefused(h *harness, identity *auth.Identity) bool {
	rec := httptest.NewRecorder()
	h.server.completeSignIn(rec, httptest.NewRequest(http.MethodGet, "/auth/start", nil), identity, "/dashboard")
	return strings.Contains(rec.Header().Get("Location"), "/auth/login?error=")
}

// The directory switches off, renames or deletes the person whose address is
// on JANUS_BOOTSTRAP_ADMIN_EMAILS, and they can still sign in and administer.
// Its requests succeed; the log and the audit log say what was not done. On
// PostgreSQL too when JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestBreakGlassAdministratorCanStillSignInAfterDirectorySync(t *testing.T) {
	h := signinTestHarness(t)
	h.server.Config.BootstrapAdminEmails = []string{"owner@example.com"}
	var log bytes.Buffer
	h.server.Logger = slog.New(slog.NewTextHandler(&log, nil))
	r, secret := scimRig(t, h)
	owner := &auth.Identity{Subject: "sub-owner", Email: "owner@example.com", Name: "Owner", EmailVerified: true}
	u := signIn(t, h, owner)
	_, key, err := h.store.CreateToken(t.Context(), u.ID, "agent")
	if err != nil {
		t.Fatal(err)
	}
	const users = "/scim/v2/Users"
	for _, step := range []struct {
		name, method, path, body string
		status                   int
		asked                    string
	}{
		{"add as inactive", "POST", users, scimTestUser + `owner@example.com","active":false}`, 201, `["switch_off"]`},
		{"switch off", "PATCH", users + "/" + u.ID, scimTestPatch + `{"op":"replace","path":"active","value":false}]}`, 200, `["switch_off"]`},
		{"rename", "PATCH", users + "/" + u.ID, scimTestPatch + `{"op":"replace","value":{"userName":"gone@example.com","active":true}}]}`, 200, `["change_address"]`},
		{"switch off after the rename", "PUT", users + "/" + u.ID, scimTestUser + `gone@example.com","active":false}`, 200, `["change_address","switch_off"]`},
		{"delete", "DELETE", users + "/" + u.ID, "", 204, `["delete"]`},
	} {
		log.Reset()
		w, b := scimRequest(t, r, step.method, step.path, secret, step.body)
		if w.Code != step.status || (step.status != 204 && b["active"] != true) {
			t.Fatalf("%s: %d %v", step.name, w.Code, b)
		}
		if w, b = scimRequest(t, r, "GET", users+"/"+u.ID, secret, ""); w.Code != 200 || b["active"] != true {
			t.Errorf("%s: the directory then reads %d %v", step.name, w.Code, b)
		}
		rows := auditRows(t, h, store.AuditFilter{Action: "break_glass_kept"})
		if len(rows) == 0 || rows[0].ResourceID != u.ID || !strings.Contains(rows[0].NewValue, `"directory_asked":`+step.asked) || !strings.Contains(rows[0].NewValue, "JANUS_BOOTSTRAP_ADMIN_EMAILS") {
			t.Errorf("%s: audit %+v", step.name, rows)
		}
		if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), "break-glass") {
			t.Errorf("%s: log %q", step.name, log.String())
		}
		if providerSignInRefused(h, owner) {
			t.Fatalf("%s: the break-glass administrator cannot sign in", step.name)
		}
		if rec := h.doWithToken(key, http.MethodGet, "/api/v1/admin/users", nil); rec.Code != http.StatusOK {
			t.Errorf("%s: their API key = %d %s", step.name, rec.Code, rec.Body)
		}
	}
	if rows := auditRows(t, h, store.AuditFilter{Action: "scim.delete"}); len(rows) != 0 {
		t.Errorf("the audit log says the account was deleted: %+v", rows[0])
	}

	// An administrator can still do it by hand.
	boss := signIn(t, h, &auth.Identity{Subject: "sub-boss", Email: "boss@example.com", Name: "Boss", EmailVerified: true})
	if err := h.store.UpdateUser(t.Context(), boss.ID, store.RoleAdmin, true); err != nil {
		t.Fatal(err)
	}
	sess, err := h.server.Sessions.Create(t.Context(), boss.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/admin/users/"+u.ID, map[string]any{"is_active": false}); rec.Code != http.StatusOK {
		t.Fatalf("switch off by hand: %d %s", rec.Code, rec.Body)
	}
	if !providerSignInRefused(h, owner) {
		t.Error("switched off by hand, and still able to sign in")
	}
}

// An address on the list protects only its owner: the rule of the sign-in.
// Everybody else loses access when the directory says so.
func TestDirectorySyncStillSwitchesEverybodyElseOff(t *testing.T) {
	h := signinTestHarness(t)
	ctx := context.Background()
	h.server.Config.BootstrapAdminEmails = []string{"owner@example.com"}
	r, secret := scimRig(t, h)
	admin := signIn(t, h, &auth.Identity{Subject: "sub-admin", Email: "admin@example.com", Name: "A", EmailVerified: true})
	if err := h.store.UpdateUser(ctx, admin.ID, store.RoleAdmin, true); err != nil {
		t.Fatal(err)
	}
	// The provider says that the address is not verified.
	refuted := signIn(t, h, &auth.Identity{Subject: "sub-eve", Email: "owner@example.com", Name: "Eve", EmailRefuted: true})
	for name, u := range map[string]*store.User{"another administrator": admin, "an unverified address on the list": refuted} {
		w, b := scimRequest(t, r, "POST", "/scim/v2/Users", secret, scimTestUser+u.Email+`","active":false}`)
		after, err := h.store.UserByID(ctx, u.ID)
		if err != nil || w.Code != 201 || b["id"] != u.ID || b["active"] != false || after.IsActive {
			t.Errorf("%s: %d %v; %+v, %v", name, w.Code, b, after, err)
		}
	}
	if rows := auditRows(t, h, store.AuditFilter{Action: "break_glass_kept"}); len(rows) != 0 {
		t.Errorf("kept: %+v", rows[0])
	}
}

// Somebody a sync switched off before the upgrade stays off until an
// administrator, or the directory, switches them on.
func TestBreakGlassAdministratorAlreadyOffIsNotSwitchedOn(t *testing.T) {
	h := signinTestHarness(t)
	h.server.Config.BootstrapAdminEmails = []string{"owner@example.com"}
	r, secret := scimRig(t, h)
	owner := &auth.Identity{Subject: "sub-owner", Email: "owner@example.com", Name: "Owner", EmailVerified: true}
	u := signIn(t, h, owner)
	if w, b := scimRequest(t, r, "POST", "/scim/v2/Users", secret, scimTestUser+u.Email+`","active":true}`); w.Code != 201 {
		t.Fatal(w.Code, b)
	}
	if _, err := h.store.DB().Exec(`UPDATE app_user SET is_active = 0 WHERE email = 'owner@example.com'`); err != nil {
		t.Fatal(err)
	}
	path := "/scim/v2/Users/" + u.ID
	if w, b := scimRequest(t, r, "PATCH", path, secret, scimTestPatch+`{"op":"replace","path":"active","value":false}]}`); w.Code != 200 || b["active"] != false {
		t.Errorf("switch off again: %d %v", w.Code, b)
	}
	if !providerSignInRefused(h, owner) {
		t.Fatal("switched on by itself")
	}
	if w, b := scimRequest(t, r, "PATCH", path, secret, scimTestPatch+`{"op":"replace","path":"active","value":true}]}`); w.Code != 200 || b["active"] != true || providerSignInRefused(h, owner) {
		t.Errorf("the directory switches the account on again: %d %v", w.Code, b)
	}
}
