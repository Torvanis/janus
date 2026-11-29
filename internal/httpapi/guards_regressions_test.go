package httpapi

// Regression tests for the release review of the classifier benchmark and
// the classifier resolver (area B). Each one failed on the reviewed
// release candidate.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/store"
)

// B8: a run left "running" by a replica that stopped stayed running
// forever: only starting a new run failed it, and the page disables the
// Run button while any run is running. Listing (and reading) runs now fails
// stale ones.
func TestStaleBenchmarkIsFailedWhenListed(t *testing.T) {
	h := newHarness(t)
	sess := adminSession(t, h)
	ctx := context.Background()
	stale := &store.ClassifierBenchmark{CreatedAt: time.Now().UTC().Add(-20 * time.Minute), CreatedBy: "someone"}
	if err := h.store.CreateClassifierBenchmark(ctx, stale); err != nil {
		t.Fatal(err)
	}
	rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/classification/benchmarks", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Benchmarks []store.ClassifierBenchmark `json:"benchmarks"`
	}
	decodeInto(t, rec, &out)
	if len(out.Benchmarks) != 1 || out.Benchmarks[0].Status != store.BenchmarkFailed {
		t.Fatalf("stale run = %+v, want failed", out.Benchmarks)
	}
}

// B8: the one-run-at-a-time rule was per replica (a package-level slot), so
// two replicas could benchmark at once and measure each other. A run that
// another replica started (a fresh running row) now refuses the start.
func TestBenchmarkRefusedWhileAnotherReplicaRuns(t *testing.T) {
	h := newHarness(t)
	f := newFakeDecider(t)
	m := h.decisionGuard(t, f, "nimble", "llama_cpp")
	sess := adminSession(t, h)
	other := &store.ClassifierBenchmark{CreatedBy: "replica-2"}
	if err := h.store.CreateClassifierBenchmark(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	rec := h.doAsSession(sess, http.MethodPost, "/api/v1/admin/classification/benchmarks", map[string]any{
		"injection_model_id": m.ID, "levels": []int{1}, "requests_per_level": 2, "budget_ms": 5000,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("start while another replica runs: %d %s, want 409", rec.Code, rec.Body.String())
	}
	list, _ := h.store.ListClassifierBenchmarks(context.Background(), 10)
	if len(list) != 1 {
		t.Fatalf("%d runs stored, want only the other replica's", len(list))
	}
}

// benchmarkDrainBudget is how long Drain may take to stop a running
// benchmark: cancel it, end its in-flight classifier call, and write the
// run as failed. Not counted is time the store was unavailable (see
// stopClock): that final write queues behind the SQLite test store's one
// writer, and on a loaded CI runner a commit can wait seconds on fsync.
// Holding the writer for 1.5 s / 3.5 s made Drain take 1.5 s / 3.5 s, while
// a decider ten seconds slow still let Drain return in milliseconds.
const benchmarkDrainBudget = 1500 * time.Millisecond

// B10: a running benchmark (up to ten minutes, context.Background) held
// Drain until its deadline and stayed "running". Drain now stops it and the
// run is recorded as failed because the gateway stopped. The level it cut
// short is not recorded: its unsent requests read as instant successes.
func TestDrainStopsARunningBenchmark(t *testing.T) {
	h := newHarness(t)
	f := newFakeDecider(t)
	f.delay = 150 * time.Millisecond
	m := h.decisionGuard(t, f, "nimble", "llama_cpp")
	sess := adminSession(t, h)
	rec := h.doAsSession(sess, http.MethodPost, "/api/v1/admin/classification/benchmarks", map[string]any{
		"injection_model_id": m.ID, "levels": []int{1, 2, 4, 8}, "requests_per_level": 40, "budget_ms": 5000,
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	var b store.ClassifierBenchmark
	decodeInto(t, rec, &b)
	// Stop it inside the first level (two warm-up calls, then 40 calls of
	// 150 ms each): the whole run would hold Drain for about 11 s.
	inLevel := time.Now().Add(30 * time.Second)
	for {
		f.mu.Lock()
		calls := len(f.batches)
		f.mu.Unlock()
		if calls >= 4 {
			break
		}
		if time.Now().After(inLevel) {
			t.Fatalf("the benchmark made %d classifier calls in 30 s", calls)
		}
		time.Sleep(5 * time.Millisecond)
	}
	clk := &stopClock{}
	clk.probeStore(t, h, "no-such-message")
	// A harness budget, not the contract: the check is clk.within below.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clk.t0 = time.Now()
	if err := h.server.Drain(ctx); err != nil {
		t.Fatalf("Drain waited for the benchmark: %v after %v", err, time.Since(clk.t0))
	}
	clk.within(t, "Drain returned", time.Now(), benchmarkDrainBudget)
	got, err := h.store.ClassifierBenchmarkByID(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.BenchmarkFailed || !strings.Contains(got.Error, "gateway stopped") {
		t.Fatalf("after drain: status=%s error=%q, want failed because the gateway stopped", got.Status, got.Error)
	}
	var res benchmarkResult
	if err := json.Unmarshal(got.Result, &res); err != nil {
		t.Fatalf("result %s: %v", got.Result, err)
	}
	if len(res.Levels) != 0 || res.MaxConcurrent != 0 || res.SingleMs != 0 {
		t.Fatalf("the level Drain cut short was recorded: %s", got.Result)
	}
}

// B9: every classifier resolution read the model and its call profile from
// the database (two queries per check per request). Lookups are now cached
// against the model revision; a role change still takes effect at once.
func TestClassifierLookupIsCachedUntilTheCatalogChanges(t *testing.T) {
	h := newHarness(t)
	f := newFakeDecider(t)
	m := h.decisionGuard(t, f, "nimble", "llama_cpp")
	ctx := context.Background()
	if _, err := h.server.secgwClassifiers().For(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	// A write behind the store's back (another replica) is not seen until
	// the cache expires: proof the hot path no longer reads the database.
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE model SET classifier_role = '' WHERE id = ?`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.secgwClassifiers().For(ctx, m.ID); err != nil {
		t.Fatalf("second resolution read the database again: %v", err)
	}
	// A role change through the store bumps the revision and is seen.
	if err := h.store.SetModelClassifierRole(ctx, m.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.secgwClassifiers().For(ctx, m.ID); err == nil || !strings.Contains(err.Error(), "no classifier role") {
		t.Fatalf("after a role change: err=%v, want the change seen", err)
	}
}

// B3 (end to end): failed auto-routing questions on the guard's decision
// model do not stop the guard from judging the next request.
func TestRoutingFailuresDoNotOpenTheGuardBreaker(t *testing.T) {
	h := newHarness(t)
	f := newFakeDecider(t)
	m := h.decisionGuard(t, f, "nimble", "llama_cpp")
	ctx := context.Background()
	cl, err := h.server.secgwClassifiers().For(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := cl.(routingClassifier)
	if !ok {
		t.Fatal("not a decision classifier")
	}
	f.Close() // the classifier is down for routing's calls
	q := []classify.Question{{ID: "route_category", Options: []classify.Option{{Slug: "a", Name: "a"}, {Slug: "b", Name: "b"}}}}
	for i := 0; i < 5; i++ {
		if _, err := d.Decide(ctx, "route me", q); err == nil {
			t.Fatal("routing call succeeded against a closed server")
		}
	}
	if br, ok := cl.(interface{ Open() bool }); !ok || br.Open() {
		t.Fatal("routing failures opened the breaker the guards use")
	}
}
