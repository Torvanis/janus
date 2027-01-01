package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestAdminCallsForMissingItemsAnswer404(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	const id = "00000000-0000-0000-0000-000000000000"
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodDelete, "/api/v1/admin/groups/" + id, nil},
		{http.MethodDelete, "/api/v1/admin/teams/" + id, nil},
		{http.MethodPost, "/api/v1/admin/users/" + id + "/password", map[string]any{"password": "correct horse battery"}},
		{http.MethodPut, "/api/v1/admin/users/" + id + "/smart-card", map[string]any{"identity": "a@b.mil"}},
		{http.MethodPut, "/api/v1/admin/decision-models/" + id + "/settings", map[string]any{}},
	} {
		rec := h.do(c.method, c.path, c.body)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"code":"`+CodeNotFound+`"`) {
			t.Errorf("%s %s = %d %s, want 404", c.method, c.path, rec.Code, rec.Body)
		}
	}
}

func TestDeletingAnIdentityProviderGroupSaysWhyNot(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	ctx := context.Background()
	g, err := h.store.EnsureGroup(ctx, "from-okta", true)
	if err != nil {
		t.Fatal(err)
	}
	rec := h.do(http.MethodDelete, "/api/v1/admin/groups/"+g.ID, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "read-only. Change them in the identity provider.") {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
}

// openapi.json requires both dates on every team.
func TestTeamListCarriesTheDatesItsSchemaRequires(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	if _, err := h.store.CreateTeam(context.Background(), "Ops", ""); err != nil {
		t.Fatal(err)
	}
	teams, _ := decodeBody(t, h.do(http.MethodGet, "/api/v1/admin/teams", nil))["teams"].([]any)
	if len(teams) == 0 {
		t.Fatal("no teams listed")
	}
	for _, row := range teams {
		team := row.(map[string]any)
		if team["archived_at"] != "0001-01-01T00:00:00Z" {
			t.Errorf("archived_at = %v, want the zero time", team["archived_at"])
		}
		if created, _ := team["created_at"].(string); created == "" || strings.HasPrefix(created, "0001") {
			t.Errorf("created_at = %v", team["created_at"])
		}
	}
}
