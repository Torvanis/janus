package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

// Every password set or checked costs seconds under the race detector, so
// these tests open sessions directly where the sign-in form is not the point.
func localUser(t *testing.T, h *harness, email string) *store.User {
	t.Helper()
	u, err := h.store.CreateLocalUser(t.Context(), email, "Ada", "right-password-1", false)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// Somebody with another person's open session guesses their password on the
// account forms. It counts like the sign-in form does.
func TestPasswordGuessesInsideASessionLockAndAreAudited(t *testing.T) {
	forms := map[string]struct{ method, path, field string }{
		"turn two-factor off": {http.MethodPost, "/api/v1/me/local/totp/disable", "password"},
		"change the password": {http.MethodPut, "/api/v1/me/local/password", "current_password"},
	}
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			u := localUser(t, h, "ada@example.com")
			pol := h.store.SecurityPolicy(t.Context())
			pol.Lockout.MaxFailures = 2
			if err := h.store.PutSecurityPolicy(t.Context(), pol); err != nil {
				t.Fatal(err)
			}
			sess, err := h.server.Sessions.Create(t.Context(), u.ID)
			if err != nil {
				t.Fatal(err)
			}
			try := func(password string) int {
				return h.doAsSession(sess, form.method, form.path, map[string]any{form.field: password, "new_password": "another-password-1"}).Code
			}
			// One failure on the sign-in form, then one here.
			if _, err := h.store.RecordSignInFailure(t.Context(), u.Email, pol.Lockout); err != nil {
				t.Fatal(err)
			}
			if code := try("guess"); code != http.StatusLocked {
				t.Fatalf("second wrong password = %d, want 423", code)
			}
			if code := try("right-password-1"); code != http.StatusLocked {
				t.Fatalf("the right password while locked = %d, want 423", code)
			}
			failed, _, err := h.store.ListAudit(t.Context(), store.AuditFilter{Action: "sign_in_failed"})
			if err != nil || len(failed) != 2 {
				t.Fatalf("%d failure records (%v), want 2", len(failed), err)
			}
			if locked, _, err := h.store.ListAudit(t.Context(), store.AuditFilter{Action: "account_locked"}); err != nil || len(locked) != 1 {
				t.Fatalf("%d lock records (%v), want 1", len(locked), err)
			}
		})
	}
}

// Under the lock limit, one account still gets a bounded number of checks a
// minute: each one costs a full password hash.
func TestPasswordChecksInsideASessionAreRateLimited(t *testing.T) {
	h := newHarness(t)
	u := localUser(t, h, "ada@example.com")
	pol := h.store.SecurityPolicy(t.Context())
	pol.Lockout.MaxFailures = 100
	if err := h.store.PutSecurityPolicy(t.Context(), pol); err != nil {
		t.Fatal(err)
	}
	sess, err := h.server.Sessions.Create(t.Context(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	try := func() int {
		return h.doAsSession(sess, http.MethodPost, "/api/v1/me/local/totp/disable", map[string]any{"password": "guess"}).Code
	}
	if code := try(); code != http.StatusForbidden {
		t.Fatalf("first check = %d, want 403", code)
	}
	for i := 0; i < totpRatePerMin; i++ {
		h.server.RateLimits.Allow("password:"+u.ID, totpRatePerMin, time.Now())
	}
	if code := try(); code != http.StatusTooManyRequests {
		t.Fatalf("check past %d a minute = %d, want 429", totpRatePerMin, code)
	}
}

func TestBearerSchemeIsCaseInsensitive(t *testing.T) {
	h := newHarness(t)
	for _, scheme := range []string{"Bearer", "bearer", "BEARER"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", scheme+" "+h.token)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Errorf("%s: %d %s", scheme, rec.Code, rec.Body)
		}
	}
}

func TestClientIPReadsForwardedForFromTheRight(t *testing.T) {
	_, inner, _ := net.ParseCIDR("10.0.0.0/8")
	_, edge, _ := net.ParseCIDR("192.0.2.0/24")
	trusted := []*net.IPNet{inner, edge}
	for _, tc := range []struct {
		name, peer string
		headers    []string
		want       string
	}{
		{"the caller wrote the first entry", "10.0.0.5", []string{"198.51.100.1, 203.0.113.7"}, "203.0.113.7"},
		{"two trusted proxies", "10.0.0.5", []string{"198.51.100.1, 203.0.113.7, 192.0.2.8"}, "203.0.113.7"},
		{"one entry per header line", "10.0.0.5", []string{"198.51.100.1", "203.0.113.7"}, "203.0.113.7"},
		{"a proxy that replaces the header", "10.0.0.5", []string{"203.0.113.7"}, "203.0.113.7"},
		{"only trusted addresses", "10.0.0.5", []string{"10.0.0.9, 192.0.2.8"}, "10.0.0.9"},
		{"IPv6 caller", "10.0.0.5", []string{"198.51.100.1, 2001:db8::7"}, "2001:db8::7"},
		{"garbage before the proxy's entry", "10.0.0.5", []string{"x, 203.0.113.7"}, "203.0.113.7"},
		{"garbage last", "10.0.0.5", []string{"203.0.113.7, x"}, "10.0.0.5"},
		{"no header", "10.0.0.5", nil, "10.0.0.5"},
		{"untrusted peer", "203.0.113.9", []string{"198.51.100.1"}, "203.0.113.9"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = net.JoinHostPort(tc.peer, "4444")
		r.Header["X-Forwarded-For"] = tc.headers
		if got := ClientIP(r, trusted); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Inventing X-Forwarded-For addresses does not dodge the per-address limit.
func TestForwardedForDoesNotDodgeTheSignInLimit(t *testing.T) {
	h := newHarness(t)
	_, n, _ := net.ParseCIDR("10.0.0.0/8")
	h.server.Config.TrustedProxies = []*net.IPNet{n}
	localUser(t, h, "ada@example.com")
	for i := 0; i < loginRatePerMin; i++ {
		h.server.RateLimits.Allow("login:203.0.113.7", loginRatePerMin, time.Now())
	}
	raw, _ := json.Marshal(map[string]any{"email": "nobody@example.com", "password": "x"})
	req := httptest.NewRequest(http.MethodPost, "/auth/local/login", bytes.NewReader(raw))
	req.RemoteAddr = "10.0.0.5:4444"
	req.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.7")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("sign-in %d from one address = %d, want 429", loginRatePerMin+1, rec.Code)
	}
}

func TestTwoFactorCodeSignsInOnce(t *testing.T) {
	h := newHarness(t)
	u := localUser(t, h, "ada@example.com")
	key, alg, err := generateTOTPKey(u.Email)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.StageTOTP(t.Context(), h.server.Cipher, u.ID, key.Secret(), alg); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.ConfirmTOTP(t.Context(), h.server.Cipher, u.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	signInWith := func(code string) *httptest.ResponseRecorder {
		// What a right password leaves behind.
		pending := store.NewID()
		if err := h.store.PutPendingLogin(t.Context(), pending, u.ID, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		return h.jsonPost("/auth/local/totp", map[string]any{"pending": pending, "code": code}, nil)
	}
	// The edition's own algorithm: the FIPS edition refuses HMAC-SHA-1.
	codeAt := func(at time.Time) string {
		c, err := totp.GenerateCodeCustom(key.Secret(), at, totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otpAlgorithm(alg)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	code := codeAt(now)
	if rec := signInWith(code); rec.Code != 200 {
		t.Fatalf("first use = %d %s", rec.Code, rec.Body)
	}
	if rec := signInWith(code); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "already used") {
		t.Fatalf("second use = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := signInWith(codeAt(now.Add(30 * time.Second))); rec.Code != 200 {
		t.Fatalf("the next code = %d %s", rec.Code, rec.Body)
	}
}

// The session row cannot be deleted (a read-only database during a
// switchover): the person is told, and keeps the cookie to try again.
func TestSignOutThatFailedSaysSo(t *testing.T) {
	h := newHarness(t)
	h.server.Sessions = auth.NewDBSessionStore(h.store, time.Hour, time.Hour)
	s, err := h.server.Sessions.Create(t.Context(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`CREATE TRIGGER ro BEFORE DELETE ON web_session BEGIN SELECT RAISE(ABORT, 'read-only'); END`); err != nil {
		t.Fatal(err)
	}
	ck := []*http.Cookie{{Name: "janus_session", Value: s.ID}, {Name: "janus_csrf", Value: s.CSRFToken}}
	if rec := h.withSession(http.MethodPost, "/auth/logout", nil, ck); rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("sign-out = %d %s, cookies %v", rec.Code, rec.Body, rec.Result().Cookies())
	}
	if n, _, err := h.store.ListAudit(t.Context(), store.AuditFilter{Action: "sign_out"}); err != nil || len(n) != 0 {
		t.Fatalf("%d sign_out records (%v)", len(n), err)
	}
	if _, err := h.store.DB().Exec(`DROP TRIGGER ro`); err != nil {
		t.Fatal(err)
	}
	if rec := h.withSession(http.MethodPost, "/auth/logout", nil, ck); rec.Code != 200 {
		t.Fatalf("second try = %d", rec.Code)
	}
	if rec := h.withSession(http.MethodGet, "/api/v1/me", nil, ck); rec.Code != http.StatusUnauthorized {
		t.Fatalf("/me after signing out = %d", rec.Code)
	}
}

// A database that cannot be read says nothing about the password or code.
func TestSignInDuringADatabaseOutageIsRetryable(t *testing.T) {
	h := newHarness(t)
	h.server.Config.DevAuthEnabled = false
	localUser(t, h, "ada@example.com")
	h.breakDatabase()
	for path, body := range map[string]map[string]any{
		"/auth/local/login": {"email": "ada@example.com", "password": "right-password-1"},
		"/auth/local/totp":  {"pending": "x", "code": "123456"},
		"/auth/local/setup": {"email": "eve@example.com", "password": "right-password-1"},
	} {
		rec := h.jsonPost(path, body, nil)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s = %d %s, want a retryable 503", path, rec.Code, rec.Body)
		}
	}
	if _, _, err := h.store.CheckPassword(t.Context(), "ada@example.com", "right-password-1"); err == nil || errors.Is(err, store.ErrBadCredentials) {
		t.Errorf("password check: %v", err)
	}
}

// loginErrorShown is the text the sign-in page shows after a redirect to it.
func loginErrorShown(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path != "/auth/login" {
		t.Fatalf("answer %d, location %q", rec.Code, rec.Header().Get("Location"))
	}
	return loc.Query().Get("error")
}

// The provider callback fails on the database: the page gets a sentence, the
// log gets the detail.
func TestProviderCallbackHidesDatabaseErrors(t *testing.T) {
	h, idp := idpHarness(t)
	h.server.Config.DevAuthEnabled = false
	p, err := auth.NewOIDCProvider(t.Context(), auth.OIDCConfig{ProviderURL: idp.srv.URL, ClientID: "janus"}, idp.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	p.UseStateStore(auth.NewDBOIDCStateStore(h.store))
	h.server.OIDC = p
	start := h.do(http.MethodGet, "/auth/start", nil)
	loc, _ := url.Parse(start.Header().Get("Location"))
	callback := func() string {
		req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=c&state="+url.QueryEscape(loc.Query().Get("state")), nil)
		for _, c := range start.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		return loginErrorShown(t, rec)
	}
	if _, err := h.store.DB().Exec(`ALTER TABLE oidc_state RENAME TO oidc_state_gone`); err != nil {
		t.Fatal(err)
	}
	if msg := callback(); !strings.HasPrefix(msg, "Sign-in could not be completed.") {
		t.Errorf("the page shows %q", msg)
	}
	if _, err := h.store.DB().Exec(`ALTER TABLE oidc_state_gone RENAME TO oidc_state`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`DELETE FROM oidc_state`); err != nil {
		t.Fatal(err)
	}
	if msg := callback(); !strings.Contains(msg, "expired or was already used") {
		t.Errorf("an expired request shows %q", msg)
	}
}

// The gateway started while its identity provider was down: it is ready,
// says so, offers password sign-in, and recovers without a restart.
func TestGatewayStartedDuringAnIdentityProviderOutage(t *testing.T) {
	h, idp := newOIDCReadyzHarness(t)
	localUser(t, h, "ada@example.com")
	idp.setDown(true)
	p, outage, err := auth.StartOIDCProvider(t.Context(), auth.OIDCConfig{ProviderURL: idp.server.URL, ClientID: "janus-client"},
		&http.Client{Transport: &http.Transport{DisableKeepAlives: true}})
	if err != nil || outage == nil {
		t.Fatal(outage, err)
	}
	opts := auth.DefaultHealthCheckOptions()
	opts.HealthyTTL, opts.UnhealthyTTL, opts.RetryDelay = 0, 0, 0
	p.ConfigureHealthCheck(opts)
	h.server.OIDC = p
	if rec := h.get("/readyz"); rec.Code != 200 || idpCheck(t, rec)["ok"] != false {
		t.Fatalf("/readyz = %d %s, want ready and degraded", rec.Code, rec.Body)
	}
	if rec := h.get("/auth/health"); rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["local_auth"] != true {
		t.Fatalf("/auth/health = %d %s", rec.Code, rec.Body)
	}
	if msg := loginErrorShown(t, h.get("/auth/start")); !strings.Contains(msg, "not responding") {
		t.Fatalf("starting a sign-in shows %q", msg)
	}
	signInLocal(t, h, "ada@example.com", "right-password-1")
	idp.setDown(false)
	if rec := h.get("/readyz"); idpCheck(t, rec)["ok"] != true {
		t.Fatalf("/readyz after the outage = %s", rec.Body)
	}
	if loc := h.get("/auth/start").Header().Get("Location"); !strings.HasPrefix(loc, idp.server.URL) {
		t.Fatalf("starting a sign-in after the outage goes to %q", loc)
	}
}

// Keys called more often than the cache expires are never looked up again;
// their last use is recorded all the same.
func TestLastUsedFollowsKeysInConstantUse(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	svc, svcKey, err := h.store.CreateServiceToken(ctx, "busy", "", h.user.ID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := h.store.ListTokens(ctx, h.user.ID)
	if err != nil || len(tokens) == 0 {
		t.Fatal(tokens, err)
	}
	id := tokens[0].ID
	use := func() {
		t.Helper()
		if _, _, err := h.server.resolveToken(ctx, h.token); err != nil {
			t.Fatal(err)
		}
		if _, err := h.server.resolveServiceToken(ctx, svcKey); err != nil {
			t.Fatal(err)
		}
	}
	lastUsed := func() (time.Time, time.Time) {
		tok, err := h.store.TokenByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		st, err := h.store.ServiceTokenByID(ctx, svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		return tok.LastUsedAt, st.LastUsedAt
	}
	waitRecent := func(what string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			a, b := lastUsed()
			if time.Since(a) < time.Hour && time.Since(b) < time.Hour {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: last used %s and %s", what, a, b)
			}
		}
	}
	use()
	waitRecent("first use")
	// Three hours of use every few seconds: the cache entries are current.
	old := time.Now().Add(-3 * time.Hour)
	for table, tokenID := range map[string]string{"api_token": id, "service_token": svc.ID} {
		if _, err := h.store.DB().Exec(`UPDATE `+table+` SET last_used_at = ? WHERE id = ?`, store.FormatTime(old), tokenID); err != nil {
			t.Fatal(err)
		}
	}
	h.server.touched.Store("tok|"+id, old)
	h.server.touched.Store("svc|"+svc.ID, old)
	use()
	waitRecent("use on a cache hit")
}

// Typos in a short directory name are forgotten after a successful sign-in,
// like those in an email.
func TestDirectoryShortNameSignInResetsTheFailureCount(t *testing.T) {
	ldap := ldapURL(t)
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	dir := fixtureDirectory(ldap)
	dir["user_filter"] = "(&(objectClass=posixAccount)(|(mail={login})(cn={login})))"
	if rec := h.do(http.MethodPut, "/api/v1/admin/directory", dir); rec.Code != 200 {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	try := func(password string) int {
		return h.jsonPost("/auth/local/login", map[string]any{"email": "bob", "password": password}, nil).Code
	}
	if code := try("typo"); code != http.StatusUnauthorized {
		t.Fatalf("typo = %d", code)
	}
	if code := try("pw-bob"); code != 200 {
		t.Fatalf("sign-in = %d", code)
	}
	var n int
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM sign_in_lockout WHERE login = 'bob'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d failure counts left for bob (%v)", n, err)
	}
}
