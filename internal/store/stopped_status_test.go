package store

import (
	"context"
	"testing"
	"time"
)

// A request the caller stopped is recorded as 499. It is not an error: it is
// left out of error counts (raw and rolled up), error filters, model health
// and the troubleshooting "failure" outcome, and it has its own filter.
func TestStoppedRequestsAreNotErrors(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	insert := func(at time.Time, status int, code string) {
		t.Helper()
		if err := s.InsertUsageEvent(ctx, &UsageEvent{
			CreatedAt: at, UserID: "u1", TokenID: "t1", UpstreamID: "up", ModelID: "m1", ModelName: "m",
			Modality: "chat", HTTPStatus: status, ErrorCode: code,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Two hours back (rolled up below) and recent (raw).
	for _, at := range []time.Time{now.Add(-2 * time.Hour), now.Add(-time.Minute)} {
		insert(at, 200, "")
		insert(at, HTTPStatusStopped, "request.stopped")
		insert(at, HTTPStatusStopped, "request.stopped")
		insert(at, 503, "upstream.unavailable")
	}
	if _, err := s.RollupUsage(ctx, now); err != nil {
		t.Fatalf("rollup: %v", err)
	}

	tot, err := s.AggregateUsage(ctx, UsageScope{Start: now.Add(-3 * time.Hour), End: now})
	if err != nil {
		t.Fatal(err)
	}
	if tot.Requests != 8 || tot.ErrorCount != 2 {
		t.Fatalf("totals = %d requests / %d errors, want 8 / 2 (stops are not errors)", tot.Requests, tot.ErrorCount)
	}

	count := func(status string) int {
		t.Helper()
		evs, _, err := s.ListRequests(ctx, RequestFilter{Status: status, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	if n := count("error"); n != 2 {
		t.Errorf("error filter = %d rows, want 2 (the 503s only)", n)
	}
	if n := count("stopped"); n != 4 {
		t.Errorf("stopped filter = %d rows, want 4", n)
	}

	stats, err := s.ModelHealthStats(ctx, now.Add(-ModelHealthWindow))
	if err != nil {
		t.Fatal(err)
	}
	if got := stats["m1"]; got.Requests != 2 || got.Errors != 1 {
		t.Errorf("model health = %+v, want {Requests:2 Errors:1}: a stop says nothing about the model", got)
	}

	if !IsErrorStatus(500) || !IsErrorStatus(400) || IsErrorStatus(HTTPStatusStopped) || IsErrorStatus(200) {
		t.Error("IsErrorStatus must be true for 4xx/5xx except 499")
	}
	stopped := &UsageEvent{HTTPStatus: HTTPStatusStopped, ErrorCode: "request.stopped"}
	failed := &UsageEvent{HTTPStatus: 503, ErrorCode: "upstream.unavailable"}
	c := TroubleshootingCriteria{Outcome: TroubleshootOutcomeFailure}
	if v := c.criteria(stopped); len(v) != 1 || v[0] {
		t.Error("a stopped request matched the troubleshooting failure outcome")
	}
	if v := c.criteria(failed); len(v) != 1 || !v[0] {
		t.Error("a 503 no longer matches the troubleshooting failure outcome")
	}
}
