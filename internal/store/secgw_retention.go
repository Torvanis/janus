package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// SecgwRetentions is the per-kind bound on violation rows. Jailbreak
// captures are worth keeping for months (they are the tuning corpus); the
// rest are audit trail and expire sooner. "Keep forever" is deliberately not
// expressible: every kind has a bound.
var SecgwRetentions = map[SecgwCheckKind]SecgwRetention{
	SecgwCheckPromptInjection: {MaxAgeHours: 90 * 24, MaxCount: 50_000},
	SecgwCheckSecrets:         {MaxAgeHours: 30 * 24, MaxCount: 100_000},
	SecgwCheckPII:             {MaxAgeHours: 30 * 24, MaxCount: 100_000},
	SecgwCheckTerms:           {MaxAgeHours: 30 * 24, MaxCount: 100_000},
	SecgwCheckShape:           {MaxAgeHours: 30 * 24, MaxCount: 100_000},
	// Content safety (Security Gateway categories and every Child Safety
	// event) may keep the matched text when its policy captures it, like
	// prompt injection: the same 90 days. Image and video safety findings
	// are the same kind of record.
	SecgwCheckContentSafety: {MaxAgeHours: 90 * 24, MaxCount: 100_000},
	SecgwCheckImageSafety:   {MaxAgeHours: 90 * 24, MaxCount: 100_000},
	SecgwCheckVideoSafety:   {MaxAgeHours: 90 * 24, MaxCount: 100_000},
}

// reportSecgwRetentionWarnings says which findings of the period from start to
// end may already be deleted: by age, or by the limit on their number. Age is
// counted from the data cutoff, which is the same for every part of a report
// that is computed in chunks.
func (s *Store) reportSecgwRetentionWarnings(ctx context.Context, r *reporting.Result, start, end time.Time) error {
	byAge := map[int][]string{}
	for kind, keep := range SecgwRetentions {
		if start.Before(r.DataCutoff.Add(-time.Duration(keep.MaxAgeHours) * time.Hour)) {
			byAge[keep.MaxAgeHours/24] = append(byAge[keep.MaxAgeHours/24], strings.ToLower(reportSecgwCheckName(string(kind))))
		}
	}
	for _, days := range []int{30, 90} {
		if names := byAge[days]; len(names) > 0 {
			slices.Sort(names)
			reportWarn(r, fmt.Sprintf("Findings are deleted after %d days for these checks: %s. Earlier days in this report show fewer findings than there were.", days, strings.Join(names, ", ")))
		}
	}
	rows, err := s.query(ctx, `SELECT kind, COUNT(*), MIN(created_at) FROM secgw_violation GROUP BY kind ORDER BY kind`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, oldest string
		var n int
		if err := rows.Scan(&kind, &n, &oldest); err != nil {
			return err
		}
		if keep := SecgwRetentions[SecgwCheckKind(kind)]; keep.MaxCount > 0 && n >= keep.MaxCount && start.Before(ParseTime(oldest)) && ParseTime(oldest).Before(end) {
			reportWarn(r, fmt.Sprintf("Only the newest %d findings are kept for this check: %s. Findings before %s are missing.", keep.MaxCount, strings.ToLower(reportSecgwCheckName(kind)), ParseTime(oldest).Format("2006-01-02")))
		}
	}
	return rows.Err()
}
