package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/jobs"
)

// TestProxyRidesOutOutageAfterReportWorkerRun is a failover-test regression:
// every planned PostgreSQL switchover produced 503s with "lookup":"model"
// on the replicas that hit the connect pause. The report worker, which runs
// every 2 s on every replica, wrote through modelTx and so bumped the model
// revision on each pass, and cachedModelRead deleted any entry tagged with
// an older revision before cachedRead could consider it as an outage
// fallback. Unless a request re-resolved the model between the worker's
// last pass and the outage, the replica had nothing to fall back on.
func TestProxyRidesOutOutageAfterReportWorkerRun(t *testing.T) {
	h := outageHarness(t)
	before := h.store.ModelRevision()
	worker := jobs.NewReportWorker(h.store, false, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if _, err := worker.RunOnce(context.Background()); err != nil {
		t.Fatalf("report worker: %v", err)
	}
	if after := h.store.ModelRevision(); after != before {
		t.Errorf("a report worker pass moved the model revision %d -> %d; it changes no catalog data", before, after)
	}
	h.breakDatabase()
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("during the outage", false)); rec.Code != http.StatusOK {
		t.Fatalf("recently resolved model after a report worker pass: %d %s", rec.Code, rec.Body.String())
	}
}

// TestProxyRidesOutOutageAfterModelRevisionBump: the revision also moves for
// real catalog writes in this process (scheduled discovery, stale marking).
// Such a bump means "reload", not "forget": the last resolution stays usable
// as the outage fallback within configStaleGrace.
func TestProxyRidesOutOutageAfterModelRevisionBump(t *testing.T) {
	h := outageHarness(t)
	h.store.InvalidateModelRevision()
	h.breakDatabase()
	if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("during the outage", false)); rec.Code != http.StatusOK {
		t.Fatalf("recently resolved model after a revision bump: %d %s", rec.Code, rec.Body.String())
	}
}

// TestProxyOutageNeverServesInvalidatedModel: an admin write on this replica
// deletes what it affects, so the fallback never brings it back.
func TestProxyOutageNeverServesInvalidatedModel(t *testing.T) {
	t.Run("resolved model", func(t *testing.T) {
		h := outageHarness(t)
		h.server.InvalidateResolvedModelCache("test-model")
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)))
	})
	t.Run("whole configuration", func(t *testing.T) {
		h := outageHarness(t)
		h.server.configCache.invalidate()
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", false)))
	})
}

// TestCachedModelReadKeepsOlderRevisionAsFallback pins cachedModelRead: an
// entry from an older revision is never served as fresh, is served while the
// database is unreachable within the grace, and is replaced by a reload.
func TestCachedModelReadKeepsOlderRevisionAsFallback(t *testing.T) {
	var c configCache
	unavailable := errors.New("sql: database is closed")
	if v, err := cachedModelRead(&c, 1, "k", func() (string, error) { return "v1", nil }); err != nil || v != "v1" {
		t.Fatalf("first load = %q, %v", v, err)
	}
	loads := 0
	v, err := cachedModelRead(&c, 2, "k", func() (string, error) { loads++; return "v2", nil })
	if err != nil || v != "v2" || loads != 1 {
		t.Fatalf("newer revision = %q, %v (loads %d); want a reload", v, err, loads)
	}
	if v, err := cachedModelRead(&c, 3, "k", func() (string, error) { return "", unavailable }); err != nil || v != "v2" {
		t.Fatalf("older revision while unavailable = %q, %v; want the last good value", v, err)
	}
	broken := errors.New("syntax error")
	if _, err := cachedModelRead(&c, 3, "k", func() (string, error) { return "", broken }); !errors.Is(err, broken) {
		t.Fatalf("a non-connection error must surface, got %v", err)
	}
	h, _ := c.entries.Load("k")
	e := h.(configCacheEntry)
	e.cachedAt = time.Now().Add(-(defaultConfigCacheTTL + configStaleGrace + time.Second))
	c.entries.Store("k", e)
	if _, err := cachedModelRead(&c, 3, "k", func() (string, error) { return "", unavailable }); err == nil {
		t.Fatal("an entry past the stale grace must not be served")
	}
}

// TestFallbackRead pins the fallback-only read: always loads, remembers the
// last success, and hands it out only for an unreachable database within
// configStaleGrace.
func TestFallbackRead(t *testing.T) {
	var c configCache
	unavailable := errors.New("sql: database is closed")
	loads := 0
	load := func(v string, err error) func() (string, error) {
		return func() (string, error) { loads++; return v, err }
	}
	if _, err := fallbackRead(&c, "k", load("", unavailable)); err == nil {
		t.Fatal("nothing remembered yet: the error must surface")
	}
	if v, _ := fallbackRead(&c, "k", load("a", nil)); v != "a" {
		t.Fatalf("load = %q", v)
	}
	if v, _ := fallbackRead(&c, "k", load("b", nil)); v != "b" || loads != 3 {
		t.Fatalf("a fallback read must load every time: %q after %d loads", v, loads)
	}
	if v, err := fallbackRead(&c, "k", load("", unavailable)); err != nil || v != "b" {
		t.Fatalf("unavailable = %q, %v; want the last success", v, err)
	}
	broken := errors.New("syntax error")
	if _, err := fallbackRead(&c, "k", load("", broken)); !errors.Is(err, broken) {
		t.Fatalf("a non-connection error must surface, got %v", err)
	}
	v, _ := c.entries.Load("fallback|k")
	e := v.(configCacheEntry)
	e.cachedAt = time.Now().Add(-configStaleGrace - time.Second)
	c.entries.Store("fallback|k", e)
	if _, err := fallbackRead(&c, "k", load("", unavailable)); err == nil {
		t.Fatal("a result older than the grace must not be served")
	}
	if _, err := fallbackRead(&c, "k", load("c", nil)); err != nil {
		t.Fatal(err)
	}
	c.invalidate()
	if _, err := fallbackRead(&c, "k", load("", unavailable)); err == nil {
		t.Fatal("invalidation must drop remembered results")
	}
}
