package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

func reportOpsAudits(t *testing.T, h *harness, action string) []*store.AuditEntry {
	t.Helper()
	entries, _, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: action, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func reportOpsSessions(t *testing.T, h *harness) (admin, other *auth.Session, otherID string) {
	t.Helper()
	admin, err := h.server.Sessions.Create(context.Background(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	other = h.sessionFor(t, "report-ops-other@example.com")
	return admin, other, other.UserID
}

func TestReportOperationsEndpointAuthAndContent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin, other, otherID := reportOpsSessions(t, h)
	if rr := h.doAsSession(other, http.MethodGet, "/api/v1/admin/reports/operations", nil); rr.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", rr.Code)
	}
	run, err := h.store.EnqueueReport(ctx, otherID, "", reportDefinitionHTTP())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.ClaimReportRunWith(ctx, store.ReportClaimOptions{Lease: 2 * time.Minute, Worker: "janus-reports-1-cafe"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.EnqueueReport(ctx, otherID, "", reportDefinitionHTTP()); err != nil {
		t.Fatal(err)
	}
	if err := h.store.HeartbeatReportRun(ctx, run.ID, "", time.Minute); err == nil {
		t.Fatal("heartbeat without a token must fail")
	}
	// Make the running run look stuck: last update 2 minutes ago.
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE report_run SET heartbeat_at=? WHERE id=?`, store.FormatTime(time.Now().Add(-2*time.Minute)), run.ID); err != nil {
		t.Fatal(err)
	}
	rr := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/reports/operations", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin: %d %s", rr.Code, rr.Body)
	}
	var snap store.ReportOpsSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Running) != 1 || snap.Running[0].Worker != "janus-reports-1-cafe" || !snap.Running[0].Stale || !strings.Contains(snap.Running[0].Blocker, "No update from janus-reports-1-cafe") {
		t.Fatalf("running: %+v", snap.Running)
	}
	if len(snap.Queue) != 1 || snap.Queue[0].OwnerName != "Other User" || snap.QueueByLane["interactive"] != 1 || snap.Slots.Max < 1 {
		t.Fatalf("queue: %+v %+v %+v", snap.Queue, snap.QueueByLane, snap.Slots)
	}
	for _, key := range []string{`"summaries"`, `"failures"`, `"retention"`, `"result_days":30`, `"heartbeat_age_seconds"`} {
		if !strings.Contains(rr.Body.String(), key) {
			t.Fatalf("body lacks %s: %s", key, rr.Body)
		}
	}
	// The worker name stays off the owner's own run view.
	own := h.doAsSession(other, http.MethodGet, "/api/v1/reports/runs/"+run.ID, nil)
	if own.Code != http.StatusOK || strings.Contains(own.Body.String(), "janus-reports-1-cafe") {
		t.Fatalf("owner view: %d %s", own.Code, own.Body)
	}
}

func TestReportRetentionEndpoint(t *testing.T) {
	h := newHarness(t)
	admin, other, _ := reportOpsSessions(t, h)
	if rr := h.doAsSession(other, http.MethodPut, "/api/v1/admin/reports/retention", map[string]any{"result_days": 5}); rr.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", rr.Code)
	}
	rr := h.doAsSession(admin, http.MethodGet, "/api/v1/admin/reports/retention", nil)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"result_days":30`) || !strings.Contains(rr.Body.String(), `"run_days":180`) {
		t.Fatalf("defaults: %d %s", rr.Code, rr.Body)
	}
	rr = h.doAsSession(admin, http.MethodPut, "/api/v1/admin/reports/retention", map[string]any{"result_days": 40, "run_days": 10, "deleted_user_reports": "transfer"})
	if rr.Code != 400 || !strings.Contains(rr.Body.String(), "at least as long as results") {
		t.Fatalf("invalid: %d %s", rr.Code, rr.Body)
	}
	rr = h.doAsSession(admin, http.MethodPut, "/api/v1/admin/reports/retention", map[string]any{"result_days": 14, "run_days": 90, "deleted_user_reports": "delete", "audit_all_views": true})
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"result_days":14`) || !strings.Contains(rr.Body.String(), `"deleted_user_reports":"delete"`) {
		t.Fatalf("save: %d %s", rr.Code, rr.Body)
	}
	if got := reportOpsAudits(t, h, "report.retention.save"); len(got) != 1 || !strings.Contains(got[0].NewValue, `"result_days":14`) {
		t.Fatalf("audit: %+v", got)
	}
}

func TestAdminReportRetryRunsForOwner(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin, other, otherID := reportOpsSessions(t, h)
	failRun := func(cause string) *store.ReportRun {
		r, err := h.store.EnqueueReport(ctx, otherID, "", reportDefinitionHTTP())
		if err != nil {
			t.Fatal(err)
		}
		c, err := h.store.ClaimReportRun(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.FailReportRun(ctx, r.ID, c.LeaseToken, store.ReportFailure{Code: cause}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	timeout := failRun(store.ReportCauseTimeout)
	if rr := h.doAsSession(other, http.MethodPost, "/api/v1/admin/reports/runs/"+timeout.ID+"/retry", map[string]any{}); rr.Code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", rr.Code)
	}
	rr := h.doAsSession(admin, http.MethodPost, "/api/v1/admin/reports/runs/"+timeout.ID+"/retry", map[string]any{})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", rr.Code, rr.Body)
	}
	var b struct {
		Run store.ReportRun `json:"run"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &b)
	if b.Run.OwnerUserID != otherID || b.Run.Status != "queued" {
		t.Fatalf("retried run must belong to the owner: %+v", b.Run)
	}
	if got := reportOpsAudits(t, h, "report.run"); len(got) != 1 || !strings.Contains(got[0].NewValue, timeout.ID) {
		t.Fatalf("audit: %+v", got)
	}
	// Leave room in the queue for the next failure.
	_ = h.store.CancelReportRun(ctx, b.Run.ID)
	tooLarge := failRun(store.ReportCauseTooLarge)
	rr = h.doAsSession(admin, http.MethodPost, "/api/v1/admin/reports/runs/"+tooLarge.ID+"/retry", map[string]any{})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "not_retryable") {
		t.Fatalf("too large: %d %s", rr.Code, rr.Body)
	}
	// Cancel from the operations page reuses the user route (admins may).
	q, _ := h.store.EnqueueReport(ctx, otherID, "", reportDefinitionHTTP())
	if rr := h.doAsSession(admin, http.MethodPost, "/api/v1/reports/runs/"+q.ID+"/cancel", map[string]any{}); rr.Code != 200 {
		t.Fatalf("admin cancel: %d %s", rr.Code, rr.Body)
	}
}

func TestReportRevisionsHTTP(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin, other, _ := reportOpsSessions(t, h)
	stranger := h.sessionFor(t, "report-ops-stranger@example.com")
	d := reportDefinitionHTTP()
	rr := h.doAsSession(other, http.MethodPost, "/api/v1/reports", map[string]any{"definition": d})
	if rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body)
	}
	var saved struct {
		Report store.ReportDefinition `json:"report"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &saved)
	id := saved.Report.ID
	d2 := d
	d2.Period = "last_30_days"
	if rr := h.doAsSession(other, http.MethodPut, "/api/v1/reports/"+id, map[string]any{"definition": d2, "revision": 1}); rr.Code != 200 {
		t.Fatalf("update: %d %s", rr.Code, rr.Body)
	}
	rr = h.doAsSession(other, http.MethodGet, "/api/v1/reports/"+id+"/revisions", nil)
	var list struct {
		Revisions []store.ReportDefinitionRevision `json:"revisions"`
		Current   int                              `json:"current_revision"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if rr.Code != 200 || len(list.Revisions) != 2 || list.Current != 2 || list.Revisions[0].AuthorName != "Other User" || list.Revisions[0].Definition.Period != "last_30_days" {
		t.Fatalf("list: %d %s", rr.Code, rr.Body)
	}
	if rr := h.doAsSession(stranger, http.MethodGet, "/api/v1/reports/"+id+"/revisions", nil); rr.Code != 403 {
		t.Fatalf("stranger list: %d", rr.Code)
	}
	if rr := h.doAsSession(other, http.MethodGet, "/api/v1/reports/"+id+"/revisions/1", nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"revision":1`) {
		t.Fatalf("get 1: %d %s", rr.Code, rr.Body)
	}
	if rr := h.doAsSession(other, http.MethodGet, "/api/v1/reports/"+id+"/revisions/x", nil); rr.Code != 400 {
		t.Fatalf("bad n: %d", rr.Code)
	}
	if rr := h.doAsSession(stranger, http.MethodPost, "/api/v1/reports/"+id+"/revisions/1/restore", map[string]any{}); rr.Code != 403 {
		t.Fatalf("stranger restore: %d", rr.Code)
	}
	if rr := h.doAsSession(other, http.MethodPost, "/api/v1/reports/"+id+"/revisions/2/restore", map[string]any{}); rr.Code != 409 {
		t.Fatalf("restore current: %d", rr.Code)
	}
	if rr := h.doAsSession(other, http.MethodPost, "/api/v1/reports/"+id+"/revisions/1/restore", map[string]any{"revision": 1}); rr.Code != 409 || !strings.Contains(rr.Body.String(), "report_changed") {
		t.Fatalf("stale restore: %d %s", rr.Code, rr.Body)
	}
	rr = h.doAsSession(other, http.MethodPost, "/api/v1/reports/"+id+"/revisions/1/restore", map[string]any{"revision": 2})
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"revision":3`) {
		t.Fatalf("restore: %d %s", rr.Code, rr.Body)
	}
	got, _ := h.store.ReportDefinitionByID(ctx, id)
	if got.Definition.Period != d.Period || got.Revision != 3 {
		t.Fatalf("restored definition: %+v", got)
	}
	if a := reportOpsAudits(t, h, "report.definition.restore"); len(a) != 1 || a[0].ResourceID != id || !strings.Contains(a[0].NewValue, `"restored_from":1`) {
		t.Fatalf("restore audit: %+v", a)
	}
	// An administrator's edit is recorded under the administrator.
	if rr := h.doAsSession(admin, http.MethodPut, "/api/v1/reports/"+id, map[string]any{"definition": d2, "revision": 3}); rr.Code != 200 {
		t.Fatalf("admin update: %d %s", rr.Code, rr.Body)
	}
	r4, err := h.store.ReportDefinitionRevisionByNumber(ctx, id, 4)
	if err != nil || r4.AuthorUserID != h.user.ID {
		t.Fatalf("admin revision author: %+v %v", r4, err)
	}
}

func TestReportViewAudit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin, other, otherID := reportOpsSessions(t, h)
	run, err := h.store.EnqueueReport(ctx, otherID, "", reportDefinitionHTTP())
	if err != nil {
		t.Fatal(err)
	}
	if rr := h.doAsSession(other, http.MethodGet, "/api/v1/reports/runs/"+run.ID, nil); rr.Code != 200 {
		t.Fatalf("owner view: %d", rr.Code)
	}
	if got := reportOpsAudits(t, h, "report.view"); len(got) != 0 {
		t.Fatalf("owner view audited by default: %+v", got)
	}
	for i := 0; i < 3; i++ { // the result page polls
		if rr := h.doAsSession(admin, http.MethodGet, "/api/v1/reports/runs/"+run.ID, nil); rr.Code != 200 {
			t.Fatalf("admin view: %d", rr.Code)
		}
	}
	got := reportOpsAudits(t, h, "report.view")
	if len(got) != 1 || got[0].ActorUserID != h.user.ID || got[0].ResourceID != run.ID || !strings.Contains(got[0].NewValue, otherID) {
		t.Fatalf("admin view audit: %+v", got)
	}
	// Cancel is a POST on the same handler: not a view.
	if rr := h.doAsSession(admin, http.MethodPost, "/api/v1/reports/runs/"+run.ID+"/cancel", map[string]any{}); rr.Code != 200 {
		t.Fatalf("cancel: %d", rr.Code)
	}
	if got := reportOpsAudits(t, h, "report.view"); len(got) != 1 {
		t.Fatalf("cancel recorded as a view: %d", len(got))
	}
	// With "audit all views" the owner's own views are recorded too.
	if err := h.store.SetReportRetention(ctx, store.ReportRetentionSettings{ResultDays: 30, RunDays: 180, DeletedUserReports: "transfer", AuditAllViews: true}); err != nil {
		t.Fatal(err)
	}
	if rr := h.doAsSession(other, http.MethodGet, "/api/v1/reports/runs/"+run.ID, nil); rr.Code != 200 {
		t.Fatalf("owner view: %d", rr.Code)
	}
	if got := reportOpsAudits(t, h, "report.view"); len(got) != 2 {
		t.Fatalf("all-views audit: %d", len(got))
	}
}
