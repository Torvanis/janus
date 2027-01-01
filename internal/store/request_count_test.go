package store

import (
	"context"
	"testing"
)

// A count that stops early reads one row past its limit and no further.
func TestListRequestsStopsCounting(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		for range 7 {
			insertUsage(t, s, &UsageEvent{ID: NewID(), UserID: "u", HTTPStatus: 200, CreatedAt: nowUTC()})
		}
		for upTo, want := range map[int]int{0: 7, 3: 4, 6: 7, 7: 7, 50: 7} {
			rows, total, err := s.ListRequests(context.Background(), RequestFilter{UserID: "u", Limit: 2, CountUpTo: upTo})
			if err != nil || total != want || len(rows) != 2 {
				t.Errorf("count up to %d: %d counted, %d rows (%v), want %d", upTo, total, len(rows), err, want)
			}
		}
	})
}
