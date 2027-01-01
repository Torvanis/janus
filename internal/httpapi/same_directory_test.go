package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// signInAt signs in through an added provider and returns where that leads.
func signInAt(t *testing.T, h *harness, idp *tinyIdP, slug string) string {
	t.Helper()
	rec := h.do(http.MethodGet, "/auth/start/"+slug+"?redirect_uri=/models", nil)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	idp.lastNonce = loc.Query().Get("nonce")
	req := httptest.NewRequest(http.MethodGet, "/auth/callback/"+slug+"?code=abc&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	for _, c := range rec.Result().Cookies() {
		req.AddCookie(c)
	}
	out := httptest.NewRecorder()
	h.handler.ServeHTTP(out, req)
	return out.Header().Get("Location")
}

// Accounts are keyed by slug and the provider's subject, which is unique
// within one issuer only. Number 2 of another directory must not get the
// account of number 2 of this one because an administrator typed an address.
func TestAnotherIssuerUnderASlugWithAccountsNeedsConfirmation(t *testing.T) {
	for _, how := range []string{"edit the issuer", "delete and add again", "rename another provider to the slug"} {
		t.Run(how, func(t *testing.T) {
			h, first := idpHarness(t)
			second := newTinyIdP(t)
			for _, idp := range []*tinyIdP{first, second} { // the API takes https issuers only
				idp.srv = httptest.NewTLSServer(idp.srv.Config.Handler)
				t.Cleanup(idp.srv.Close)
			}
			h.server.Registry = auth.NewRegistry(h.store, h.server.Cipher, first.srv.Client(), "http://janus.test", auth.NewDBOIDCStateStore(h.store), nil)
			ctx := context.Background()
			const base = "/api/v1/admin/identity-providers"
			body := func(slug string, idp *tinyIdP) map[string]any {
				return map[string]any{"slug": slug, "name": "GitLab", "issuer_url": idp.srv.URL, "client_id": "janus", "client_secret": "s"}
			}
			for _, idp := range []*tinyIdP{first, second} {
				idp.claims = func(nonce string) map[string]any {
					return map[string]any{"iss": idp.srv.URL, "aud": "janus", "sub": "2", "email": "ada@example.com", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce}
				}
			}
			create := func(b map[string]any) string {
				t.Helper()
				rec := h.do(http.MethodPost, base, b)
				if rec.Code != http.StatusCreated {
					t.Fatalf("create: %d %s", rec.Code, rec.Body)
				}
				return decodeBody(t, rec)["id"].(string)
			}
			id := create(body("gitlab", first))
			if loc := signInAt(t, h, first, "gitlab"); loc != "/models" {
				t.Fatal(loc)
			}
			ada, err := h.store.UserByAuthID(ctx, "gitlab:2")
			if err != nil {
				t.Fatal(err)
			}

			method, path, action := http.MethodPut, base+"/"+id, "identity_provider.update"
			switch how {
			case "delete and add again":
				h.do(http.MethodDelete, base+"/"+id, nil)
				method, path, action = http.MethodPost, base, "identity_provider.create"
			case "rename another provider to the slug":
				h.do(http.MethodDelete, base+"/"+id, nil)
				path = base + "/" + create(body("other", second))
			}
			next := body("gitlab", second)
			rec := h.do(method, path, next)
			out := rec.Body.String()
			if rec.Code != http.StatusConflict || !strings.Contains(out, `"param":"confirm_same_directory"`) || !strings.Contains(out, "1 account ") || !strings.Contains(out, "another person's account") {
				t.Fatalf("not asked: %d %s", rec.Code, out)
			}
			if loc := signInAt(t, h, second, "gitlab"); loc == "/models" {
				t.Fatal("the refused issuer signs people in")
			}

			next["confirm_same_directory"] = true
			if rec = h.do(method, path, next); rec.Code >= 300 {
				t.Fatalf("confirmed: %d %s", rec.Code, rec.Body)
			}
			if rows := auditRows(t, h, store.AuditFilter{Action: action}); !strings.Contains(rows[0].NewValue, `"confirmed_same_directory":true`) || !strings.Contains(rows[0].NewValue, `"accounts_affected":1`) {
				t.Errorf("the confirmation is not in the audit log: %s", rows[0].NewValue)
			}
			if loc := signInAt(t, h, second, "gitlab"); loc != "/models" {
				t.Fatal(loc)
			}
			if u, err := h.store.UserByAuthID(ctx, "gitlab:2"); err != nil || u.ID != ada.ID {
				t.Errorf("at the new address Ada has another account: %+v, %v", u, err)
			}
		})
	}
}

// Nothing is asked when no account can end up with somebody else.
func TestProviderChangesThatKeepTheIssuerNeedNoConfirmation(t *testing.T) {
	h, _ := idpHarness(t)
	const base = "/api/v1/admin/identity-providers"
	body := map[string]any{"slug": "gitlab", "name": "GitLab", "issuer_url": "https://git.example.com/oidc", "client_id": "janus", "client_secret": "s"}
	rec := h.do(http.MethodPost, base, body)
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Code, rec.Body)
	}
	path := base + "/" + decodeBody(t, rec)["id"].(string)
	put := func(what string, want int) string {
		t.Helper()
		rec := h.do(http.MethodPut, path, body)
		if rec.Code != want {
			t.Fatalf("%s = %d %s, want %d", what, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	body["issuer_url"] = "https://git.example.com/other"
	put("another issuer, no accounts", http.StatusOK)
	for _, sub := range []string{"gitlab:1", "gitlab:2"} {
		if _, _, err := h.store.UpsertUserFromIdentity(t.Context(), sub, store.NewID()+"@example.com", "", false, false); err != nil {
			t.Fatal(err)
		}
	}
	body["name"], body["client_id"], body["client_secret"], body["enabled"] = "Git", "janus-2", "s2", false
	put("other settings", http.StatusOK)
	body["issuer_url"], body["confirm_same_directory"] = "https://GIT.example.com:443/other/", true
	put("the same issuer written differently", http.StatusOK)
	for _, row := range auditRows(t, h, store.AuditFilter{Action: "identity_provider.update"}) {
		if strings.Contains(row.NewValue, "confirmed_same_directory") {
			t.Errorf("a confirmation nobody needed is in the audit log: %s", row.NewValue)
		}
	}
	delete(body, "confirm_same_directory")
	body["issuer_url"] = "https://git.example.com/third"
	if out := put("another path on the same host", http.StatusConflict); !strings.Contains(out, "2 accounts ") {
		t.Error(out)
	}
	// The slug of a provider that is still there is taken, confirmed or not.
	if rec := h.do(http.MethodPost, base, body); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already in use") {
		t.Errorf("a slug in use: %d %s", rec.Code, rec.Body)
	}
}
