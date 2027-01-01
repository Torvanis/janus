package store

import (
	"context"
	"fmt"
	"time"
)

// Failed checks in a row, shared by every replica. Each replica checks the
// upstreams by itself; with a count of its own, one of them could offer a model
// that another one hides, and a restart would forget an outage. A row exists
// only while a check fails: the first success deletes it.
//
// Additive: an older Janus on this database does not read the table.
var failedCheckMigration = migration{name: "0120_failed_check", stmt: []string{
	`CREATE TABLE IF NOT EXISTS failed_check (
		name TEXT PRIMARY KEY,
		failures INTEGER NOT NULL DEFAULT 0,
		failed_at TEXT NOT NULL DEFAULT '',
		failed_by TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT ''
	)`,
}, down: []string{
	`DROP TABLE IF EXISTS failed_check`,
}}

const (
	// NotRespondingAfter is how many checks in a row must fail before
	// something counts as not responding. Administrators are alerted at the
	// same point.
	NotRespondingAfter = 3
	// sameCheckWithin: a failure this soon after one that another replica
	// counted is the same one. Without it a single blip would count once per
	// replica.
	sameCheckWithin = time.Minute

	upstreamCheckPrefix = "upstream:"
	// ChatSearchCheck names the web search service of Chat.
	ChatSearchCheck = "chat_search"
)

// UpstreamCheck names the check of one upstream.
func UpstreamCheck(id string) string { return upstreamCheckPrefix + id }

// CountFailedCheck adds a failure that replica by saw, and returns how many
// there are in a row now.
func (s *Store) CountFailedCheck(ctx context.Context, name, by, cause string) (int, error) {
	return s.countFailedCheckAt(ctx, name, by, cause, sameCheckWithin, nowUTC())
}

// CountFailedScheduledCheck is CountFailedCheck for a check that every replica
// makes at an interval, each from the moment it started. Failures of several
// replicas within most of an interval are one, or an outage would count faster
// the more replicas there are. counted is false for one that another replica
// had counted already.
func (s *Store) CountFailedScheduledCheck(ctx context.Context, name, by, cause string, every time.Duration) (n int, counted bool, err error) {
	return s.addFailedCheck(ctx, name, by, cause, every*3/4, nowUTC())
}

func (s *Store) countFailedCheckAt(ctx context.Context, name, by, cause string, within time.Duration, now time.Time) (int, error) {
	n, _, err := s.addFailedCheck(ctx, name, by, cause, within, now)
	return n, err
}

func (s *Store) addFailedCheck(ctx context.Context, name, by, cause string, within time.Duration, now time.Time) (n int, counted bool, err error) {
	const same = `failed_check.failed_by <> excluded.failed_by AND failed_check.failed_at > ?`
	since := FormatTime(now.Add(-within))
	var last string
	err = s.queryRow(ctx, `INSERT INTO failed_check (name, failures, failed_at, failed_by, last_error) VALUES (?,1,?,?,?)
		ON CONFLICT (name) DO UPDATE SET
			failures = failed_check.failures + CASE WHEN `+same+` THEN 0 ELSE 1 END,
			failed_at = CASE WHEN `+same+` THEN failed_check.failed_at ELSE excluded.failed_at END,
			failed_by = CASE WHEN `+same+` THEN failed_check.failed_by ELSE excluded.failed_by END,
			last_error = excluded.last_error
		RETURNING failures, failed_by`, name, FormatTime(now), by, cause, since, since, since).Scan(&n, &last)
	if err != nil {
		return 0, false, fmt.Errorf("count failed check: %w", err)
	}
	return n, last == by, nil
}

// ClearFailedChecks notes a success, and reports whether checks had failed.
func (s *Store) ClearFailedChecks(ctx context.Context, name string) (bool, error) {
	res, err := s.runner(ctx).ExecContext(ctx, s.rebind(`DELETE FROM failed_check WHERE name = ?`), name)
	if err != nil {
		return false, fmt.Errorf("clear failed checks: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// FailedChecks is how many checks in a row failed (0: the last one worked).
func (s *Store) FailedChecks(ctx context.Context, name string) (int, error) {
	n := 0
	if err := s.scanAll(ctx, func(scan func(...any) error) error { return scan(&n) },
		`SELECT failures FROM failed_check WHERE name = ?`, name); err != nil {
		return 0, fmt.Errorf("read failed checks: %w", err)
	}
	return n, nil
}

// ModelsByResponse sorts the enabled models of enabled upstreams by whether
// their upstream responds.
func (s *Store) ModelsByResponse(ctx context.Context) (responding, down map[string]bool, err error) {
	responding, down = map[string]bool{}, map[string]bool{}
	err = s.scanAll(ctx, func(scan func(...any) error) error {
		var id string
		var failures int
		if err := scan(&id, &failures); err != nil {
			return err
		}
		if failures >= NotRespondingAfter {
			down[id] = true
		} else {
			responding[id] = true
		}
		return nil
	}, `SELECT m.id, COALESCE(f.failures, 0) FROM model m JOIN upstream u ON u.id = m.upstream_id
		LEFT JOIN failed_check f ON f.name = '`+upstreamCheckPrefix+`' || u.id
		WHERE m.status = ? AND u.enabled = 1 AND u.deleted_at = ''`, ModelEnabled)
	if err != nil {
		return nil, nil, fmt.Errorf("models by response: %w", err)
	}
	return responding, down, nil
}
