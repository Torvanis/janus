package store

import (
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// The comparison period of each calendar preset: complete units compare with
// the unit before; "to date" periods with the equal elapsed time before.
func TestReportPreviousCalendarPresets(t *testing.T) {
	d := reporting.GetCatalog().Templates[0]
	d.Timezone = "America/New_York"
	now := time.Date(2026, 5, 14, 16, 0, 0, 0, time.UTC)
	for _, c := range []struct{ period, prev string }{
		{"today", "2026-05-13T12:00:00-04:00"},
		{"yesterday", "2026-05-12T00:00:00-04:00"},
		{"last_90_days", "2025-11-15T12:00:00-05:00"},
		{"this_month", "2026-04-17T12:00:00-04:00"},
		{"previous_quarter", "2025-10-01T00:00:00-04:00"},
	} {
		d.Period = c.period
		start, end, err := reporting.ResolvePeriod(d, now)
		if err != nil {
			t.Fatal(err)
		}
		// Frozen at enqueue: the source period carries the preset.
		frozen := d
		frozen.Period, frozen.SourcePeriod = "custom", c.period
		frozen.Start, frozen.End = start.Format(time.RFC3339), end.Format(time.RFC3339)
		ps, pe := reportPrevious(frozen, start, end)
		loc, _ := time.LoadLocation(d.Timezone)
		if got := ps.In(loc).Format(time.RFC3339); got != c.prev || !pe.Equal(start) {
			t.Fatalf("%s: previous %s..%v, want %s..%v", c.period, got, pe, c.prev, start)
		}
	}
}
