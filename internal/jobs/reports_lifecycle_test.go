package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

func reportLifecycleFixture(t *testing.T) (*store.Store, *ReportWorker, string, reporting.Definition) {
	t.Helper()
	db, _, logger := newPurgeFixture(t)
	user, _, err := db.UpsertUserFromIdentity(context.Background(), "report-life", "life@example.test", "Life", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reporting.Definition{Version: 1, Name: "Usage", Template: "usage", Scope: "self", Period: "last_7_days", Timezone: "UTC", GroupMode: "historical", Dimensions: []string{"model"}, Metrics: []string{"requests"}}
	return db, NewReportWorker(db, false, logger), user.ID, d
}

func TestReportWorkerHeartbeatKeepsLongRunAlive(t *testing.T) {
	db, w, owner, d := reportLifecycleFixture(t)
	ctx := context.Background()
	run, err := db.EnqueueReport(ctx, owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	// The run outlasts its lease by a second: only the heartbeat keeps the
	// claim valid until the result is published. The lease is long because
	// the single SQLite writer connection on a loaded CI runner (FIPS) has
	// stalled for over 3 s; the test measures run time, not loop counts.
	w.Heartbeat = 50 * time.Millisecond
	w.Lease = 5 * time.Second
	var beats []time.Time
	w.Query = func(qctx context.Context, d reporting.Definition, _ reporting.Scope) (*reporting.Result, error) {
		began := time.Now()
		for time.Since(began) < w.Lease+time.Second {
			time.Sleep(100 * time.Millisecond)
			if r, err := db.ReportRunByID(qctx, run.ID); err == nil && r.HeartbeatAt != nil {
				beats = append(beats, *r.HeartbeatAt)
			}
		}
		return &reporting.Result{Version: 1, Definition: d}, nil
	}
	worked, err := w.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("worked=%v err=%v", worked, err)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "complete" {
		t.Fatalf("lease lapsed without heartbeat: %+v", got)
	}
	if len(beats) < 2 || !beats[len(beats)-1].After(beats[0]) {
		t.Fatalf("heartbeat_at never advanced: %v", beats)
	}
}

func TestReportWorkerShutdownHandsRunBack(t *testing.T) {
	db, w, owner, d := reportLifecycleFixture(t)
	run, err := db.EnqueueReport(context.Background(), owner, "", d)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	w.Query = func(qctx context.Context, _ reporting.Definition, _ reporting.Scope) (*reporting.Result, error) {
		close(started)
		<-qctx.Done()
		return nil, qctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := w.RunOnce(ctx); errc <- err }()
	<-started
	cancel() // SIGTERM
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown error: %v", err)
	}
	got, _ := db.ReportRunByID(context.Background(), run.ID)
	if got.Status != "queued" || got.Attempts != 0 || got.RequeueCount != 1 || got.ErrorCode != "" || got.StartedAt != nil {
		t.Fatalf("run not handed back: %+v", got)
	}
	// Another replica picks it up on its next poll, not after the lease.
	other := NewReportWorker(db, false, w.Logger)
	other.Query = func(_ context.Context, d reporting.Definition, _ reporting.Scope) (*reporting.Result, error) {
		return &reporting.Result{Version: 1, Definition: d}, nil
	}
	if worked, err := other.RunOnce(context.Background()); err != nil || !worked {
		t.Fatalf("other replica: worked=%v err=%v", worked, err)
	}
	got, _ = db.ReportRunByID(context.Background(), run.ID)
	if got.Status != "complete" || got.Attempts != 1 {
		t.Fatalf("not completed by the other replica: %+v", got)
	}
}

func TestReportWorkerRunTimeoutIsConfigurable(t *testing.T) {
	db, w, owner, d := reportLifecycleFixture(t)
	ctx := context.Background()
	run, _ := db.EnqueueReport(ctx, owner, "", d)
	w.RunTimeout = 50 * time.Millisecond
	w.Query = func(qctx context.Context, _ reporting.Definition, _ reporting.Scope) (*reporting.Result, error) {
		<-qctx.Done()
		return nil, fmt.Errorf("read report facts: %w", qctx.Err())
	}
	start := time.Now()
	if _, err := w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not applied")
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	if got.Status != "failed" || got.ErrorCode != store.ReportCauseTimeout || !got.Retryable {
		t.Fatalf("timeout cause: %+v", got)
	}
	if NewReportWorker(db, false, nil).RunTimeout != 10*time.Minute {
		t.Fatal("default run timeout is not 10 minutes")
	}
}

func TestReportWorkerTypedCauses(t *testing.T) {
	db, w, owner, d := reportLifecycleFixture(t)
	ctx := context.Background()
	d.Compare = true
	run, _ := db.EnqueueReport(ctx, owner, "", d)
	w.Query = func(context.Context, reporting.Definition, reporting.Scope) (*reporting.Result, error) {
		return nil, fmt.Errorf("report exceeds 250000 source rows; select a shorter period or narrower user scope")
	}
	if _, err := w.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := db.ReportRunByID(ctx, run.ID)
	// The current period is empty, so comparison is what pushed it over.
	if got.ErrorCode != store.ReportCauseTooLarge || got.SuggestedFix != store.ReportFixTurnOffCompare || got.Retryable {
		t.Fatalf("too_large: %+v", got)
	}
}

func TestReportWorkerExpiresAtMostOncePerInterval(t *testing.T) {
	w := &ReportWorker{ExpireEvery: time.Minute}
	now := time.Now()
	if !w.expireDue(now) || w.expireDue(now.Add(30*time.Second)) || !w.expireDue(now.Add(61*time.Second)) {
		t.Fatal("expiry cadence")
	}
}
