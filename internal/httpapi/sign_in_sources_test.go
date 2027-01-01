package httpapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/pki"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/truststore"
	"github.com/torvanis/janus/internal/voice"
)

// A provider that sends the groups only from UserInfo, and UserInfo has a bad
// moment during one sign-in: "could not ask" is not "in no groups".
func TestUserInfoFailureKeepsGroupsAndGroupAdmin(t *testing.T) {
	h, idp := idpHarness(t)
	ctx := context.Background()
	var answer atomic.Value // what UserInfo says: a status, or groups
	answer.Store("janus-admins,research")
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/userinfo" {
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.srv.URL, "authorization_endpoint": idp.srv.URL + "/authorize",
				"token_endpoint": idp.srv.URL + "/token", "jwks_uri": idp.srv.URL + "/jwks", "userinfo_endpoint": "http://" + r.Host + "/userinfo"})
			return
		}
		switch a := answer.Load().(string); a {
		case "503":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "429":
			w.WriteHeader(http.StatusTooManyRequests)
		case "403":
			w.WriteHeader(http.StatusForbidden)
		case "html":
			_, _ = w.Write([]byte("<html>"))
		case "none":
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "ada"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "ada", "groups": strings.Split(a, ",")})
		}
	}))
	defer front.Close()
	h.server.Registry = auth.NewRegistry(h.store, h.server.Cipher, front.Client(), "http://janus.test", auth.NewDBOIDCStateStore(h.store), nil)
	if _, err := h.store.CreateIdentityProvider(ctx, h.server.Cipher, store.IdentityProviderInput{Slug: "acme", Name: "Acme", IssuerURL: front.URL,
		ClientID: "janus", ClientSecret: "s", AdminGroups: []string{"janus-admins"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		userInfo string
		admin    bool
		groups   int
	}{{"janus-admins,research", true, 2}, {"503", true, 2}, {"429", true, 2}, {"403", true, 2}, {"html", true, 2}, {"research", false, 1}, {"503", false, 1}, {"none", false, 0}} {
		answer.Store(step.userInfo)
		if loc := signInVia(h, idp, "acme", map[string]any{"sub": "ada", "email": "ada@example.com", "email_verified": true, "name": "Ada"}); loc != "/models" {
			t.Fatalf("UserInfo %s: sent to %s", step.userInfo, loc)
		}
		u, err := h.store.UserByAuthID(ctx, "acme:ada")
		if err != nil {
			t.Fatal(err)
		}
		names, err := h.store.GroupNamesForUser(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		if u.IsAdmin() != step.admin || len(names) != step.groups {
			t.Errorf("UserInfo %s: administrator %v, groups %v; want %v and %d", step.userInfo, u.IsAdmin(), names, step.admin, step.groups)
		}
	}
}

// The first-administrator list promotes an address that is the person's own.
// A provider said it is not; a password or a smart card for the same account
// says nothing about it.
func TestProviderAccountIsNotPromotedByPasswordOrCard(t *testing.T) {
	h, idp := idpHarness(t)
	h.server.Config.BootstrapAdminEmails = []string{"owner@example.com", "local@example.com"}
	ctx := context.Background()
	addProvider(t, h, idp, "partners")
	if loc := signInVia(h, idp, "partners", map[string]any{"sub": "contractor", "email": "owner@example.com", "email_verified": false}); loc != "/models" {
		t.Fatal(loc)
	}
	u, err := h.store.UserByAuthID(ctx, "partners:contractor")
	if err != nil {
		t.Fatal(err)
	}
	stillNot := func(after string) {
		t.Helper()
		if u, err := h.store.UserByID(ctx, u.ID); err != nil || u.IsAdmin() {
			t.Fatalf("administrator after %s: %+v, %v", after, u, err)
		}
	}
	stillNot("the provider's sign-in")

	password := func(id, email string) {
		t.Helper()
		if rec := h.do(http.MethodPost, "/api/v1/admin/users/"+id+"/password", map[string]any{"password": "temporary-pass-1"}); rec.Code >= 300 {
			t.Fatal(rec.Code, rec.Body)
		}
		if rec := h.jsonPost("/auth/local/login", map[string]any{"email": email, "password": "temporary-pass-1"}, nil); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	password(u.ID, "owner@example.com")
	stillNot("a password")

	card, err := pki.NewTestCard("OWNER.O.1234567890", "1234567890@mil", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bundle, card.CAPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	restore, err := truststore.Configure(truststore.Options{BundleFile: bundle})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	_, proxies, _ := net.ParseCIDR("10.9.0.0/16")
	h.server.Config.TrustedProxies = []*net.IPNet{proxies}
	setPolicy(t, h, func(p *store.SecurityPolicy) {
		p.SmartCard = store.SmartCardPolicy{Enabled: true, Source: "proxy", Header: "X-Forwarded-Client-Cert", HeaderFormat: "xfcc", Match: []string{"email"}}
	})
	req := httptest.NewRequest(http.MethodGet, "/auth/pki?redirect_uri=/models", nil)
	req.RemoteAddr = "10.9.1.1:443"
	req.Header.Set("X-Forwarded-Client-Cert", `Hash=x;Cert="`+url.QueryEscape(string(card.CertPEM))+`"`)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if loc := rec.Header().Get("Location"); loc != "/models" {
		t.Fatal(loc)
	}
	stillNot("a smart card")

	// An account made here is promoted as before.
	local, err := h.store.CreateLocalUser(ctx, "local@example.com", "L", "temporary-pass-0", false)
	if err != nil {
		t.Fatal(err)
	}
	password(local.ID, "local@example.com")
	if local, err = h.store.UserByID(ctx, local.ID); err != nil || !local.IsAdmin() {
		t.Fatalf("a listed Janus account is not an administrator: %+v, %v", local, err)
	}
}

// Azure Application Gateway writes ip:port, others put IPv6 in brackets.
func TestCallerBehindAProxyThatAddsPorts(t *testing.T) {
	h := newHarness(t)
	_, n, _ := net.ParseCIDR("10.0.0.0/8")
	h.server.Config.TrustedProxies = []*net.IPNet{n}
	for header, want := range map[string]string{
		"203.0.113.7:51234":                               "203.0.113.7",
		"[2001:db8::7]:51234":                             "2001:db8::7",
		"[2001:db8::7]":                                   "2001:db8::7",
		"203.0.113.7:1, 10.0.0.9:2":                       "203.0.113.7", // a second trusted proxy
		"198.51.100.1:1, 203.0.113.7:51234":               "203.0.113.7", // the caller wrote the first one
		"198.51.100.1, not an address, 10.0.0.9:443":      "10.0.0.9",
		"198.51.100.1:1, [2001:db8::7]:2, 10.0.0.9:51234": "2001:db8::7",
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "10.0.0.5:4444"
		r.Header.Set("X-Forwarded-For", header)
		if got := ClientIP(r, h.server.Config.TrustedProxies); got != want {
			t.Errorf("X-Forwarded-For %q: caller %s, want %s", header, got, want)
		}
		if h.server.trustedForwardedFor(r) != header {
			t.Errorf("X-Forwarded-For %q is not read by policy rules", header)
		}
	}
}

// A person the sync knows by the entry's permanent id or DN signs in with the
// directory password and is that person.
func TestSyncedPersonSignsInThroughLDAP(t *testing.T) {
	dir := fixtureDirectory(ldapURL(t))
	dir["user_filter"] = "(&(objectClass=posixAccount)(cn=hedy)(|(mail={login})(cn=*)))"
	for name, external := range map[string]string{"permanent id": "0D7F3C5A-1111-4222-8333-444455556666", "DN": "CN=hedy,OU=staff,OU=users,DC=example,DC=com"} {
		h := newHarness(t)
		promote(t, h)
		bizLicense(t, h)
		ctx := context.Background()
		if rec := h.do(http.MethodPut, "/api/v1/admin/directory", dir); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
		if err := h.store.SetSCIMSignInProvider(ctx, store.SCIMProviderLDAP); err != nil {
			t.Fatal(err)
		}
		saved, err := h.store.SaveSCIMResource(ctx, "Users", "", map[string]any{"userName": "hedy", "externalId": external, "active": true})
		if err != nil {
			t.Fatal(err)
		}
		rec := h.jsonPost("/auth/local/login", map[string]any{"email": "hedy@example.com", "password": "pw-ada"}, nil)
		if rec.Code != http.StatusOK {
			t.Fatal(name, rec.Code, rec.Body)
		}
		if id := decodeBody(t, h.withSession(http.MethodGet, "/api/v1/me", nil, rec.Result().Cookies()))["id"]; id != saved["id"] {
			t.Errorf("%s: signed in as %v, the synced account is %v", name, id, saved["id"])
		}
	}
}

// Without the provider the synced people who have not signed in yet are locked
// out, so it stays until another one is chosen.
func TestProviderOfSyncedPeopleCannotBeDeleted(t *testing.T) {
	h, idp := idpHarness(t)
	p := addProvider(t, h, idp, "okta")
	choose := func(provider string) {
		t.Helper()
		if rec := h.do(http.MethodPut, "/api/v1/admin/scim/config", map[string]any{"sign_in_provider": provider}); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	choose("okta")
	if rec := h.do(http.MethodDelete, "/api/v1/admin/identity-providers/"+p.ID, nil); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Synced people sign in with") {
		t.Fatalf("delete the provider directory sync uses: %d %s", rec.Code, rec.Body)
	}
	if _, err := h.store.IdentityProviderByID(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	if rows := auditRows(t, h, store.AuditFilter{Action: "identity_provider.delete"}); len(rows) != 0 {
		t.Fatalf("a refused delete is in the audit log: %+v", rows[0])
	}
	choose("main")
	if rec := h.do(http.MethodDelete, "/api/v1/admin/identity-providers/"+p.ID, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete it afterwards: %d %s", rec.Code, rec.Body)
	}
}

// The scheme name is case-insensitive when a voice call opens, so also when
// its key is checked again during the call.
func TestVoiceCallRechecksTheKeyWhateverTheCaseOfBearer(t *testing.T) {
	h := newHarness(t)
	token, user, err := h.server.resolveToken(t.Context(), h.token)
	if err != nil {
		t.Fatal(err)
	}
	for _, scheme := range []string{"Bearer", "bearer", "BEARER"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=m", nil)
		r.Header.Set("Authorization", scheme+" "+h.token)
		r = r.WithContext(context.WithValue(context.WithValue(r.Context(), ctxUser, user), ctxToken, token))
		c := h.server.newVoiceCall(r, voice.OpenAIRealtime, time.Now())
		if who, err := c.confirmToken(t.Context()); err != nil || who.user.ID != user.ID {
			t.Errorf("%s: the recheck ends the call: %v", scheme, err)
		}
	}
}
