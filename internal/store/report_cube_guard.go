package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Reporting cube guards.
//
// Cardinality guard. Every cube row is one combination of 24 dimensions per
// hour, so a dimension whose values are effectively unbounded (endpoint paths
// carrying ids, client app strings carrying build numbers) multiplies an
// hour's rows. The roller counts, per hour it rolls, the distinct values of
// each guarded column (cubeDimCaps); an hour above the cap stores that
// column as cubeOtherValue for every row and is recorded in
// report_cube_overflow. Sums, counts and every other dimension of the hour
// stay exact, so reports that neither group nor filter by the capped column
// still read the hour from the cube. Readers that do (the planner, through
// reportGuardCols and a per-question safety net in query; ReportCubeTotals)
// read those hours from the raw log instead: correctness first, never an
// approximation. Their raw reads count towards the raw row cap like any
// other raw part.
//
// Late events. The forward roll folds an hour once and the routine reconcile
// re-checks only the last cubeReconcileSpan hours. An event committed with an
// older created_at (a replayed spool, a clock-skewed replica, an import) is
// missed by both. usage_event ids are random text, so there is no insertion
// order to follow; instead SweepLateReportCube walks the cube's last
// cubeLateLookback below the reconcile window a slice per call (bounded by
// cubeLateSweepHours hours and cubeLateSweepRows summarized requests),
// compares each hour's fingerprint (count, errors, tokens, cost) with the raw
// log and re-rolls the hours that differ inside cubeTx (repairs bounded by
// cubeChunkRows raw events per call; the rest are resumed next call). Its
// cursor, last full pass and repair count live in report_cube_state and are
// reported by ReportCubeHealth.

// cubeOtherValue is what a capped hour stores for a guarded column.
const cubeOtherValue = "(other)"

// cubeGuardedCols are the guarded cube columns, in a stable order.
var cubeGuardedCols = []string{"endpoint_path", "client_app"}

// cubeDimCaps is the per-hour distinct-value cap of each guarded column. A
// var so tests can shrink it.
var cubeDimCaps = map[string]int{"endpoint_path": 256, "client_app": 256}

// cubeGuardDims maps report dimension ids onto guarded cube columns.
var cubeGuardDims = map[string]string{"endpoint": "endpoint_path", "client_app": "client_app"}

// Late-event sweep bounds. Vars so tests can shrink them.
var (
	// cubeLateLookback is how far below the watermark the sweep checks.
	cubeLateLookback = 7 * 24 * time.Hour
	// cubeLateSweepHours bounds the hours one sweep call checks.
	cubeLateSweepHours = 24
	// cubeLateSweepRows bounds the summarized requests one call checks
	// (at least one hour).
	cubeLateSweepRows int64 = 1_000_000
)

var reportCubeGuardsMigration = migration{name: "0104_report_cube_guards", stmt: []string{
	// Hours whose guarded column was stored as cubeOtherValue.
	`CREATE TABLE IF NOT EXISTS report_cube_overflow (
		bucket TEXT NOT NULL,
		dim TEXT NOT NULL,
		distinct_values BIGINT NOT NULL DEFAULT 0,
		PRIMARY KEY (bucket, dim)
	)`,
}, down: []string{
	`DROP TABLE IF EXISTS report_cube_overflow`,
}}

// --- cardinality guard -------------------------------------------------------

// guardCubeHours replaces the overflow records of [from, to) with the hours
// in it whose guarded columns exceed their caps, and returns them per
// column (FormatTime hours). Runs in the roller's transaction.
func (s *Store) guardCubeHours(ctx context.Context, from, to time.Time) (map[string][]string, error) {
	if err := s.exec(ctx, `DELETE FROM report_cube_overflow WHERE bucket >= ? AND bucket < ?`, FormatTime(from), FormatTime(to)); err != nil {
		return nil, fmt.Errorf("clear report cube overflow: %w", err)
	}
	sel := []string{rollupHourExpr}
	having := []string{}
	args := []any{FormatTime(from), FormatTime(to)}
	for _, c := range cubeGuardedCols {
		sel = append(sel, "COUNT(DISTINCT "+c+")")
		having = append(having, "COUNT(DISTINCT "+c+") > ?")
		args = append(args, cubeDimCaps[c])
	}
	rows, err := s.query(ctx, `SELECT `+strings.Join(sel, ", ")+` FROM usage_event WHERE created_at >= ? AND created_at < ?
		GROUP BY `+rollupHourExpr+` HAVING `+strings.Join(having, " OR "), args...)
	if err != nil {
		return nil, fmt.Errorf("count distinct report cube values: %w", err)
	}
	type over struct {
		hour, col string
		n         int64
	}
	var found []over
	for rows.Next() {
		var h string
		ns := make([]int64, len(cubeGuardedCols))
		dest := []any{&h}
		for i := range ns {
			dest = append(dest, &ns[i])
		}
		if err := rows.Scan(dest...); err != nil {
			_ = rows.Close()
			return nil, err
		}
		for i, c := range cubeGuardedCols {
			if ns[i] > int64(cubeDimCaps[c]) {
				found = append(found, over{FormatTime(ParseTime(h)), c, ns[i]})
			}
		}
	}
	// Read everything before writing: SQLite has one connection.
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, o := range found {
		if err := s.exec(ctx, `INSERT INTO report_cube_overflow (bucket, dim, distinct_values) VALUES (?, ?, ?)`, o.hour, o.col, o.n); err != nil {
			return nil, fmt.Errorf("record report cube overflow: %w", err)
		}
		out[o.col] = append(out[o.col], o.hour)
	}
	return out, nil
}

// cubeGuardOverrides renders the roller's projection of the capped columns:
// cubeOtherValue in their capped hours, the value elsewhere.
func cubeGuardOverrides(capped map[string][]string) map[string]string {
	if len(capped) == 0 {
		return nil
	}
	out := map[string]string{}
	for col, hours := range capped {
		quoted := make([]string, len(hours))
		for i, h := range hours {
			quoted[i] = "'" + FormatTime(ParseTime(h)) + "'"
		}
		keep := ""
		if col == "client_app" {
			// Readers tell classifier runs from requests by the app.
			keep = " AND NOT (" + runSQL("u.client_app") + ")"
		}
		out[col] = "CASE WHEN " + rollupHourExpr + " IN (" + strings.Join(quoted, ", ") + ")" + keep + " THEN '" + cubeOtherValue + "' ELSE u." + col + " END"
	}
	return out
}

// cubeOverflowHours returns the capped hours in [from, to) per guarded
// column (FormatTime keys).
func (s *Store) cubeOverflowHours(ctx context.Context, from, to time.Time) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	if !to.After(from) {
		return out, nil
	}
	rows, err := s.query(ctx, `SELECT bucket, dim FROM report_cube_overflow WHERE bucket >= ? AND bucket < ?`, FormatTime(from), FormatTime(to))
	if err != nil {
		return nil, fmt.Errorf("read report cube overflow: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var b, dim string
		if err := rows.Scan(&b, &dim); err != nil {
			return nil, err
		}
		if out[dim] == nil {
			out[dim] = map[string]bool{}
		}
		out[dim][FormatTime(ParseTime(b))] = true
	}
	return out, rows.Err()
}

// reportGuardCols lists the guarded cube columns a definition groups by
// (its own dimensions and every section grouping) or filters on.
func reportGuardCols(d reporting.Definition) map[string]bool {
	out := map[string]bool{}
	add := func(dim string) {
		if c, ok := cubeGuardDims[dim]; ok {
			out[c] = true
		}
	}
	for _, sp := range reportGroupingSpecs(d) {
		for _, dim := range sp[0] {
			add(dim)
		}
	}
	for dim, v := range d.Filters {
		if len(v) > 0 {
			add(dim)
		}
	}
	return out
}

// moveHoursToRaw moves the cube hours of p listed in hours to its raw part.
func (p planPeriod) moveHoursToRaw(hours map[string]bool) planPeriod {
	var cube []timeRange
	raw := append([]timeRange{}, p.raw...)
	moved := false
	for _, r := range p.cube {
		for h := r.from; h.Before(r.to); h = h.Add(time.Hour) {
			if hours[FormatTime(h)] {
				raw = append(raw, timeRange{h, h.Add(time.Hour)})
				moved = true
				continue
			}
			cube = append(cube, timeRange{h, h.Add(time.Hour)})
		}
	}
	if !moved {
		return p
	}
	out := planPeriod{from: p.from, to: p.to, cube: mergeRanges(cube), raw: mergeRanges(raw)}
	for _, r := range out.cube {
		out.cubeHours += int(r.to.Sub(r.from) / time.Hour)
	}
	return out
}

// --- late events -------------------------------------------------------------

// cubeMismatches compares every hour in [from, to) of the cube with the raw
// log and returns the hours whose fingerprint differs, oldest first.
func (s *Store) cubeMismatches(ctx context.Context, from, to time.Time) ([]CubeMismatch, error) {
	args := []any{FormatTime(from), FormatTime(to)}
	rows, err := s.query(ctx, `SELECT `+rollupHourExpr+`, COUNT(*),
		CAST(COALESCE(SUM(CASE WHEN `+ErrorStatusSQL+` THEN 1 ELSE 0 END), 0) AS BIGINT),
		CAST(COALESCE(SUM(tokens_in), 0) AS BIGINT), CAST(COALESCE(SUM(tokens_out), 0) AS BIGINT),
		CAST(COALESCE(SUM(cost_nanousd), 0) AS BIGINT)
		FROM usage_event WHERE created_at >= ? AND created_at < ? GROUP BY `+rollupHourExpr, args...)
	if err != nil {
		return nil, err
	}
	raw, err := scanChecks(rows)
	if err != nil {
		return nil, err
	}
	rows, err = s.query(ctx, `SELECT bucket, CAST(SUM(request_count) AS BIGINT), CAST(SUM(error_count) AS BIGINT),
		CAST(SUM(tokens_in) AS BIGINT), CAST(SUM(tokens_out) AS BIGINT), CAST(SUM(cost_nanousd) AS BIGINT)
		FROM report_cube_hourly WHERE bucket >= ? AND bucket < ? GROUP BY bucket`, args...)
	if err != nil {
		return nil, err
	}
	cube, err := scanChecks(rows)
	if err != nil {
		return nil, err
	}
	var out []CubeMismatch
	for h := from; h.Before(to); h = h.Add(time.Hour) {
		k := FormatTime(h)
		if raw[k] != cube[k] {
			out = append(out, CubeMismatch{Hour: h, Raw: raw[k], Cube: cube[k]})
		}
	}
	return out, nil
}

// ReportCubeSweep is what one SweepLateReportCube call did.
type ReportCubeSweep struct {
	// Hours checked, hours found to differ, hours re-rolled.
	Checked, Mismatched, Repaired int
	// PassDone: the sweep reached the bottom of its lookback.
	PassDone bool
}

func (s *Store) cubeStateValues(ctx context.Context) (map[string]string, error) {
	rows, err := s.query(ctx, `SELECT key, value FROM report_cube_state`)
	if err != nil {
		return nil, fmt.Errorf("read report cube state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func (s *Store) setCubeStateValue(ctx context.Context, key, value string) error {
	return s.exec(ctx, `INSERT INTO report_cube_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
}

// SweepLateReportCube checks the next slice of the cube's last
// cubeLateLookback below the reconcile window against the raw log and
// re-rolls the hours that differ (late events). One bounded transaction per
// call; another replica holding the cube lock makes it a no-op. Call it
// periodically: a full pass takes lookback / cubeLateSweepHours calls.
func (s *Store) SweepLateReportCube(ctx context.Context, now time.Time) (ReportCubeSweep, error) {
	var out ReportCubeSweep
	err := s.cubeTx(ctx, func(s *Store) error {
		ok, err := s.cubeLock(ctx, false)
		if err != nil || !ok {
			return err
		}
		c, err := s.ReportCubeCoverage(ctx)
		if err != nil || !c.Initialized {
			return err
		}
		floor, err := s.cubeRetentionFloor(ctx)
		if err != nil {
			return err
		}
		top := c.To.Add(-cubeReconcileSpan)
		bottom := c.To.Add(-cubeLateLookback)
		for _, lo := range []time.Time{c.From, floor} {
			if bottom.Before(lo) {
				bottom = lo
			}
		}
		if !top.After(bottom) {
			return nil
		}
		st, err := s.cubeStateValues(ctx)
		if err != nil {
			return err
		}
		cursor := top
		if v := st["late_cursor"]; v != "" {
			if t := ParseTime(v); t.After(bottom) && !t.After(top) {
				cursor = t
			}
		}
		// Size the slice by the cube's own request counts (cheap: no raw
		// read), newest hour first.
		lo := cursor.Add(-time.Duration(cubeLateSweepHours) * time.Hour)
		if lo.Before(bottom) {
			lo = bottom
		}
		counts, err := s.cubeRequestCounts(ctx, lo, cursor)
		if err != nil {
			return err
		}
		n, sum := 0, int64(0)
		for h := cursor.Add(-time.Hour); !h.Before(lo); h = h.Add(-time.Hour) {
			cnt := counts[FormatTime(h)]
			if n > 0 && sum+cnt > cubeLateSweepRows {
				break
			}
			sum += cnt
			n++
		}
		lo = cursor.Add(-time.Duration(n) * time.Hour)
		out.Checked = n
		bad, err := s.cubeMismatches(ctx, lo, cursor)
		if err != nil {
			return fmt.Errorf("check report cube for late events: %w", err)
		}
		out.Mismatched = len(bad)
		next := lo
		var spent int64
		for i := len(bad) - 1; i >= 0; i-- { // newest first
			m := bad[i]
			if out.Repaired > 0 && spent+m.Raw.Requests > cubeChunkRows {
				// Resume here next call.
				next = m.Hour.Add(time.Hour)
				break
			}
			if _, err := s.rollCubeHours(ctx, m.Hour, m.Hour.Add(time.Hour)); err != nil {
				return err
			}
			spent += m.Raw.Requests
			out.Repaired++
		}
		if out.Repaired > 0 {
			total, _ := strconv.ParseInt(st["late_repaired"], 10, 64)
			if err := s.setCubeStateValue(ctx, "late_repaired", strconv.FormatInt(total+int64(out.Repaired), 10)); err != nil {
				return err
			}
			if err := s.setCubeState(ctx, "late_repaired_at", now); err != nil {
				return err
			}
		}
		if !next.After(bottom) {
			out.PassDone = true
			if err := s.setCubeState(ctx, "late_pass_at", now); err != nil {
				return err
			}
		}
		return s.setCubeState(ctx, "late_cursor", next)
	})
	return out, err
}

// cubeRequestCounts sums request_count per cube hour in [from, to).
func (s *Store) cubeRequestCounts(ctx context.Context, from, to time.Time) (map[string]int64, error) {
	rows, err := s.query(ctx, `SELECT bucket, CAST(SUM(request_count) AS BIGINT) FROM report_cube_hourly
		WHERE bucket >= ? AND bucket < ? GROUP BY bucket`, FormatTime(from), FormatTime(to))
	if err != nil {
		return nil, fmt.Errorf("count report cube requests: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var b string
		var n int64
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		out[FormatTime(ParseTime(b))] = n
	}
	return out, rows.Err()
}

// --- health --------------------------------------------------------------------

// ReportCubeHealth is the guards' state for the operations view and gauges.
type ReportCubeHealth struct {
	// CappedHours counts hours of the last 30 days in which at least one
	// guarded dimension exceeded its cap (reports grouping or filtering by
	// it read those hours from the raw log).
	CappedHours int64 `json:"capped_hours"`
	// LateRepairs is the number of hours re-summarized because late
	// requests arrived after they were summarized (since the summaries
	// started); LateRepairedAt is the latest.
	LateRepairs    int64      `json:"late_repairs"`
	LateRepairedAt *time.Time `json:"late_repaired_at"`
	// LateCheckedAt is when the late-request check last finished a pass
	// over its lookback (LateLookbackHours).
	LateCheckedAt     *time.Time `json:"late_checked_at"`
	LateLookbackHours int64      `json:"late_lookback_hours"`
}

// ReportCubeHealth reads the guards' counters (two small reads).
func (s *Store) ReportCubeHealth(ctx context.Context, now time.Time) (ReportCubeHealth, error) {
	h := ReportCubeHealth{LateLookbackHours: int64(cubeLateLookback / time.Hour)}
	if err := s.queryRow(ctx, `SELECT COUNT(DISTINCT bucket) FROM report_cube_overflow WHERE bucket >= ?`,
		FormatTime(floorHour(now.Add(-30*24*time.Hour)))).Scan(&h.CappedHours); err != nil {
		return h, fmt.Errorf("count capped report cube hours: %w", err)
	}
	st, err := s.cubeStateValues(ctx)
	if err != nil {
		return h, err
	}
	h.LateRepairs, _ = strconv.ParseInt(st["late_repaired"], 10, 64)
	at := func(k string) *time.Time {
		if v := st[k]; v != "" {
			t := ParseTime(v)
			return &t
		}
		return nil
	}
	h.LateRepairedAt, h.LateCheckedAt = at("late_repaired_at"), at("late_pass_at")
	return h, nil
}

// --- bounded report reads ------------------------------------------------------

// reportReadLimits are the transaction-local settings of every PostgreSQL
// report read (raw engine, comparison totals, cube totals, planner): like
// cubeSessionLimits, JIT off (a wide aggregate compiled once leaves ~200 MB
// in the pooled backend), no parallel workers (each would hold its own
// work_mem), and an explicit work_mem whatever the server default.
var reportReadLimits = [][2]string{
	{"jit", "off"},
	{"max_parallel_workers_per_gather", "0"},
	{"work_mem", "64MB"},
}

// reportPlannerLimits adds the planner's hint: its few-group aggregates
// over wide cube rows hash far faster than the sorts the optimizer picks.
var reportPlannerLimits = append(append([][2]string{}, reportReadLimits...), [2]string{"enable_sort", "off"})

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// setLocal applies limits as transaction-local settings in one round trip.
func (s *Store) setLocal(ctx context.Context, tx sqlExecer, limits [][2]string) error {
	parts := make([]string, len(limits))
	args := make([]any, 0, 2*len(limits))
	for i, kv := range limits {
		parts[i] = "set_config(?, ?, true)"
		args = append(args, kv[0], kv[1])
	}
	_, err := tx.ExecContext(ctx, s.rebind(`SELECT `+strings.Join(parts, ", ")), args...)
	return err
}

// reportPG reports whether report reads should open their own bounded
// transaction (PostgreSQL, not already inside a transaction).
func (s *Store) reportPG(ctx context.Context) bool {
	return s.dialect == DialectPostgres && s.tx == nil && requestTxFrom(ctx) == nil
}

// reportReadTx runs fn against a read-only transaction with
// reportReadLimits on PostgreSQL (fn's store runs every statement in it);
// elsewhere, or inside a transaction, fn runs on s.
func (s *Store) reportReadTx(ctx context.Context, fn func(*Store) error) error {
	if !s.reportPG(ctx) {
		return fn(s)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.setLocal(ctx, tx, reportReadLimits); err != nil {
		return fmt.Errorf("bound report read: %w", err)
	}
	c := *s
	c.tx = tx
	return fn(&c)
}

// reportReadWith runs one report query, on PostgreSQL in its own read-only
// transaction with limits. done closes the rows (and the transaction).
func (s *Store) reportReadWith(ctx context.Context, limits [][2]string, q string, args ...any) (*sql.Rows, func(), error) {
	if !s.reportPG(ctx) {
		rows, err := s.query(ctx, q, args...)
		if err != nil {
			return nil, func() {}, err
		}
		// done closes the rows, so an early return never leaks a pooled
		// connection (SQLite's read pool is small).
		return rows, func() { _ = rows.Close() }, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	if err := s.setLocal(ctx, tx, limits); err != nil {
		_ = tx.Rollback()
		return nil, nil, fmt.Errorf("bound report read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}
	return rows, func() { _ = rows.Close(); _ = tx.Rollback() }, nil
}

// reportScanRow is queryRow(...).Scan through reportReadWith(reportReadLimits).
func (s *Store) reportScanRow(ctx context.Context, q string, args []any, dest ...any) error {
	rows, done, err := s.reportReadWith(ctx, reportReadLimits, q, args...)
	if err != nil {
		return err
	}
	defer done()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	return rows.Err()
}
