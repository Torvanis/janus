package discovery_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// A poll that finds nothing new writes no model but the time it was last
// listed, and leaves the proxy's cached models alone; news is still recorded.
func TestDiscoveryWritesOnlyWhatChanged(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	up := h.createUpstream(t, "u")
	names := []string{"gpt-4o", "text-embedding-3-small"} // with and without catalog prices of their own
	for i := range 60 {
		names = append(names, fmt.Sprintf("model-%d", i))
	}
	h.provider.set(http.StatusOK, names...)
	run := func() (statements int64) {
		t.Helper()
		return h.store.CountStatements(func() {
			if res := h.svc.RunFor(ctx, up); res.Error != "" {
				t.Fatal(res.Error)
			}
		})
	}
	snapshot := func() string {
		t.Helper()
		rows, err := h.store.DB().QueryContext(ctx, `SELECT name, status, modalities, metadata_json, capabilities_json, rate_effective_from, rate_in_nanousd, status_before_stale FROM model ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := ""
		for rows.Next() {
			var a, b, c, d, e, f, i string
			var g int64
			if err := rows.Scan(&a, &b, &c, &d, &e, &f, &g, &i); err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintln(a, b, c, d, e, f, g, i)
		}
		return out
	}
	first := run()
	before, revision := snapshot(), h.store.ModelRevision()
	m, err := h.store.ModelByUpstreamAndName(ctx, up.ID, "model-1")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	again := run()
	if again > 15 || first < 60 {
		t.Errorf("first poll %d statements, an unchanged one %d", first, again)
	}
	if snapshot() != before {
		t.Error("an unchanged poll changed a model")
	}
	if h.store.ModelRevision() != revision {
		t.Error("an unchanged poll flushed the cached models")
	}
	if n, _ := h.store.ModelByUpstreamAndName(ctx, up.ID, "model-1"); !n.DiscoveredAt.After(m.DiscoveredAt) {
		t.Error("the listing time was not refreshed")
	}

	priced, err := h.store.ModelByUpstreamAndName(ctx, up.ID, "gpt-4o")
	if err != nil {
		t.Fatal(err)
	}
	price := priced.RateInNano
	// Prices written by hand into the columns, a model that went stale and
	// came back, and a new one are all news.
	if _, err := h.store.DB().ExecContext(ctx, `UPDATE model SET rate_in_nanousd = 1 WHERE name = 'gpt-4o'`); err != nil {
		t.Fatal(err)
	}
	h.provider.set(http.StatusOK, append([]string{"brand-new"}, names[:len(names)-1]...)...)
	run()
	h.provider.set(http.StatusOK, append([]string{"brand-new"}, names...)...)
	run()
	st := h.modelStatuses(t, up.ID)
	if st["brand-new"] != store.ModelPending || st["model-59"] != store.ModelPending || len(st) != len(names)+1 {
		t.Errorf("statuses %v", st)
	}
	if m, _ := h.store.ModelByUpstreamAndName(ctx, up.ID, "gpt-4o"); m.RateInNano != price {
		t.Errorf("a wrong price column was kept: %d, want %d", m.RateInNano, price)
	}
}
