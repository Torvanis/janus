package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// QuotaSpan is a part of the usage log by time, without To; a zero To is open.
type QuotaSpan struct{ From, To time.Time }

// QuotaLogMark says which version of the older usage log a sum was read from.
type QuotaLogMark struct {
	// Rewritten changes when usage is dated back or moves to another team.
	Rewritten string
	// RetentionBefore is the time before which usage has been deleted.
	RetentionBefore time.Time
}

// SumQuotaSpans adds up a quota's metric over spans of the usage log. since is
// where the quota's window starts. One statement reads everything, so all of
// it comes from the same snapshot.
func (s *Store) SumQuotaSpans(ctx context.Context, q *Quota, since time.Time, spans ...QuotaSpan) ([]int64, QuotaLogMark, error) {
	var mark QuotaLogMark
	parts, args := make([]string, len(spans)), []any{}
	for i, span := range spans {
		var part string
		var partArgs []any
		var err error
		if q.SubjectType == "team" {
			part, partArgs, err = teamMetricSumSQL(q.SubjectID, q.ModelID, q.Metric, span.From)
		} else {
			part, partArgs, err = s.metricSumSQL(ctx, q.SubjectType, q.SubjectID, q.ModelID, q.Metric, span.From)
		}
		if err != nil {
			return nil, mark, err
		}
		if part == "" {
			part = "SELECT 0"
		} else if !span.To.IsZero() {
			part += " AND created_at < ?"
			partArgs = append(partArgs, FormatTime(span.To))
		}
		parts[i] = "(" + part + ")"
		args = append(args, partArgs...)
	}
	sums, retentionBefore := make([]int64, len(spans)), ""
	into := make([]any, 0, len(spans)+2)
	for i := range sums {
		into = append(into, &sums[i])
	}
	if err := s.queryRow(ctx, `SELECT `+strings.Join(parts, ", ")+`,
		COALESCE((SELECT value FROM usage_rollup_state WHERE key = 'rewritten'), ''),
		COALESCE((SELECT started_at FROM reporting_coverage WHERE key = 'retention_before'), '')`, args...).
		Scan(append(into, &mark.Rewritten, &retentionBefore)...); err != nil {
		return nil, mark, fmt.Errorf("sum quota metric: %w", err)
	}
	mark.RetentionBefore = ParseTime(retentionBefore)
	if q.SubjectType == "team" {
		if err := teamUsageCovered(q.SubjectID, since, retentionBefore); err != nil {
			return nil, mark, err
		}
	}
	return sums, mark, nil
}

// markUsageRewritten tells every replica that sums it keeps of older usage are
// out of date (QuotaLogMark). Runs in the transaction that changes the usage.
func (s *Store) markUsageRewritten(ctx context.Context) error {
	if err := s.exec(ctx, `INSERT INTO usage_rollup_state (key, value) VALUES ('rewritten', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, NewID()); err != nil {
		return fmt.Errorf("mark usage as rewritten: %w", err)
	}
	return nil
}
