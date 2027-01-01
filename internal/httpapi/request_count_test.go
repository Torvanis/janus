package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// The company-wide log is counted only as far as the page asks, says when
// there is more, and can still be paged past that.
func TestRequestListCountsOnlyAsFarAsAsked(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	for range 7 {
		if err := h.store.InsertUsageEvent(context.Background(), &store.UsageEvent{UserID: h.user.ID, ModelName: "m", HTTPStatus: 200}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		query string
		total int
		more  bool
		rows  int
	}{{"", 7, false, 7}, {"&count_up_to=7", 7, false, 7}, {"&count_up_to=5", 5, true, 7}, {"&count_up_to=5&limit=2&offset=6", 5, true, 1}} {
		rec := h.do(http.MethodGet, "/api/v1/requests?scope=all"+c.query, nil)
		b := decodeBody(t, rec)
		rows, _ := b["requests"].([]any)
		if rec.Code != http.StatusOK || b["total_count"] != float64(c.total) || b["total_is_more"] != c.more || len(rows) != c.rows {
			t.Errorf("%q: %d total %v more %v rows %d", c.query, rec.Code, b["total_count"], b["total_is_more"], len(rows))
		}
	}
	for _, bad := range []string{"0", "-1", "x", strconv.Itoa(1 << 30)} {
		if rec := h.do(http.MethodGet, "/api/v1/requests?count_up_to="+bad, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("count_up_to=%s: %d", bad, rec.Code)
		}
	}
}
