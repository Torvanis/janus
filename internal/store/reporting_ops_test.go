package store

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

func TestReportDefinitionRevisionsOnCreateUpdateRestore(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	editor, _, err := s.UpsertUserFromIdentity(ctx, "rev-editor-"+NewID(), NewID()+"@example.com", "Rev Editor", false, false)
	if err != nil {
		t.Fatal(err)
	}
	def := &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	d2 := d
	d2.Period = "last_30_days"
	def.Definition = d2
	if err := s.SaveReportDefinitionBy(ctx, def, editor.ID); err != nil {
		t.Fatal(err)
	}
	revs, err := s.ListReportDefinitionRevisions(ctx, def.ID)
	if err != nil || len(revs) != 2 {
		t.Fatalf("revisions: %+v %v", revs, err)
	}
	if revs[0].Revision != 2 || revs[0].AuthorUserID != editor.ID || revs[0].AuthorName != "Rev Editor" || !revs[0].Current || revs[0].Definition.Period != "last_30_days" {
		t.Fatalf("newest revision: %+v", revs[0])
	}
	if revs[1].Revision != 1 || revs[1].AuthorUserID != owner || revs[1].Current || revs[1].Definition.Period != d.Period {
		t.Fatalf("first revision: %+v", revs[1])
	}
	// A stale expected revision is refused.
	if _, err := s.RestoreReportDefinitionRevision(ctx, def.ID, 1, 1, editor.ID); err != ErrReportConflict {
		t.Fatalf("stale restore: %v", err)
	}
	restored, err := s.RestoreReportDefinitionRevision(ctx, def.ID, 1, 2, editor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Revision != 3 || restored.Definition.Period != d.Period {
		t.Fatalf("restored: %+v", restored)
	}
	r3, err := s.ReportDefinitionRevisionByNumber(ctx, def.ID, 3)
	if err != nil || r3.RestoredFrom == nil || *r3.RestoredFrom != 1 || !r3.Current {
		t.Fatalf("revision 3: %+v %v", r3, err)
	}
	if _, err := s.ReportDefinitionRevisionByNumber(ctx, def.ID, 9); err != ErrNotFound {
		t.Fatalf("missing revision: %v", err)
	}
	if err := s.DeleteReportDefinition(ctx, def.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM report_definition_revision WHERE report_id=?`, def.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("revisions left after delete: %d", n)
	}
}

func TestReportRunStoresSavedRevision(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	def := &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	def.Definition.Compare = !d.Compare
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	run, err := s.EnqueueReport(ctx, owner, def.ID, def.Definition)
	if err != nil {
		t.Fatal(err)
	}
	if run.ReportRevision == nil || *run.ReportRevision != 2 {
		t.Fatalf("run revision: %v", run.ReportRevision)
	}
	edited := def.Definition
	edited.Name = "Edited before running"
	adhoc, err := s.EnqueueReport(ctx, owner, def.ID, edited)
	if err != nil {
		t.Fatal(err)
	}
	if adhoc.ReportRevision != nil {
		t.Fatalf("edited run must have unknown revision: %v", *adhoc.ReportRevision)
	}
	b, _ := json.Marshal(adhoc)
	if !strings.Contains(string(b), `"report_revision":null`) || strings.Contains(string(b), "worker") {
		t.Fatalf("run json: %s", b)
	}
}

func TestReportRetentionPurgeKeepsStatusAndSetsPurgedAt(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	if err := s.SetReportRetention(ctx, ReportRetentionSettings{ResultDays: 2, RunDays: 10, DeletedUserReports: ReportDeletedUserTransfer}); err != nil {
		t.Fatal(err)
	}
	complete, _ := s.EnqueueReport(ctx, owner, "", d)
	c, _ := s.ClaimReportRun(ctx, time.Minute)
	if err := s.FinishReportRun(ctx, complete.ID, c.LeaseToken, &reporting.Result{Version: 1}, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ReportRunByID(ctx, complete.ID)
	if d := got.ExpiresAt.Sub(*got.CompletedAt); d < 47*time.Hour || d > 49*time.Hour {
		t.Fatalf("result TTL not applied at finish: %s", d)
	}
	failed, _ := s.EnqueueReport(ctx, owner, "", d)
	c, _ = s.ClaimReportRun(ctx, time.Minute)
	if err := s.FailReportRun(ctx, failed.ID, c.LeaseToken, reportFailure(ReportCauseTimeout, "")); err != nil {
		t.Fatal(err)
	}
	queued, _ := s.EnqueueReport(ctx, owner, "", d)
	// Results finished three days ago are past the 2-day TTL even though
	// their stored expiry (written under an older, longer TTL) is later.
	old := FormatTime(time.Now().Add(-72 * time.Hour))
	far := FormatTime(time.Now().Add(20 * 24 * time.Hour))
	if err := s.exec(ctx, `UPDATE report_run SET completed_at=?,expires_at=? WHERE id IN (?,?)`, old, far, complete.ID, failed.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.ExpireReportRuns(ctx, now); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{complete.ID: "expired", failed.ID: "failed", queued.ID: "queued"} {
		var status, purged, result string
		if err := s.queryRow(ctx, `SELECT status,result_purged_at,result_json FROM report_run WHERE id=?`, id).Scan(&status, &purged, &result); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("%s: status %s", want, status)
		}
		if (want == "queued") != (purged == "") || result != "" {
			t.Fatalf("%s: purged=%q result=%q", want, purged, result)
		}
	}
	f, _ := s.ReportRunByID(ctx, failed.ID)
	if f.ErrorCode != ReportCauseTimeout || f.ResultPurgedAt == nil || f.ExpiresAt.After(now.Add(time.Second)) {
		t.Fatalf("failed run after purge: %+v", f)
	}
}

func TestReportRunTTLDeletesRowsAndChunks(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	if err := s.SetReportRetention(ctx, ReportRetentionSettings{ResultDays: 1, RunDays: 5, DeletedUserReports: ReportDeletedUserTransfer}); err != nil {
		t.Fatal(err)
	}
	old, _ := s.EnqueueReport(ctx, owner, "", d)
	if err := s.CancelReportRun(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	oldQueued, _ := s.EnqueueReport(ctx, owner, "", d)
	recent, _ := s.EnqueueReport(ctx, owner, "", d)
	if err := s.CancelReportRun(ctx, recent.ID); err != nil {
		t.Fatal(err)
	}
	ago := FormatTime(time.Now().Add(-6 * 24 * time.Hour))
	if err := s.exec(ctx, `UPDATE report_run SET created_at=? WHERE id IN (?,?)`, ago, old.ID, oldQueued.ID); err != nil {
		t.Fatal(err)
	}
	// A leftover part of the old run.
	if err := s.exec(ctx, `INSERT INTO report_run_chunk(run_id,seq,window_start,window_end) VALUES (?,0,?,?)`, old.ID, ago, ago); err != nil {
		t.Fatal(err)
	}
	n, err := s.purgeOldReportRuns(ctx, time.Now().UTC(), 5)
	if err != nil || n != 1 {
		t.Fatalf("purged %d %v", n, err)
	}
	if _, err := s.ReportRunByID(ctx, old.ID); err != ErrNotFound {
		t.Fatalf("old run still there: %v", err)
	}
	var chunks int
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM report_run_chunk WHERE run_id=?`, old.ID).Scan(&chunks)
	if chunks != 0 {
		t.Fatalf("chunks left: %d", chunks)
	}
	for _, id := range []string{oldQueued.ID, recent.ID} {
		if _, err := s.ReportRunByID(ctx, id); err != nil {
			t.Fatalf("run %s deleted: %v", id, err)
		}
	}
	// The expiry pass runs the same delete.
	if err := s.exec(ctx, `UPDATE report_run SET status='failed',created_at=? WHERE id=?`, ago, oldQueued.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ExpireReportRuns(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportRunByID(ctx, oldQueued.ID); err != ErrNotFound {
		t.Fatalf("expiry pass kept old run: %v", err)
	}
}

func TestReportRetentionSettingsValidation(t *testing.T) {
	s, owner, _ := reportRunsFixture(t)
	ctx := context.Background()
	got, err := s.ReportRetention(ctx)
	if err != nil || got != DefaultReportRetention() || got.ResultDays != 30 || got.RunDays != 180 {
		t.Fatalf("defaults: %+v %v", got, err)
	}
	for _, bad := range []ReportRetentionSettings{
		{ResultDays: 0, RunDays: 10, DeletedUserReports: "transfer"},
		{ResultDays: 40, RunDays: 10, DeletedUserReports: "transfer"},
		{ResultDays: 10, RunDays: 9999, DeletedUserReports: "transfer"},
		{ResultDays: 10, RunDays: 10, DeletedUserReports: "keep"},
		{ResultDays: 10, RunDays: 10, DeletedUserReports: "transfer", TransferToUserID: owner}, // not an admin
	} {
		if err := s.SetReportRetention(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestReportRunEventsForTerminalStates(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	var mu sync.Mutex
	events := []ReportRunEvent{}
	SetReportRunObserver(func(ev ReportRunEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	t.Cleanup(func() { SetReportRunObserver(nil) })
	a, _ := s.EnqueueReport(ctx, owner, "", d)
	c, _ := s.ClaimReportRun(ctx, time.Minute)
	if err := s.FinishReportRun(ctx, a.ID, c.LeaseToken, &reporting.Result{Version: 1}, ""); err != nil {
		t.Fatal(err)
	}
	b, _ := s.EnqueueReport(ctx, owner, "", d)
	c, _ = s.ClaimReportRun(ctx, time.Minute)
	if err := s.FailReportRun(ctx, b.ID, c.LeaseToken, reportFailure(ReportCauseTooLarge, "")); err != nil {
		t.Fatal(err)
	}
	cc, _ := s.EnqueueReport(ctx, owner, "", d)
	if err := s.CancelReportRun(ctx, cc.ID); err != nil {
		t.Fatal(err)
	}
	// A rejected cancel (already finished) emits nothing.
	_ = s.CancelReportRun(ctx, a.ID)
	mu.Lock()
	defer mu.Unlock()
	want := []ReportRunEvent{{RunID: a.ID, Status: "complete", Lane: "interactive"}, {RunID: b.ID, Status: "failed", Cause: ReportCauseTooLarge, Lane: "interactive"}, {RunID: cc.ID, Status: "cancelled", Cause: ReportCauseCanceled, Lane: "interactive"}}
	if len(events) != len(want) {
		t.Fatalf("events: %+v", events)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event %d: %+v want %+v", i, events[i], want[i])
		}
	}
}

func TestReportOperationsSnapshot(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	old := ReportMaxConcurrent
	ReportMaxConcurrent = 1
	t.Cleanup(func() { ReportMaxConcurrent = old })
	running, _ := s.EnqueueReport(ctx, owner, "", d)
	claimed, err := s.ClaimReportRunWith(ctx, ReportClaimOptions{Lease: 2 * time.Minute, Worker: "janus-reports-0-ab12"})
	if err != nil || claimed.ID != running.ID {
		t.Fatalf("claim: %v", err)
	}
	queued, _ := s.EnqueueReport(ctx, owner, "", d)
	// The worker has not reported for 90 s; its claim still holds 30 s.
	if err := s.exec(ctx, `UPDATE report_run SET heartbeat_at=?,lease_until=? WHERE id=?`, FormatTime(time.Now().Add(-90*time.Second)), FormatTime(time.Now().Add(30*time.Second)), running.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		f, _ := s.EnqueueReport(ctx, owner, "", d)
		if err := s.exec(ctx, `UPDATE report_run SET status='failed',error_code=?,error=?,completed_at=? WHERE id=?`, ReportCauseTimeout, "took too long "+f.ID, FormatTime(time.Now().Add(-time.Duration(i+1)*time.Hour)), f.ID); err != nil {
			t.Fatal(err)
		}
	}
	ancient, _ := s.EnqueueReport(ctx, owner, "", d)
	_ = s.exec(ctx, `UPDATE report_run SET status='failed',error_code=?,completed_at=? WHERE id=?`, ReportCauseInternal, FormatTime(time.Now().Add(-48*time.Hour)), ancient.ID)
	snap, err := s.ReportOperations(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Slots.Max != 1 || snap.Slots.Running != 1 || snap.QueueByLane["interactive"] != 1 || snap.QueueByLane["schedule"] != 0 {
		t.Fatalf("slots/depth: %+v %+v", snap.Slots, snap.QueueByLane)
	}
	if len(snap.Queue) != 1 || snap.Queue[0].RunID != queued.ID || snap.Queue[0].Position == nil || *snap.Queue[0].Position != 1 || snap.Queue[0].OwnerName != "Runs Owner" {
		t.Fatalf("queue: %+v", snap.Queue)
	}
	if !strings.Contains(snap.QueueBlocker, "All 1 report slots are in use") {
		t.Fatalf("queue blocker: %q", snap.QueueBlocker)
	}
	if len(snap.Running) != 1 {
		t.Fatalf("running: %+v", snap.Running)
	}
	r := snap.Running[0]
	if r.Worker != "janus-reports-0-ab12" || !r.Stale || r.HeartbeatAgeSeconds == nil || *r.HeartbeatAgeSeconds < 89 || !strings.Contains(r.Blocker, "No update from janus-reports-0-ab12 for") || !strings.Contains(r.Blocker, "takes the run over in about") {
		t.Fatalf("stale running: %+v", r)
	}
	if snap.FailuresTotal != 2 || len(snap.Failures) != 1 || snap.Failures[0].Cause != ReportCauseTimeout || snap.Failures[0].Count != 2 || !strings.HasPrefix(snap.Failures[0].LatestMessage, "took too long") || !snap.Failures[0].LatestRetryable || snap.Failures[0].LatestOwnerName != "Runs Owner" {
		t.Fatalf("failures: %+v", snap.Failures)
	}
	// A fresh heartbeat is not stale.
	if err := s.HeartbeatReportRun(ctx, running.ID, claimed.LeaseToken, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	snap, _ = s.ReportOperations(ctx, time.Now())
	if snap.Running[0].Stale || snap.Running[0].Blocker != "" {
		t.Fatalf("fresh run flagged: %+v", snap.Running[0])
	}
	// Lease lapsed: the blocker says the run waits to be picked up again.
	_ = s.exec(ctx, `UPDATE report_run SET heartbeat_at=?,lease_until=? WHERE id=?`, FormatTime(time.Now().Add(-5*time.Minute)), FormatTime(time.Now().Add(-time.Minute)), running.ID)
	snap, _ = s.ReportOperations(ctx, time.Now())
	if !strings.Contains(snap.Running[0].Blocker, "waits for a free worker") || snap.Slots.Running != 0 {
		t.Fatalf("lapsed run: %+v", snap.Running[0])
	}
	resuming := false
	for _, q := range snap.Queue {
		resuming = resuming || (q.RunID == running.ID && q.Resuming)
	}
	if !resuming {
		t.Fatalf("lapsed run not listed as resuming: %+v", snap.Queue)
	}
}

func TestReportScheduleFireIsAudited(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	def := &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	sched := &ReportSchedule{ReportID: def.ID, OwnerUserID: owner, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true}
	if err := s.SaveReportSchedule(ctx, sched); err != nil {
		t.Fatal(err)
	}
	if n, err := s.EnqueueDueReports(ctx, sched.NextRunAt.Add(time.Minute)); err != nil || n != 1 {
		t.Fatalf("enqueue due: %d %v", n, err)
	}
	entries, _, err := s.ListAudit(ctx, AuditFilter{Action: "report.schedule.fire", Limit: 10})
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit: %+v %v", entries, err)
	}
	e := entries[0]
	if e.ResourceID != sched.ID || e.ActorLabel != "report scheduler" || !strings.Contains(e.NewValue, def.ID) || !strings.Contains(e.NewValue, `"run_id"`) {
		t.Fatalf("audit entry: %+v", e)
	}
	// The scheduled run records the saved revision it ran.
	runs, _ := s.ListReportRuns(ctx)
	if len(runs) != 1 || runs[0].ReportRevision == nil || *runs[0].ReportRevision != 1 {
		t.Fatalf("scheduled run revision: %+v", runs)
	}
}

func TestDeletedUserReportsTransferOrDelete(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	admin, _, err := s.UpsertUserFromIdentity(ctx, "rep-admin-"+NewID(), NewID()+"@example.com", "Report Admin", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `UPDATE app_user SET role='admin' WHERE id=?`, admin.ID); err != nil {
		t.Fatal(err)
	}
	def := &ReportDefinition{OwnerUserID: owner, Definition: d}
	if err := s.SaveReportDefinition(ctx, def); err != nil {
		t.Fatal(err)
	}
	sched := &ReportSchedule{ReportID: def.ID, OwnerUserID: owner, Frequency: "daily", Timezone: "UTC", At: "06:00", Enabled: true}
	if err := s.SaveReportSchedule(ctx, sched); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUserDeleted(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeUserContent(ctx, owner); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReportDefinitionByID(ctx, def.ID)
	if err != nil || got.OwnerUserID != admin.ID {
		t.Fatalf("transfer: %+v %v", got, err)
	}
	var owner2 string
	var enabled int
	_ = s.queryRow(ctx, `SELECT owner_user_id,enabled FROM report_schedule WHERE id=?`, sched.ID).Scan(&owner2, &enabled)
	if owner2 != admin.ID || enabled != 0 {
		t.Fatalf("schedule after transfer: %s %d", owner2, enabled)
	}
	// Delete mode.
	other, _, _ := s.UpsertUserFromIdentity(ctx, "rep-other-"+NewID(), NewID()+"@example.com", "Other", false, false)
	def2 := &ReportDefinition{OwnerUserID: other.ID, Definition: d}
	if err := s.SaveReportDefinition(ctx, def2); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReportRetention(ctx, ReportRetentionSettings{ResultDays: 30, RunDays: 180, DeletedUserReports: ReportDeletedUserDelete}); err != nil {
		t.Fatal(err)
	}
	_ = s.MarkUserDeleted(ctx, other.ID)
	if err := s.PurgeUserContent(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportDefinitionByID(ctx, def2.ID); err != ErrNotFound {
		t.Fatalf("delete mode kept definition: %v", err)
	}
	var n int
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM report_definition_revision WHERE report_id=?`, def2.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("revisions left: %d", n)
	}
}

func TestReportRunTTLDeletesPagesAndExportsButWaitsForStoredFiles(t *testing.T) {
	s, owner, d := reportRunsFixture(t)
	ctx := context.Background()
	gone, _ := s.EnqueueReport(ctx, owner, "", d)
	held, _ := s.EnqueueReport(ctx, owner, "", d)
	for _, r := range []string{gone.ID, held.ID} {
		if err := s.CancelReportRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	ago := FormatTime(time.Now().Add(-6 * 24 * time.Hour))
	if err := s.exec(ctx, `UPDATE report_run SET created_at=? WHERE id IN (?,?)`, ago, gone.ID, held.ID); err != nil {
		t.Fatal(err)
	}
	for i, r := range []string{gone.ID, held.ID} {
		key := ""
		if r == held.ID {
			key = "blob-still-stored"
		}
		if err := s.exec(ctx, `INSERT INTO report_run_section(run_id,section_id,page,row_count,rows_json) VALUES (?,'main',0,1,'[]')`, r); err != nil {
			t.Fatal(err)
		}
		if err := s.exec(ctx, `INSERT INTO report_export(id,run_id,owner_user_id,format,status,storage_key,created_by,created_at,expires_at) VALUES (?,?,?,'csv','expired',?,?,?,?)`, NewID(), r, owner, key, owner, ago, ago); err != nil {
			t.Fatalf("export %d: %v", i, err)
		}
	}
	n, err := s.purgeOldReportRuns(ctx, time.Now().UTC(), 5)
	if err != nil || n != 1 {
		t.Fatalf("purged %d %v", n, err)
	}
	count := func(table, run string) (c int) {
		_ = s.queryRow(ctx, `SELECT COUNT(*) FROM `+table+` WHERE run_id=?`, run).Scan(&c)
		return c
	}
	if count("report_run_section", gone.ID)+count("report_export", gone.ID) != 0 {
		t.Fatal("pages or exports of the deleted run were left behind")
	}
	if _, err := s.ReportRunByID(ctx, held.ID); err != nil || count("report_export", held.ID) != 1 {
		t.Fatalf("a run whose export file is still stored was deleted: %v", err)
	}
}
