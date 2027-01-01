package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Deleting something that is not there answers "not found" on every
// administrator route and leaves nothing in the audit log.
func TestDeletingWhatIsNotThereIsNotFound(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	ctx := context.Background()
	audited := func() int {
		t.Helper()
		var n int
		if err := h.store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	tried := 0
	err := chi.Walk(h.handler.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method != http.MethodDelete || !strings.HasPrefix(route, "/api/v1/admin/") || !strings.HasSuffix(strings.TrimSuffix(route, "/"), "}") {
			return nil
		}
		path := route
		for strings.Contains(path, "{") {
			i, j := strings.Index(path, "{"), strings.Index(path, "}")
			path = path[:i] + "00000000-0000-4000-8000-000000000000" + path[j+1:]
		}
		tried++
		before := audited()
		rec := h.do(http.MethodDelete, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("DELETE %s: %d %s", route, rec.Code, strings.TrimSpace(rec.Body.String()))
		}
		if n := audited() - before; n != 0 {
			t.Errorf("DELETE %s wrote %d audit entries", route, n)
		}
		return nil
	})
	if err != nil || tried < 15 {
		t.Fatalf("%d routes tried (%v)", tried, err)
	}
	before := audited()
	if rec := h.do(http.MethodPatch, "/api/v1/admin/groups/nobody", map[string]any{"name": "x"}); rec.Code != http.StatusNotFound || audited() != before {
		t.Errorf("rename a group that is not there: %d, %d audit entries", rec.Code, audited()-before)
	}
}
