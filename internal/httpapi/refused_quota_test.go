package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// A request quota counts the requests Janus sent on, whether the provider
// answered or not. What Janus refused does not use it up, so a client that
// keeps trying gets back in as soon as the window allows, and every counter
// says the same before and after it is rebuilt from the log.
func TestRefusedRequestsDoNotUseRequestQuotas(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, w := range []string{store.WindowRolling24, store.WindowDaily} {
		if err := h.store.CreateQuota(ctx, &store.Quota{SubjectType: "user", SubjectID: h.user.ID, Metric: store.MetricRequests, Limit: 4, Window: w, BreachBehavior: store.BreachLetFinish}); err != nil {
			t.Fatal(err)
		}
	}
	h.server.invalidateQuotaRules()
	ask := func(model string) int {
		code := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": model, "messages": []map[string]string{{"role": "user", "content": "hi"}}}).Code
		_ = h.server.Drain(ctx)
		return code
	}
	counters := func(when string, want int64) {
		t.Helper()
		all, err := h.server.Quota.Status(ctx, h.user.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range all {
			if s.Current != want {
				t.Errorf("%s: the %s counter says %d, want %d", when, s.Quota.Window, s.Current, want)
			}
		}
	}
	for range 5 {
		if code := ask("no-such-model"); code < 400 {
			t.Fatalf("unknown model: %d", code)
		}
	}
	counters("after requests for an unknown model", 0)
	ask("test-model")
	h.upstream.Close()
	if code := ask("test-model"); code < 500 {
		t.Fatalf("provider down: %d", code)
	}
	counters("after one answer and one provider failure", 2)
	ask("test-model")
	ask("test-model")
	for range 5 {
		if code := ask("test-model"); code != http.StatusTooManyRequests {
			t.Fatalf("over the quota: %d", code)
		}
	}
	counters("after five refusals over the quota", 4)
	if err := h.server.Quota.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	counters("rebuilt from the log", 4)
}
