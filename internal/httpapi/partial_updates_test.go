package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A field a caller leaves out of an update keeps its stored value; only an
// explicit empty value clears it.

func updatedServiceToken(t *testing.T, h *harness, id string, body map[string]any) map[string]any {
	t.Helper()
	rec := h.do(http.MethodPatch, "/api/v1/admin/service-tokens/"+id, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch %v: %d %s", body, rec.Code, rec.Body)
	}
	return decodeBody(t, rec)["service_token"].(map[string]any)
}

func TestServiceTokenUpdateKeepsFieldsLeftOut(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	rec := h.do(http.MethodPost, "/api/v1/admin/service-tokens", map[string]any{"name": "ci", "description": "nightly", "expires_at": "2099-06-01T12:30:00Z"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	created := decodeBody(t, rec)["service_token"].(map[string]any)
	id, expiry := created["id"].(string), created["expires_at"]
	if expiry == "" {
		t.Fatalf("no expiry on the new token: %v", created)
	}

	// What the Edit dialog sent: name and description only.
	if got := updatedServiceToken(t, h, id, map[string]any{"name": "ci-2", "description": "nightly"}); got["expires_at"] != expiry || got["name"] != "ci-2" {
		t.Fatalf("a rename changed the expiry: %v", got)
	}
	if got := updatedServiceToken(t, h, id, map[string]any{"name": "ci-3"}); got["expires_at"] != expiry || got["description"] != "nightly" {
		t.Fatalf("a name-only update cleared another field: %v", got)
	}
	if got := updatedServiceToken(t, h, id, map[string]any{"expires_at": "2099-07-01T00:00:00Z"}); got["expires_at"] == expiry || got["name"] != "ci-3" || got["description"] != "nightly" {
		t.Fatalf("moving the expiry: %v", got)
	}
	if rec := h.do(http.MethodPatch, "/api/v1/admin/service-tokens/"+id, map[string]any{"expires_at": "tomorrow"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad date: %d %s", rec.Code, rec.Body)
	}
	// The audit log carries the expiry that is stored, not the one that was sent.
	var after string
	if err := h.store.DB().QueryRow(`SELECT new_value FROM audit_log WHERE action = 'service_token_updated' ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(after, "2099-07-01") {
		t.Fatalf("audit new_value = %s", after)
	}
	// Removing the expiry and the description takes an explicit empty value.
	if got := updatedServiceToken(t, h, id, map[string]any{"expires_at": "", "description": ""}); got["expires_at"] != "" || got["description"] != "" {
		t.Fatalf("explicit clear: %v", got)
	}
}

func TestIdentityProviderUpdateKeepsFieldsLeftOut(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	rec := h.do(http.MethodPost, "/api/v1/admin/identity-providers", map[string]any{
		"slug": "okta", "name": "Okta", "issuer_url": "https://okta.example.com", "client_id": "c", "client_secret": "s",
		"scopes": []string{"openid", "groups"}, "email_claim": "preferred_username", "name_claim": "display", "groups_claim": "roles",
		"admin_groups": []string{"janus-admins"}, "enabled": false, "sort_order": 5,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	id := decodeBody(t, rec)["id"].(string)
	put := map[string]any{"slug": "okta", "name": "Okta Prod", "issuer_url": "https://okta.example.com", "client_id": "c"}
	rec = h.do(http.MethodPut, "/api/v1/admin/identity-providers/"+id, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	got := decodeBody(t, rec)
	want := map[string]any{"name": "Okta Prod", "email_claim": "preferred_username", "name_claim": "display", "groups_claim": "roles", "enabled": false, "sort_order": float64(5)}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if lists, _ := json.Marshal([]any{got["scopes"], got["admin_groups"]}); string(lists) != `[["openid","groups"],["janus-admins"]]` {
		t.Errorf("scopes and admin_groups = %s", lists)
	}
	// An explicit empty value still goes back to the default.
	put["email_claim"], put["admin_groups"] = "", []string{}
	got = decodeBody(t, h.do(http.MethodPut, "/api/v1/admin/identity-providers/"+id, put))
	if groups, _ := got["admin_groups"].([]any); got["email_claim"] != "email" || len(groups) != 0 || got["name_claim"] != "display" {
		t.Errorf("explicit clear: %v", got)
	}
}

func TestDirectoryUpdateKeepsFieldsLeftOut(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	rec := h.do(http.MethodPut, "/api/v1/admin/directory", map[string]any{
		"url": "ldaps://ad.example.com:636", "base_dn": "dc=example,dc=com", "bind_dn": "cn=svc", "user_filter": "(uid={login})",
		"groups_attr": "", "group_filter": "(member={dn})", "group_name_attr": "sAMAccountName", "admin_groups": []string{"janus-admins"},
		"default_domain": "corp.example.com", "windows_domain": "ACME", "enabled": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("first put: %d %s", rec.Code, rec.Body)
	}
	put := map[string]any{"url": "ldaps://ad.example.com:636", "base_dn": "ou=people,dc=example,dc=com"}
	rec = h.do(http.MethodPut, "/api/v1/admin/directory", put)
	if rec.Code != http.StatusOK {
		t.Fatalf("second put: %d %s", rec.Code, rec.Body)
	}
	got := decodeBody(t, rec)
	want := map[string]any{"base_dn": "ou=people,dc=example,dc=com", "bind_dn": "cn=svc", "user_filter": "(uid={login})", "group_filter": "(member={dn})",
		"group_name_attr": "sAMAccountName", "default_domain": "corp.example.com", "windows_domain": "ACME", "enabled": false}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if groups, _ := got["admin_groups"].([]any); len(groups) != 1 {
		t.Errorf("admin_groups = %v", got["admin_groups"])
	}
	// Clearing the default domain alone drops the Windows name that needs it.
	put["default_domain"] = ""
	if got = decodeBody(t, h.do(http.MethodPut, "/api/v1/admin/directory", put)); got["default_domain"] != "" || got["windows_domain"] != "" || got["group_name_attr"] != "sAMAccountName" {
		t.Errorf("explicit clear: %v", got)
	}
}

func TestPreferencesUpdateKeepsFieldLeftOut(t *testing.T) {
	h := newHarness(t)
	session, err := h.server.Sessions.Create(context.Background(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	patch := func(body map[string]any) (string, string) {
		t.Helper()
		if rec := h.doAsSession(session, http.MethodPatch, "/api/v1/me/preferences", body); rec.Code != http.StatusOK {
			t.Fatalf("patch %v: %d %s", body, rec.Code, rec.Body)
		}
		u, err := h.store.UserByID(context.Background(), h.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		return u.Timezone, u.Locale
	}
	patch(map[string]any{"timezone": "Europe/Berlin", "locale": "en"})
	if tz, locale := patch(map[string]any{"locale": "de"}); tz != "Europe/Berlin" || locale != "de" {
		t.Fatalf("locale-only update: timezone %q, locale %q", tz, locale)
	}
	if tz, locale := patch(map[string]any{"timezone": ""}); tz != "" || locale != "de" {
		t.Fatalf("explicit clear: timezone %q, locale %q", tz, locale)
	}
}
