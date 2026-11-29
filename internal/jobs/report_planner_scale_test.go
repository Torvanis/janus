package jobs

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// TestPlannerExecutorScaleETA runs 30-day reports through the worker on the
// planner scale fixture (seeded by the store package's
// TestReportPlannerScalePostgres into JANUS_PLAN_SCALE_SCHEMA) and logs the
// total time, the chunk count and the ETA against the actual remaining time
// at 25/50/75 % progress. Opt-in: JANUS_ROLLUP_TEST_DATABASE_URL and
// JANUS_PLAN_SCALE_SCHEMA.
func TestPlannerExecutorScaleETA(t *testing.T) {
	dsn, schema := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL"), os.Getenv("JANUS_PLAN_SCALE_SCHEMA")
	if dsn == "" || schema == "" {
		t.Skip("set JANUS_ROLLUP_TEST_DATABASE_URL and JANUS_PLAN_SCALE_SCHEMA (seeded)")
	}
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := store.Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	admin, _, err := db.UpsertUserFromIdentity(ctx, "scale-eta-admin", "scale-eta@example.test", "Scale", true, false)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 20, 10, 37, 12, 0, time.UTC) // the fixture's cubeNow
	from, to := now.Add(-45*24*time.Hour).Add(17*time.Minute), now.Add(-15*24*time.Hour)
	base := reporting.Definition{Version: 1, Template: "usage", Scope: "organization", Period: "custom",
		Start: from.Format(time.RFC3339), End: to.Format(time.RFC3339), Timezone: "UTC", GroupMode: "historical",
		Dimensions: []string{"model"}, Metrics: []string{"requests", "tokens_in", "cost_usd", "errors", "active_users", "latency_p95_ms"}}
	heavy := base
	heavy.Compare = true
	heavy.Sections = []string{"executive", "usage", "reliability", "governance", "integrations"}
	heaviest := heavy
	heaviest.Dimensions, heaviest.Timezone = []string{"day", "user"}, "Asia/Kolkata"
	for _, c := range []struct {
		name string
		d    reporting.Definition
	}{{"30d unfiltered", base}, {"30d compare + 5 sections", heavy}, {"30d day x user Kolkata, compare + 5 sections", heaviest}} {
		run, err := db.EnqueueReport(ctx, admin.ID, "", c.d)
		if err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		want, err := db.QueryReport(ctx, run.Definition, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		single := time.Since(began)
		w := NewReportWorker(db, false, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		w.Executor = PlannerReportExecutor{Store: db}
		type sample struct {
			at      time.Duration
			percent int
			eta     *int
			done    int
		}
		var samples []sample
		done := make(chan error, 1)
		began = time.Now()
		go func() { _, err := w.RunOnce(ctx); done <- err }()
		var total time.Duration
	poll:
		for {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				total = time.Since(began)
				break poll
			case <-time.After(20 * time.Millisecond):
			}
			r, err := db.ReportRunByID(ctx, run.ID)
			if err != nil || r.Status != "running" {
				continue
			}
			samples = append(samples, sample{time.Since(began), r.Progress.Percent, r.ETASeconds, r.Progress.ChunksDone})
		}
		got, _ := db.ReportRunByID(ctx, run.ID)
		if got.Status != "complete" || resultJSON(t, got.Result) != resultJSON(t, want) {
			t.Fatalf("%s: %s %s", c.name, got.Status, got.Error)
		}
		t.Logf("%s: %d requests, single QueryReport %v, worker %v, %d chunks, plan estimate %.1f s",
			c.name, got.Result.SourceRows, single.Round(time.Millisecond), total.Round(time.Millisecond), got.Progress.ChunksTotal, estimateSeconds(t, db, admin.ID, c.d))
		for _, p := range []int{25, 50, 75} {
			for _, s := range samples {
				if s.percent < p {
					continue
				}
				actual := total - s.at
				eta := "null (estimating)"
				if s.eta != nil {
					eta = (time.Duration(*s.eta) * time.Second).String()
				}
				// What the worker's rate gives without its rounding and
				// 3 s gate: elapsed scaled by the remaining share.
				rate := time.Duration(float64(s.at) * float64(100-s.percent) / float64(s.percent))
				t.Logf("  at %d%% (t=%v, %d chunks done): eta_seconds %s, rate-based %v, actual remaining %v",
					s.percent, s.at.Round(time.Millisecond), s.done, eta, rate.Round(time.Millisecond), actual.Round(time.Millisecond))
				break
			}
		}
	}
}

func estimateSeconds(t *testing.T, db *store.Store, owner string, d reporting.Definition) float64 {
	t.Helper()
	est, err := db.EstimateReportRun(context.Background(), owner, d, time.Now().UTC())
	if err != nil || est.EstimatedSeconds == nil {
		return 0
	}
	return *est.EstimatedSeconds
}
