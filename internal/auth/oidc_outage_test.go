package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// gatedIdP is newFakeIdP behind a switch: while down, every request is
// answered 503. It also serves UserInfo.
type gatedIdP struct {
	*fakeIdP
	front        *httptest.Server
	down         atomic.Bool
	userInfo     map[string]any
	userInfoDown atomic.Bool
	asked        atomic.Int32
}

func newGatedIdP(t *testing.T) *gatedIdP {
	t.Helper()
	g := &gatedIdP{fakeIdP: newFakeIdP(t)}
	back, err := url.Parse(g.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(back)
	g.front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case g.down.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/userinfo":
			g.asked.Add(1)
			if g.userInfoDown.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(g.userInfo)
		case r.URL.Path == "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": g.server.URL, "authorization_endpoint": g.front.URL + "/authorize",
				"token_endpoint": g.front.URL + "/token", "jwks_uri": g.front.URL + "/jwks", "userinfo_endpoint": g.front.URL + "/userinfo"})
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(g.front.Close)
	return g
}

func (g *gatedIdP) config() OIDCConfig {
	return OIDCConfig{ProviderURL: g.front.URL, ClientID: "janus-client", RedirectURL: "https://janus.example.com/auth/callback",
		Scopes: []string{"openid"}, Claims: ClaimMapping{Email: "email", Name: "name", Groups: "groups"}}
}

// begin starts a sign-in and returns its state.
func (g *gatedIdP) begin(t *testing.T, p *OIDCProvider) string {
	t.Helper()
	target, err := p.AuthCodeURL(t.Context(), "/")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	g.lastNonce = u.Query().Get("nonce")
	return u.Query().Get("state")
}

// Janus starts while the provider is down, refuses sign-ins it cannot
// verify, and works as soon as the provider answers.
func TestStartWhileTheIdentityProviderIsDown(t *testing.T) {
	idp := newGatedIdP(t)
	idp.idToken = func(nonce string) string {
		return idp.sign(t, map[string]any{"alg": "RS256", "kid": idp.kid}, idp.standardClaims(nonce))
	}
	idp.down.Store(true)
	p, outage, err := StartOIDCProvider(t.Context(), idp.config(), idp.front.Client())
	if err != nil || outage == nil {
		t.Fatalf("start during an outage: outage %v, error %v", outage, err)
	}
	opts := DefaultHealthCheckOptions()
	opts.HealthyTTL, opts.UnhealthyTTL, opts.RetryDelay = 0, 0, 0
	p.ConfigureHealthCheck(opts)
	if p.Healthy(t.Context()) {
		t.Fatal("healthy while the provider is down")
	}
	if _, err := p.AuthCodeURL(t.Context(), "/"); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("start a sign-in during the outage: %v", err)
	}
	// Somebody else's pending sign-in, started on another replica.
	if err := p.states.Save(t.Context(), &AuthState{State: "s", Nonce: "n", ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if id, _, err := p.Exchange(t.Context(), "code", "s"); id != nil || !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("finish a sign-in during the outage: %+v, %v", id, err)
	}

	idp.down.Store(false)
	idp.lastNonce = "n"
	if id, _, err := p.Exchange(t.Context(), "code", "s"); err != nil || id.Subject != "user-42" {
		t.Fatalf("the same sign-in after the outage: %+v, %v", id, err)
	}
	if !p.Healthy(t.Context()) {
		t.Fatal("still unhealthy after the provider came back")
	}
	// What it learned late is checked like what it learns at startup.
	idp.idToken = func(nonce string) string {
		claims := idp.standardClaims(nonce)
		claims["iss"] = "https://somebody.else"
		return idp.sign(t, map[string]any{"alg": "RS256", "kid": idp.kid}, claims)
	}
	if _, _, err := p.Exchange(t.Context(), "code", idp.begin(t, p)); err == nil {
		t.Fatal("accepted an ID token of another issuer")
	}
}

// The health check alone brings the provider back: nobody has to sign in.
func TestHealthCheckRecoversAProviderThatWasDownAtStartup(t *testing.T) {
	idp := newGatedIdP(t)
	idp.down.Store(true)
	p, _, err := StartOIDCProvider(t.Context(), idp.config(), idp.front.Client())
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultHealthCheckOptions()
	opts.HealthyTTL, opts.UnhealthyTTL, opts.RetryDelay = 0, 0, 0
	p.ConfigureHealthCheck(opts)
	if p.Healthy(t.Context()) {
		t.Fatal("healthy while down")
	}
	idp.down.Store(false)
	if !p.Healthy(t.Context()) || p.Metadata().TokenURL == "" {
		t.Fatal("the health check did not pick up the provider")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// KeepTrying asks again on its own and stops after the first success.
func TestKeepTryingStopsOnceTheProviderAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			calls++
			if calls < 4 {
				return nil, errors.New("connection refused")
			}
			rec := httptest.NewRecorder()
			_, _ = rec.WriteString(`{"issuer":"https://i","authorization_endpoint":"https://i/a","token_endpoint":"https://i/t","jwks_uri":"https://i/k"}`)
			return rec.Result(), nil
		})}
		p, outage, err := StartOIDCProvider(t.Context(), OIDCConfig{ProviderURL: "https://i"}, client)
		if err != nil || outage == nil {
			t.Fatal(outage, err)
		}
		start := time.Now()
		p.KeepTrying(t.Context())
		if calls != 4 || time.Since(start) != 35*time.Second || p.Metadata().Issuer != "https://i" {
			t.Fatalf("%d calls in %s, issuer %q", calls, time.Since(start), p.Metadata().Issuer)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		newOIDCProvider(OIDCConfig{}, client).KeepTrying(ctx) // returns when Janus shuts down
	})
}

// Settings that can never work still stop startup.
func TestStartRefusesProviderSettingsThatCannotWork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"x","authorization_endpoint":"a","token_endpoint":"t"}`))
	}))
	defer srv.Close()
	for _, u := range []string{srv.URL, "idp.example.com", "ftp://idp.example.com", "https://"} {
		if p, _, err := StartOIDCProvider(t.Context(), OIDCConfig{ProviderURL: u}, srv.Client()); err == nil || p != nil {
			t.Errorf("%q was accepted", u)
		}
	}
}

// A provider that follows OIDC Core 5.4: with the code flow the email, name
// and groups come from UserInfo and not in the ID token.
func TestUserInfoSuppliesWhatTheIDTokenLeavesOut(t *testing.T) {
	idp := newGatedIdP(t)
	drop := []string{"email", "name"}
	extra := map[string]any{}
	idp.idToken = func(nonce string) string {
		claims := idp.standardClaims(nonce)
		for _, k := range drop {
			delete(claims, k)
		}
		for k, v := range extra {
			claims[k] = v
		}
		return idp.sign(t, map[string]any{"alg": "RS256", "kid": idp.kid}, claims)
	}
	idp.userInfo = map[string]any{"sub": "user-42", "email": "ada@example.com", "email_verified": true, "name": "Ada", "groups": []string{"janus-admins"}}
	p, err := NewOIDCProvider(t.Context(), idp.config(), idp.front.Client())
	if err != nil {
		t.Fatal(err)
	}
	signIn := func() (*Identity, error) {
		id, _, err := p.Exchange(t.Context(), "code", idp.begin(t, p))
		return id, err
	}
	id, err := signIn()
	if err != nil || id.Email != "ada@example.com" || !id.EmailVerified || id.Name != "Ada" || strings.Join(id.Groups, ",") != "janus-admins" {
		t.Fatalf("identity %+v, %v", id, err)
	}
	// The endpoint is down: better no sign-in than an account whose email
	// becomes the subject id.
	idp.userInfoDown.Store(true)
	if id, err := signIn(); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("UserInfo down: %+v, %v", id, err)
	}
	idp.userInfoDown.Store(false)

	// Only the groups are missing.
	drop = nil
	if id, err := signIn(); err != nil || id.Email != "ada@example.com" || strings.Join(id.Groups, ",") != "janus-admins" {
		t.Fatalf("groups from UserInfo: %+v, %v", id, err)
	}
	// The ID token says "no groups": that is an answer, nobody is asked.
	extra["groups"] = []string{}
	before := idp.asked.Load()
	if id, err := signIn(); err != nil || len(id.Groups) != 0 || idp.asked.Load() != before {
		t.Fatalf("empty groups claim: %+v, %v, asked %d times", id, err, idp.asked.Load()-before)
	}
	// No email anywhere: the subject still names the account.
	drop, idp.userInfo = []string{"email", "name"}, map[string]any{"sub": "user-42"}
	if id, err := signIn(); err != nil || id.Email != "user-42" || id.Name != "user-42" || id.EmailVerified {
		t.Fatalf("no email anywhere: %+v, %v", id, err)
	}
}
