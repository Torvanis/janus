package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// signInVia signs a person in through an added provider and returns where they
// were sent.
func signInVia(h *harness, idp *tinyIdP, slug string, claims map[string]any) string {
	idp.claims = func(nonce string) map[string]any {
		out := map[string]any{"iss": idp.srv.URL, "aud": "janus", "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce}
		for k, v := range claims {
			out[k] = v
		}
		return out
	}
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

func addProvider(t *testing.T, h *harness, idp *tinyIdP, slug string) *store.IdentityProvider {
	t.Helper()
	p, err := h.store.CreateIdentityProvider(context.Background(), h.server.Cipher, store.IdentityProviderInput{
		Slug: slug, Name: slug, IssuerURL: idp.srv.URL, ClientID: "janus", ClientSecret: "s", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Directory-synced people belong to the sign-in provider chosen in the
// settings: its subjects match their externalId, and no other provider can
// claim their accounts.
func TestSCIMPeopleBelongToTheChosenProvider(t *testing.T) {
	h, idp := idpHarness(t)
	ctx := context.Background()
	addProvider(t, h, idp, "entra")
	addProvider(t, h, idp, "partners")
	if rec := h.do(http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"sign_in_provider": "nobody"}); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown provider: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"sign_in_provider": "entra"}); rec.Code != http.StatusOK {
		t.Fatalf("choose: %d %s", rec.Code, rec.Body)
	}
	if got := decodeBody(t, h.do(http.MethodGet, "/api/v1/admin/scim/config", nil))["sign_in_provider"]; got != "entra" {
		t.Errorf("chosen provider reads back as %v", got)
	}
	saved, err := h.store.SaveSCIMResource(ctx, "Users", "", map[string]any{"userName": "ada@example.com", "externalId": "sub-42", "active": true})
	if err != nil {
		t.Fatal(err)
	}
	account := func() *store.User {
		t.Helper()
		u, err := h.store.UserByID(ctx, saved["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	// The same address and number at another provider is somebody else.
	if loc := signInVia(h, idp, "partners", map[string]any{"sub": "sub-42", "email": "ada@example.com", "email_verified": true}); loc == "/models" || !strings.HasPrefix(account().AuthID, "scim:") {
		t.Errorf("another provider claimed the account: sent to %q, account bound to %q", loc, account().AuthID)
	}
	// Entra ID sends no email_verified: the externalId links.
	if loc := signInVia(h, idp, "entra", map[string]any{"sub": "sub-42", "email": "ada@example.com"}); loc != "/models" || account().AuthID != "entra:sub-42" {
		t.Errorf("sent to %q, account bound to %q", loc, account().AuthID)
	}
	// An account from before the directory took over is found the same way.
	if loc := signInVia(h, idp, "entra", map[string]any{"sub": "sub-43", "email": "bea@example.com"}); loc != "/models" {
		t.Fatal(loc)
	}
	before, err := h.store.UserByAuthID(ctx, "entra:sub-43")
	if err != nil {
		t.Fatal(err)
	}
	took, err := h.store.SaveSCIMResource(ctx, "Users", "", map[string]any{"userName": "b.smith", "externalId": "sub-43", "active": true})
	if err != nil || took["id"] != before.ID {
		t.Errorf("the directory made %v for the existing account %s (%v)", took["id"], before.ID, err)
	}
}

// The directory can manage an account an administrator restored, and a person
// hired again after the content was purged gets a new account.
func TestSCIMPeopleWhoComeBack(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	ctx := context.Background()
	r := chi.NewRouter()
	h.server.mountSCIMRoutes(r)
	_, secret, err := h.store.CreateSCIMToken(ctx, "d", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	const person = `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"back@example.com","externalId":"e1","active":true}`
	w, b := scimRequest(t, r, "POST", "/scim/v2/Users", secret, person)
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, b)
	}
	id := b["id"].(string)
	if w, b = scimRequest(t, r, "DELETE", "/scim/v2/Users/"+id, secret, ""); w.Code != http.StatusNoContent {
		t.Fatal(w.Code, b)
	}
	if rec := h.do(http.MethodPatch, "/api/v1/admin/users/"+id, map[string]any{"is_active": true}); rec.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
	if w, b = scimRequest(t, r, "GET", "/scim/v2/Users?filter="+url.QueryEscape(`userName eq "back@example.com"`), secret, ""); b["totalResults"] != float64(1) {
		t.Errorf("the directory does not find the restored person: %d %v", w.Code, b)
	}
	w, b = scimRequest(t, r, "PATCH", "/scim/v2/Users/"+id, secret, `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"active","value":false}]}`)
	if u, err := h.store.UserByID(ctx, id); err != nil || u.IsActive {
		t.Errorf("the directory cannot disable the restored person: %d %v (%v)", w.Code, b, err)
	}

	// Bound to a sign-in, deleted, and purged when the hold ends.
	if _, err := h.store.UpdateSCIMResource(ctx, "Users", id, func(m map[string]any) (map[string]any, error) { m["active"] = true; return m, nil }); err != nil {
		t.Fatal(err)
	}
	h.server.completeSignIn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/callback", nil), &auth.Identity{Subject: "e1", Email: "back@example.com"}, "/")
	if err := h.store.DeleteSCIMResource(ctx, "Users", id); err != nil {
		t.Fatal(err)
	}
	h.server.PurgeHeldContent(ctx, time.Now().Add(31*24*time.Hour))
	w, b = scimRequest(t, r, "POST", "/scim/v2/Users", secret, person)
	if w.Code != http.StatusCreated || b["id"] == id {
		t.Fatalf("hired again after the purge: %d %v, want a new account", w.Code, b)
	}
	h.server.completeSignIn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/callback", nil), &auth.Identity{Subject: "e1", Email: "back@example.com"}, "/")
	if u, err := h.store.UserByAuthID(ctx, "e1"); err != nil || u.ID != b["id"] || !u.IsActive {
		t.Errorf("signing in again reaches %+v (%v), want the new account %v", u, err, b["id"])
	}
	if old, err := h.store.UserByID(ctx, id); err != nil || old.IsActive {
		t.Errorf("the old account: %+v (%v), want it kept and disabled", old, err)
	}
}

// The list of first administrators names addresses, so it holds only for an
// address the provider vouches for. One that says nothing is trusted when it
// is the main provider.
func TestFirstAdministratorsNeedAnAddressTheProviderVouchesFor(t *testing.T) {
	h, idp := idpHarness(t)
	ctx := context.Background()
	h.server.Config.BootstrapAdminEmails = []string{"owner@example.com"}
	addProvider(t, h, idp, "partners")
	for name, c := range map[string]struct {
		slug     string
		verified any
		admin    bool
	}{
		"added, verified":     {"partners", true, true},
		"added, says no":      {"partners", "false", false},
		"added, not verified": {"partners", false, false},
		"added, not stated":   {"partners", nil, false},
		"main, verified":      {"", true, true},
		"main, not verified":  {"", false, false},
		"main, not stated":    {"", nil, true},
	} {
		claims := map[string]any{"sub": "s-" + name, "email": "owner@example.com"}
		if c.verified != nil {
			claims["email_verified"] = c.verified
		}
		subject := claims["sub"].(string)
		if c.slug != "" {
			subject = c.slug + ":" + subject
			signInVia(h, idp, c.slug, claims)
		} else {
			h.server.completeSignIn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/callback", nil), &auth.Identity{
				Subject: subject, Email: "owner@example.com", EmailVerified: c.verified == true, EmailRefuted: c.verified == false}, "/")
		}
		if u, err := h.store.UserByAuthID(ctx, subject); err != nil || u.IsAdmin() != c.admin {
			t.Errorf("%s: %+v (%v), want administrator %v", name, u, err, c.admin)
		}
	}
}

// An account's sign-in id contains the provider's slug, so the slug is fixed
// once somebody signed in.
func TestProviderSlugIsLockedAfterFirstUse(t *testing.T) {
	h, idp := idpHarness(t)
	p := addProvider(t, h, idp, "okta")
	save := func(slug string) int {
		return h.do(http.MethodPut, "/api/v1/admin/identity-providers/"+p.ID, map[string]any{"slug": slug, "name": "Okta", "issuer_url": "https://idp.example.com", "client_id": "janus", "client_secret": "s", "enabled": true}).Code
	}
	locked := func() any {
		return decodeBody(t, h.do(http.MethodGet, "/api/v1/admin/identity-providers", nil))["providers"].([]any)[0].(map[string]any)["slug_locked"]
	}
	if locked() != false || save("ldap") != http.StatusBadRequest || save("okta-2") != http.StatusOK || save("okta") != http.StatusOK {
		t.Error("the slug of an unused provider cannot be changed, or takes a name Janus uses")
	}
	if _, err := h.store.UpdateIdentityProvider(context.Background(), h.server.Cipher, p.ID, store.IdentityProviderInput{Slug: "okta", Name: "Okta", IssuerURL: idp.srv.URL, ClientID: "janus", Enabled: true}); err != nil {
		t.Fatal(err) // the test provider speaks http, which the page refuses
	}
	h.server.Registry.Forget("okta")
	if loc := signInVia(h, idp, "okta", map[string]any{"sub": "42", "email": "ada@example.com", "email_verified": true}); loc != "/models" {
		t.Fatal(loc)
	}
	if locked() != true || save("corp") != http.StatusConflict {
		t.Error("the slug can still be changed after somebody signed in")
	}
	if _, err := h.store.UpdateIdentityProvider(context.Background(), h.server.Cipher, p.ID, store.IdentityProviderInput{Slug: "okta", Name: "Okta", IssuerURL: "https://idp.example.com", ClientID: "janus", Enabled: true}); err != nil {
		t.Fatal(err) // back to the issuer the edits name: another one needs a confirmation
	}
	if code := save("okta"); code != http.StatusOK {
		t.Errorf("an edit that keeps the slug: %d", code)
	}
}
