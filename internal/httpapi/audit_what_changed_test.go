package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// lastAudit is the newest entry of an action, its two sides decoded.
func lastAudit(t *testing.T, h *harness, action string) (before, after map[string]any, raw string) {
	t.Helper()
	rows := auditRows(t, h, store.AuditFilter{Action: action})
	if len(rows) == 0 {
		t.Fatalf("no %s in the audit log", action)
	}
	for in, out := range map[string]*map[string]any{rows[0].OldValue: &before, rows[0].NewValue: &after} {
		if in != "" {
			if err := json.Unmarshal([]byte(in), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	return before, after, rows[0].OldValue + rows[0].NewValue
}

// Naming a group whose members become administrators is the change an auditor
// looks for: the entry shows every setting before and after, and never a secret.
func TestSignInSourceChangesAreAuditedInFull(t *testing.T) {
	h, _ := idpHarness(t)
	dir := map[string]any{"url": "ldap://127.0.0.1:1", "base_dn": "dc=example,dc=com", "bind_dn": "cn=a", "bind_password": "blueberry-1", "enabled": false}
	put := func(path string, body any) string {
		t.Helper()
		rec := h.do(http.MethodPut, path, body)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
		id, _ := decodeBody(t, rec)["id"].(string)
		return id
	}
	const directory = "/api/v1/admin/directory"
	put(directory, dir)
	delete(dir, "bind_password")
	dir["admin_groups"], dir["bind_dn"], dir["user_filter"] = []string{"all-staff"}, "cn=b", "(uid={login})"
	put(directory, dir)
	before, after, raw := lastAudit(t, h, "directory.update")
	if fmt.Sprint(before["admin_groups"]) == fmt.Sprint(after["admin_groups"]) || fmt.Sprint(after["admin_groups"]) != "[all-staff]" ||
		before["bind_dn"] != "cn=a" || after["bind_dn"] != "cn=b" || before["user_filter"] != "" || after["user_filter"] != "(uid={login})" || after["bind_password_changed"] != false {
		t.Errorf("directory change: %s", raw)
	}
	dir["bind_password"] = "blueberry-2"
	put(directory, dir)
	if _, after, raw := lastAudit(t, h, "directory.update"); after["bind_password_changed"] != true || strings.Contains(raw, "blueberry") {
		t.Errorf("new bind password: %s", raw)
	}
	if rec := h.do(http.MethodDelete, directory, nil); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code, rec.Body)
	}
	if before, _, raw := lastAudit(t, h, "directory.delete"); before["bind_dn"] != "cn=b" {
		t.Errorf("deleted directory: %s", raw)
	}

	idp := map[string]any{"slug": "okta", "name": "Okta", "issuer_url": "https://okta.example.com", "client_id": "c1", "client_secret": "blueberry-3", "admin_groups": []string{"it"}, "enabled": false}
	const providers = "/api/v1/admin/identity-providers"
	rec := h.do(http.MethodPost, providers, idp)
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Code, rec.Body)
	}
	id := decodeBody(t, rec)["id"].(string)
	if _, after, raw := lastAudit(t, h, "identity_provider.create"); fmt.Sprint(after["admin_groups"]) != "[it]" {
		t.Errorf("new provider: %s", raw)
	}
	delete(idp, "client_secret")
	idp["admin_groups"], idp["client_id"], idp["groups_claim"], idp["scopes"] = []string{"it", "all-staff"}, "c2", "roles", []string{"openid"}
	put(providers+"/"+id, idp)
	before, after, raw = lastAudit(t, h, "identity_provider.update")
	if fmt.Sprint(before["admin_groups"]) != "[it]" || fmt.Sprint(after["admin_groups"]) != "[it all-staff]" || before["client_id"] != "c1" || after["client_id"] != "c2" ||
		after["groups_claim"] != "roles" || fmt.Sprint(after["scopes"]) != "[openid]" || after["client_secret_changed"] != false {
		t.Errorf("provider change: %s", raw)
	}
	idp["client_secret"] = "blueberry-4"
	put(providers+"/"+id, idp)
	if _, after, raw := lastAudit(t, h, "identity_provider.update"); after["client_secret_changed"] != true || strings.Contains(raw, "blueberry") {
		t.Errorf("new client secret: %s", raw)
	}
	if rec := h.do(http.MethodDelete, providers+"/"+id, nil); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code, rec.Body)
	}
	if before, _, raw := lastAudit(t, h, "identity_provider.delete"); fmt.Sprint(before["admin_groups"]) != "[it all-staff]" {
		t.Errorf("deleted provider: %s", raw)
	}
}

// The entry of a deletion says what is gone, not only its id.
func TestDeletionsAreAuditedWithWhatWasRemoved(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	bizLicense(t, h)
	ctx := context.Background()
	remove := func(path string) {
		t.Helper()
		if rec := h.do(http.MethodDelete, path, nil); rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body)
		}
	}
	grants, err := h.store.ListGrants(ctx, "")
	if err != nil || len(grants) == 0 {
		t.Fatal(len(grants), err)
	}
	g := grants[0]
	q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, ModelID: g.ModelID, Metric: store.MetricCostUSD, Limit: quotaLimitFromInput(store.MetricCostUSD, 12.5), Window: store.WindowDaily, BreachBehavior: store.BreachHardKill}
	if err := h.store.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	rule := &store.AlertRule{Trigger: "quota_80", Severity: "warning", Channels: []string{"webhook"}, WebhookURL: "https://hooks.example.com/services/blueberry", Enabled: true}
	if err := h.store.CreateAlertRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	remove("/api/v1/admin/grants/" + g.ID)
	remove("/api/v1/admin/quotas/" + q.ID)
	remove("/api/v1/admin/alerts/" + rule.ID)

	if old, _, raw := lastAudit(t, h, "grant_deleted"); old["model_id"] != g.ModelID || old["model_name"] != g.ModelName || old["grantee_type"] != g.GranteeType || old["grantee_name"] != g.GranteeName {
		t.Errorf("grant: %s", raw)
	}
	if old, _, raw := lastAudit(t, h, "quota_deleted"); old["subject_type"] != "user" || old["subject_id"] != h.user.ID || old["model_id"] != g.ModelID ||
		old["metric"] != store.MetricCostUSD || old["limit"] != 12.5 || old["window"] != store.WindowDaily || old["breach_behavior"] != store.BreachHardKill {
		t.Errorf("quota: %s", raw)
	}
	if old, _, raw := lastAudit(t, h, "alert_deleted"); old["trigger"] != "quota_80" || fmt.Sprint(old["channels"]) != "[webhook]" ||
		!strings.Contains(fmt.Sprint(old["webhook_url"]), "hooks.example.com") || strings.Contains(raw, "blueberry") {
		t.Errorf("alert rule: %s", raw)
	}
	for _, path := range []string{"grants/" + g.ID, "quotas/" + q.ID, "alerts/" + rule.ID} {
		if rec := h.do(http.MethodDelete, "/api/v1/admin/"+path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("delete %s again: %d", path, rec.Code)
		}
	}
}

// A mistyped id is not found, and a second factor that was not there is not
// reported as removed.
func TestRemovingASecondFactorThatIsNotThereIsNotAudited(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	const unknown = "11111111-2222-3333-4444-555555555555"
	if rec := h.do(http.MethodDelete, "/api/v1/admin/users/"+unknown+"/totp", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown person: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodPost, "/api/v1/admin/docs-feedback/"+unknown+"/resolve", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown feedback: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodDelete, "/api/v1/admin/users/"+h.user.ID+"/totp", nil); rec.Code != http.StatusOK {
		t.Errorf("a person without a second factor: %d %s", rec.Code, rec.Body)
	}
	if rows := auditRows(t, h, store.AuditFilter{Action: "user_totp_disabled"}); len(rows) != 0 {
		t.Errorf("the audit log says a second factor was removed: %+v", rows[0])
	}
}
