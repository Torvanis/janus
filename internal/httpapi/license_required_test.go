package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/jobs"
	"github.com/torvanis/janus/internal/license"
	"github.com/torvanis/janus/internal/store"
)

// Owner ruling 2026-12-18 ("people are running Janus without any license
// installed at all ... get that hole closed"): no key = unlicensed, locked
// for new items like an expired key; installing a key and first-run setup are
// never gated; probes stay healthy.
func TestNoLicenseKeyIsUnlicensedAndLocked(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h.server.License = license.NewManager("", h.store, map[string]ed25519.PublicKey{"test": pub}, nil)
	withNoLicense(t, h)

	st := h.server.licenseState()
	if st.Status != license.StatusUnlicensed || !st.Restricted() || st.Installed || st.Seats != license.CommunitySeats || st.Nodes != license.CommunityNodes {
		t.Fatalf("no-key state = %+v", st)
	}

	// Every create is a 402 that says a key is required and the Community key is free.
	for _, c := range []struct{ path, what string }{
		{"/api/v1/admin/teams", `{"name":"blocked"}`},
		{"/api/v1/tokens", `{"description":"x"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.what))
		req.Header.Set("Authorization", "Bearer "+h.token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusPaymentRequired {
			t.Fatalf("%s without a key = %d, want 402: %s", c.path, rec.Code, rec.Body.String())
		}
		e := decodeBody(t, rec)["error"].(map[string]any)
		msg, _ := e["message"].(string)
		if e["code"] != CodeLicenseRequired || !strings.Contains(msg, "requires a license key") ||
			!strings.Contains(msg, "Community key is free") || !strings.Contains(msg, license.CommunityKeyURL) {
			t.Fatalf("%s error = %v", c.path, e)
		}
	}
	// A Business feature says the same thing, not "upgrade".
	if rec := h.do(http.MethodPost, "/api/v1/admin/scim/tokens", map[string]any{"label": "x"}); rec.Code != http.StatusPaymentRequired ||
		decodeBody(t, rec)["error"].(map[string]any)["code"] != CodeLicenseRequired {
		t.Fatalf("scim token without a key = %d %s", rec.Code, rec.Body.String())
	}

	// Everything configured keeps running: the existing token proxies.
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": h.model.Name, "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy without a key = %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.do(http.MethodGet, "/api/v1/admin/teams", nil); rec.Code != http.StatusOK {
		t.Fatalf("read without a key = %d", rec.Code)
	}

	// The banner state reaches every signed-in user.
	lic := decodeBody(t, h.do(http.MethodGet, "/api/v1/me", nil))["license"].(map[string]any)
	if lic["status"] != "unlicensed" || lic["restricted"] != true || lic["community_key_url"] != license.CommunityKeyURL {
		t.Fatalf("me.license = %v", lic)
	}
	doc := decodeBody(t, h.do(http.MethodGet, "/api/v1/admin/system/license", nil))
	if doc["license"].(map[string]any)["status"] != "unlicensed" || doc["community_key_url"] != license.CommunityKeyURL {
		t.Fatalf("license doc = %v", doc)
	}

	// Probes are unaffected.
	for _, p := range []string{"/readyz", "/healthz"} {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s without a key = %d %s", p, rec.Code, rec.Body.String())
		}
	}

	// Installing a key is never gated, and it unlocks creation at once.
	exp := time.Now().Add(365 * 24 * time.Hour)
	raw, err := license.Sign(priv, license.Claims{KeyID: "test", LicenseID: "JNS-COM-FREE", Org: "Acme", IssuedTo: "a@b", Edition: license.EditionCommunity,
		Seats: 25, Nodes: 1, Issued: time.Now().Add(-time.Hour), Exp: &exp, GraceDays: 30, Term: license.TermSubscription})
	if err != nil {
		t.Fatal(err)
	}
	if rec := h.do(http.MethodPut, "/api/v1/admin/system/license", map[string]any{"key": raw}); rec.Code != http.StatusOK {
		t.Fatalf("install without a key = %d %s", rec.Code, rec.Body.String())
	}
	if st := h.server.licenseState(); st.Status != license.StatusValid || st.Restricted() {
		t.Fatalf("after install: %+v", st)
	}
	if rec := h.do(http.MethodPost, "/api/v1/admin/teams", map[string]any{"name": "after-key"}); rec.Code >= 300 {
		t.Fatalf("create after install = %d %s", rec.Code, rec.Body.String())
	}
}

// First-run setup must work on a brand-new, unlicensed install: it is how
// the administrator who installs the key gets in.
func TestFirstRunSetupIsNotGatedWithoutAKey(t *testing.T) {
	h := newHarness(t)
	h.server.Config.DevAuthEnabled = false
	h.server.OIDC = nil
	h.server.License = license.NewManager("", h.store, map[string]ed25519.PublicKey{}, nil)
	withNoLicense(t, h)
	// Fill every Community seat first: setup must still succeed.
	fillSeats(t, h, license.CommunitySeats)

	rec := h.jsonPost("/auth/local/setup", map[string]any{"email": "owner@example.com", "name": "Owner", "password": "correct horse battery"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup without a key = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"signed_in":true`) {
		t.Fatalf("setup did not sign in: %s", rec.Body.String())
	}
}

// fillSeats makes n active, recently signed-in users.
func fillSeats(t *testing.T, h *harness, n int) {
	t.Helper()
	ctx := context.Background()
	used, err := h.store.ActiveSeatCount(ctx, time.Now().Add(-seatWindow))
	if err != nil {
		t.Fatal(err)
	}
	for i := used; i < n; i++ {
		// UpsertUserFromIdentity records the sign-in (last_login_at).
		if _, _, err := h.store.UpsertUserFromIdentity(ctx, "seat-"+itoa(i), "seat"+itoa(i)+"@example.com", "Seat", false, false); err != nil {
			t.Fatal(err)
		}
	}
	if used, _ := h.store.ActiveSeatCount(ctx, time.Now().Add(-seatWindow)); used < n {
		t.Fatalf("seats used = %d, want %d", used, n)
	}
}

// Owner ruling 2026-12-18: administrators take seats like everyone else.
// Group admins and pre-provisioned admins are refused when the seats are
// full; only the bootstrap admin always signs in. Admins count as seats.
func TestAdminsUseSeatsOnlyBootstrapExempt(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	exp := time.Now().Add(365 * 24 * time.Hour)
	installLicense(t, h, license.Claims{LicenseID: "JNS-BUS-2SEAT", Org: "Acme", IssuedTo: "a@b", Edition: license.EditionBusiness,
		Seats: 2, Nodes: 1, Features: license.BusinessFeatures, Exp: &exp, GraceDays: 30, Term: license.TermSubscription})
	h.server.Config.AdminGroups = []string{"janus-admins"}
	h.server.Config.BootstrapAdminEmails = []string{"boss@example.com"}
	ctx := context.Background()

	// An admin that signed in holds a seat: the harness admin plus one more
	// admin fill both seats.
	signIn(t, h, &auth.Identity{Subject: "admin-2", Email: "admin2@example.com", Name: "Admin Two", Groups: []string{"janus-admins"}})
	if used, _ := h.store.ActiveSeatCount(ctx, time.Now().Add(-seatWindow)); used != 2 {
		t.Fatalf("seats used = %d, want 2 (admins count)", used)
	}

	refused := func(identity *auth.Identity) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.server.completeSignIn(rec, httptest.NewRequest(http.MethodGet, "/auth/start", nil), identity, "/dashboard")
		return rec.Header().Get("Location")
	}
	// A new admin-group member is refused.
	if loc := refused(&auth.Identity{Subject: "group-admin", Email: "ga@example.com", Name: "GA", Groups: []string{"janus-admins"}}); !strings.Contains(loc, "no+free+seats") {
		t.Fatalf("group admin over seats: %q", loc)
	}
	// A pre-provisioned administrator that never signed in is refused.
	pre, err := h.store.CreateLocalUser(ctx, "pre@example.com", "Pre", "pre-password-123", true)
	if err != nil {
		t.Fatal(err)
	}
	if loc := refused(&auth.Identity{Subject: pre.AuthID, Email: pre.Email, Name: pre.Name}); !strings.Contains(loc, "no+free+seats") {
		t.Fatalf("pre-provisioned admin over seats: %q", loc)
	}
	// The same through the local password form (an admin-created account).
	if rec := h.jsonPost("/auth/local/login", map[string]any{"email": "pre@example.com", "password": "pre-password-123"}, nil); rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "no free seats") {
		t.Fatalf("local login over seats = %d %s", rec.Code, rec.Body.String())
	}
	// Reactivating a disabled administrator needs a seat too.
	if err := h.store.UpdateUser(ctx, pre.ID, store.RoleAdmin, false); err != nil {
		t.Fatal(err)
	}
	if rec := h.do(http.MethodPatch, "/api/v1/admin/users/"+pre.ID, map[string]any{"is_active": true}); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("reactivate admin over seats = %d %s", rec.Code, rec.Body.String())
	}
	// The bootstrap admin always gets in.
	boss := signIn(t, h, &auth.Identity{Subject: "boss", Email: "boss@example.com", Name: "Boss"})
	if !boss.IsAdmin() {
		t.Fatalf("bootstrap admin not admin: %+v", boss)
	}
}

// nodeServer is a second gateway replica over the harness store: same
// database, its own node gate (the HA test pattern).
func nodeServer(h *harness) *Server {
	srv := &Server{Config: h.server.Config, Store: h.store, Sessions: h.server.Sessions, Cipher: h.server.Cipher,
		Quota: h.server.Quota, Metrics: h.server.Metrics, Alerts: h.server.Alerts, License: h.server.License,
		Logger: slog.New(slog.NewJSONHandler(io.Discard, nil)), StartedAt: time.Now()}
	srv.Nodes = license.NewNodeGate(srv.Logger)
	return srv
}

// beat is one instance heartbeat at an injected time.
func beat(t *testing.T, s *store.Store, gate *license.NodeGate, id string, now time.Time, limit int) {
	t.Helper()
	n, err := s.HeartbeatInstance(context.Background(), id, now)
	if err != nil {
		t.Fatal(err)
	}
	jobs.ObserveNodeLimit(context.Background(), s, gate, id, now, n, limit)
}

func readyz(t *testing.T, srv *Server) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec.Code, decodeBody(t, rec)
}

// Owner ruling 2026-12-18: the node limit is enforced. Two replicas over one
// database with nodes=1: the one that started first is licensed; the second
// keeps serving through the surge window (a rolling update), then refuses
// traffic with a 503 license.node_limit and an unready /readyz, while probes
// and the license API still answer. A dead replica's expired heartbeat frees
// its slot.
func TestNodeLimitEnforcedAfterSurgeWindow(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	exp := time.Now().Add(365 * 24 * time.Hour)
	installLicense(t, h, license.Claims{LicenseID: "JNS-BUS-1NODE", Org: "Acme", IssuedTo: "a@b", Edition: license.EditionBusiness,
		Seats: 0, Nodes: 1, Features: license.BusinessFeatures, Exp: &exp, GraceDays: 30, Term: license.TermSubscription})
	a := h.server
	a.Nodes = license.NewNodeGate(a.Logger)
	b := nodeServer(h)
	limit := h.server.licenseState().Nodes
	t0 := time.Now().UTC()

	// A alone: licensed. B starts a second later (a surge pod).
	beat(t, h.store, a.Nodes, "a", t0, limit)
	beat(t, h.store, b.Nodes, "b", t0.Add(time.Second), limit)
	if !a.Nodes.Status().Licensed || b.Nodes.Status().Licensed || b.Nodes.Refusing() {
		t.Fatalf("start: a=%+v b=%+v", a.Nodes.Status(), b.Nodes.Status())
	}
	// Inside the window B still serves and is ready (says when it would stop).
	for i := 1; i <= 14; i++ {
		now := t0.Add(time.Duration(i) * time.Minute)
		beat(t, h.store, a.Nodes, "a", now, limit)
		beat(t, h.store, b.Nodes, "b", now.Add(time.Second), limit)
	}
	if b.Nodes.Refusing() {
		t.Fatal("b refused inside the surge window")
	}
	if code, body := readyz(t, b); code != http.StatusOK || body["checks"].(map[string]any)["license_nodes"].(map[string]any)["surge"] != true {
		t.Fatalf("b readyz in window = %d %v", code, body)
	}
	if rec := proxyChat(h, b); rec.Code != http.StatusOK {
		t.Fatalf("b proxy in window = %d %s", rec.Code, rec.Body.String())
	}

	// Past the window B refuses; A is unaffected.
	now := t0.Add(16 * time.Minute)
	beat(t, h.store, a.Nodes, "a", now, limit)
	beat(t, h.store, b.Nodes, "b", now.Add(time.Second), limit)
	if !b.Nodes.Refusing() || a.Nodes.Refusing() {
		t.Fatalf("after window: a=%+v b=%+v", a.Nodes.Status(), b.Nodes.Status())
	}
	code, body := readyz(t, b)
	if code != http.StatusServiceUnavailable || body["ready"] != false || body["reason"] != "license_node_limit" ||
		!strings.Contains(body["message"].(string), "license covers 1 node") {
		t.Fatalf("b readyz refusing = %d %v", code, body)
	}
	if code, _ := readyz(t, a); code != http.StatusOK {
		t.Fatalf("a readyz = %d", code)
	}
	rec := proxyChat(h, b)
	if rec.Code != http.StatusServiceUnavailable || decodeBody(t, rec)["error"].(map[string]any)["code"] != CodeNodeLimit {
		t.Fatalf("b proxy refusing = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveAs(h, b, http.MethodPost, "/api/v1/admin/teams", `{"name":"x"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("b api refusing = %d", rec.Code)
	}
	for _, p := range []string{"/healthz", "/api/v1/admin/system/license", "/api/v1/me"} {
		if rec := serveAs(h, b, http.MethodGet, p, ""); rec.Code != http.StatusOK {
			t.Fatalf("b %s refusing = %d %s", p, rec.Code, rec.Body.String())
		}
	}
	if doc := decodeBody(t, serveAs(h, b, http.MethodGet, "/api/v1/admin/system/license", "")); doc["node"].(map[string]any)["refusing"] != true {
		t.Fatalf("license doc node = %v", doc["node"])
	}
	if rec := proxyChat(h, a); rec.Code != http.StatusOK {
		t.Fatalf("a proxy = %d %s", rec.Code, rec.Body.String())
	}

	// A dies without saying goodbye: once its heartbeat expires B holds the
	// licensed slot and serves again.
	later := now.Add(store.InstanceStaleAfter + 5*time.Second)
	beat(t, h.store, b.Nodes, "b", later, limit)
	if b.Nodes.Refusing() || !b.Nodes.Status().Licensed {
		t.Fatalf("after a expired: %+v", b.Nodes.Status())
	}
	if code, _ := readyz(t, b); code != http.StatusOK {
		t.Fatalf("b readyz after a expired = %d", code)
	}
	// A restarts (a new process id): it is now the one outside the set.
	beat(t, h.store, a.Nodes, "a2", later.Add(time.Second), limit)
	if a.Nodes.Status().Licensed {
		t.Fatalf("restarted a should be outside: %+v", a.Nodes.Status())
	}
}

// A rolling update (maxSurge 1) with nodes == replicas never refuses: the
// surge pod is outside the set only until the old pod leaves.
func TestNodeLimitRollingUpdateWithinWindow(t *testing.T) {
	h := newHarness(t)
	exp := time.Now().Add(365 * 24 * time.Hour)
	installLicense(t, h, license.Claims{LicenseID: "JNS-BUS-2NODE", Org: "Acme", IssuedTo: "a@b", Edition: license.EditionBusiness,
		Seats: 0, Nodes: 2, Features: license.BusinessFeatures, Exp: &exp, GraceDays: 30, Term: license.TermSubscription})
	limit := h.server.licenseState().Nodes
	ctx := context.Background()
	t0 := time.Now().UTC()
	gates := map[string]*license.NodeGate{}
	for _, id := range []string{"old-1", "old-2", "new-1", "new-2"} {
		gates[id] = license.NewNodeGate(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	}
	beat(t, h.store, gates["old-1"], "old-1", t0, limit)
	beat(t, h.store, gates["old-2"], "old-2", t0.Add(time.Second), limit)
	// Surge: new-1 starts, runs 3 min, old-1 leaves (row removed), new-2
	// starts, runs 3 min, old-2 leaves.
	now := t0.Add(time.Hour)
	beat(t, h.store, gates["new-1"], "new-1", now, limit)
	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		for _, id := range []string{"old-1", "old-2", "new-1"} {
			beat(t, h.store, gates[id], id, now, limit)
		}
	}
	if err := h.store.RemoveInstance(ctx, "old-1"); err != nil {
		t.Fatal(err)
	}
	beat(t, h.store, gates["new-2"], "new-2", now.Add(time.Second), limit)
	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		for _, id := range []string{"old-2", "new-1", "new-2"} {
			beat(t, h.store, gates[id], id, now, limit)
		}
	}
	if err := h.store.RemoveInstance(ctx, "old-2"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	for _, id := range []string{"new-1", "new-2"} {
		beat(t, h.store, gates[id], id, now, limit)
		if st := gates[id].Status(); !st.Licensed || st.Refusing {
			t.Fatalf("%s after rollout: %+v", id, st)
		}
	}
	for id, g := range gates {
		if g.Refusing() {
			t.Fatalf("%s refused during a rolling update", id)
		}
	}
}

// A single instance is never affected, whatever the key says, and nodes=0
// is unlimited.
func TestNodeLimitSingleInstanceAndUnlimited(t *testing.T) {
	h := newHarness(t)
	g := license.NewNodeGate(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	t0 := time.Now().UTC()
	for i := 0; i < 30; i++ {
		beat(t, h.store, g, "solo", t0.Add(time.Duration(i)*time.Minute), 1)
	}
	if !g.Status().Licensed || g.Refusing() {
		t.Fatalf("single instance: %+v", g.Status())
	}
	other := license.NewNodeGate(slog.New(slog.NewJSONHandler(io.Discard, nil)))
	for i := 0; i < 30; i++ {
		now := t0.Add(time.Duration(i) * time.Minute)
		beat(t, h.store, g, "solo", now, 0)
		beat(t, h.store, other, "extra", now.Add(time.Second), 0)
	}
	if other.Refusing() || !other.Status().Licensed {
		t.Fatalf("unlimited refused: %+v", other.Status())
	}
}

func proxyChat(h *harness, srv *Server) *httptest.ResponseRecorder {
	return serveAs(h, srv, http.MethodPost, "/v1/chat/completions", `{"model":"`+h.model.Name+`","messages":[{"role":"user","content":"hi"}]}`)
}

func serveAs(h *harness, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}
