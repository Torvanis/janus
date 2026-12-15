package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/config"
)

// readyzIdP is a controllable OIDC discovery endpoint for readiness tests:
// while down is set, discovery requests are dropped at the TCP level, which is
// what a restarting IdP pod looks like from the gateway ("connection
// refused" / EOF).
type readyzIdP struct {
	server *httptest.Server
	mu     sync.Mutex
	down   bool
	// failNext drops exactly that many upcoming requests, then recovers.
	failNext int
}

func newReadyzIdP(t *testing.T) *readyzIdP {
	t.Helper()
	idp := &readyzIdP{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		idp.mu.Lock()
		fail := idp.down || idp.failNext > 0
		if idp.failNext > 0 {
			idp.failNext--
		}
		idp.mu.Unlock()
		if fail {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 idp.server.URL,
			"authorization_endpoint": idp.server.URL + "/authorize",
			"token_endpoint":         idp.server.URL + "/token",
			"jwks_uri":               idp.server.URL + "/jwks",
		})
	})
	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

func (i *readyzIdP) setDown(down bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.down = down
}

func (i *readyzIdP) dropNext(n int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.failNext = n
}

// newOIDCReadyzHarness wires a real OIDCProvider into the gateway harness with
// dev-auth off, so /readyz and /auth/health exercise the documented identity
// provider check. Both cache TTLs are zero so every request runs one probe
// round; the failure threshold keeps the production value, which is what the
// tolerance assertions below are about.
func newOIDCReadyzHarness(t *testing.T) (*harness, *readyzIdP) {
	t.Helper()
	h := newHarness(t)
	idp := newReadyzIdP(t)
	client := idp.server.Client()
	transport := client.Transport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	p, err := auth.NewOIDCProvider(t.Context(), auth.OIDCConfig{
		ProviderURL: idp.server.URL, ClientID: "janus-client", ClientSecret: "s",
		RedirectURL: "http://janus.test/auth/callback",
	}, &http.Client{Transport: transport})
	if err != nil {
		t.Fatalf("NewOIDCProvider: %v", err)
	}
	p.UseLogger(h.server.Logger)
	opts := auth.DefaultHealthCheckOptions()
	opts.HealthyTTL, opts.UnhealthyTTL, opts.RetryDelay = 0, 0, 0
	p.ConfigureHealthCheck(opts)
	h.server.Config.DevAuthEnabled = false
	h.server.OIDC = p
	return h, idp
}

func (h *harness) get(path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func idpCheck(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	body := decodeBody(t, rec)
	checks, _ := body["checks"].(map[string]any)
	idp, _ := checks["identity_provider"].(map[string]any)
	if idp == nil {
		t.Fatalf("/readyz body has no identity_provider check: %s", rec.Body.String())
	}
	return idp
}

// TestReadyzToleratesTransientIdPFailure: one dropped discovery
// request must not take the replica out of rotation.
func TestReadyzToleratesTransientIdPFailure(t *testing.T) {
	h, idp := newOIDCReadyzHarness(t)

	if rec := h.get("/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz with a healthy IdP returned %d: %s", rec.Code, rec.Body.String())
	}

	// A single connection failure: the in-round retry succeeds.
	idp.dropNext(1)
	rec := h.get("/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz must stay 200 across a single failed probe, got %d: %s", rec.Code, rec.Body.String())
	}
	if idpCheck(t, rec)["ok"] != true {
		t.Fatalf("identity_provider check must stay ok across a blip: %s", rec.Body.String())
	}

	// A whole failed round (both attempts) is still tolerated once.
	idp.dropNext(2)
	if rec := h.get("/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz must stay 200 after one failed probe round, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := h.get("/auth/health"); rec.Code != http.StatusOK {
		t.Fatalf("/auth/health must share the tolerant verdict, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestReadyzDegradedOnSustainedIdPOutageAndRecovers: a real
// IdP outage marks the replica degraded (identity_provider ok=false,
// detail "unreachable", top-level degraded=true) but keeps it ready (200):
// the IdP is shared by every replica, so failing readiness on it would pull
// all of them out at once. Sign-in still reports the outage via
// /auth/health (503), the transition is logged once (WARN) however often the
// probe runs, and recovery is logged once (INFO).
func TestReadyzDegradedOnSustainedIdPOutageAndRecovers(t *testing.T) {
	h, idp := newOIDCReadyzHarness(t)
	var logs bytes.Buffer
	h.server.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	const degradedMsg = "identity provider unreachable; replica stays ready (degraded)"
	const recoveredMsg = "identity provider reachable again"
	threshold := auth.DefaultHealthCheckOptions().FailureThreshold

	if rec := h.get("/readyz"); rec.Code != http.StatusOK || decodeBody(t, rec)["degraded"] != false {
		t.Fatalf("/readyz with a healthy IdP = %d %s, want 200 degraded=false", rec.Code, rec.Body.String())
	}

	idp.setDown(true)
	// The first threshold-1 rounds are tolerated: not even degraded yet.
	for i := 1; i < threshold; i++ {
		rec := h.get("/readyz")
		if rec.Code != http.StatusOK || idpCheck(t, rec)["ok"] != true {
			t.Fatalf("round %d: /readyz = %d %s before the tolerance window was exhausted", i, rec.Code, rec.Body.String())
		}
	}
	// The round that reaches the threshold confirms the outage: degraded,
	// still ready. A second unhealthy probe must not log again.
	var rec *httptest.ResponseRecorder
	for i := 0; i < 2; i++ {
		rec = h.get("/readyz")
		if rec.Code != http.StatusOK {
			t.Fatalf("/readyz must stay 200 (degraded) during an IdP outage, got %d: %s", rec.Code, rec.Body.String())
		}
	}
	body := decodeBody(t, rec)
	if body["ready"] != true || body["degraded"] != true {
		t.Fatalf("/readyz body during IdP outage = %s, want ready=true degraded=true", rec.Body.String())
	}
	check := idpCheck(t, rec)
	if check["ok"] != false || check["detail"] != "unreachable" || check["degraded"] != true {
		t.Fatalf("identity_provider check = %v, want ok=false detail=unreachable degraded=true", check)
	}
	if db, _ := body["checks"].(map[string]any)["database"].(map[string]any); db["ok"] != true {
		t.Fatalf("the database check must be unaffected by the IdP outage: %s", rec.Body.String())
	}
	if n := strings.Count(logs.String(), degradedMsg); n != 1 {
		t.Fatalf("degraded WARN logged %d times over two unhealthy probes, want exactly 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), `"issuer_host":"`+strings.TrimPrefix(idp.server.URL, "http://")+`"`) {
		t.Fatalf("degraded log must be WARN and carry the issuer host:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), recoveredMsg) {
		t.Fatalf("no recovery may be logged while the IdP is down:\n%s", logs.String())
	}
	// Sign-in keeps reporting the outage.
	if rec := h.get("/auth/health"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/auth/health must report the outage, got %d: %s", rec.Code, rec.Body.String())
	}

	// Recovery is immediate on the next probe (the negative verdict is not
	// pinned for the healthy TTL) and logged once.
	idp.setDown(false)
	for i := 0; i < 2; i++ {
		rec = h.get("/readyz")
		if rec.Code != http.StatusOK || decodeBody(t, rec)["degraded"] != false || idpCheck(t, rec)["ok"] != true {
			t.Fatalf("/readyz after IdP recovery = %d %s, want 200 degraded=false", rec.Code, rec.Body.String())
		}
	}
	if n := strings.Count(logs.String(), recoveredMsg); n != 1 {
		t.Fatalf("recovery INFO logged %d times, want exactly 1:\n%s", n, logs.String())
	}
	if n := strings.Count(logs.String(), degradedMsg); n != 1 {
		t.Fatalf("degraded WARN re-logged after recovery (%d), want 1:\n%s", n, logs.String())
	}
	if rec := h.get("/auth/health"); rec.Code != http.StatusOK {
		t.Fatalf("/auth/health must clear with the recovered verdict, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestReadyzDatabaseDown: losing the database still fails readiness (503),
// whether or not the IdP is healthy.
func TestReadyzDatabaseDown(t *testing.T) {
	h, _ := newOIDCReadyzHarness(t)
	if rec := h.get("/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz before the database loss = %d: %s", rec.Code, rec.Body.String())
	}
	_ = h.server.Store.Close()
	rec := h.get("/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz with the database down = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["ready"] != false || body["degraded"] != false {
		t.Fatalf("/readyz body with the database down = %s, want ready=false degraded=false", rec.Body.String())
	}
	db, _ := body["checks"].(map[string]any)["database"].(map[string]any)
	if db["ok"] != false || db["detail"] != "unreachable" {
		t.Fatalf("database check = %v, want ok=false detail=unreachable", db)
	}
	if idpCheck(t, rec)["ok"] != true {
		t.Fatalf("a healthy IdP must still read ok with the database down: %s", rec.Body.String())
	}
}

// TestReadyzDevAuthUnchanged: dev-auth mode never consults an IdP.
func TestReadyzDevAuthUnchanged(t *testing.T) {
	if !config.DevAuthCompiled {
		t.Skip("dev auth is not compiled into the Janus FIPS edition")
	}
	h := newHarness(t)
	rec := h.get("/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz in dev-auth mode returned %d: %s", rec.Code, rec.Body.String())
	}
	check := idpCheck(t, rec)
	if check["ok"] != true || check["detail"] != "local evaluation sign-in" {
		t.Fatalf("dev-auth identity_provider check = %v", check)
	}
}

// With neither an IdP nor dev auth, local accounts are the sign-in path:
// the replica is ready as long as the database answers.
func TestReadyzLocalAccountsOnly(t *testing.T) {
	h := newHarness(t)
	h.server.Config.DevAuthEnabled = false
	h.server.OIDC = nil
	rec := h.get("/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz with local accounts only returned %d: %s", rec.Code, rec.Body.String())
	}
	if check := idpCheck(t, rec); check["ok"] != true || check["detail"] != "local accounts" {
		t.Fatalf("identity_provider check = %v", check)
	}
}

// TestReadyzDraining: after BeginDrain (SIGTERM) /readyz answers 503 at once
// with draining=true so Kubernetes removes the pod from its endpoints, while
// /healthz stays 200 (no liveness restart) and ordinary requests are still
// served, with "Connection: close" so keep-alive clients move elsewhere.
func TestReadyzDraining(t *testing.T) {
	h := newHarness(t)

	if rec := h.get("/readyz"); rec.Code != http.StatusOK {
		t.Fatalf("/readyz before drain = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if rec := h.get("/healthz"); rec.Header().Get("Connection") == "close" {
		t.Fatal("Connection: close must not be sent before the replica drains")
	}
	if h.server.Draining() {
		t.Fatal("a new server must not start out draining")
	}

	h.server.BeginDrain()
	h.server.BeginDrain() // idempotent

	rec := h.get("/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz while draining = %d, want 503", rec.Code)
	}
	var body struct {
		Ready    bool `json:"ready"`
		Draining bool `json:"draining"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /readyz: %v (%s)", err, rec.Body.String())
	}
	if body.Ready || !body.Draining {
		t.Fatalf("/readyz body while draining = %s, want ready=false draining=true", rec.Body.String())
	}

	live := h.get("/healthz")
	if live.Code != http.StatusOK {
		t.Fatalf("/healthz while draining = %d, want 200 (liveness must not restart a draining pod)", live.Code)
	}
	if got := live.Header().Get("Connection"); got != "close" {
		t.Fatalf("Connection header while draining = %q, want close", got)
	}
	// Real traffic is still served during the delay.
	if rec := h.get("/api/v1/config"); rec.Code != http.StatusOK {
		t.Fatalf("public config while draining = %d, want 200: %s", rec.Code, rec.Body.String())
	}
}
