package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/license"
	"github.com/torvanis/janus/internal/store"
)

// groupAdmin is an administrator through a directory group: role "user" with
// admin_via_group.
func groupAdmin(t *testing.T, h *harness) *store.User {
	t.Helper()
	u, _, err := h.store.UpsertUserFromIdentity(context.Background(), "via", "via@example.com", "Group Admin", false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !u.IsAdmin() || u.Role == store.RoleAdmin {
		t.Fatalf("setup: %+v", u)
	}
	return u
}

// expiredBusinessLicense installs a Business key past its grace period.
func expiredBusinessLicense(t *testing.T, h *harness) {
	t.Helper()
	exp := time.Now().Add(-60 * 24 * time.Hour)
	installLicense(t, h, license.Claims{LicenseID: "JNS-BUS-EXP", Org: "Acme", IssuedTo: "a@b", Edition: license.EditionBusiness,
		Seats: 100, Nodes: 3, Features: license.BusinessFeatures, Exp: &exp, GraceDays: 30, Term: license.TermSubscription})
}

// An administrator through a directory group gets the alerts other
// administrators get, and can receive a deleted person's reports.
func TestGroupAdministratorsGetAlertsAndReports(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	via := groupAdmin(t, h)
	h.server.Alerts.Dispatch(ctx, alerting.Event{Title: "Upstream unreachable", Body: "x", Severity: "critical", NotifyAdmins: true})
	notes, _, err := h.store.ListNotifications(ctx, via.ID, false, 10)
	if err != nil || len(notes) != 1 {
		t.Errorf("notices for a group administrator = %d (%v), want 1", len(notes), err)
	}
	sess, _ := h.server.Sessions.Create(ctx, via.ID)
	doc := decodeBody(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/reports/retention", nil))["retention"].(map[string]any)
	doc["transfer_to_user_id"] = via.ID
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/reports/retention", doc); rec.Code != http.StatusOK {
		t.Errorf("choose a group administrator to receive reports = %d %s", rec.Code, rec.Body)
	}
}

// The last-administrator refusal is about the person being changed: one
// working administrator can change anybody who is not the last one.
func TestLastAdministratorGuardCountsTheOthers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	promote(t, h) // the one active administrator by role
	sess, _ := h.server.Sessions.Create(ctx, h.user.ID)
	gone, _, err := h.store.UpsertUserFromIdentity(ctx, "gone", "gone@example.com", "Former Admin", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpdateUser(ctx, gone.ID, store.RoleAdmin, false); err != nil {
		t.Fatal(err)
	}
	via := groupAdmin(t, h)
	want := func(what string, code int, method, id string, body map[string]any) {
		t.Helper()
		if rec := h.doAsSession(sess, method, "/api/v1/admin/users/"+id, body); rec.Code != code {
			t.Errorf("%s = %d %s, want %d", what, rec.Code, rec.Body, code)
		}
	}
	want("demote an already disabled administrator", 200, http.MethodPatch, gone.ID, map[string]any{"role": "user"})
	want("delete an already disabled administrator", 200, http.MethodDelete, gone.ID, nil)
	want("edit the teams of a group administrator", 200, http.MethodPatch, via.ID, map[string]any{"team_ids": []string{}})
	want("demote yourself while a group administrator remains", 200, http.MethodPatch, h.user.ID, map[string]any{"role": "user"})

	// Now the group administrator is the last one.
	viaSess, _ := h.server.Sessions.Create(ctx, via.ID)
	sess = viaSess
	want("change the teams of the last administrator", 200, http.MethodPatch, via.ID, map[string]any{"team_ids": []string{}})
	want("disable the last administrator", 400, http.MethodPatch, via.ID, map[string]any{"is_active": false})
	want("promote somebody", 200, http.MethodPatch, h.user.ID, map[string]any{"role": "admin"})
	sess, _ = h.server.Sessions.Create(ctx, h.user.ID)
	want("disable a group administrator", 200, http.MethodPatch, via.ID, map[string]any{"is_active": false})
	want("demote the last administrator", 400, http.MethodPatch, h.user.ID, map[string]any{"role": "user"})
}

// Two administrators demote each other at the same moment: one stays.
func TestTwoAdministratorsCannotDemoteEachOtherAtOnce(t *testing.T) {
	h := signinTestHarness(t)
	ctx := context.Background()
	other, _, err := h.store.UpsertUserFromIdentity(ctx, "second", "second@example.com", "Second", false, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		for _, id := range []string{h.user.ID, other.ID} {
			if err := h.store.UpdateUser(ctx, id, store.RoleAdmin, true); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for actor, target := range map[string]string{h.user.ID: other.ID, other.ID: h.user.ID} {
			sess, err := h.server.Sessions.Create(ctx, actor)
			if err != nil {
				t.Fatal(err)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				h.doAsSession(sess, http.MethodPatch, "/api/v1/admin/users/"+target, map[string]any{"role": "user"})
			}()
		}
		close(start)
		wg.Wait()
		if admins, err := h.store.AdminUserIDs(ctx); err != nil || len(admins) == 0 {
			t.Fatalf("round %d left %d administrators (%v)", i, len(admins), err)
		}
	}
}

// Leaving "enabled" out of the request starts a capture just the same, so it
// needs the Business feature just the same.
func TestCaptureNeedsTheFeatureWithoutEnabledInTheBody(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	body := map[string]any{"config": map[string]any{"filter": map[string]any{"match": "all", "outcome": "failure"}, "retention": map[string]any{"max_age_hours": 1, "max_count": 10}}}
	rec := h.do(http.MethodPut, "/api/v1/admin/troubleshooting", body)
	cur, err := h.store.CurrentTroubleshootingSession(context.Background())
	running := err == nil && cur != nil && cur.Enabled
	if rec.Code != http.StatusPaymentRequired || running {
		t.Errorf("captures on Community = %d %s (session running: %v), want 402", rec.Code, rec.Body, running)
	}
	withBusinessLicense(t, h)
	if rec := h.do(http.MethodPut, "/api/v1/admin/troubleshooting", body); rec.Code != http.StatusOK {
		t.Errorf("captures on Business = %d %s, want 200", rec.Code, rec.Body)
	}
}

// Custom engine models and ComfyUI workflows are models: like every other
// model they cannot be created on an expired key.
func TestExpiredLicenseBlocksCustomEngineAndComfyModels(t *testing.T) {
	rg := newCustomRig(t)
	promote(t, rg.harness)
	expiredBusinessLicense(t, rg.harness)
	for path, body := range map[string]map[string]any{
		"/custom-engine/models": {"name": "pixel-gen", "template": json.RawMessage(customImageTemplate)},
		"/comfyui/workflows":    {"name": "w", "workflow": map[string]any{}},
	} {
		if rec := rg.do(http.MethodPost, "/api/v1/admin/upstreams/"+rg.up.ID+path, body); rec.Code != http.StatusPaymentRequired {
			t.Errorf("POST %s on an expired key = %d %s, want 402", path, rec.Code, rec.Body)
		}
	}
}

// An administrator working under a team opens a person who is not in it.
func TestPersonPageIgnoresTheCallersTeam(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	promote(t, h)
	other, _, err := h.store.UpsertUserFromIdentity(ctx, "o", "o@example.com", "Other", false, false)
	if err != nil {
		t.Fatal(err)
	}
	tm, err := h.store.CreateTeam(ctx, "Admins", h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.AddTeamMember(ctx, tm.ID, h.user.ID, "leader", "manual", ""); err != nil {
		t.Fatal(err)
	}
	if err := h.store.CreateQuota(ctx, &store.Quota{SubjectType: "team", SubjectID: tm.ID, Metric: "requests", Limit: 10, Window: store.WindowDaily, BreachBehavior: store.BreachHardKill}); err != nil {
		t.Fatal(err)
	}
	_, key, err := h.store.CreateTeamToken(ctx, h.user.ID, "ops", tm.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec := h.doWithToken(key, http.MethodGet, "/api/v1/admin/users/"+other.ID, nil)
	if rec.Code != 200 {
		t.Fatalf("open a person with an administrator's team key = %d %s", rec.Code, rec.Body)
	}
	if q := decodeBody(t, rec)["quotas"].([]any); len(q) != 0 {
		t.Errorf("their quotas list the caller's team: %v", q)
	}
}

// Past the grace period, what is already set up can still be edited and
// turned off; only turning something on needs a license.
func TestExpiredLicenseAllowsEditsOfExistingItems(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	ctx := context.Background()
	withBusinessLicense(t, h)
	if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, "second", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	second, err := h.store.ModelByUpstreamAndName(ctx, h.model.UpstreamID, "second")
	if err != nil {
		t.Fatal(err)
	}
	mk := func(path string, body map[string]any, key string) string {
		t.Helper()
		rec := h.do(http.MethodPost, path, body)
		if rec.Code >= 300 {
			t.Fatalf("setup %s = %d %s", path, rec.Code, rec.Body)
		}
		return decodeBody(t, rec)[key].(map[string]any)["id"].(string)
	}
	withFallback := mk("/api/v1/admin/managed-models", map[string]any{"name": "fast", "target_model_id": h.model.ID, "fallback_model_id": second.ID, "fallback_triggers": []string{"model_down"}}, "managed_model")
	plain := mk("/api/v1/admin/managed-models", map[string]any{"name": "plain", "target_model_id": h.model.ID}, "managed_model")
	mail := mk("/api/v1/admin/alerts", map[string]any{"trigger": "quota_exhausted", "channels": []string{"email"}}, "alert")
	inApp := mk("/api/v1/admin/alerts", map[string]any{"trigger": "quota_exhausted", "channels": []string{"in_app"}}, "alert")
	idp, err := h.store.CreateIdentityProvider(ctx, h.server.Cipher, store.IdentityProviderInput{Slug: "partner", Name: "Partner", IssuerURL: "https://idp.invalid", ClientID: "c", ClientSecret: "old", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	provider := func(enabled bool, secret string) map[string]any {
		return map[string]any{"slug": "partner", "name": "Partner", "issuer_url": "https://idp.invalid", "client_id": "c", "client_secret": secret, "enabled": enabled}
	}
	directory := func(enabled bool) map[string]any {
		return map[string]any{"url": "ldap://127.0.0.1:1", "base_dn": "dc=x", "user_filter": "(uid={login})", "enabled": enabled}
	}
	if rec := h.do(http.MethodPut, "/api/v1/admin/directory", directory(true)); rec.Code != 200 {
		t.Fatalf("setup directory = %d %s", rec.Code, rec.Body)
	}
	policy := func(name string, enabled bool, checks ...map[string]any) map[string]any {
		return map[string]any{"name": name, "enabled": enabled, "checks": checks}
	}
	check := func(kind, mode string, enabled bool) map[string]any {
		return map[string]any{"kind": kind, "mode": mode, "enabled": enabled}
	}
	enforcing := mk("/api/v1/admin/secgw/policies", policy("enforcing", true, check("secrets", "block", true), check("pii", "observe", true), check("shape", "block", false)), "policy")
	expiredBusinessLicense(t, h)
	want := func(what string, code int, method, path string, body map[string]any) {
		t.Helper()
		if rec := h.do(method, "/api/v1/admin"+path, body); rec.Code != code {
			t.Errorf("%s = %d %s, want %d", what, rec.Code, rec.Body, code)
		}
	}
	want("rename a managed model whose fallback is unchanged", 200, http.MethodPatch, "/managed-models/"+withFallback,
		map[string]any{"name": "faster", "target_model_id": h.model.ID, "fallback_model_id": second.ID, "fallback_triggers": []string{"model_down"}})
	want("rename a managed model and add a fallback", 402, http.MethodPatch, "/managed-models/"+plain,
		map[string]any{"name": "plainer", "fallback_model_id": second.ID, "fallback_triggers": []string{"model_down"}})
	if after, err := h.store.ManagedModelByID(ctx, plain); err != nil || after.Name != "plain" {
		t.Errorf("the refused edit was half saved: name is now %q (%v)", after.Name, err)
	}
	want("turn an e-mail alert off", 200, http.MethodPut, "/alerts/"+mail, map[string]any{"trigger": "quota_exhausted", "channels": []string{"email"}, "enabled": false})
	want("turn an e-mail alert on", 402, http.MethodPut, "/alerts/"+mail, map[string]any{"trigger": "quota_exhausted", "channels": []string{"email"}, "enabled": true})
	want("add e-mail to an alert", 402, http.MethodPut, "/alerts/"+inApp, map[string]any{"trigger": "quota_exhausted", "channels": []string{"in_app", "email"}})
	want("give an identity provider its new client secret", 200, http.MethodPut, "/identity-providers/"+idp.ID, provider(true, "new"))
	want("turn an identity provider off", 200, http.MethodPut, "/identity-providers/"+idp.ID, provider(false, ""))
	want("turn an identity provider on", 402, http.MethodPut, "/identity-providers/"+idp.ID, provider(true, ""))
	want("edit the directory", 200, http.MethodPut, "/directory", directory(true))
	want("turn the directory off", 200, http.MethodPut, "/directory", directory(false))
	want("turn the directory on", 402, http.MethodPut, "/directory", directory(true))
	want("remove the directory", 204, http.MethodDelete, "/directory", nil)
	want("connect a directory", 402, http.MethodPut, "/directory", directory(false))
	secgw := "/secgw/policies/" + enforcing
	want("rename an enforcing policy", 200, http.MethodPut, secgw, policy("renamed", true, check("secrets", "block", true), check("pii", "observe", true), check("shape", "block", false)))
	want("block with a check that observed", 402, http.MethodPut, secgw, policy("renamed", true, check("secrets", "block", true), check("pii", "block", true)))
	want("turn on a check that was off", 402, http.MethodPut, secgw, policy("renamed", true, check("secrets", "block", true), check("shape", "block", true)))
	want("add a blocking check", 402, http.MethodPut, secgw, policy("renamed", true, check("secrets", "block", true), check("terms", "block", true)))
	want("redact instead of block, and remove a check", 200, http.MethodPut, secgw, policy("renamed", true, check("secrets", "redact", true)))
	want("turn the policy off", 200, http.MethodPut, secgw, policy("renamed", false, check("secrets", "redact", true)))
	want("turn the policy on again", 402, http.MethodPut, secgw, policy("renamed", true, check("secrets", "redact", true)))
	want("create an enforcing policy", 402, http.MethodPost, "/secgw/policies", policy("new", false, check("secrets", "block", true)))
}
