package httpapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

func reportAdminRequest(t *testing.T, h *harness, u *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	h.server.mountReportDeliveryAdminRoutes(router)
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req = req.WithContext(context.WithValue(req.Context(), ctxUser, u))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	return rr
}

type deliveryHTTPRig struct {
	h      *harness
	owner  *store.User
	viewer *store.User
	admin  *store.User
}

func newDeliveryHTTPRig(t *testing.T) *deliveryHTTPRig {
	t.Helper()
	h := newHarness(t)
	ctx := context.Background()
	if err := h.store.UpdateUser(ctx, h.user.ID, "user", true); err != nil {
		t.Fatal(err)
	}
	h.user.Role = "user"
	viewer, _, err := h.store.UpsertUserFromIdentity(ctx, "viewer", "viewer@example.com", "Vera Viewer", false, false)
	if err != nil {
		t.Fatal(err)
	}
	admin, _, err := h.store.UpsertUserFromIdentity(ctx, "boss", "boss@example.com", "Ada Admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	return &deliveryHTTPRig{h: h, owner: h.user, viewer: viewer, admin: admin}
}

// completedRun runs the owner's personal report to completion.
func (g *deliveryHTTPRig) completedRun(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	d := reportDefinitionHTTP()
	if d.Scope != "self" {
		t.Fatalf("fixture expects a personal report, got %q", d.Scope)
	}
	run, err := g.h.store.EnqueueReport(ctx, g.owner.ID, "", d)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := g.h.store.ClaimReportRun(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	n := 3.0
	res := reporting.Result{Version: 1, Definition: d, Columns: []reporting.Column{{Key: "requests", Label: "Requests", Unit: "count"}}, Rows: []reporting.Row{{Values: map[string]*float64{"requests": &n}}}, Totals: map[string]*float64{"requests": &n}}
	if err := g.h.store.FinishReportRun(ctx, run.ID, claimed.LeaseToken, &res, ""); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

func reportAudits(t *testing.T, h *harness, action string) []*store.AuditEntry {
	t.Helper()
	entries, _, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: action, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestReportShareHTTPEnforcesViewerScopeAndAuditsSnapshots(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	runID := g.completedRun(t)
	path := "/reports/runs/" + runID

	// Not shared: plain refusal.
	if rr := reportingRequest(t, h, g.viewer, "GET", path, nil); rr.Code != 403 || strings.Contains(rr.Body.String(), "share_scope_denied") {
		t.Fatalf("unshared view %d %s", rr.Code, rr.Body)
	}
	// Too long, and snapshot by a non-admin.
	if rr := reportingRequest(t, h, g.owner, "POST", path+"/shares", map[string]any{"target_type": "user", "target_id": g.viewer.ID, "days": 999}); rr.Code != 400 || !strings.Contains(rr.Body.String(), "invalid_share") {
		t.Fatalf("over-long share %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, g.owner, "POST", path+"/shares", map[string]any{"target_type": "user", "target_id": g.viewer.ID, "snapshot": true}); rr.Code != 403 {
		t.Fatalf("owner snapshot %d %s", rr.Code, rr.Body)
	}
	rr := reportingRequest(t, h, g.owner, "POST", path+"/shares", map[string]any{"target_type": "user", "target_id": g.viewer.ID})
	if rr.Code != 201 {
		t.Fatalf("share %d %s", rr.Code, rr.Body)
	}
	var created struct {
		Share store.ReportShare `json:"share"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	if d := time.Until(created.Share.ExpiresAt); d < 6*24*time.Hour || d > 7*24*time.Hour+time.Minute || created.Share.TargetName != "Vera Viewer" {
		t.Fatalf("share defaults %+v", created.Share)
	}
	// Named, but the viewer's own access does not cover the owner's
	// personal data: refused with the plain-language reason, no data.
	rr = reportingRequest(t, h, g.viewer, "GET", path, nil)
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "share_scope_denied") || !strings.Contains(rr.Body.String(), "You don't have access to all of this report's data") || strings.Contains(rr.Body.String(), "requests") {
		t.Fatalf("scope not enforced %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, g.viewer, "GET", path+"/sections/summary", nil); rr.Code != 403 {
		t.Fatalf("section scope not enforced %d %s", rr.Code, rr.Body)
	}
	// The viewer cannot list or manage the run's shares.
	if rr := reportingRequest(t, h, g.viewer, "GET", path+"/shares", nil); rr.Code != 403 {
		t.Fatalf("viewer listed shares %d", rr.Code)
	}

	// An administrator's snapshot share: the viewer sees the run as is.
	rr = reportingRequest(t, h, g.admin, "POST", path+"/shares", map[string]any{"target_type": "user", "target_id": g.viewer.ID, "snapshot": true, "days": 2})
	if rr.Code != 201 {
		t.Fatalf("snapshot %d %s", rr.Code, rr.Body)
	}
	var snap struct {
		Share store.ReportShare `json:"share"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &snap)
	rr = reportingRequest(t, h, g.viewer, "GET", path, nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"snapshot":true`) {
		t.Fatalf("snapshot view %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, g.viewer, "POST", path+"/cancel", map[string]any{}); rr.Code != 403 {
		t.Fatalf("viewer could change the run %d", rr.Code)
	}
	mine := reportingRequest(t, h, g.viewer, "GET", "/reports/shared", nil)
	if mine.Code != 200 || strings.Count(mine.Body.String(), `"run_id":"`+runID+`"`) != 2 {
		t.Fatalf("shared with me %d %s", mine.Code, mine.Body)
	}
	creates := reportAudits(t, h, "report.share.create")
	if len(creates) != 2 {
		t.Fatalf("create audits %d", len(creates))
	}
	snapAudited := false
	for _, e := range creates {
		if e.ResourceID == snap.Share.ID && strings.Contains(e.NewValue, `"snapshot":true`) && e.ActorUserID == g.admin.ID {
			snapAudited = true
		}
	}
	if !snapAudited {
		t.Fatalf("snapshot share not audited as such: %+v", creates)
	}
	if views := reportAudits(t, h, "report.share.view"); len(views) != 1 || views[0].ResourceID != snap.Share.ID {
		t.Fatalf("view audits %+v", views)
	}

	// Revoke: not by the viewer; by the admin; then by the owner.
	if rr := reportingRequest(t, h, g.viewer, "DELETE", "/reports/shares/"+snap.Share.ID, nil); rr.Code != 403 {
		t.Fatalf("viewer revoked %d", rr.Code)
	}
	if rr := reportingRequest(t, h, g.admin, "DELETE", "/reports/shares/"+snap.Share.ID, nil); rr.Code != 204 {
		t.Fatalf("revoke %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, g.viewer, "GET", path, nil); rr.Code != 403 || !strings.Contains(rr.Body.String(), "share_scope_denied") {
		t.Fatalf("after snapshot revoke %d %s", rr.Code, rr.Body)
	}
	if rr := reportingRequest(t, h, g.owner, "DELETE", "/reports/shares/"+created.Share.ID, nil); rr.Code != 204 {
		t.Fatalf("owner revoke %d", rr.Code)
	}
	if rr := reportingRequest(t, h, g.owner, "DELETE", "/reports/shares/"+created.Share.ID, nil); rr.Code != 409 {
		t.Fatalf("double revoke %d", rr.Code)
	}
	if rr := reportingRequest(t, h, g.viewer, "GET", path, nil); rr.Code != 403 || strings.Contains(rr.Body.String(), "share_scope_denied") {
		t.Fatalf("after all revokes %d %s", rr.Code, rr.Body)
	}
	if n := len(reportAudits(t, h, "report.share.revoke")); n != 2 {
		t.Fatalf("revoke audits %d", n)
	}
	list := reportingRequest(t, h, g.owner, "GET", path+"/shares", nil)
	if list.Code != 200 || !strings.Contains(list.Body.String(), `"shares":[]`) {
		t.Fatalf("active shares after revoke %d %s", list.Code, list.Body)
	}
}

func TestReportScheduleDeliveryHTTP(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	withBusinessLicense(t, h) // scheduled reports are licensed
	ctx := context.Background()
	// Admin: destinations are checked, stored encrypted, never echoed.
	if rr := reportAdminRequest(t, h, g.admin, "POST", "/admin/reports/webhooks", map[string]any{"name": "Ops", "kind": "slack", "url": "https://10.1.2.3/hook"}); rr.Code != 400 || !strings.Contains(rr.Body.String(), "private network") {
		t.Fatalf("private destination %d %s", rr.Code, rr.Body)
	}
	if rr := reportAdminRequest(t, h, g.admin, "POST", "/admin/reports/webhooks", map[string]any{"name": "Ops", "kind": "slack", "url": "http://hooks.example.com/x"}); rr.Code != 400 {
		t.Fatalf("plain http destination %d %s", rr.Code, rr.Body)
	}
	rr := reportAdminRequest(t, h, g.admin, "POST", "/admin/reports/webhooks", map[string]any{"name": "Ops", "kind": "slack", "url": "https://hooks.example.com/services/T000/B000/secret-part"})
	if rr.Code != 201 || strings.Contains(rr.Body.String(), "secret-part") || !strings.Contains(rr.Body.String(), `"url_hint":"https://hooks.example.com"`) {
		t.Fatalf("create destination %d %s", rr.Code, rr.Body)
	}
	var hook struct {
		Webhook store.ReportWebhookDestination `json:"webhook"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &hook)
	stored, _ := h.store.ReportWebhookDestinationByID(ctx, hook.Webhook.ID)
	if strings.Contains(stored.URLEnc, "secret-part") {
		t.Fatal("webhook address stored in the clear")
	}
	opts := reportingRequest(t, h, g.owner, "GET", "/reports/delivery-options", nil)
	if opts.Code != 200 || !strings.Contains(opts.Body.String(), `"email_enabled":false`) || !strings.Contains(opts.Body.String(), hook.Webhook.ID) || strings.Contains(opts.Body.String(), "hooks.example.com") {
		t.Fatalf("options %d %s", opts.Code, opts.Body)
	}

	// Schedule with delivery.
	rr = reportingRequest(t, h, g.owner, "POST", "/reports", map[string]any{"definition": reportDefinitionHTTP()})
	var saved struct {
		Report store.ReportDefinition `json:"report"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &saved)
	base := map[string]any{"report_id": saved.Report.ID, "frequency": "daily", "timezone": "UTC", "at": "07:00", "enabled": true}
	withEmail := map[string]any{}
	for k, v := range base {
		withEmail[k] = v
	}
	withEmail["delivery"] = map[string]any{"recipients": []any{map[string]string{"type": "user", "id": g.viewer.ID}}, "email": true, "email_format": "csv"}
	if rr := reportingRequest(t, h, g.owner, "POST", "/reports/schedules", withEmail); rr.Code != 400 || !strings.Contains(rr.Body.String(), "email_not_set_up") {
		t.Fatalf("email without SMTP %d %s", rr.Code, rr.Body)
	}
	base["delivery"] = map[string]any{"recipients": []any{map[string]string{"type": "user", "id": g.viewer.ID}}, "in_app": true, "webhooks": []string{hook.Webhook.ID}}
	rr = reportingRequest(t, h, g.owner, "POST", "/reports/schedules", base)
	if rr.Code != 201 {
		t.Fatalf("schedule %d %s", rr.Code, rr.Body)
	}
	var sch struct {
		Schedule store.ReportSchedule `json:"schedule"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &sch)
	id := sch.Schedule.ID
	list := reportingRequest(t, h, g.owner, "GET", "/reports/schedules", nil)
	if !strings.Contains(list.Body.String(), `"name":"Vera Viewer"`) {
		t.Fatalf("recipient names %s", list.Body)
	}
	// Saving without "delivery" (the older client) keeps the plan.
	delete(base, "delivery")
	if rr := reportingRequest(t, h, g.owner, "PUT", "/reports/schedules/"+id, base); rr.Code != 200 || !strings.Contains(rr.Body.String(), hook.Webhook.ID) {
		t.Fatalf("plan lost on update %d %s", rr.Code, rr.Body)
	}

	// Three failed runs pause it; history shows why; resume clears it.
	fired := 0
	fire := func(ok bool) string {
		cur, _ := h.store.ReportScheduleByID(ctx, id)
		// A later day each time, so each occurrence is new.
		fired += 10
		if n, err := h.store.EnqueueDueReports(ctx, cur.NextRunAt.Add(time.Duration(fired)*24*time.Hour+time.Minute)); err != nil || n != 1 {
			t.Fatalf("enqueue %d %v", n, err)
		}
		run, err := h.store.ClaimReportRun(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			n := 1.0
			err = h.store.FinishReportRun(ctx, run.ID, run.LeaseToken, &reporting.Result{Version: 1, Definition: run.Definition, Totals: map[string]*float64{"requests": &n}}, "")
		} else {
			err = h.store.FailReportRun(ctx, run.ID, run.LeaseToken, store.ReportFailure{Code: store.ReportCauseInternal})
		}
		if err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	for i := 0; i < 3; i++ {
		fire(false)
	}
	hist := reportingRequest(t, h, g.owner, "GET", "/reports/schedules/"+id+"/history", nil)
	if hist.Code != 200 || !strings.Contains(hist.Body.String(), "Paused after 3 failed runs in a row") || !strings.Contains(hist.Body.String(), `"next_run_at":null`) {
		t.Fatalf("history %d %s", hist.Code, hist.Body)
	}
	if rr := reportingRequest(t, h, g.viewer, "GET", "/reports/schedules/"+id+"/history", nil); rr.Code != 403 {
		t.Fatalf("someone else's history %d", rr.Code)
	}
	if rr := reportingRequest(t, h, g.owner, "POST", "/reports/schedules/"+id+"/resume", map[string]any{}); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"paused_at":null`) {
		t.Fatalf("resume %d %s", rr.Code, rr.Body)
	}
	if len(reportAudits(t, h, "report.schedule.resume")) != 1 {
		t.Fatal("resume not audited")
	}

	// Send again: only a failed delivery.
	runID := fire(true)
	hist = reportingRequest(t, h, g.owner, "GET", "/reports/schedules/"+id+"/history", nil)
	var hb struct {
		Runs []store.ReportScheduleRunHistory `json:"runs"`
	}
	_ = json.Unmarshal(hist.Body.Bytes(), &hb)
	var hookDelivery store.ReportDeliveryRow
	for _, run := range hb.Runs {
		if run.RunID != runID {
			continue
		}
		for _, d := range run.Deliveries {
			if d.Channel == store.ReportChannelWebhook {
				hookDelivery = d
			}
		}
	}
	if hookDelivery.ID == "" {
		t.Fatalf("no webhook delivery in %s", hist.Body)
	}
	if rr := reportingRequest(t, h, g.owner, "POST", "/reports/deliveries/"+hookDelivery.ID+"/resend", map[string]any{}); rr.Code != 409 {
		t.Fatalf("resend of pending %d", rr.Code)
	}
	claimed, err := h.store.ClaimReportDelivery(ctx, time.Now().Add(time.Second), time.Minute)
	for err == nil && claimed.ID != hookDelivery.ID {
		_ = h.store.CompleteReportDelivery(ctx, claimed.ID, claimed.LeaseToken, store.ReportDeliverySent, "")
		claimed, err = h.store.ClaimReportDelivery(ctx, time.Now().Add(time.Second), time.Minute)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.FailReportDelivery(ctx, claimed.ID, claimed.LeaseToken, "The webhook answered HTTP 404", false); err != nil {
		t.Fatal(err)
	}
	if rr := reportingRequest(t, h, g.viewer, "POST", "/reports/deliveries/"+hookDelivery.ID+"/resend", map[string]any{}); rr.Code != 403 {
		t.Fatalf("someone else's resend %d", rr.Code)
	}
	if rr := reportingRequest(t, h, g.owner, "POST", "/reports/deliveries/"+hookDelivery.ID+"/resend", map[string]any{}); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"status":"pending"`) {
		t.Fatalf("resend %d %s", rr.Code, rr.Body)
	}
}

func TestReportDeliveryAdminSettingsHTTP(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	rr := reportAdminRequest(t, h, g.admin, "GET", "/admin/reports/delivery", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"pause_after_failures":3`) || !strings.Contains(rr.Body.String(), `"configured":false`) {
		t.Fatalf("get %d %s", rr.Code, rr.Body)
	}
	bad := map[string]any{"pause_after_failures": 0, "max_attempts": 5, "attachment_max_mb": 10, "share_default_days": 7, "share_max_days": 30}
	if rr := reportAdminRequest(t, h, g.admin, "PUT", "/admin/reports/delivery", bad); rr.Code != 400 {
		t.Fatalf("invalid %d %s", rr.Code, rr.Body)
	}
	good := map[string]any{"pause_after_failures": 5, "max_attempts": 3, "attachment_max_mb": 5, "share_default_days": 3, "share_max_days": 14, "webhook_allow_private": true}
	if rr := reportAdminRequest(t, h, g.admin, "PUT", "/admin/reports/delivery", good); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"share_max_days":14`) {
		t.Fatalf("save %d %s", rr.Code, rr.Body)
	}
	// Private destinations are now allowed (never this host).
	if rr := reportAdminRequest(t, h, g.admin, "POST", "/admin/reports/webhooks", map[string]any{"name": "Intranet", "kind": "json", "url": "http://10.1.2.3/hook"}); rr.Code != 201 {
		t.Fatalf("allowed private %d %s", rr.Code, rr.Body)
	}
	if rr := reportAdminRequest(t, h, g.admin, "POST", "/admin/reports/webhooks", map[string]any{"name": "Self", "kind": "json", "url": "http://127.0.0.1:8080/x"}); rr.Code != 400 {
		t.Fatalf("this host %d %s", rr.Code, rr.Body)
	}
	if rr := reportAdminRequest(t, h, g.admin, "POST", "/admin/reports/delivery/test-email", map[string]any{}); rr.Code != 502 || !strings.Contains(rr.Body.String(), "Email is not set up") {
		t.Fatalf("test email %d %s", rr.Code, rr.Body)
	}
	if len(reportAudits(t, h, "report.delivery.settings")) != 1 {
		t.Fatal("settings change not audited")
	}
}

func TestReportRecipientSearchIsScopedForNonAdmins(t *testing.T) {
	g := newDeliveryHTTPRig(t)
	h := g.h
	ctx := context.Background()
	team, err := h.store.CreateTeam(ctx, "Finance", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{g.owner.ID, g.viewer.ID} {
		if err := h.store.AddTeamMember(ctx, team.ID, id, "member", "manual", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.CreateTeam(ctx, "Secret team", ""); err != nil {
		t.Fatal(err)
	}
	rr := reportingRequest(t, h, g.owner, "GET", "/reports/recipients?type=user&q=", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "Vera Viewer") || strings.Contains(rr.Body.String(), "Ada Admin") {
		t.Fatalf("people %d %s", rr.Code, rr.Body)
	}
	rr = reportingRequest(t, h, g.owner, "GET", "/reports/recipients?type=team&q=", nil)
	if !strings.Contains(rr.Body.String(), "Finance") || strings.Contains(rr.Body.String(), "Secret team") {
		t.Fatalf("teams %s", rr.Body)
	}
	rr = reportingRequest(t, h, g.admin, "GET", "/reports/recipients?type=team&q=secret", nil)
	if !strings.Contains(rr.Body.String(), "Secret team") {
		t.Fatalf("admin teams %s", rr.Body)
	}
	if rr := reportingRequest(t, h, g.owner, "GET", "/reports/recipients?type=robot", nil); rr.Code != 400 {
		t.Fatalf("bad type %d", rr.Code)
	}
}
