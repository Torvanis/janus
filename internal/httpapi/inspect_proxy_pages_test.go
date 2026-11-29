package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// writeProxyCA mints a throwaway root and an intermediate it signs and
// writes both to dir, returning (intermediate path, root path).
func writeProxyCA(t *testing.T, dir string) (string, string, []byte) {
	t.Helper()
	mk := func(cn string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(20 * 24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}
		if parent == nil {
			parent, parentKey = tmpl, key
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		return c, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	root, rootKey, rootPEM := mk("Proxy Test Root", nil, nil)
	_, _, interPEM := mk("Proxy Test Intermediate", root, rootKey)
	interPath, rootPath := filepath.Join(dir, "inter.pem"), filepath.Join(dir, "root.pem")
	if err := os.WriteFile(interPath, interPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootPath, rootPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return interPath, rootPath, rootPEM
}

// enableProxyConfig turns the inspecting proxy on in the harness config
// (the listener itself is not started: these pages only read config).
func enableProxyConfig(t *testing.T, h *harness, withRoot bool) []byte {
	t.Helper()
	inter, root, rootPEM := writeProxyCA(t, t.TempDir())
	c := h.server.Config
	c.InspectProxyAddr = ":3128"
	c.InspectProxyPublicAddr = "janus-proxy.example.com:3128"
	c.InspectProxyCACert = inter
	c.InspectProxyHosts = []string{"api.anthropic.com", "api.openai.com"}
	c.InspectProxyUnknownHosts = "tunnel"
	c.InspectProxyFailMode = "closed"
	if withRoot {
		c.InspectProxyCARoot = root
	}
	return rootPEM
}

func seedInspectEvent(t *testing.T, h *harness, e store.InspectProxyEvent) {
	t.Helper()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC().Add(-time.Minute)
	}
	if err := h.store.InsertInspectProxyEvent(context.Background(), &e); err != nil {
		t.Fatal(err)
	}
}

func TestInspectProxyCADownload(t *testing.T) {
	h := newHarness(t)
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/inspect-proxy/ca.pem", nil))
		return rec
	}
	if rec := get(); rec.Code != http.StatusNotFound {
		t.Fatalf("proxy off: %d", rec.Code)
	}

	rootPEM := enableProxyConfig(t, h, true)
	rec := get()
	if rec.Code != http.StatusOK || rec.Body.String() != string(rootPEM) {
		t.Fatalf("root: %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Janus-CA-Kind") != "root" || len(rec.Header().Get("X-Janus-CA-SHA256")) != 95 ||
		rec.Header().Get("Warning") != "" || !strings.Contains(rec.Header().Get("Content-Disposition"), "janus-proxy-ca.pem") {
		t.Fatalf("headers = %v", rec.Header())
	}

	h.server.Config.InspectProxyCARoot = ""
	rec = get()
	if rec.Code != http.StatusOK || rec.Header().Get("X-Janus-CA-Kind") != "intermediate" || !strings.Contains(rec.Header().Get("Warning"), "JANUS_INSPECT_PROXY_CA_ROOT") {
		t.Fatalf("intermediate: %d %v", rec.Code, rec.Header())
	}
	if !strings.Contains(rec.Body.String(), "BEGIN CERTIFICATE") || rec.Body.String() == string(rootPEM) {
		t.Fatal("intermediate body wrong")
	}
}

func TestInspectProxyAdminEndpointsNeedAdmin(t *testing.T) {
	h := newHarness(t)
	enableProxyConfig(t, h, true)
	member := h.sessionFor(t, "member@example.com")
	for _, p := range []string{"/api/v1/admin/inspect-proxy/status", "/api/v1/admin/inspect-proxy/summary", "/api/v1/admin/inspect-proxy/events"} {
		if rec := h.doAsSession(member, http.MethodGet, p, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("%s as non-admin: %d", p, rec.Code)
		}
	}
}

func TestInspectProxyAdminStatus(t *testing.T) {
	h := newHarness(t)
	admin := adminSession(t, h)
	var off map[string]any
	decodeInto(t, h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/status", nil), &off)
	if off["enabled"] != false || len(off) != 1 {
		t.Fatalf("off = %v", off)
	}

	enableProxyConfig(t, h, true)
	var on struct {
		Enabled        bool     `json:"enabled"`
		ListenAddr     string   `json:"listen_addr"`
		PublicAddr     string   `json:"public_addr"`
		DecryptedHosts []string `json:"decrypted_hosts"`
		FailMode       string   `json:"fail_mode"`
		CA             struct {
			Kind                  string   `json:"kind"`
			Subject               string   `json:"subject"`
			DaysLeft              int      `json:"days_left"`
			SHA256                string   `json:"sha256"`
			RootSignsIntermediate bool     `json:"root_signs_intermediate"`
			Warnings              []string `json:"warnings"`
			DownloadURL           string   `json:"download_url"`
		} `json:"ca"`
	}
	decodeInto(t, h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/status", nil), &on)
	if !on.Enabled || on.ListenAddr != ":3128" || on.PublicAddr != "janus-proxy.example.com:3128" || len(on.DecryptedHosts) != 2 || on.FailMode != "closed" {
		t.Fatalf("status = %+v", on)
	}
	if on.CA.Kind != "root" || on.CA.Subject != "CN=Proxy Test Root" || !on.CA.RootSignsIntermediate || len(on.CA.Warnings) != 0 ||
		on.CA.DaysLeft < 18 || on.CA.DaysLeft > 20 || on.CA.DownloadURL != "http://janus.test/inspect-proxy/ca.pem" {
		t.Fatalf("ca = %+v", on.CA)
	}
}

func TestInspectProxyAdminSummaryAndEvents(t *testing.T) {
	h := newHarness(t)
	enableProxyConfig(t, h, true)
	admin := adminSession(t, h)
	ctx := context.Background()

	// Empty state: zero calls, empty breakdowns (never null).
	var empty struct {
		Summary store.InspectProxySummary `json:"summary"`
	}
	rec := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/summary", nil)
	decodeInto(t, rec, &empty)
	if rec.Code != 200 || empty.Summary.Totals.Requests != 0 || empty.Summary.ByPerson == nil || empty.Summary.BlockedBy == nil ||
		!strings.Contains(rec.Body.String(), `"by_provider":[]`) {
		t.Fatalf("empty summary: %d %s", rec.Code, rec.Body.String())
	}
	var emptyEvents struct {
		Events []any `json:"events"`
		Total  int   `json:"total"`
	}
	decodeInto(t, h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/events", nil), &emptyEvents)
	if emptyEvents.Events == nil || emptyEvents.Total != 0 {
		t.Fatalf("empty events = %+v", emptyEvents)
	}

	bob, _, err := h.store.UpsertUserFromIdentity(ctx, "sub-bob", "bob@example.com", "Bob Builder", false, false)
	if err != nil {
		t.Fatal(err)
	}
	seedInspectEvent(t, h, store.InspectProxyEvent{UserID: h.user.ID, Provider: "anthropic", ClientApp: "claude-code", RequestedModel: "claude-sonnet-4-5",
		HTTPStatus: 200, Decision: "allow", UsageReported: true, TokensIn: 1000, TokensOut: 200, TokensCached: 800, TokensCacheWrite5m: 50, TokensCacheWrite1h: 10})
	seedInspectEvent(t, h, store.InspectProxyEvent{UserID: h.user.ID, Provider: "anthropic", ClientApp: "claude-code", HTTPStatus: 451,
		Decision: "block", PolicyReason: "secrets"})
	seedInspectEvent(t, h, store.InspectProxyEvent{UserID: bob.ID, Provider: "openai", ClientApp: "codex", HTTPStatus: 400,
		Decision: "block", PolicyReason: inspectReasonSubscriptionTools})
	seedInspectEvent(t, h, store.InspectProxyEvent{UserID: bob.ID, Provider: "openai", ClientApp: "codex", HTTPStatus: 200, Decision: "allow"})
	// Outside the 30-day window: never counted by default.
	seedInspectEvent(t, h, store.InspectProxyEvent{UserID: bob.ID, Provider: "openai", ClientApp: "codex", HTTPStatus: 200,
		CreatedAt: time.Now().UTC().AddDate(0, 0, -40)})

	var got struct {
		Summary store.InspectProxySummary `json:"summary"`
	}
	decodeInto(t, h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/summary", nil), &got)
	s := got.Summary
	if s.Totals.Requests != 4 || s.Totals.Blocked != 2 || s.Totals.UsageReported != 1 || s.Totals.TokensIn != 1000 ||
		s.Totals.TokensOut != 200 || s.Totals.TokensCached != 800 || s.Totals.CacheWrite != 60 || s.People != 2 {
		t.Fatalf("totals = %+v people=%d", s.Totals, s.People)
	}
	if len(s.ByPerson) != 2 || len(s.ByProvider) != 2 || len(s.ByClientApp) != 2 || len(s.BlockedBy) != 2 {
		t.Fatalf("breakdowns = %+v", s)
	}
	var bobRow *store.InspectProxyGroup
	for i := range s.ByPerson {
		if s.ByPerson[i].Key == bob.ID {
			bobRow = &s.ByPerson[i]
		}
	}
	if bobRow == nil || bobRow.Name != "Bob Builder" || bobRow.Email != "bob@example.com" || bobRow.Requests != 2 || bobRow.UsageReported != 0 {
		t.Fatalf("bob = %+v", bobRow)
	}
	var since90 struct {
		Summary store.InspectProxySummary `json:"summary"`
	}
	decodeInto(t, h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/summary?since=90d", nil), &since90)
	if since90.Summary.Totals.Requests != 5 {
		t.Fatalf("since=90d requests = %d", since90.Summary.Totals.Requests)
	}
	if rec := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/summary?since=soon", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad since: %d", rec.Code)
	}

	type page struct {
		Events []store.InspectProxyEventRow `json:"events"`
		Total  int                          `json:"total"`
	}
	list := func(q string) page {
		t.Helper()
		var p page
		rec := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/events"+q, nil)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body.String())
		}
		decodeInto(t, rec, &p)
		return p
	}
	if p := list(""); p.Total != 4 || len(p.Events) != 4 {
		t.Fatalf("all: %d/%d", p.Total, len(p.Events))
	}
	if p := list("?person=" + bob.ID); p.Total != 2 || p.Events[0].UserName != "Bob Builder" {
		t.Fatalf("person: %+v", p)
	}
	if p := list("?provider=anthropic&decision=block"); p.Total != 1 || p.Events[0].PolicyReason != "secrets" {
		t.Fatalf("provider+decision: %+v", p)
	}
	if p := list("?decision=allow&limit=1&offset=1"); p.Total != 2 || len(p.Events) != 1 {
		t.Fatalf("paging: %d/%d", p.Total, len(p.Events))
	}
	if p := list("?decision=none"); p.Total != 0 {
		t.Fatalf("none: %d", p.Total)
	}
	for _, bad := range []string{"?decision=maybe", "?limit=-1", "?offset=x"} {
		if rec := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/inspect-proxy/events"+bad, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, rec.Code)
		}
	}
}

func TestMyInspectProxy(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	member := h.sessionFor(t, "pat.lee+dev@example.com")
	var off map[string]any
	decodeInto(t, h.doAsSession(member, http.MethodGet, "/api/v1/me/inspect-proxy", nil), &off)
	if off["enabled"] != false || len(off) != 1 {
		t.Fatalf("off = %v", off)
	}
	var me map[string]any
	decodeInto(t, h.doAsSession(member, http.MethodGet, "/api/v1/me", nil), &me)
	if me["inspect_proxy"] != false {
		t.Fatalf("/me inspect_proxy = %v", me["inspect_proxy"])
	}

	enableProxyConfig(t, h, true)
	decodeInto(t, h.doAsSession(member, http.MethodGet, "/api/v1/me", nil), &me)
	if me["inspect_proxy"] != true {
		t.Fatalf("/me inspect_proxy = %v", me["inspect_proxy"])
	}
	type view struct {
		Enabled    bool                         `json:"enabled"`
		PublicAddr string                       `json:"public_addr"`
		ProxyUser  string                       `json:"proxy_user"`
		Access     string                       `json:"access"`
		Recent     []store.InspectProxyEventRow `json:"recent"`
		CA         map[string]any               `json:"ca"`
	}
	get := func() view {
		t.Helper()
		var v view
		rec := h.doAsSession(member, http.MethodGet, "/api/v1/me/inspect-proxy", nil)
		if rec.Code != 200 {
			t.Fatalf("me/inspect-proxy: %d %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "warnings") || strings.Contains(rec.Body.String(), "intermediate\":{") {
			t.Fatalf("person view leaks admin detail: %s", rec.Body.String())
		}
		decodeInto(t, rec, &v)
		return v
	}
	v := get()
	if !v.Enabled || v.PublicAddr != "janus-proxy.example.com:3128" || v.ProxyUser != "pat.leedev" || v.Access != "allowed" ||
		len(v.Recent) != 0 || v.CA["kind"] != "root" || v.CA["sha256"] == "" {
		t.Fatalf("view = %+v", v)
	}

	// Their own calls only, newest first, at most 10.
	var memberID string
	if u, err := h.store.UserByEmail(ctx, "pat.lee+dev@example.com"); err == nil {
		memberID = u.ID
	} else {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		seedInspectEvent(t, h, store.InspectProxyEvent{UserID: memberID, Provider: "anthropic", ClientApp: "claude-code",
			HTTPStatus: 200, CreatedAt: time.Now().UTC().Add(-time.Duration(i+1) * time.Minute)})
	}
	seedInspectEvent(t, h, store.InspectProxyEvent{UserID: h.user.ID, Provider: "openai"})
	if v := get(); len(v.Recent) != 10 || v.Recent[0].UserID != memberID {
		t.Fatalf("recent = %d", len(v.Recent))
	}

	// A blocking group, then Child Safety (which wins).
	grp, err := h.store.CreateGroup(ctx, "Contractors")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, grp.ID, []string{memberID}); err != nil {
		t.Fatal(err)
	}
	setGroupTools(t, h, grp.ID, store.SubscriptionToolsBlock)
	if v := get(); v.Access != inspectReasonSubscriptionTools {
		t.Fatalf("group block: %s", v.Access)
	}
	if err := h.store.SetSecgwFamily(ctx, store.SecgwFamilyInput{Enabled: true, Assignments: []store.SecgwFamilyAssignment{
		{ScopeType: store.SecgwFamilyScopeUser, ScopeID: memberID, ProfileID: store.ChildProfileKids},
	}}, h.user.ID); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if v := get(); v.Access != inspectReasonChildSafety {
		t.Fatalf("child safety: %s", v.Access)
	}
}

func TestProxyUserName(t *testing.T) {
	for in, want := range map[string]string{"Pat.Lee@x.com": "pat.lee", "a+b@x": "ab", "@x": "janus", "ü@x": "janus", "dev_1-x@y": "dev_1-x"} {
		if got := proxyUserName(in); got != want {
			t.Errorf("%q => %q, want %q", in, got, want)
		}
	}
}
