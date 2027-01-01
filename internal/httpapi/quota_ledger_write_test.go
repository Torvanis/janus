package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
)

// The moment a request's usage event is in the log, its quota counters
// include it, with and without performance mode. Any gap lets a counter that
// is rebuilt from the log in between count the request twice.
func TestUsageEventAndQuotaCountersAreWrittenTogether(t *testing.T) {
	for _, performance := range []bool{false, true} {
		h := newHarness(t)
		ctx := context.Background()
		if performance {
			h.server.StartPerformanceMode(PerformanceMode{Active: true})
			t.Cleanup(h.server.StopPerformanceMode)
		}
		q := &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricTokensIn, Limit: 1 << 40, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}
		if err := h.store.CreateQuota(ctx, q); err != nil {
			t.Fatal(err)
		}
		start, _, _ := quota.WindowBounds(q.Window, time.Now().UTC())
		seen := int64(-1)
		h.server.recordEvent(ctx, &store.UsageEvent{UserID: h.user.ID, ModelID: h.model.ID, TokensIn: 40, HTTPStatus: http.StatusOK,
			AfterInsert: func(ctx context.Context) { seen, _ = h.store.LedgerValue(ctx, q.ID, start) }},
			quota.UserSubject(h.user.ID, nil), h.model, nil)
		if err := h.server.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		if seen != 40 {
			t.Errorf("performance mode %v: the event was in the log while the counter said %d, want 40", performance, seen)
		}
		if v, err := h.store.LedgerValue(ctx, q.ID, start); err != nil || v != 40 {
			t.Errorf("performance mode %v: counter %d (%v), want 40", performance, v, err)
		}
	}
}
