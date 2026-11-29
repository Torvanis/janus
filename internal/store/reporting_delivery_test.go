package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

type deliveryFixture struct {
	s                       *Store
	owner, bob, carol, dave string
	admin                   string
	team                    *Team
	group                   *Group
	def                     *ReportDefinition
	hook                    *ReportWebhookDestination
	schedule                *ReportSchedule
	reportDefinition        reporting.Definition
	ctx                     context.Context
	lease                   time.Duration
}

func newDeliveryFixture(t *testing.T) *deliveryFixture {
	t.Helper()
	// SQLite, or PostgreSQL with JANUS_ROLLUP_TEST_DATABASE_URL.
	s := newRollupStore(t)
	ctx := context.Background()
	ou, _, err := s.UpsertUserFromIdentity(ctx, "report-owner", "report@example.com", "Report Owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	owner, d := ou.ID, reporting.GetCatalog().Templates[0]
	f := &deliveryFixture{s: s, owner: owner, ctx: ctx, lease: time.Minute, reportDefinition: d}
	mk := func(name string, admin bool) string {
		u, _, err := s.UpsertUserFromIdentity(ctx, name, name+"@example.com", strings.ToUpper(name[:1])+name[1:], admin, false)
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	f.bob, f.carol, f.dave, f.admin = mk("bob", false), mk("carol", false), mk("dave", false), mk("admin", true)
	team, err := s.CreateTeam(ctx, "Delivery team", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTeamMember(ctx, team.ID, f.carol, "member", "manual", ""); err != nil {
		t.Fatal(err)
	}
	f.team = team
	g, err := s.CreateGroup(ctx, "delivery-group")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroupMembers(ctx, g.ID, []string{f.dave, f.carol}); err != nil {
		t.Fatal(err)
	}
	f.group = g
	f.hook = &ReportWebhookDestination{Name: "Finance Slack", Kind: ReportWebhookSlack, URLEnc: "enc", URLHint: "https://hooks.slack.com"}
	if err := s.CreateReportWebhookDestination(ctx, f.hook); err != nil {
		t.Fatal(err)
	}
	f.def = &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, f.def); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *deliveryFixture) saveSchedule(t *testing.T, plan ReportScheduleDelivery) {
	t.Helper()
	v := &ReportSchedule{ReportID: f.def.ID, OwnerUserID: f.owner, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true, Delivery: plan}
	if err := f.s.SaveReportSchedule(f.ctx, v); err != nil {
		t.Fatal(err)
	}
	f.schedule = v
}

// fire queues the schedule's next run, claims it and finishes it (ok) or
// fails it; returns the run.
func (f *deliveryFixture) fire(t *testing.T, ok bool) *ReportRun {
	t.Helper()
	sch, err := f.s.ReportScheduleByID(f.ctx, f.schedule.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.EnqueueDueReports(f.ctx, sch.NextRunAt.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("enqueue %d %v", n, err)
	}
	run, err := f.s.ClaimReportRun(f.ctx, f.lease)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		err = f.s.FinishReportRun(f.ctx, run.ID, run.LeaseToken, &reporting.Result{Version: 1}, "")
	} else {
		err = f.s.FailReportRun(f.ctx, run.ID, run.LeaseToken, ReportFailure{Code: ReportCauseInternal})
	}
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.s.ReportRunByID(f.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReportDeliveryFanOutResolvesPeopleAtCompletion(t *testing.T) {
	f := newDeliveryFixture(t)
	f.saveSchedule(t, ReportScheduleDelivery{
		Recipients: []ReportRecipient{{Type: "user", ID: f.owner}, {Type: "user", ID: f.bob}, {Type: "team", ID: f.team.ID}, {Type: "group", ID: f.group.ID}, {Type: "user", ID: f.bob}},
		InApp:      true, Email: true, EmailFormat: "csv", Webhooks: []string{f.hook.ID},
	})
	sch, _ := f.s.ReportScheduleByID(f.ctx, f.schedule.ID)
	if len(sch.Delivery.Recipients) != 4 || sch.Delivery.Recipients[2].Name != "Delivery team" {
		t.Fatalf("plan not normalized/named: %+v", sch.Delivery.Recipients)
	}
	// Dave leaves the group before the run finishes: membership is read
	// at send time, not when the schedule was saved.
	if err := f.s.SetGroupMembers(f.ctx, f.group.ID, []string{f.carol}); err != nil {
		t.Fatal(err)
	}
	run := f.fire(t, true)
	if run.Status != "complete" {
		t.Fatalf("run %s", run.Status)
	}
	hist, err := f.s.ReportScheduleHistory(f.ctx, f.schedule.ID, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("history %v %v", hist, err)
	}
	if hist[0].DeliveryStatus != ReportDeliveryPending {
		t.Fatalf("delivery status %q", hist[0].DeliveryStatus)
	}
	got := map[string]int{}
	for _, d := range hist[0].Deliveries {
		got[d.Channel+":"+d.RecipientID]++
		if d.Status != ReportDeliveryPending {
			t.Fatalf("not pending: %+v", d)
		}
	}
	want := map[string]int{
		"email:" + f.owner: 1, "email:" + f.bob: 1, "email:" + f.carol: 1,
		"in_app:" + f.bob: 1, "in_app:" + f.carol: 1, // the owner has the run notice already
		"webhook:" + f.hook.ID: 1,
	}
	if len(got) != len(want) {
		t.Fatalf("deliveries %v want %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Fatalf("deliveries %v want %v", got, want)
		}
	}
}

func TestReportDeliveryValidation(t *testing.T) {
	f := newDeliveryFixture(t)
	bad := []ReportScheduleDelivery{
		{Recipients: []ReportRecipient{{Type: "robot", ID: "x"}}},
		{Recipients: []ReportRecipient{{Type: "user", ID: "nobody"}}},
		{Webhooks: []string{"missing"}},
		{Email: true, EmailFormat: "docx"},
	}
	for i, plan := range bad {
		v := &ReportSchedule{ReportID: f.def.ID, OwnerUserID: f.owner, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true, Delivery: plan}
		err := f.s.SaveReportSchedule(f.ctx, v)
		var ve *ValidationError
		if err == nil || !asValidation(err, &ve) {
			t.Fatalf("%d: plan accepted: %v", i, err)
		}
	}
}

func asValidation(err error, target **ValidationError) bool {
	v, ok := err.(*ValidationError)
	if ok {
		*target = v
	}
	return ok
}

func TestReportDeliveryRetriesWithBackoffThenFails(t *testing.T) {
	f := newDeliveryFixture(t)
	if err := f.s.SetReportDelivery(f.ctx, ReportDeliverySettings{PauseAfterFailures: 1, MaxAttempts: 3, AttachmentMaxMB: 10, ShareDefaultDays: 7, ShareMaxDays: 30}); err != nil {
		t.Fatal(err)
	}
	f.saveSchedule(t, ReportScheduleDelivery{Webhooks: []string{f.hook.ID}})
	run := f.fire(t, true)
	now := time.Now().UTC()
	for attempt := 1; attempt <= 3; attempt++ {
		d, err := f.s.ClaimReportDelivery(f.ctx, now, time.Minute)
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if d.Attempts != attempt {
			t.Fatalf("attempts %d want %d", d.Attempts, attempt)
		}
		if _, err := f.s.ClaimReportDelivery(f.ctx, now, time.Minute); err != ErrNotFound {
			t.Fatalf("double claim: %v", err)
		}
		if err := f.s.FailReportDelivery(f.ctx, d.ID, d.LeaseToken, "endpoint returned HTTP 500", true); err != nil {
			t.Fatal(err)
		}
		got, _ := f.s.ReportDeliveryByID(f.ctx, d.ID)
		if attempt < 3 {
			wait := ReportDeliveryBackoff(attempt)
			if got.Status != ReportDeliveryPending || got.NextAttemptAt == nil || got.NextAttemptAt.Before(time.Now().Add(wait-5*time.Second)) {
				t.Fatalf("attempt %d: not rescheduled after %v: %+v", attempt, wait, got)
			}
			// Not due before the backoff ends.
			if _, err := f.s.ClaimReportDelivery(f.ctx, now, time.Minute); err != ErrNotFound {
				t.Fatalf("claimed before backoff: %v", err)
			}
			now = got.NextAttemptAt.Add(time.Second)
		} else if got.Status != ReportDeliveryFailed || got.Error == "" {
			t.Fatalf("final: %+v", got)
		}
	}
	_ = run
	hist, _ := f.s.ReportScheduleHistory(f.ctx, f.schedule.ID, 5)
	if hist[0].DeliveryStatus != ReportDeliveryFailed {
		t.Fatalf("run delivery %q", hist[0].DeliveryStatus)
	}
	// Every delivery failed: a failed run; the limit is 1, so paused.
	sch, _ := f.s.ReportScheduleByID(f.ctx, f.schedule.ID)
	if sch.PausedAt == nil || !strings.Contains(sch.PausedReason, "no delivery could be sent") {
		t.Fatalf("not paused: %+v", sch)
	}
	// Send again: back to pending with fresh attempts, and no recount.
	failed := hist[0].Deliveries[0]
	again, err := f.s.RetryReportDelivery(f.ctx, failed.ID)
	if err != nil || again.Status != ReportDeliveryPending || again.Attempts != 0 {
		t.Fatalf("send again %+v %v", again, err)
	}
	if _, err := f.s.RetryReportDelivery(f.ctx, failed.ID); err != ErrReportConflict {
		t.Fatalf("resend of pending: %v", err)
	}
	if ReportDeliveryBackoff(1) != time.Minute || ReportDeliveryBackoff(3) != 4*time.Minute || ReportDeliveryBackoff(20) != time.Hour {
		t.Fatal("backoff curve")
	}
}

func TestReportSchedulePausesAfterFailuresAndResumes(t *testing.T) {
	f := newDeliveryFixture(t)
	f.saveSchedule(t, ReportScheduleDelivery{})
	// Default limit 3.
	for i := 0; i < 2; i++ {
		f.fire(t, false)
	}
	sch, _ := f.s.ReportScheduleByID(f.ctx, f.schedule.ID)
	if sch.PausedAt != nil || sch.ConsecutiveFailures != 2 {
		t.Fatalf("early pause %+v", sch)
	}
	// A success in between resets the count.
	f.fire(t, true)
	sch, _ = f.s.ReportScheduleByID(f.ctx, f.schedule.ID)
	if sch.ConsecutiveFailures != 0 {
		t.Fatalf("not reset %d", sch.ConsecutiveFailures)
	}
	for i := 0; i < 3; i++ {
		f.fire(t, false)
	}
	sch, _ = f.s.ReportScheduleByID(f.ctx, f.schedule.ID)
	if sch.PausedAt == nil || !strings.HasPrefix(sch.PausedReason, "Paused after 3 failed runs in a row") {
		t.Fatalf("not paused %+v", sch)
	}
	var notes int
	_ = f.s.queryRow(f.ctx, `SELECT COUNT(*) FROM notification WHERE user_id=? AND title='Report schedule paused'`, f.owner).Scan(&notes)
	if notes != 1 {
		t.Fatalf("pause notices %d", notes)
	}
	var audits int
	_ = f.s.queryRow(f.ctx, `SELECT COUNT(*) FROM audit_log WHERE action='report.schedule.pause' AND resource_id=?`, f.schedule.ID).Scan(&audits)
	if audits != 1 {
		t.Fatalf("pause audit %d", audits)
	}
	// Paused: nothing is queued however late it is.
	if n, err := f.s.EnqueueDueReports(f.ctx, time.Now().Add(72*time.Hour)); err != nil || n != 0 {
		t.Fatalf("paused schedule fired %d %v", n, err)
	}
	resumed, err := f.s.ResumeReportSchedule(f.ctx, f.schedule.ID)
	if err != nil || resumed.PausedAt != nil || resumed.PausedReason != "" || resumed.ConsecutiveFailures != 0 || !resumed.NextRunAt.After(time.Now()) {
		t.Fatalf("resume %+v %v", resumed, err)
	}
	// Resumed: due runs are queued again (a later day than the runs above,
	// whose occurrence keys are already used).
	if n, err := f.s.EnqueueDueReports(f.ctx, resumed.NextRunAt.Add(30*24*time.Hour)); err != nil || n != 1 {
		t.Fatalf("resumed schedule did not fire %d %v", n, err)
	}
}

func TestReportScopeCoversViewer(t *testing.T) {
	f := newDeliveryFixture(t)
	self := &ReportRun{OwnerUserID: f.owner, Definition: reporting.Definition{Scope: "self"}}
	if !f.s.ReportScopeCovers(f.ctx, f.owner, self) || f.s.ReportScopeCovers(f.ctx, f.bob, self) || !f.s.ReportScopeCovers(f.ctx, f.admin, self) {
		t.Fatal("self scope")
	}
	team := &ReportRun{OwnerUserID: f.admin, Definition: reporting.Definition{Scope: "team", TeamID: f.team.ID}}
	if f.s.ReportScopeCovers(f.ctx, f.carol, team) {
		t.Fatal("a plain member covers a team report")
	}
	if err := f.s.SetTeamMemberRole(f.ctx, f.team.ID, f.carol, "leader"); err != nil {
		t.Fatal(err)
	}
	if !f.s.ReportScopeCovers(f.ctx, f.carol, team) {
		t.Fatal("leader does not cover the team report")
	}
	org := &ReportRun{OwnerUserID: f.admin, Definition: reporting.Definition{Scope: "organization"}}
	if f.s.ReportScopeCovers(f.ctx, f.carol, org) || !f.s.ReportScopeCovers(f.ctx, f.admin, org) {
		t.Fatal("organization scope")
	}
}

func TestReportSharesEnforceScopeSnapshotExpiryRevoke(t *testing.T) {
	f := newDeliveryFixture(t)
	r, err := f.s.EnqueueReport(f.ctx, f.owner, "", f.reportDefinition)
	if err != nil {
		t.Fatal(err)
	}
	claimed, _ := f.s.ClaimReportRun(f.ctx, time.Minute)
	if err := f.s.FinishReportRun(f.ctx, r.ID, claimed.LeaseToken, &reporting.Result{Version: 1}, ""); err != nil {
		t.Fatal(err)
	}
	run, _ := f.s.ReportRunByID(f.ctx, r.ID)
	// Too long.
	if err := f.s.CreateReportShare(f.ctx, &ReportShare{RunID: run.ID, CreatedBy: f.owner, TargetType: ReportShareUser, TargetID: f.bob}, 31); err == nil {
		t.Fatal("share beyond the maximum accepted")
	}
	share := &ReportShare{RunID: run.ID, CreatedBy: f.owner, TargetType: ReportShareUser, TargetID: f.bob}
	if err := f.s.CreateReportShare(f.ctx, share, 0); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(share.ExpiresAt); d < 6*24*time.Hour || d > 7*24*time.Hour+time.Minute {
		t.Fatalf("default expiry %v", d)
	}
	// Bob is named, but a "self" run of the owner is not data Bob can see.
	acc, err := f.s.ReportShareAccessFor(f.ctx, run, f.bob)
	if err != nil || acc.Allowed || !acc.ScopeDenied {
		t.Fatalf("scope not enforced %+v %v", acc, err)
	}
	// Carol is not named at all.
	if acc, _ := f.s.ReportShareAccessFor(f.ctx, run, f.carol); acc.Share != nil || acc.Allowed {
		t.Fatalf("unnamed viewer %+v", acc)
	}
	// An admin's snapshot share for the team: Carol sees it regardless.
	snap := &ReportShare{RunID: run.ID, CreatedBy: f.admin, TargetType: ReportShareTeam, TargetID: f.team.ID, Snapshot: true}
	if err := f.s.CreateReportShare(f.ctx, snap, 2); err != nil {
		t.Fatal(err)
	}
	if acc, _ := f.s.ReportShareAccessFor(f.ctx, run, f.carol); !acc.Allowed || !acc.Share.Snapshot {
		t.Fatalf("snapshot %+v", acc)
	}
	mine, _ := f.s.ReportSharesForViewer(f.ctx, f.carol)
	if len(mine) != 1 || mine[0].ID != snap.ID || mine[0].TargetName != "Delivery team" {
		t.Fatalf("shared with carol %+v", mine)
	}
	if err := f.s.RevokeReportShare(f.ctx, snap.ID, f.admin); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RevokeReportShare(f.ctx, snap.ID, f.admin); err != ErrReportConflict {
		t.Fatalf("double revoke %v", err)
	}
	if acc, _ := f.s.ReportShareAccessFor(f.ctx, run, f.carol); acc.Allowed {
		t.Fatal("revoked share still grants")
	}
	// Expiry.
	if err := f.s.exec(f.ctx, `UPDATE report_share SET expires_at=? WHERE id=?`, FormatTime(time.Now().Add(-time.Minute)), share.ID); err != nil {
		t.Fatal(err)
	}
	if acc, _ := f.s.ReportShareAccessFor(f.ctx, run, f.bob); acc.Share != nil {
		t.Fatal("expired share still names the viewer")
	}
	list, _ := f.s.ListReportShares(f.ctx, run.ID)
	if len(list) != 0 {
		t.Fatalf("inactive shares listed %+v", list)
	}
}
