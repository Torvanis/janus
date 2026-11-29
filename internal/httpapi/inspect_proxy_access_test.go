package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/store"
)

// vendorReply stands in for the vendor: it counts every request that
// would have reached it and answers 200.
type vendorReply struct{ hits atomic.Int64 }

func (v *vendorReply) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	v.hits.Add(1)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","usage":{"input_tokens":3,"output_tokens":1}}`)), Request: r}, nil
}

// accessRig runs the real inspecting proxy with the gateway's policy,
// authenticator and recorder in front of a counting vendor.
type accessRig struct {
	h      *harness
	addr   string
	pool   *x509.CertPool
	vendor *vendorReply
}

func newAccessRig(t *testing.T, h *harness) *accessRig {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "Janus access test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	ca, err := inspectproxy.NewAuthority(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}))
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	vendor := &vendorReply{}
	p, err := inspectproxy.New(inspectproxy.Options{
		Authority: ca, Hosts: []string{"api.anthropic.com", "chatgpt.com"},
		Authenticate: h.server.AuthenticateProxyCredential, Recorder: h.store,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Policy: h.server.InspectProxyPolicy(), Transport: vendor,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return &accessRig{h: h, addr: ln.Addr().String(), pool: pool, vendor: vendor}
}

// call sends one request through the proxy with a Janus key and a fake
// vendor sign-in.
func (a *accessRig) call(t *testing.T, janusKey, method, rawURL, body string) (int, string) {
	t.Helper()
	proxyURL, _ := url.Parse("http://anyone:" + janusKey + "@" + a.addr)
	c := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: a.pool}, ForceAttemptHTTP2: true,
	}}
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, rawURL, rd)
	req.Header.Set("Authorization", "Bearer sk-ant-oat01-vendor-seat-credential")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const accessMessagesBody = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`

// lastInspectEvent waits for the user's newest recorded proxy call.
func (h *harness) lastInspectEvent(t *testing.T, userID string, want int) *store.InspectProxyEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		evs, err := h.store.ListInspectProxyEvents(context.Background(), userID, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) >= want {
			return evs[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorded %d proxy events for the user, want %d", len(evs), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func setGroupTools(t *testing.T, h *harness, groupID, value string) {
	t.Helper()
	sess := adminSession(t, h)
	rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/admin/groups/"+groupID, map[string]any{"subscription_tools": value})
	if rec.Code != http.StatusOK {
		t.Fatalf("set subscription tools: %d %s", rec.Code, rec.Body.String())
	}
}

// TestInspectAccessGroupBlock: a member of a group set to Block gets
// nothing through the proxy (model call and model list), sees where to go
// instead, and the vendor is never reached; the same person is relayed
// again once the group is set back to Allow, and a non-member is never
// affected.
func TestInspectAccessGroupBlock(t *testing.T) {
	h := newHarness(t)
	h.server.Config.PublicURL = "https://janus.example"
	ctx := context.Background()
	kid, kidKey := h.otherUser(t, "member-1", "member@example.com")
	_, otherKey := h.otherUser(t, "other-1", "other@example.com")
	grp, err := h.store.CreateGroup(ctx, "Contractors")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, grp.ID, []string{kid.ID}); err != nil {
		t.Fatal(err)
	}
	a := newAccessRig(t, h)

	// Allow (the default): relayed.
	if code, body := a.call(t, kidKey, http.MethodPost, "https://api.anthropic.com/v1/messages", accessMessagesBody); code != 200 || a.vendor.hits.Load() != 1 {
		t.Fatalf("allow: %d %s hits=%d", code, body, a.vendor.hits.Load())
	}

	setGroupTools(t, h, grp.ID, store.SubscriptionToolsBlock)
	before := a.vendor.hits.Load()
	code, body := a.call(t, kidKey, http.MethodPost, "https://api.anthropic.com/v1/messages", accessMessagesBody)
	if code != http.StatusUnavailableForLegalReasons {
		t.Fatalf("block: status %d %s", code, body)
	}
	for _, want := range []string{`"type":"permission_error"`, "Blocked by Janus: AI subscription tools are turned off for your account.",
		"https://janus.example/chat", "https://janus.example/docs/getting-started"} {
		if !strings.Contains(body, want) {
			t.Fatalf("block body lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "sk-ant-oat01") || strings.Contains(body, kidKey) {
		t.Fatalf("block body carries a credential: %s", body)
	}
	ev := h.lastInspectEvent(t, kid.ID, 2)
	if ev.Decision != store.InspectDecisionBlock || ev.PolicyReason != inspectReasonSubscriptionTools ||
		ev.HTTPStatus != 451 || ev.RequestedModel != "claude-opus-5-5" {
		t.Fatalf("event = %+v", ev)
	}
	// Side calls are refused too (Codex's shape on chatgpt.com).
	if code, body := a.call(t, kidKey, http.MethodGet, "https://api.anthropic.com/v1/models", ""); code != 451 || !strings.Contains(body, "/chat") {
		t.Fatalf("models list: %d %s", code, body)
	}
	if code, body := a.call(t, kidKey, http.MethodGet, "https://chatgpt.com/backend-api/codex/models", ""); code != 400 || !strings.Contains(body, "janus_policy_block") {
		t.Fatalf("codex models: %d %s", code, body)
	}
	if got := a.vendor.hits.Load(); got != before {
		t.Fatalf("a blocked member reached the vendor %d times", got-before)
	}
	// No content violation is written for an access refusal.
	if vs, err := h.store.ListSecgwViolations(ctx, store.SecgwViolationFilter{}); err != nil || len(vs) != 0 {
		t.Fatalf("violations = %d (%v), want none", len(vs), err)
	}

	// A non-member is relayed.
	if code, body := a.call(t, otherKey, http.MethodPost, "https://api.anthropic.com/v1/messages", accessMessagesBody); code != 200 || a.vendor.hits.Load() != before+1 {
		t.Fatalf("non-member: %d %s", code, body)
	}

	// Back to Allow: relayed again.
	setGroupTools(t, h, grp.ID, store.SubscriptionToolsAllow)
	if code, body := a.call(t, kidKey, http.MethodPost, "https://api.anthropic.com/v1/messages", accessMessagesBody); code != 200 {
		t.Fatalf("allow again: %d %s", code, body)
	}
}

// TestInspectAccessChildSafetyForcesBlock: Child Safety blocks a covered
// child even when their only group allows subscription tools, and needs
// no safety model to do it.
func TestInspectAccessChildSafetyForcesBlock(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	kid, kidKey := h.otherUser(t, "kid-1", "kid@example.com")
	grp, err := h.store.CreateGroup(ctx, "Family")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, grp.ID, []string{kid.ID}); err != nil {
		t.Fatal(err)
	}
	setGroupTools(t, h, grp.ID, store.SubscriptionToolsAllow)
	if err := h.store.SetSecgwFamily(ctx, store.SecgwFamilyInput{Enabled: true, Assignments: []store.SecgwFamilyAssignment{
		{ScopeType: store.SecgwFamilyScopeUser, ScopeID: kid.ID, ProfileID: store.ChildProfileKids},
	}}, h.user.ID); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	a := newAccessRig(t, h)
	code, body := a.call(t, kidKey, http.MethodPost, "https://api.anthropic.com/v1/messages", accessMessagesBody)
	if code != 451 || !strings.Contains(body, "/chat") || a.vendor.hits.Load() != 0 {
		t.Fatalf("child: %d %s hits=%d", code, body, a.vendor.hits.Load())
	}
	if ev := h.lastInspectEvent(t, kid.ID, 1); ev.Decision != store.InspectDecisionBlock || ev.PolicyReason != inspectReasonChildSafety {
		t.Fatalf("event = %+v", ev)
	}

	// Child Safety switched off: the group's Allow applies again.
	if err := h.store.SetSecgwFamily(ctx, store.SecgwFamilyInput{Enabled: false}, h.user.ID); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if code, body := a.call(t, kidKey, http.MethodPost, "https://api.anthropic.com/v1/messages", accessMessagesBody); code != 200 || a.vendor.hits.Load() != 1 {
		t.Fatalf("child safety off: %d %s", code, body)
	}
}

// TestInspectAccessServiceTokenAndNoUser: a service token belongs to no
// group or child, so the access rule never refuses it.
func TestInspectAccessServiceTokenAndNoUser(t *testing.T) {
	h := newHarness(t)
	dec, err := h.server.InspectProxyPolicy().(inspectproxy.AccessPolicy).Access(context.Background(),
		inspectproxy.AccessRequest{Principal: inspectproxy.Principal{ServiceTokenID: "svc-1"}, Host: "api.anthropic.com"})
	if err != nil || dec.Block {
		t.Fatalf("service token: %+v %v", dec, err)
	}
}

// TestAdminGroupSubscriptionToolsSetting: the setting is listed, settable
// on any group (identity-provider groups included), validated, and audited.
func TestAdminGroupSubscriptionToolsSetting(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	sess := adminSession(t, h)
	grp, err := h.store.CreateGroup(ctx, "Interns")
	if err != nil {
		t.Fatal(err)
	}
	idp, err := h.store.EnsureGroup(ctx, "idp-students", true)
	if err != nil {
		t.Fatal(err)
	}
	list := func() map[string]string {
		rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/groups", nil)
		var out struct {
			Groups []store.Group `json:"groups"`
		}
		decodeInto(t, rec, &out)
		m := map[string]string{}
		for _, g := range out.Groups {
			m[g.ID] = g.SubscriptionTools
		}
		return m
	}
	if got := list(); got[grp.ID] != "allow" || got[idp.ID] != "allow" {
		t.Fatalf("default = %v, want allow", got)
	}
	setGroupTools(t, h, grp.ID, "block")
	setGroupTools(t, h, idp.ID, "block")
	if got := list(); got[grp.ID] != "block" || got[idp.ID] != "block" {
		t.Fatalf("after block = %v", got)
	}
	// Membership of an identity-provider group stays read-only.
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/admin/groups/"+idp.ID, map[string]any{"name": "x"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("idp rename: %d", rec.Code)
	}
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/admin/groups/"+grp.ID, map[string]any{"subscription_tools": "maybe"}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "subscription_tools") {
		t.Fatalf("bad value: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/admin/groups/nope", map[string]any{"subscription_tools": "block"}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing group: %d", rec.Code)
	}
	entries, _, err := h.store.ListAudit(ctx, store.AuditFilter{Action: "group_subscription_tools_changed"})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("audit entries = %d, want 2", len(entries))
	}
	for _, e := range entries {
		if !strings.Contains(e.OldValue, `"allow"`) || !strings.Contains(e.NewValue, `"block"`) {
			t.Fatalf("audit = %+v", e)
		}
	}
	// Setting the same value again writes no new entry.
	setGroupTools(t, h, grp.ID, "block")
	if entries, _, _ := h.store.ListAudit(ctx, store.AuditFilter{Action: "group_subscription_tools_changed"}); len(entries) != 2 {
		t.Fatalf("a no-op change was audited: %d", len(entries))
	}
}
