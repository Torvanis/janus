package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// sharedXAI is one xAI account that several people sign in to: every sign-in
// has its own tokens, and a revoke ends all of them (the worst a vendor may
// do under RFC 7009, and what Janus has to assume).
type sharedXAI struct {
	mu        sync.Mutex
	seq       int
	access    map[string]bool // live access tokens
	refresh   map[string]bool // live refresh tokens
	revoked   []string
	inference []string // access token of each chat
	refuse    bool     // the model list answers 403 (no API access)
	gate      *sync.WaitGroup
}

func newSharedXAI(t *testing.T) *sharedXAI {
	f := &sharedXAI{access: map[string]bool{}, refresh: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	p, _ := subscription.Get("xai")
	x := p.(*subscription.XAI)
	saved := *x
	*x = subscription.XAI{ClientID: "test-client", DeviceURL: srv.URL + "/device", TokenURL: srv.URL + "/token",
		UserinfoURL: srv.URL + "/userinfo", RevokeURL: srv.URL + "/revoke", InferenceURL: srv.URL + "/v1"}
	t.Cleanup(func() { *x = saved })
	return f
}

func (f *sharedXAI) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.URL.Path == "/v1/models" {
		f.mu.Lock()
		gate := f.gate
		f.mu.Unlock()
		if gate != nil { // hold until everybody connecting has got this far
			gate.Done()
			gate.Wait()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch r.URL.Path {
	case "/device":
		reply(200, map[string]any{"device_code": "dev", "user_code": "ABCD-EFGH", "verification_uri": "https://accounts.x.ai/device", "expires_in": 600, "interval": 1})
		return
	case "/token":
		if old := r.Form.Get("refresh_token"); r.Form.Get("grant_type") == "refresh_token" {
			if !f.refresh[old] {
				reply(400, map[string]any{"error": "invalid_grant"})
				return
			}
			delete(f.refresh, old)
		}
		f.seq++
		a, rt := "access-"+itoa(f.seq), "refresh-"+itoa(f.seq)
		f.access[a], f.refresh[rt] = true, true
		reply(200, map[string]any{"access_token": a, "refresh_token": rt, "expires_in": 86400})
		return
	case "/revoke":
		f.revoked = append(f.revoked, r.Form.Get("token"))
		f.access, f.refresh = map[string]bool{}, map[string]bool{}
		return
	}
	if !f.access[bearer] {
		reply(401, map[string]any{"error": "invalid_token"})
		return
	}
	switch r.URL.Path {
	case "/userinfo":
		reply(200, map[string]any{"sub": "family-account", "email": "family@example.com", "name": "Family"})
	case "/v1/models":
		if f.refuse {
			reply(403, map[string]any{"error": "forbidden"})
			return
		}
		reply(200, map[string]any{"data": []any{map[string]any{"id": "grok-a"}, map[string]any{"id": "grok-b"}}})
	case "/v1/chat/completions":
		f.inference = append(f.inference, bearer)
		reply(200, map[string]any{"id": "x", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "hi"}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 1}})
	default:
		reply(404, map[string]any{})
	}
}

func (f *sharedXAI) revokes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.revoked...)
}

// sharingHarness is newHarness, on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL names a disposable loopback database.
func sharingHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		return newHarness(t)
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "sharing_" + strings.ReplaceAll(strings.ToLower(store.NewID()), "-", "")[:16]
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	st, err := store.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return newHarnessOn(t, st)
}

// sharer is one Janus user who signs in to the shared account.
type sharer struct {
	h     *harness
	id    string
	sess  *auth.Session
	token string
}

func newSharer(t *testing.T, h *harness, name string) *sharer {
	t.Helper()
	sess := h.sessionFor(t, name+"@example.com")
	_, token, err := h.store.CreateToken(context.Background(), sess.UserID, name)
	if err != nil {
		t.Fatal(err)
	}
	return &sharer{h: h, id: sess.UserID, sess: sess, token: token}
}

func (p *sharer) connect(t *testing.T) map[string]any {
	t.Helper()
	_, out := p.h.connectXAI(t, p.sess)
	return out
}

func (p *sharer) mustConnect(t *testing.T) *store.SubscriptionConnection {
	t.Helper()
	if out := p.connect(t); out["status"] != "connected" {
		t.Fatalf("connect: %v", out)
	}
	return p.conn(t)
}

func (p *sharer) mustBeRefused(t *testing.T) {
	t.Helper()
	out := p.connect(t)
	msg, _ := out["message"].(string)
	if out["status"] != "failed" || !strings.Contains(msg, "already connected to another Janus user") || !strings.Contains(msg, "administrator can allow sharing") {
		t.Fatalf("want a refusal that names the remedy, got %v", out)
	}
	if strings.Contains(msg, "@") {
		t.Fatalf("the refusal names somebody: %s", msg)
	}
}

func (p *sharer) conn(t *testing.T) *store.SubscriptionConnection {
	t.Helper()
	c, err := p.h.store.UserSubscription(context.Background(), p.id, "xai")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (p *sharer) chat(model string) *httptest.ResponseRecorder {
	return p.h.doAsServiceToken(p.token, http.MethodPost, "/v1/chat/completions",
		[]byte(`{"model":"my/xai/`+model+`","messages":[{"role":"user","content":"hi"}]}`))
}

// mustWork proves the person's own sign-in still answers, renewal included.
func (p *sharer) mustWork(t *testing.T, model string) {
	t.Helper()
	if err := p.h.store.ExpireSubscriptionAccess(context.Background(), p.conn(t).ID); err != nil {
		t.Fatal(err)
	}
	if rec := p.chat(model); rec.Code != http.StatusOK {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
}

func setSharing(t *testing.T, h *harness, on bool) {
	t.Helper()
	if rec := h.doAsSession(adminSession(t, h), http.MethodPut, "/api/v1/admin/subscriptions/sharing", map[string]any{"enabled": on}); rec.Code != http.StatusOK {
		t.Fatalf("set sharing: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSharedSubscriptionAccount(t *testing.T) {
	h := sharingHarness(t)
	fake := newSharedXAI(t)
	ctx := context.Background()
	admin := adminSession(t, h)
	h.enableXAISubscriptions(t, admin, true)
	alice, bob, carol := newSharer(t, h, "alice"), newSharer(t, h, "bob"), newSharer(t, h, "carol")

	// Off by default: the second person is refused and the first keeps working.
	a := alice.mustConnect(t)
	h.selectModels(t, alice.sess, a.ID, "grok-a")
	bob.mustBeRefused(t)
	alice.mustWork(t, "grok-a")

	// Only an administrator can change that.
	if rec := h.doAsSession(bob.sess, http.MethodPut, "/api/v1/admin/subscriptions/sharing", map[string]any{"enabled": true}); rec.Code != http.StatusForbidden {
		t.Fatalf("a member changed the switch: %d", rec.Code)
	}
	bob.mustBeRefused(t)
	setSharing(t, h, true)

	// On: an own connection, own tokens, own model choice, own history.
	b := bob.mustConnect(t)
	if b.ID == a.ID || len(b.SelectedModels) != 0 {
		t.Fatalf("second connection: %+v", b)
	}
	h.selectModels(t, bob.sess, b.ID, "grok-b")
	alice.mustWork(t, "grok-a")
	bob.mustWork(t, "grok-b")
	fake.mu.Lock()
	sent := append([]string{}, fake.inference...)
	fake.mu.Unlock()
	for i, p := range []*sharer{alice, bob} {
		stored, err := h.server.Cipher.Decrypt(p.conn(t).EncryptedAccessToken())
		if got := sent[len(sent)-2+i]; err != nil || got != stored {
			t.Fatalf("person %d: sent %s, own token %s (%v)", i, got, stored, err)
		}
	}
	if sent[len(sent)-1] == sent[len(sent)-2] {
		t.Fatal("both people used the same token")
	}
	if rec := alice.chat("grok-b"); rec.Code != http.StatusForbidden {
		t.Fatalf("alice used bob's model choice: %d", rec.Code)
	}
	h.waitForUsageEvents(4)
	for _, p := range []*sharer{alice, bob} {
		events, _, err := h.store.ListRequests(ctx, store.RequestFilter{Limit: 100, Source: "subscription", UserID: p.id})
		if err != nil || len(events) == 0 {
			t.Fatalf("requests of %s: %d %v", p.id, len(events), err)
		}
		for _, e := range events {
			if e.SubscriptionID != p.conn(t).ID {
				t.Fatalf("a request of %s is on connection %s", p.id, e.SubscriptionID)
			}
		}
	}
	if rec := h.doAsSession(bob.sess, http.MethodDelete, "/api/v1/me/subscriptions/"+a.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("bob reached alice's connection: %d", rec.Code)
	}

	// Administrators see that the account is shared; the people do not.
	var list struct {
		Sharing     bool `json:"sharing"`
		Connections []struct {
			Shared bool `json:"shared_account"`
		} `json:"connections"`
	}
	decodeInto(t, h.doAsSession(admin, http.MethodGet, "/api/v1/admin/subscriptions", nil), &list)
	if !list.Sharing || len(list.Connections) != 2 || !list.Connections[0].Shared || !list.Connections[1].Shared {
		t.Fatalf("admin list: %+v", list)
	}
	mine := h.doAsSession(bob.sess, http.MethodGet, "/api/v1/me/subscriptions", nil).Body.String()
	if !strings.Contains(mine, b.ID) || strings.Contains(mine, "shared") || strings.Contains(mine, a.ID) || strings.Contains(mine, "alice") {
		t.Fatalf("bob's own page: %s", mine)
	}

	// Bob's sign-in dies: only his connection needs reconnecting.
	bobRefresh, _ := h.server.Cipher.Decrypt(bob.conn(t).EncryptedRefreshToken())
	fake.mu.Lock()
	delete(fake.refresh, bobRefresh)
	fake.mu.Unlock()
	_ = h.store.ExpireSubscriptionAccess(ctx, b.ID)
	if rec := bob.chat("grok-b"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), CodeSubscriptionReauth) {
		t.Fatalf("bob after his sign-in ended: %d %s", rec.Code, rec.Body.String())
	}
	alice.mustWork(t, "grok-a")

	// Off again: whoever is connected stays and can reconnect; nobody joins.
	setSharing(t, h, false)
	if again := bob.mustConnect(t); again.ID != b.ID || again.Status != store.SubscriptionActive {
		t.Fatalf("bob's reconnect: %+v", again)
	}
	bob.mustWork(t, "grok-b")
	alice.mustWork(t, "grok-a")
	carol.mustBeRefused(t)

	// Disconnecting, deleting a person and a failed connect leave alice alone.
	if rec := h.doAsSession(bob.sess, http.MethodDelete, "/api/v1/me/subscriptions/"+b.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("disconnect: %d %s", rec.Code, rec.Body.String())
	}
	alice.mustWork(t, "grok-a")
	bob.mustBeRefused(t)
	setSharing(t, h, true)
	bob.mustConnect(t)
	for _, step := range []struct{ method, path string }{
		{http.MethodDelete, "/api/v1/admin/users/" + bob.id}, {http.MethodPost, "/api/v1/admin/users/" + bob.id + "/purge"},
	} {
		if rec := h.doAsSession(admin, step.method, step.path, nil); rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", step.method, step.path, rec.Code, rec.Body.String())
		}
	}
	if _, err := h.store.UserSubscription(ctx, bob.id, "xai"); err != store.ErrNotFound {
		t.Fatalf("bob's connection after the purge: %v", err)
	}
	alice.mustWork(t, "grok-a")
	fake.mu.Lock()
	fake.refuse = true
	fake.mu.Unlock()
	if out := carol.connect(t); out["status"] != "failed" {
		t.Fatalf("connect without API access: %v", out)
	}
	fake.mu.Lock()
	fake.refuse = false
	fake.mu.Unlock()
	alice.mustWork(t, "grok-a")
	if got := fake.revokes(); len(got) != 0 {
		t.Fatalf("revoked at the vendor while alice was connected: %v", got)
	}

	// The last person's sign-in is still revoked.
	last, _ := h.server.Cipher.Decrypt(alice.conn(t).EncryptedRefreshToken())
	if rec := h.doAsSession(alice.sess, http.MethodDelete, "/api/v1/me/subscriptions/"+a.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("last disconnect: %d", rec.Code)
	}
	if got := fake.revokes(); len(got) != 1 || got[0] != last {
		t.Fatalf("last disconnect revoked %v, want its own token", got)
	}

	audits, _, err := h.store.ListAudit(ctx, store.AuditFilter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	changes := 0
	for _, e := range audits {
		if e.Action == "subscription_sharing_updated" {
			changes++
		}
	}
	if changes != 3 {
		t.Fatalf("audited switch changes: %d, want 3", changes)
	}
}

// Two people whose sign-ins both pass the first check at the same moment:
// while sharing is off, one of them gets the account.
func TestSharedAccountConnectRace(t *testing.T) {
	h := sharingHarness(t)
	fake := newSharedXAI(t)
	h.enableXAISubscriptions(t, adminSession(t, h), true)
	people := []*sharer{newSharer(t, h, "alice"), newSharer(t, h, "bob")}
	pending := make([]string, len(people))
	for i, p := range people {
		var start struct {
			ID string `json:"pending_id"`
		}
		decodeInto(t, h.doAsSession(p.sess, http.MethodPost, "/api/v1/me/subscriptions/xai/connect", nil), &start)
		pending[i] = start.ID
	}
	time.Sleep(1100 * time.Millisecond) // the vendor's polling interval
	gate := &sync.WaitGroup{}
	gate.Add(len(people))
	fake.mu.Lock()
	fake.gate = gate
	fake.mu.Unlock()
	bodies := make([]string, len(people))
	var wg sync.WaitGroup
	for i, p := range people {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bodies[i] = h.doAsSession(p.sess, http.MethodPost, "/api/v1/me/subscriptions/connect/"+pending[i]+"/poll", nil).Body.String()
		}()
	}
	// After both model lists were read the winner reads it once more.
	gate.Wait()
	fake.mu.Lock()
	fake.gate = nil
	fake.mu.Unlock()
	wg.Wait()
	connected, refused := 0, 0
	for _, b := range bodies {
		if strings.Contains(b, `"status":"connected"`) {
			connected++
		}
		if strings.Contains(b, "another Janus user") {
			refused++
		}
	}
	if connected != 1 || refused != 1 {
		t.Fatalf("connected %d, refused %d: %v", connected, refused, bodies)
	}
	if got := fake.revokes(); len(got) != 0 {
		t.Fatalf("the refused sign-in was revoked: %v", got)
	}
}
