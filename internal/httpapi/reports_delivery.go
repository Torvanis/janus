package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/reportdelivery"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/safehttp"
	"github.com/torvanis/janus/internal/store"
)

// Scheduled report delivery and run sharing.
//
//	GET    /api/v1/reports/delivery-options              channels the caller can pick (email set up, formats, webhook destinations, share limits)
//	GET    /api/v1/reports/recipients?type=user|team|group&q=   people, teams and groups the caller may pick
//	GET    /api/v1/reports/schedules/{id}/history        a schedule's latest runs with each delivery's status, and its next run
//	POST   /api/v1/reports/schedules/{id}/resume         resume a paused schedule
//	POST   /api/v1/reports/deliveries/{id}/resend        send a failed delivery again
//	GET    /api/v1/reports/runs/{id}/shares              a run's active shares (owner, admin)
//	POST   /api/v1/reports/runs/{id}/shares              share a finished run with a person, a team or the organization
//	DELETE /api/v1/reports/shares/{id}                   revoke a share
//	GET    /api/v1/reports/shared                        runs shared with the caller
//	GET    /api/v1/admin/reports/delivery                delivery settings and the email server status
//	PUT    /api/v1/admin/reports/delivery                change delivery settings
//	POST   /api/v1/admin/reports/delivery/test-email     send a test email to the caller
//	GET    /api/v1/admin/reports/webhooks                approved webhook destinations
//	POST   /api/v1/admin/reports/webhooks                add a destination (address stored encrypted)
//	DELETE /api/v1/admin/reports/webhooks/{id}           remove a destination
//	POST   /api/v1/admin/reports/webhooks/{id}/test      send a sample message

func (s *Server) mountReportDeliveryRoutes(r chi.Router) {
	r.Get("/reports/delivery-options", s.reportDeliveryOptions)
	r.Get("/reports/recipients", s.reportRecipientSearch)
	r.Get("/reports/schedules/{id}/history", s.reportScheduleHistory)
	r.Post("/reports/schedules/{id}/resume", s.reportScheduleResume)
	r.Post("/reports/deliveries/{id}/resend", s.reportDeliveryResend)
	r.Get("/reports/runs/{id}/shares", s.reportRunShares)
	r.Post("/reports/runs/{id}/shares", s.reportRunShares)
	r.Delete("/reports/shares/{id}", s.reportShareRevoke)
	r.Get("/reports/shared", s.reportSharedWithMe)
}

func (s *Server) mountReportDeliveryAdminRoutes(r chi.Router) {
	r.Get("/admin/reports/delivery", s.adminReportDelivery)
	r.Put("/admin/reports/delivery", s.adminReportDelivery)
	r.Post("/admin/reports/delivery/test-email", s.adminReportTestEmail)
	r.Get("/admin/reports/webhooks", s.adminReportWebhooks)
	r.Post("/admin/reports/webhooks", s.adminReportWebhooks)
	r.Delete("/admin/reports/webhooks/{id}", s.adminReportWebhookDelete)
	r.Post("/admin/reports/webhooks/{id}/test", s.adminReportWebhookTest)
}

// reportSender returns the delivery sender (built lazily for tests).
func (s *Server) reportSender() *reportdelivery.Sender {
	s.reportDeliveryOnce.Do(func() {
		if s.ReportDelivery != nil {
			return
		}
		sender := &reportdelivery.Sender{Store: s.Store, Cipher: s.Cipher, SMTP: func() alerting.SMTPConfig {
			if s.Alerts == nil {
				return alerting.SMTPConfig{}
			}
			return s.Alerts.SMTP()
		}}
		if s.Config != nil {
			sender.PublicURL, sender.LocalOnly = s.Config.PublicURL, s.Config.LocalOnly
		}
		s.ReportDelivery = sender
	})
	return s.ReportDelivery
}

func (s *Server) reportEmailConfigured() bool {
	sender := s.reportSender()
	return sender.SMTP != nil && sender.SMTP().Configured()
}

func reportValidationError(w http.ResponseWriter, err error, code string) bool {
	var ve *store.ValidationError
	if errors.As(err, &ve) {
		reportHTTPErrorCode(w, http.StatusBadRequest, code, ve.Message, nil)
		return true
	}
	return false
}

// --- access through shares ------------------------------------------------------

// reportRunAccess decides whether u may read run v and writes the refusal
// when not: the owner (with current access) and administrators always;
// anyone named by an active share whose own access covers the run's data;
// anyone named by an admin's snapshot share. The share that granted access
// is returned (nil for owner and administrator access).
func (s *Server) reportRunAccess(w http.ResponseWriter, r *http.Request, u *store.User, v *store.ReportRun) (bool, *store.ReportShare) {
	if s.reportRunAllowed(r, u, *v) {
		return true, nil
	}
	if v.Status == "complete" {
		acc, err := s.Store.ReportShareAccessFor(r.Context(), v, u.ID)
		if err == nil && acc.Allowed {
			return true, acc.Share
		}
		if err == nil && acc.ScopeDenied {
			owner := "the person who shared it"
			if acc.Share != nil && acc.Share.CreatedByName != "" {
				owner = acc.Share.CreatedByName
			}
			reportHTTPErrorCode(w, http.StatusForbidden, "share_scope_denied",
				"You don't have access to all of this report's data. Ask "+owner+" to check your access or to share a report you can see.",
				map[string]any{"owner": owner})
			return false, nil
		}
	}
	reportHTTPError(w, http.StatusForbidden, "Report access denied")
	return false, nil
}

// auditReportShareView records report.share.view (once a minute per viewer
// and share when rate limits are configured).
func (s *Server) auditReportShareView(r *http.Request, u *store.User, share *store.ReportShare) {
	if share == nil || r.Method != http.MethodGet {
		return
	}
	if s.RateLimits != nil {
		if ok, _ := s.RateLimits.Allow("report-share-view:"+u.ID+"|"+share.ID, 1, time.Now()); !ok {
			return
		}
	}
	s.audit(r, "report.share.view", "report_share", share.ID, nil, map[string]any{"run_id": share.RunID, "snapshot": share.Snapshot, "shared_by": share.CreatedBy})
}

// --- options -----------------------------------------------------------------------

func (s *Server) reportDeliveryOptions(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	hooks, err := s.Store.ListReportWebhookDestinations(ctx)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	type hook struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	list := make([]hook, 0, len(hooks))
	for _, h := range hooks {
		list = append(list, hook{h.ID, h.Name, h.Kind})
	}
	formats := []string{"link", "xlsx", "csv"}
	if reporting.PDFAvailable {
		formats = []string{"link", "pdf", "xlsx", "csv"}
	}
	set := s.Store.ReportDeliveryLimits(ctx)
	WriteJSON(w, http.StatusOK, map[string]any{
		"email_enabled": s.reportEmailConfigured(), "email_formats": formats, "webhooks": list,
		"attachment_max_mb": set.AttachmentMaxMB, "share_default_days": set.ShareDefaultDays, "share_max_days": set.ShareMaxDays,
		"can_snapshot": u.IsAdmin(), "pause_after_failures": set.PauseAfterFailures,
	})
}

func (s *Server) reportRecipientSearch(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	q := r.URL.Query()
	list, err := s.Store.ReportRecipientCandidates(r.Context(), u, q.Get("type"), q.Get("q"), 12)
	if err != nil {
		if reportValidationError(w, err, "invalid_type") {
			return
		}
		reportStoreError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"recipients": list})
}

// --- schedules ----------------------------------------------------------------------

// reportOwnSchedule loads a schedule the caller may manage.
func (s *Server) reportOwnSchedule(w http.ResponseWriter, r *http.Request, u *store.User) *store.ReportSchedule {
	v, err := s.Store.ReportScheduleByID(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			reportHTTPError(w, http.StatusNotFound, "Schedule not found")
			return nil
		}
		reportStoreError(w, err)
		return nil
	}
	if !s.reportScheduleAllowed(r, u, *v) {
		reportHTTPError(w, http.StatusForbidden, "Schedule access denied")
		return nil
	}
	return v
}

func (s *Server) reportScheduleHistory(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	v := s.reportOwnSchedule(w, r, u)
	if v == nil {
		return
	}
	runs, err := s.Store.ReportScheduleHistory(r.Context(), v.ID, 20)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	var next any
	if v.Enabled && v.PausedAt == nil {
		next = v.NextRunAt
	}
	WriteJSON(w, http.StatusOK, map[string]any{"schedule": v, "next_run_at": next, "runs": runs})
}

func (s *Server) reportScheduleResume(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var b struct{}
	if !reportDecode(w, r, &b) {
		return
	}
	v := s.reportOwnSchedule(w, r, u)
	if v == nil {
		return
	}
	runDef, err := s.Store.ReportScheduleRunDefinition(r.Context(), *v)
	var pe *store.ReportParameterError
	switch {
	case errors.As(err, &pe):
		reportHTTPErrorCode(w, http.StatusConflict, "invalid_parameters", "This schedule's answers are no longer allowed: "+pe.Message+" Change them, then resume.", nil)
		return
	case errors.Is(err, store.ErrReportScopeDenied):
		reportHTTPErrorCode(w, http.StatusConflict, "invalid_parameters", "This schedule's team is not one its owner may report on. Change the answer, then resume.", nil)
		return
	case err != nil:
		runDef = reporting.Definition{Scope: "invalid"}
	}
	if _, err := s.Store.ResolveReportScope(r.Context(), v.OwnerUserID, runDef); err != nil {
		reportHTTPErrorCode(w, http.StatusConflict, "access_changed", "The schedule owner no longer has access to this report's data. Change the report's scope, then resume.", nil)
		return
	}
	after, err := s.Store.ResumeReportSchedule(r.Context(), v.ID)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.schedule.resume", "report_schedule", v.ID, map[string]any{"paused_reason": v.PausedReason, "enabled": v.Enabled}, map[string]any{"enabled": true})
	WriteJSON(w, http.StatusOK, map[string]any{"schedule": after})
}

func (s *Server) reportDeliveryResend(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var b struct{}
	if !reportDecode(w, r, &b) {
		return
	}
	ctx := r.Context()
	d, err := s.Store.ReportDeliveryByID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	sch, err := s.Store.ReportScheduleByID(ctx, d.ScheduleID)
	if err != nil || !s.reportScheduleAllowed(r, u, *sch) {
		reportHTTPError(w, http.StatusForbidden, "Schedule access denied")
		return
	}
	after, err := s.Store.RetryReportDelivery(ctx, d.ID)
	if errors.Is(err, store.ErrReportConflict) {
		reportHTTPErrorCode(w, http.StatusConflict, "not_failed", "Only a failed delivery can be sent again", map[string]any{"status": d.Status})
		return
	}
	if err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.delivery.resend", "report_delivery", d.ID, nil, map[string]any{"run_id": d.RunID, "channel": d.Channel})
	WriteJSON(w, http.StatusOK, map[string]any{"delivery": after})
}

// --- shares --------------------------------------------------------------------------

func (s *Server) reportRunShares(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	run, err := s.Store.ReportRunByID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	// Only the owner (with current access) or an administrator manages shares.
	if !s.reportRunAllowed(r, u, *run) {
		reportHTTPError(w, http.StatusForbidden, "Only the person who ran this report can share it")
		return
	}
	if r.Method == http.MethodGet {
		list, err := s.Store.ListReportShares(ctx, run.ID)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"shares": list})
		return
	}
	var b struct {
		TargetType string `json:"target_type"`
		TargetID   string `json:"target_id"`
		Days       int    `json:"days"`
		Snapshot   bool   `json:"snapshot"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	if b.Snapshot && !u.IsAdmin() {
		reportHTTPErrorCode(w, http.StatusForbidden, "admin_required", "Only administrators can share a snapshot", nil)
		return
	}
	if run.Status != "complete" || run.Result == nil || !run.ExpiresAt.After(time.Now()) {
		reportHTTPErrorCode(w, http.StatusConflict, "not_complete", "Only a finished report that has not expired can be shared", map[string]any{"status": run.Status})
		return
	}
	v := &store.ReportShare{RunID: run.ID, CreatedBy: u.ID, TargetType: b.TargetType, TargetID: b.TargetID, Snapshot: b.Snapshot}
	if err := s.Store.CreateReportShare(ctx, v, b.Days); err != nil {
		if reportValidationError(w, err, "invalid_share") {
			return
		}
		reportStoreError(w, err)
		return
	}
	created, err := s.Store.ReportShareByID(ctx, v.ID)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.share.create", "report_share", v.ID, nil, map[string]any{
		"run_id": run.ID, "owner_user_id": run.OwnerUserID, "target_type": v.TargetType, "target_id": v.TargetID,
		"snapshot": v.Snapshot, "expires_at": v.ExpiresAt})
	WriteJSON(w, http.StatusCreated, map[string]any{"share": created})
}

func (s *Server) reportShareRevoke(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	ctx := r.Context()
	v, err := s.Store.ReportShareByID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	run, err := s.Store.ReportRunByID(ctx, v.RunID)
	allowed := u.IsAdmin() || v.CreatedBy == u.ID || (err == nil && run.OwnerUserID == u.ID)
	if !allowed {
		reportHTTPError(w, http.StatusForbidden, "Only the person who shared this report or an administrator can stop sharing it")
		return
	}
	if err := s.Store.RevokeReportShare(ctx, v.ID, u.ID); err != nil {
		if errors.Is(err, store.ErrReportConflict) {
			reportHTTPErrorCode(w, http.StatusConflict, "already_revoked", "This share was already stopped", nil)
			return
		}
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.share.revoke", "report_share", v.ID, map[string]any{"run_id": v.RunID, "target_type": v.TargetType, "target_id": v.TargetID, "snapshot": v.Snapshot}, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) reportSharedWithMe(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	list, err := s.Store.ReportSharesForViewer(r.Context(), u.ID)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"shares": list})
}

// --- admin ---------------------------------------------------------------------------

func (s *Server) adminEmailStatus() map[string]any {
	cfg := alerting.SMTPConfig{}
	if sender := s.reportSender(); sender.SMTP != nil {
		cfg = sender.SMTP()
	}
	security := "STARTTLS when the server offers it"
	if cfg.Port == 465 {
		security = "TLS"
	}
	return map[string]any{"configured": cfg.Configured(), "host": cfg.Host, "port": cfg.Port, "from": cfg.From, "auth": cfg.User != "", "security": security}
}

func (s *Server) adminReportDelivery(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	before, err := s.Store.ReportDelivery(ctx)
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if r.Method == http.MethodPut {
		var body store.ReportDeliverySettings
		if !reportDecode(w, r, &body) {
			return
		}
		if err := s.Store.SetReportDelivery(ctx, body); err != nil {
			if reportValidationError(w, err, "invalid_delivery_settings") {
				return
			}
			reportStoreError(w, err)
			return
		}
		after, err := s.Store.ReportDelivery(ctx)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		s.audit(r, "report.delivery.settings", "system", store.SettingReportDelivery, before, after)
		before = after
	}
	WriteJSON(w, http.StatusOK, map[string]any{"settings": before, "defaults": store.DefaultReportDeliverySettings(), "email": s.adminEmailStatus(), "pdf_available": reporting.PDFAvailable})
}

func (s *Server) adminReportTestEmail(w http.ResponseWriter, r *http.Request) {
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var b struct{}
	if !reportDecode(w, r, &b) {
		return
	}
	if err := s.reportSender().TestEmail(r.Context(), u.Email); err != nil {
		s.audit(r, "report.delivery.test_email", "user", u.ID, nil, map[string]any{"ok": false})
		reportHTTPErrorCode(w, http.StatusBadGateway, "email_failed", err.Error(), nil)
		return
	}
	s.audit(r, "report.delivery.test_email", "user", u.ID, nil, map[string]any{"ok": true})
	WriteJSON(w, http.StatusOK, map[string]any{"sent_to": u.Email})
}

func reportURLHint(raw string) string {
	u, err := safehttp.CheckDestinationURL(raw, true)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (s *Server) adminReportWebhooks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		list, err := s.Store.ListReportWebhookDestinations(ctx)
		if err != nil {
			reportStoreError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"webhooks": list})
		return
	}
	u := s.reportActor(w, r)
	if u == nil {
		return
	}
	var b struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
		URL  string `json:"url"`
	}
	if !reportDecode(w, r, &b) {
		return
	}
	allowPrivate := s.Store.ReportDeliveryLimits(ctx).WebhookAllowPrivate
	if _, err := safehttp.CheckDestinationURL(b.URL, allowPrivate); err != nil {
		msg := err.Error()
		reportHTTPErrorCode(w, http.StatusBadRequest, "invalid_webhook", strings.ToUpper(msg[:1])+msg[1:], nil)
		return
	}
	if s.Cipher == nil {
		reportHTTPError(w, http.StatusServiceUnavailable, "Encryption is not available")
		return
	}
	enc, err := s.Cipher.Encrypt(strings.TrimSpace(b.URL))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	v := &store.ReportWebhookDestination{Name: b.Name, Kind: b.Kind, URLEnc: enc, URLHint: reportURLHint(b.URL), CreatedBy: u.ID}
	if err := s.Store.CreateReportWebhookDestination(ctx, v); err != nil {
		if reportValidationError(w, err, "invalid_webhook") {
			return
		}
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.webhook.create", "report_webhook_destination", v.ID, nil, map[string]any{"name": v.Name, "kind": v.Kind, "host": v.URLHint})
	WriteJSON(w, http.StatusCreated, map[string]any{"webhook": v})
}

func (s *Server) adminReportWebhookDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v, err := s.Store.ReportWebhookDestinationByID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	if err := s.Store.DeleteReportWebhookDestination(ctx, v.ID); err != nil {
		reportStoreError(w, err)
		return
	}
	s.audit(r, "report.webhook.delete", "report_webhook_destination", v.ID, map[string]any{"name": v.Name, "kind": v.Kind, "host": v.URLHint}, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminReportWebhookTest(w http.ResponseWriter, r *http.Request) {
	var b struct{}
	if !reportDecode(w, r, &b) {
		return
	}
	ctx := r.Context()
	v, err := s.Store.ReportWebhookDestinationByID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		reportStoreError(w, err)
		return
	}
	testErr := s.reportSender().TestWebhook(ctx, v)
	msg := ""
	if testErr != nil {
		msg = testErr.Error()
	}
	_ = s.Store.RecordReportWebhookTest(ctx, v.ID, msg)
	s.audit(r, "report.webhook.test", "report_webhook_destination", v.ID, nil, map[string]any{"ok": testErr == nil})
	if testErr != nil {
		reportHTTPErrorCode(w, http.StatusBadGateway, "webhook_failed", msg, nil)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
