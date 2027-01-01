package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// A security report whose period reaches back past the retention of findings
// says so; one within it, does not.
func TestSecurityReportSaysThatFindingsWereDeleted(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		report := func(period string) string {
			t.Helper()
			d := reportDefinition()
			d.Period, d.Start, d.End = period, "", ""
			d.Template, d.Dimensions, d.Metrics, d.Sections = "security", []string{"day"}, []string{"requests", "security_blocks"}, []string{"security"}
			r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
			if err != nil {
				t.Fatal(err)
			}
			return strings.Join(r.Warnings, "\n")
		}
		if got := report("last_7_days"); strings.Contains(got, "Findings") {
			t.Errorf("a week warns: %s", got)
		}
		if got := report("last_90_days"); !strings.Contains(got, "deleted after 30 days for these checks: ") || !strings.Contains(got, "secrets") {
			t.Errorf("90 days do not say that findings are gone after 30: %q", got)
		}
		// The limit on the number of findings can delete them sooner.
		keep := SecgwRetentions[SecgwCheckSecrets]
		t.Cleanup(func() { SecgwRetentions[SecgwCheckSecrets] = keep })
		SecgwRetentions[SecgwCheckSecrets] = SecgwRetention{MaxAgeHours: keep.MaxAgeHours, MaxCount: 2}
		now := time.Now().UTC()
		for day := range 3 {
			if err := s.InsertSecgwViolations(ctx, []*SecgwViolation{{RequestID: NewID(), Kind: string(SecgwCheckSecrets), RuleID: "aws", Action: SecgwActionBlocked, Severity: "high", Direction: "input", CreatedAt: now.AddDate(0, 0, -day).Add(-time.Hour)}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.PruneSecgwViolations(ctx, string(SecgwCheckSecrets), SecgwRetentions[SecgwCheckSecrets]); err != nil {
			t.Fatal(err)
		}
		if got := report("last_7_days"); !strings.Contains(got, "Only the newest 2 findings are kept") {
			t.Errorf("deleted by the limit, and the report says %q", got)
		}
	})
}
