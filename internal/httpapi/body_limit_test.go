package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// countedBody is a request body of `left` bytes that counts what was read.
type countedBody struct{ left, read int }

func (c *countedBody) Read(p []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.left)
	for i := range p[:n] {
		p[i] = 'a'
	}
	c.left -= n
	c.read += n
	return n, nil
}

// postHuge sends a 32 MB JSON string in the named field and reports how much
// of it the server read.
func postHuge(h *harness, method, path, field string, cookies []*http.Cookie) (*httptest.ResponseRecorder, int) {
	c := &countedBody{left: 32 << 20}
	req := httptest.NewRequest(method, path, io.MultiReader(strings.NewReader(`{"`+field+`":"`), c, strings.NewReader(`"}`)))
	req.Header.Set("Content-Type", "application/json")
	for _, ck := range cookies {
		req.AddCookie(ck)
		if ck.Name == "janus_csrf" {
			req.Header.Set("X-Janus-CSRF", ck.Value)
		}
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec, c.read
}

// Nobody is signed in: the sign-in forms stop reading at 64 KB and say why.
func TestSignInBodiesAreCapped(t *testing.T) {
	h := newHarness(t)
	h.server.Config.DevAuthEnabled = false
	check := func(path, field string) {
		t.Helper()
		rec, read := postHuge(h, http.MethodPost, path, field, nil)
		if rec.Code != http.StatusRequestEntityTooLarge || read > 2*maxAuthBody {
			t.Errorf("%s = %d after reading %d bytes, want 413 within %d", path, rec.Code, read, 2*maxAuthBody)
		}
	}
	check("/auth/local/setup", "email")
	if _, err := h.store.CreateLocalUser(t.Context(), "ada@example.com", "Ada", "right-password-1", false); err != nil {
		t.Fatal(err)
	}
	check("/auth/local/login", "email")
	check("/auth/local/totp", "pending")
	// An ordinary sign-in is not affected.
	if rec := h.jsonPost("/auth/local/login", map[string]any{"email": "ada@example.com", "password": "right-password-1"}, nil); rec.Code != http.StatusOK {
		t.Fatalf("ordinary sign-in = %d %s", rec.Code, rec.Body)
	}
}

// Every route of the gateway, called by somebody without a session or key,
// reads a bounded part of the body. A new public route that decodes r.Body
// directly fails here.
func TestNoRouteReadsAnUnboundedAnonymousBody(t *testing.T) {
	h := newHarness(t)
	h.server.Config.DevAuthEnabled = false
	router, ok := h.handler.(chi.Router)
	if !ok {
		t.Fatalf("handler is %T, want a chi router", h.handler)
	}
	routes := 0
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		switch method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return nil
		}
		routes++
		path := strings.NewReplacer("{", "", "}", "", "*", "chat/completions").Replace(route)
		if rec, read := postHuge(h, method, path, "x", nil); read > 2*maxAuthBody {
			t.Errorf("%s %s read %d KB of an anonymous body (answer %d)", method, route, read>>10, rec.Code)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if routes < 100 {
		t.Fatalf("walked %d routes, expected the whole router", routes)
	}
}

// The signed-in account forms use the same limit.
func TestAccountBodiesAreCapped(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	withBusinessLicense(t, h)
	s, err := h.server.Sessions.Create(t.Context(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	ck := []*http.Cookie{{Name: "janus_session", Value: s.ID}, {Name: "janus_csrf", Value: s.CSRFToken}}
	for path, method := range map[string]string{
		"/api/v1/me/local/password":                      http.MethodPut,
		"/api/v1/me/local/totp/confirm":                  http.MethodPost,
		"/api/v1/me/local/totp/disable":                  http.MethodPost,
		"/api/v1/admin/users/local":                      http.MethodPost,
		"/api/v1/admin/users/" + h.user.ID + "/password": http.MethodPost,
		"/api/v1/admin/identity-providers":               http.MethodPost,
		"/api/v1/admin/identity-providers/test":          http.MethodPost,
		"/api/v1/admin/directory":                        http.MethodPut,
		"/api/v1/admin/directory/test":                   http.MethodPost,
	} {
		if rec, read := postHuge(h, method, path, "x", ck); read > 2*maxAuthBody || rec.Code < 400 {
			t.Errorf("%s %s = %d after reading %d bytes", method, path, rec.Code, read)
		}
	}
}
