package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/store"
)

const (
	scimTestPatch = `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[`
	scimTestUser  = `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"userName":"`
)

// scimRig is a SCIM endpoint with a token, as a directory connector sees it.
func scimRig(t *testing.T, h *harness) (http.Handler, string) {
	t.Helper()
	r := chi.NewRouter()
	h.server.mountSCIMRoutes(r)
	_, secret, err := h.store.CreateSCIMToken(context.Background(), "directory", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return r, secret
}

// The remove request is the one in Microsoft's SCIM tutorial, "Update Group
// [Remove Members]": the member is named in value, not in the path.
func TestSCIMEntraRemoveOneMemberKeepsTheOthers(t *testing.T) {
	h := newHarness(t)
	r, secret := scimRig(t, h)
	mk := func(n string) string {
		w, b := scimRequest(t, r, "POST", "/scim/v2/Users", secret, scimTestUser+n+`@example.com","active":true}`)
		if w.Code != 201 {
			t.Fatal(w.Code, b)
		}
		return b["id"].(string)
	}
	a, b, c := mk("a"), mk("b"), mk("c")
	w, g := scimRequest(t, r, "POST", "/scim/v2/Groups", secret, `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:Group"],"displayName":"Eng","members":[{"value":"`+a+`"},{"value":"`+b+`"},{"value":"`+c+`"}]}`)
	if w.Code != 201 {
		t.Fatal(w.Code, g)
	}
	path := "/scim/v2/Groups/" + g["id"].(string)
	inGroup := func(id string) bool {
		t.Helper()
		ids, err := h.store.GroupIDsForUser(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return len(ids) == 1
	}
	w, out := scimRequest(t, r, http.MethodPatch, path, secret, scimTestPatch+`{"op":"Remove","path":"members","value":[{"$ref":null,"value":"`+a+`"}]}]}`)
	if w.Code != 200 || inGroup(a) || !inGroup(b) || !inGroup(c) {
		t.Fatalf("remove one member = %d; members now %v", w.Code, out["members"])
	}
	// Without a value the RFC reading stands: every member goes.
	w, out = scimRequest(t, r, http.MethodPatch, path, secret, scimTestPatch+`{"op":"remove","path":"members"}]}`)
	if w.Code != 200 || inGroup(b) || inGroup(c) {
		t.Fatalf("remove all members = %d; members now %v", w.Code, out["members"])
	}
}

// The first request is Microsoft's "Requests made to disable users, without
// feature flag", which is Entra ID's default.
func TestSCIMEntraTextBooleansDisableAndEnable(t *testing.T) {
	h := newHarness(t)
	r, secret := scimRig(t, h)
	w, b := scimRequest(t, r, "POST", "/scim/v2/Users", secret, scimTestUser+`leaver@example.com","active":"True","emails":[{"value":"leaver@example.com","type":"work","primary":"True"}]}`)
	if w.Code != 201 || b["active"] != true {
		t.Fatal(w.Code, b)
	}
	id := b["id"].(string)
	for _, step := range []struct {
		op     string
		active bool
	}{
		{`{"op":"Replace","path":"active","value":"False"}`, false},
		{`{"op":"Replace","value":{"active":"True"}}`, true},
		{`{"op":"Replace","value":{"active":"false"}}`, false},
	} {
		w, b = scimRequest(t, r, "PATCH", "/scim/v2/Users/"+id, secret, scimTestPatch+step.op+`]}`)
		u, err := h.store.UserByID(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || u.IsActive != step.active || b["active"] != step.active {
			t.Fatalf("%s = %d %v; account active %v", step.op, w.Code, b, u.IsActive)
		}
	}
	if w, b = scimRequest(t, r, "PATCH", "/scim/v2/Users/"+id, secret, scimTestPatch+`{"op":"Replace","path":"active","value":"no"}]}`); w.Code != 400 {
		t.Fatalf("active \"no\" = %d %v, want 400", w.Code, b)
	}
}

// signinTestHarness is newHarness, on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL names a disposable database. Each
// test then gets a schema of its own.
func signinTestHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		return newHarness(t)
	}
	ctx := context.Background()
	admin, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "signin_" + strings.ReplaceAll(store.NewID(), "-", "")[:16]
	if _, err := admin.DB().Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.DB().Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		_ = admin.Close()
	})
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := store.Open(ctx, dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return newHarnessOn(t, db)
}

// A directory sends "disable" and "new title" together. Whichever is saved
// last, the person stays disabled and has the title.
func TestSCIMPatchesSentTogetherAllApply(t *testing.T) {
	h := signinTestHarness(t)
	r, secret := scimRig(t, h)
	ctx := context.Background()
	for i := 0; i < 30; i++ {
		s, err := h.store.SaveSCIMResource(ctx, "Users", "", map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:User"}, "userName": store.NewID() + "@example.com", "active": true})
		if err != nil {
			t.Fatal(err)
		}
		id := s["id"].(string)
		codes := make([]int, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for k, op := range []string{`{"op":"replace","path":"active","value":false}`, `{"op":"replace","path":"title","value":"Lead"}`} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest("PATCH", "/scim/v2/Users/"+id, strings.NewReader(scimTestPatch+op+`]}`))
				req.Header.Set("Content-Type", "application/scim+json")
				req.Header.Set("Authorization", "Bearer "+secret)
				w := httptest.NewRecorder()
				<-start
				r.ServeHTTP(w, req)
				codes[k] = w.Code
			}()
		}
		close(start)
		wg.Wait()
		if codes[0] != 200 || codes[1] != 200 {
			t.Fatalf("round %d answered %v, want both 200", i, codes)
		}
		u, err := h.store.UserByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		after, err := h.store.SCIMResource(ctx, "Users", id)
		if err != nil {
			t.Fatal(err)
		}
		if u.IsActive || after["active"] != false || after["title"] != "Lead" {
			t.Fatalf("round %d: account active %v, stored active %v, title %v", i, u.IsActive, after["active"], after["title"])
		}
	}
}
