package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/reporting"
)

// Security and credential report types are for administrators only: the
// catalog hides them from other people, and a run is refused at
// validation (organization scope) or at the scope check.
func TestReportOpsTypesAdminOnly(t *testing.T) {
	h := newHarness(t)
	admin, err := h.server.Sessions.Create(context.Background(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	other := h.sessionFor(t, "report-types-other@example.com")
	templates := func(rr int, body []byte) map[string]reporting.Definition {
		t.Helper()
		if rr != http.StatusOK {
			t.Fatalf("catalog: %d %s", rr, body)
		}
		var c reporting.Catalog
		if err := json.Unmarshal(body, &c); err != nil {
			t.Fatal(err)
		}
		out := map[string]reporting.Definition{}
		for _, d := range c.Templates {
			out[d.Template] = d
		}
		return out
	}
	rr := h.doAsSession(admin, http.MethodGet, "/api/v1/reports/catalog", nil)
	all := templates(rr.Code, rr.Body.Bytes())
	for _, id := range []string{reporting.FamilySecurity, reporting.FamilyProviderSLA, reporting.FamilyMigration, reporting.FamilyCredentials} {
		if _, ok := all[id]; !ok {
			t.Fatalf("admin catalog lacks %s", id)
		}
	}
	rr = h.doAsSession(other, http.MethodGet, "/api/v1/reports/catalog", nil)
	mine := templates(rr.Code, rr.Body.Bytes())
	if _, ok := mine[reporting.FamilySecurity]; ok {
		t.Fatal("security template shown to a non-admin")
	}
	if _, ok := mine[reporting.FamilyCredentials]; ok {
		t.Fatal("credentials template shown to a non-admin")
	}
	if _, ok := mine[reporting.FamilyProviderSLA]; !ok {
		t.Fatal("provider SLA hidden from a non-admin")
	}
	// A non-admin cannot run them, neither for the organization nor for
	// themselves.
	for _, id := range []string{reporting.FamilySecurity, reporting.FamilyCredentials} {
		d := all[id]
		if rr := h.doAsSession(other, http.MethodPost, "/api/v1/reports/runs", map[string]any{"definition": d}); rr.Code != http.StatusForbidden {
			t.Fatalf("%s organization run by non-admin: %d %s", id, rr.Code, rr.Body)
		}
		d.Scope = "self"
		if rr := h.doAsSession(other, http.MethodPost, "/api/v1/reports/runs", map[string]any{"definition": d}); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s personal run: %d %s", id, rr.Code, rr.Body)
		}
	}
	// The administrator can.
	if rr := h.doAsSession(admin, http.MethodPost, "/api/v1/reports/runs", map[string]any{"definition": all[reporting.FamilyCredentials]}); rr.Code != http.StatusAccepted {
		t.Fatalf("admin credentials run: %d %s", rr.Code, rr.Body)
	}
}
