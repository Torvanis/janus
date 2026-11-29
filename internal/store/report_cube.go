package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Reporting cube.
//
// report_cube_hourly is the widened sibling of usage_rollup that the report
// engine reads instead of scanning usage_event. It holds, per UTC hour and per
// combination of every dimension a report can group or filter by, the exact
// sums and counts reports need, plus fixed log-spaced latency and TTFB
// histograms. Reads combine it with the raw log like usageSource does:
//
//	whole hours inside [coverage.From, coverage.To) -> report_cube_hourly
//	the ragged edges and everything after To        -> usage_event
//
// Exactness. Sums and counts are exact. Distinct users are exact because
// user_id is a dimension: COUNT(DISTINCT user_id) over cube rows (UNION the
// raw tail's user ids) is the raw answer. Percentiles are approximate: the
// true nearest-rank value lies inside the histogram bucket the estimate comes
// from (half-octave buckets, at most ~41% wide; see CubeHistogram).
//
// Team sets. team_ids is kept as the recorded comma list (one row per
// distinct list), not exploded to one row per team. Exploding would make an
// unfiltered SUM double count every multi-team request and would need a
// separate "team row" flag to undo it; keeping the list keeps every sum exact
// and is what usage_event and usage_rollup store. A team filter is an exact
// token match on the list (PostgreSQL: string_to_array overlap, served by a
// GIN index); grouping by team splits the list in the planner, exactly as the
// raw engine does. group_ids (the reporting snapshot's JSON list) works the
// same way.
//
// Writers. Nothing on the request path writes the cube. One roller per
// cluster (PostgreSQL transaction advisory lock, separate from the
// usage_rollup lock so the two never wait on each other) folds whole UTC
// hours older than rollupGrace into the cube and advances the watermark
// (coverage.To). Rolling an hour deletes and re-inserts that hour, so a roll
// is idempotent and a late event is repaired by rolling its hour again;
// ReconcileRecentReportCube re-checks the last cubeReconcileSpan hours
// against the raw log as the backstop for events committed behind the
// watermark (the same contract as usage_rollup). Older late events and the
// high-cardinality cap are handled by report_cube_guard.go
// (SweepLateReportCube, report_cube_overflow).
//
// Backfill. On first run the watermark starts at the current settled hour and
// a backfill walks history newest-first in bounded hour chunks, saving the
// low frontier (coverage.From) after every chunk, so it resumes after a
// restart and recent reports benefit first. It never blocks startup or
// metering (background goroutine; SQLite steps one hour per transaction).
//
// Retention and history rewrites. PurgeUsageEvents leaves the cube alone, so
// cube rows outlive raw retention and reports beyond the raw window become
// possible (the planner must say so: raw-only figures such as exact
// percentiles are unavailable there). Reconcile therefore never rebuilds an
// hour at or before reporting_coverage.retention_before. User deletion does
// not touch usage_event or usage_rollup (deleted identities stay
// represented by their stable id), so the cube follows the same rule. The one
// raw rewrite, ChangeTokenTeam with move_history, retags that token's cube
// rows in the same transaction (retagCubeToken).
//
// Coverage. Every report dimension (internal/reporting dimensionIDs) and
// filter is served by a cube column (cubeDims notes) except:
//   - day/week/month: derived from bucket, exact for report time zones whose
//     offset is a whole number of hours; zones with a :30/:45 offset (India,
//     Nepal, parts of Australia) need the raw log for the boundary hours.
//   - group in group_mode "current": live group_member join on the cube's
//     user_id (works, but is not a cube column).
//   - sub-hour windows (rolling quota windows, budget-to-now, ragged report
//     edges): raw tail by design.
// Raw-only by choice (no report groups or filters by them; PII or mutable):
// client_ip, x_forwarded_for, client_user_agent, referer, request_id,
// finish_reason, http_method, streaming, request/response bytes,
// pool/route reasons, managed_model_id/served_managed_model_id (only quota
// rule evaluation uses them, on the raw log), classification, secgw
// violation counts, throughput, billed_unit/quantity/line, and
// estimated_cost_nanousd (rewritten later by the pricing-accuracy backfill,
// so a cube copy would drift). usage_event has no reasoning-token column.
// Exact percentiles also stay raw-only (short windows).

const (
	// cubeHistBuckets is the number of latency/TTFB histogram buckets.
	cubeHistBuckets = 40
	// cubeLockKey serializes cube writers across replicas ("janus_cu").
	cubeLockKey int64 = 0x6a616e75735f6375
	// cubeForwardChunkHours bounds the hours rolled forward per transaction.
	cubeForwardChunkHours = 6
	// cubeReconcileSpan is how far behind the watermark the routine
	// reconcile re-checks.
	cubeReconcileSpan = 6 * time.Hour
	// cubeInsertBatch rows per multi-row INSERT: ~140 columns x 100 rows
	// stays below SQLite's 32766 and PostgreSQL's 65535 bind parameters.
	cubeInsertBatch = 100
)

// Memory bounds for cube writers.
//
// The roll statement (INSERT ... SELECT ... GROUP BY bucket + 24 dimensions
// with ~130 aggregates and two 40-branch CASE projections) is costed far above
// jit_above_cost/jit_inline_above_cost/jit_optimize_above_cost on any
// non-trivial window, so with PostgreSQL's defaults every roll LLVM-compiles,
// inlines and optimizes that whole expression tree: ~200 MB of backend memory
// per compiling process, which the pooled connection keeps after the query
// (measured on PostgreSQL 16: an idle backend holding ~210 MB RssAnon after one
// roll-sized query, ~25 MB with jit off). A few pooled connections each taking
// a turn at the backfill stacked that up until a 1 GiB server was OOM-killed.
// The aggregate itself needs little memory: its sort and hash nodes spill to
// disk at work_mem, so the transaction-local settings below (applied by
// cubeTx) bound a roll to a few work_mem-sized buffers whatever the row count.
// The interpreted executor is also faster here than JIT (compile time
// dominates; 13 s vs 22 s on a 196k-event hour).
var cubeSessionLimits = [][2]string{
	{"jit", "off"},
	// No parallel plans: every worker would hold its own work_mem buffers
	// (and, with jit on, its own compiled copy). INSERT ... SELECT is serial
	// anyway; reconcile's raw scan is not.
	{"max_parallel_workers_per_gather", "0"},
	// Explicit, so a server-wide work_mem raised for analysts does not
	// multiply into the roller's sort and hash nodes.
	{"work_mem", "16MB"},
	{"hash_mem_multiplier", "1"},
}

// cubeChunkRows bounds the raw events one forward-roll or backfill
// transaction folds (whole hours; at least one hour per transaction). With
// cubeSessionLimits memory no longer grows with the row count, but the
// statement's runtime, temp-file volume and lock hold time do: a dense day
// (1.18M events) is split into several short transactions instead of one.
// A var so tests can shrink it.
var cubeChunkRows int64 = 200_000

// cubeRollHook, when set (tests only), runs inside rollCubeHours's
// transaction just before the aggregate statement.
var cubeRollHook func(ctx context.Context, s *Store)

// cubeTx runs fn in a write transaction with cubeSessionLimits applied as
// transaction-local settings (SET LOCAL semantics: they end with the
// transaction, so the pooled connection returns with its defaults).
func (s *Store) cubeTx(ctx context.Context, fn func(*Store) error) error {
	return s.writeTx(ctx, func(s *Store) error {
		if err := s.boundCubeMemory(ctx); err != nil {
			return err
		}
		return fn(s)
	})
}

// boundCubeMemory applies cubeSessionLimits to the current PostgreSQL
// transaction in one round trip. No-op on SQLite.
func (s *Store) boundCubeMemory(ctx context.Context) error {
	if s.dialect != DialectPostgres || s.tx == nil {
		return nil
	}
	if err := s.setLocal(ctx, s.tx, cubeSessionLimits); err != nil {
		return fmt.Errorf("bound report cube memory: %w", err)
	}
	return nil
}

// cubeHourCounts returns the raw event count of every hour in [from, to),
// oldest first (served by the created_at index).
func (s *Store) cubeHourCounts(ctx context.Context, from, to time.Time) ([]int64, error) {
	rows, err := s.query(ctx, `SELECT `+rollupHourExpr+`, COUNT(*) FROM usage_event
		WHERE created_at >= ? AND created_at < ? GROUP BY `+rollupHourExpr, FormatTime(from), FormatTime(to))
	if err != nil {
		return nil, fmt.Errorf("count usage per hour for report cube: %w", err)
	}
	defer func() { _ = rows.Close() }()
	by := map[string]int64{}
	for rows.Next() {
		var b string
		var n int64
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		by[FormatTime(ParseTime(b))] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []int64
	for h := from; h.Before(to); h = h.Add(time.Hour) {
		out = append(out, by[FormatTime(h)])
	}
	return out, nil
}

// cubeSpan returns how many hours, taken from counts in walk order, one roll
// transaction folds: as many as stay within budget raw events, but always at
// least one (a single hour denser than budget is rolled whole; its memory is
// bounded by cubeSessionLimits, not by the row count).
func cubeSpan(counts []int64, budget int64) int {
	n, sum := 0, int64(0)
	for _, c := range counts {
		if n > 0 && sum+c > budget {
			break
		}
		sum += c
		n++
	}
	return max(n, 1)
}

// cubeChunk plans one roll of at most maxHours hours walking from edge:
// backwards (newest first) when back, else forwards. It returns the number of
// hours to roll.
func (s *Store) cubeChunk(ctx context.Context, edge time.Time, maxHours int, back bool) (int, error) {
	if maxHours <= 1 {
		return 1, nil
	}
	from, to := edge, edge.Add(time.Duration(maxHours)*time.Hour)
	if back {
		from, to = edge.Add(-time.Duration(maxHours)*time.Hour), edge
	}
	counts, err := s.cubeHourCounts(ctx, from, to)
	if err != nil {
		return 0, err
	}
	if back {
		for i, j := 0, len(counts)-1; i < j; i, j = i+1, j-1 {
			counts[i], counts[j] = counts[j], counts[i]
		}
	}
	return min(cubeSpan(counts, cubeChunkRows), maxHours), nil
}

// CubeHistLower holds each histogram bucket's inclusive lower bound in
// milliseconds: round(2^((i+1)/2)), i.e. 1, 2, 3, 4, 6, 8, 11, 16, ... ,
// 1048576. Bucket i covers [CubeHistLower[i], CubeHistLower[i+1]); the last
// bucket is open-ended (>= ~17.5 min). Values <= 0 (not measured) are not
// counted, matching the report engine, which ignores non-positive timings.
var CubeHistLower = func() [cubeHistBuckets]int64 {
	var b [cubeHistBuckets]int64
	for i := range b {
		b[i] = int64(math.Round(math.Pow(2, float64(i+1)/2)))
	}
	return b
}()

// cubeDim is one dimension column of the cube and how to derive it from
// "usage_event u LEFT JOIN reporting_usage_snapshot f".
type cubeDim struct {
	col  string
	raw  string // SQL over u/f; "" means u.<col>
	num  bool   // INTEGER rather than TEXT
	note string
}

// cubeDims is the cube's dimension tuple. Every report dimension and filter
// maps onto these (see reportCubeDimension); the order is the dim_key order
// and must not change without a cube rebuild.
var cubeDims = []cubeDim{
	{col: "user_id", note: "user; active_users = COUNT(DISTINCT user_id)"},
	{col: "service_token_id", note: "service_token"},
	{col: "token_id", note: "API token; lets move_history retag the cube"},
	{col: "team_ids", note: "team (recorded comma list)"},
	{col: "group_ids", raw: "COALESCE(f.group_ids, '[]')", note: "group (historical mode)"},
	{col: "groups_known", raw: "COALESCE(f.groups_known, 0)", num: true, note: "group (unknown) / data_quality"},
	{col: "model_id", note: "model, quota model match"},
	{col: "model_name", note: "model (when model_id is empty), billing_source"},
	{col: "requested_model_name", note: "requested_model"},
	{col: "upstream_id", note: "upstream"},
	{col: "modality", note: "modality"},
	{col: "media_kind", note: "media breakdowns"},
	{col: "endpoint_path", note: "endpoint"},
	{col: "client_app", note: "client_app"},
	{col: "http_status", num: true, note: "status, status class, success/incomplete"},
	{col: "error_code", note: "error"},
	{col: "billing_source", note: "billing_source (organization | plan | plan:<provider>)"},
	{col: "model_family", raw: "COALESCE(f.model_family, '')", note: "model_family"},
	{col: "provider", raw: "COALESCE(f.provider, '')", note: "provider"},
	{col: "hosting", raw: "COALESCE(f.hosting, '')", note: "hosting"},
	{col: "project", raw: "COALESCE(f.project, '')", note: "project"},
	{col: "cost_center", raw: "COALESCE(f.cost_center, '')", note: "cost_center"},
	{col: "cost_status", raw: "COALESCE(f.cost_status, 'unknown')", note: "cost coverage section, unpriced_requests"},
	{col: "classification_known", raw: "COALESCE(f.classification_known, 0)", num: true, note: "data_quality"},
}

// cubeSum is one additive integer measure: the per-event expression over the
// projected event row (see cubeEventSQL) whose SUM it stores.
type cubeSum struct{ col, expr string }

var cubeSums = func() []cubeSum {
	out := []cubeSum{
		{"request_count", "1"},
		{"error_count", "CASE WHEN " + ErrorStatusSQL + " THEN 1 ELSE 0 END"},
		{"stopped_count", "CASE WHEN http_status = 499 THEN 1 ELSE 0 END"},
		{"success_count", "CASE WHEN http_status > 0 AND http_status < 400 THEN 1 ELSE 0 END"},
		{"complete_count", "CASE WHEN http_status > 0 AND http_status <> 499 THEN 1 ELSE 0 END"},
		{"tokens_in", "tokens_in"},
		{"tokens_out", "tokens_out"},
		{"tokens_cached", "tokens_cached"},
		{"tokens_cache_write_5m", "tokens_cache_write_5m"},
		{"tokens_cache_write_1h", "tokens_cache_write_1h"},
		{"cost_nanousd", "cost_nanousd"},
		{"quota_denials", "quota_denial"},
		{"security_blocks", "security_block"},
		{"fallbacks", "fallback"},
		{"estimated_requests", "estimated"},
		{"media_count", "media_count"},
		{"lat_count", "CASE WHEN latency_ms > 0 THEN 1 ELSE 0 END"},
		{"lat_sum", "CASE WHEN latency_ms > 0 THEN latency_ms ELSE 0 END"},
		{"ttfb_count", "CASE WHEN ttfb_ms > 0 THEN 1 ELSE 0 END"},
		{"ttfb_sum", "CASE WHEN ttfb_ms > 0 THEN ttfb_ms ELSE 0 END"},
	}
	for i := 0; i < cubeHistBuckets; i++ {
		out = append(out, cubeSum{fmt.Sprintf("lat_h%02d", i), fmt.Sprintf("CASE WHEN lat_idx = %d THEN 1 ELSE 0 END", i)})
	}
	for i := 0; i < cubeHistBuckets; i++ {
		out = append(out, cubeSum{fmt.Sprintf("ttfb_h%02d", i), fmt.Sprintf("CASE WHEN ttfb_idx = %d THEN 1 ELSE 0 END", i)})
	}
	return out
}()

// cubeExtremes are the MIN/MAX measures (0 when the matching count is 0).
var cubeExtremes = []struct{ col, fn, src, count string }{
	{"lat_min", "MIN", "latency_ms", "lat_count"},
	{"lat_max", "MAX", "latency_ms", "lat_count"},
	{"ttfb_min", "MIN", "ttfb_ms", "ttfb_count"},
	{"ttfb_max", "MAX", "ttfb_ms", "ttfb_count"},
}

var reportCubeMigration = func() migration {
	var cols []string
	cols = append(cols, "bucket TEXT NOT NULL", "dim_key TEXT NOT NULL")
	for _, d := range cubeDims {
		if d.num {
			cols = append(cols, d.col+" INTEGER NOT NULL DEFAULT 0")
		} else {
			cols = append(cols, d.col+" TEXT NOT NULL DEFAULT ''")
		}
	}
	for _, m := range cubeSums {
		cols = append(cols, m.col+" BIGINT NOT NULL DEFAULT 0")
	}
	for _, m := range cubeExtremes {
		cols = append(cols, m.col+" BIGINT NOT NULL DEFAULT 0")
	}
	cols = append(cols, "media_seconds DOUBLE PRECISION NOT NULL DEFAULT 0",
		"first_at TEXT NOT NULL DEFAULT ''", "last_at TEXT NOT NULL DEFAULT ''",
		"PRIMARY KEY (bucket, dim_key)")
	table := "CREATE TABLE IF NOT EXISTS report_cube_hourly (\n\t" + strings.Join(cols, ",\n\t") + "\n)"
	common := []string{
		table,
		`CREATE INDEX IF NOT EXISTS idx_report_cube_bucket ON report_cube_hourly(bucket)`,
		`CREATE INDEX IF NOT EXISTS idx_report_cube_user ON report_cube_hourly(user_id, bucket)`,
		`CREATE INDEX IF NOT EXISTS idx_report_cube_model ON report_cube_hourly(model_id, bucket)`,
		`CREATE INDEX IF NOT EXISTS idx_report_cube_token ON report_cube_hourly(token_id, bucket)`,
		`CREATE INDEX IF NOT EXISTS idx_report_cube_service_token ON report_cube_hourly(service_token_id, bucket)`,
		`CREATE INDEX IF NOT EXISTS idx_report_cube_team ON report_cube_hourly(team_ids, bucket)`,
		`CREATE TABLE IF NOT EXISTS report_cube_state (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	}
	return migration{
		name: "0097_report_cube",
		// pgStmt runs before stmt: create the table there so the GIN index
		// (team filter = array overlap) can follow; stmt's IF NOT EXISTS
		// statements are then no-ops on PostgreSQL.
		pgStmt: append(append([]string{}, common...),
			`CREATE INDEX IF NOT EXISTS idx_report_cube_team_gin ON report_cube_hourly USING GIN (string_to_array(team_ids, ','))`),
		stmt: common,
		down: []string{
			`DROP TABLE IF EXISTS report_cube_state`,
			`DROP TABLE IF EXISTS report_cube_hourly`,
		},
	}
}()

// --- SQL building ------------------------------------------------------------

// cubeBillingSQL is reportBillingSource in SQL over usage_event u.
func (s *Store) cubeBillingSQL() string {
	pos := "instr"
	if s.dialect == DialectPostgres {
		pos = "strpos"
	}
	rest := "substr(u.model_name, 4)"
	slash := pos + "(" + rest + ", '/')"
	return "CASE WHEN u.subscription_id = '' THEN 'organization' " +
		"WHEN substr(u.model_name, 1, 3) = 'my/' AND " + slash + " > 1 THEN 'plan:' || substr(" + rest + ", 1, " + slash + " - 1) " +
		"ELSE 'plan' END"
}

func cubeHistIdxSQL(col string) string {
	var b strings.Builder
	b.WriteString("CASE WHEN u." + col + " <= 0 THEN -1")
	for i := 1; i < cubeHistBuckets; i++ {
		fmt.Fprintf(&b, " WHEN u.%s < %d THEN %d", col, CubeHistLower[i], i-1)
	}
	fmt.Fprintf(&b, " ELSE %d END", cubeHistBuckets-1)
	return b.String()
}

// cubeEventSQL projects usage_event (joined with its reporting snapshot) onto
// one row per event with the cube's dimension names and per-event measure
// inputs, for created_at in [?, ?) plus where. Used by the roller and by raw
// tail reads, so both derive every value with the same SQL.
func (s *Store) cubeEventSQL(where string) string { return s.cubeEventSQLOver(where, nil) }

// cubeEventSQLOver is cubeEventSQL with some dimension expressions replaced
// (the roller's cardinality guard; see cubeGuardOverrides).
func (s *Store) cubeEventSQLOver(where string, over map[string]string) string {
	pos := "instr"
	if s.dialect == DialectPostgres {
		pos = "strpos"
	}
	sel := []string{rollupHourExpr + " AS bucket", "u.created_at AS created_at", "u.id AS event_id"}
	for _, d := range cubeDims {
		expr := d.raw
		if d.col == "billing_source" {
			expr = s.cubeBillingSQL()
		}
		if expr == "" {
			expr = "u." + d.col
		}
		if o, ok := over[d.col]; ok {
			expr = o
		}
		sel = append(sel, expr+" AS "+d.col)
	}
	sel = append(sel,
		"u.tokens_in AS tokens_in", "u.tokens_out AS tokens_out", "u.tokens_cached AS tokens_cached",
		"u.tokens_cache_write_5m AS tokens_cache_write_5m", "u.tokens_cache_write_1h AS tokens_cache_write_1h",
		"u.cost_nanousd AS cost_nanousd",
		"CASE WHEN u.quota_violated <> 0 THEN 1 ELSE 0 END AS quota_denial",
		"CASE WHEN u.secgw_action IN ('block', 'blocked', 'stream_cut') THEN 1 ELSE 0 END AS security_block",
		"CASE WHEN u.fallback_reason <> '' THEN 1 ELSE 0 END AS fallback",
		"CASE WHEN u.token_accounting_method = 'byte_count_fallback' OR "+pos+"(u.token_accounting_method, 'estimat') > 0 THEN 1 ELSE 0 END AS estimated",
		"u.media_count AS media_count", "u.media_seconds AS media_seconds",
		"u.latency_ms AS latency_ms", "u.ttfb_ms AS ttfb_ms",
		cubeHistIdxSQL("latency_ms")+" AS lat_idx", cubeHistIdxSQL("ttfb_ms")+" AS ttfb_idx",
	)
	q := "SELECT " + strings.Join(sel, ", ") +
		" FROM usage_event u LEFT JOIN reporting_usage_snapshot f ON f.usage_id = u.id WHERE u.created_at >= ? AND u.created_at < ?"
	if where != "" {
		q += " AND " + where
	}
	return q
}

// cubeMeasureAggSQL aggregates the event projection into measure columns, in
// cubeRow.ints order, then media_seconds, first_at, last_at.
func cubeMeasureAggSQL() string {
	parts := make([]string, 0, len(cubeSums)+len(cubeExtremes)+3)
	for _, m := range cubeSums {
		if m.col == "request_count" {
			parts = append(parts, "COUNT(*)")
			continue
		}
		parts = append(parts, "CAST(COALESCE(SUM("+m.expr+"), 0) AS BIGINT)")
	}
	for _, m := range cubeExtremes {
		parts = append(parts, "CAST(COALESCE("+m.fn+"(CASE WHEN "+m.src+" > 0 THEN "+m.src+" END), 0) AS BIGINT)")
	}
	parts = append(parts, "COALESCE(SUM(media_seconds), 0)", "COALESCE(MIN(created_at), '')", "COALESCE(MAX(created_at), '')")
	return strings.Join(parts, ", ")
}

func cubeDimCols() []string {
	out := make([]string, len(cubeDims))
	for i, d := range cubeDims {
		out[i] = d.col
	}
	return out
}

func cubeMeasureCols() []string {
	out := make([]string, 0, len(cubeSums)+len(cubeExtremes)+3)
	for _, m := range cubeSums {
		out = append(out, m.col)
	}
	for _, m := range cubeExtremes {
		out = append(out, m.col)
	}
	return append(out, "media_seconds", "first_at", "last_at")
}

// --- rows ----------------------------------------------------------------------

// cubeRow is one report_cube_hourly row in memory.
type cubeRow struct {
	bucket  string
	dims    []any   // string or int64, cubeDims order
	ints    []int64 // cubeSums then cubeExtremes
	mediaS  float64
	firstAt string
	lastAt  string
}

func newCubeRow() *cubeRow {
	r := &cubeRow{dims: make([]any, len(cubeDims)), ints: make([]int64, len(cubeSums)+len(cubeExtremes))}
	return r
}

// scanTargets returns pointers in SELECT bucket, dims, measures order.
func (r *cubeRow) scanTargets(dimText []string, dimNum []int64) []any {
	t := []any{&r.bucket}
	for i, d := range cubeDims {
		if d.num {
			t = append(t, &dimNum[i])
		} else {
			t = append(t, &dimText[i])
		}
	}
	for i := range r.ints {
		t = append(t, &r.ints[i])
	}
	return append(t, &r.mediaS, &r.firstAt, &r.lastAt)
}

func scanCubeRows(rows *sql.Rows) ([]*cubeRow, error) {
	defer func() { _ = rows.Close() }()
	var out []*cubeRow
	for rows.Next() {
		r := newCubeRow()
		text := make([]string, len(cubeDims))
		num := make([]int64, len(cubeDims))
		if err := rows.Scan(r.scanTargets(text, num)...); err != nil {
			return nil, err
		}
		for i, d := range cubeDims {
			if d.num {
				r.dims[i] = num[i]
			} else {
				r.dims[i] = text[i]
			}
		}
		r.bucket = FormatTime(ParseTime(r.bucket))
		out = append(out, r)
	}
	return out, rows.Err()
}

// key is the row's dimension identity: a 128-bit hash of the length-prefixed
// dimension values. Hashing keeps the primary key small whatever the text
// lengths (a 24-column btree key can exceed PostgreSQL's index row limit).
func (r *cubeRow) key() string {
	h := sha256.New()
	for _, v := range r.dims {
		var s string
		switch x := v.(type) {
		case string:
			s = "s" + x
		case int64:
			s = "i" + strconv.FormatInt(x, 10)
		}
		fmt.Fprintf(h, "%d:%s|", len(s), s)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// cubeKeySQL is cubeRow.key in PostgreSQL over the projected dimension
// columns (byte lengths, same serialization, sha256, first 16 bytes as hex).
func cubeKeySQL() string {
	parts := make([]string, len(cubeDims))
	for i, d := range cubeDims {
		v := "('s' || " + d.col + ")"
		if d.num {
			v = "('i' || CAST(" + d.col + " AS text))"
		}
		parts[i] = "CAST(octet_length(" + v + ") AS text) || ':' || " + v + " || '|'"
	}
	return "substr(encode(sha256(convert_to(" + strings.Join(parts, " || ") + ", 'UTF8')), 'hex'), 1, 32)"
}

var cubeExtremeIdx = func() map[int]int {
	// measure index -> index of its count column
	pos := map[string]int{}
	for i, m := range cubeSums {
		pos[m.col] = i
	}
	out := map[int]int{}
	for j, m := range cubeExtremes {
		out[len(cubeSums)+j] = pos[m.count]
	}
	return out
}()

// merge adds o into r (same bucket and dimensions).
func (r *cubeRow) merge(o *cubeRow) {
	n := len(cubeSums)
	for j, m := range cubeExtremes {
		i := n + j
		cnt := cubeExtremeIdx[i]
		switch {
		case o.ints[cnt] == 0:
		case r.ints[cnt] == 0:
			r.ints[i] = o.ints[i]
		case m.fn == "MIN" && o.ints[i] < r.ints[i], m.fn == "MAX" && o.ints[i] > r.ints[i]:
			r.ints[i] = o.ints[i]
		}
	}
	for i := 0; i < n; i++ {
		r.ints[i] += o.ints[i]
	}
	r.mediaS += o.mediaS
	if o.firstAt != "" && (r.firstAt == "" || o.firstAt < r.firstAt) {
		r.firstAt = o.firstAt
	}
	if o.lastAt > r.lastAt {
		r.lastAt = o.lastAt
	}
}

func (s *Store) insertCubeRows(ctx context.Context, rows []*cubeRow) error {
	cols := append(append([]string{"bucket", "dim_key"}, cubeDimCols()...), cubeMeasureCols()...)
	per := len(cols)
	for start := 0; start < len(rows); start += cubeInsertBatch {
		chunk := rows[start:min(start+cubeInsertBatch, len(rows))]
		args := make([]any, 0, per*len(chunk))
		vals := make([]string, 0, len(chunk))
		one := "(" + placeholders(per) + ")"
		for _, r := range chunk {
			args = append(args, r.bucket, r.key())
			args = append(args, r.dims...)
			for _, v := range r.ints {
				args = append(args, v)
			}
			args = append(args, r.mediaS, r.firstAt, r.lastAt)
			vals = append(vals, one)
		}
		if err := s.exec(ctx, `INSERT INTO report_cube_hourly (`+strings.Join(cols, ", ")+`) VALUES `+strings.Join(vals, ","), args...); err != nil {
			return fmt.Errorf("insert report cube rows: %w", err)
		}
	}
	return nil
}

// rollCubeHours replaces the cube's rows for every hour in [from, to) with a
// fresh aggregate of the raw log. Idempotent. Runs in the caller's
// transaction, which must hold the cube lock.
func (s *Store) rollCubeHours(ctx context.Context, from, to time.Time) (int, error) {
	if !to.After(from) {
		return 0, nil
	}
	if err := s.exec(ctx, `DELETE FROM report_cube_hourly WHERE bucket >= ? AND bucket < ?`, FormatTime(from), FormatTime(to)); err != nil {
		return 0, fmt.Errorf("clear report cube hours: %w", err)
	}
	// Cardinality guard: hours where a guarded dimension has too many
	// distinct values store it as cubeOtherValue (recorded in
	// report_cube_overflow so readers send those hours to the raw log).
	capped, err := s.guardCubeHours(ctx, from, to)
	if err != nil {
		return 0, err
	}
	over := cubeGuardOverrides(capped)
	dims := strings.Join(cubeDimCols(), ", ")
	if cubeRollHook != nil {
		cubeRollHook(ctx, s)
	}
	if s.dialect == DialectPostgres {
		// Server-side: no row leaves the database. cubeKeySQL computes the
		// same key as cubeRow.key.
		cols := "bucket, dim_key, " + dims + ", " + strings.Join(cubeMeasureCols(), ", ")
		res, err := s.tx.ExecContext(ctx, s.rebind(`INSERT INTO report_cube_hourly (`+cols+`)
			SELECT bucket, `+cubeKeySQL()+`, `+dims+`, `+cubeMeasureAggSQL()+` FROM (`+s.cubeEventSQLOver("", over)+`) e GROUP BY bucket, `+dims),
			FormatTime(from), FormatTime(to))
		if err != nil {
			return 0, fmt.Errorf("roll report cube: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	q := `SELECT bucket, ` + dims + `, ` + cubeMeasureAggSQL() + ` FROM (` + s.cubeEventSQLOver("", over) + `) e GROUP BY bucket, ` + dims
	rows, err := s.query(ctx, q, FormatTime(from), FormatTime(to))
	if err != nil {
		return 0, fmt.Errorf("aggregate usage for report cube: %w", err)
	}
	// Read everything before writing: SQLite has one connection.
	out, err := scanCubeRows(rows)
	if err != nil {
		return 0, fmt.Errorf("scan report cube aggregate: %w", err)
	}
	return len(out), s.insertCubeRows(ctx, out)
}

// --- state -------------------------------------------------------------------

// ReportCubeCoverage is the cube's state, for the planner and an admin view.
type ReportCubeCoverage struct {
	// Initialized is false until the roller first runs: read raw only.
	Initialized bool `json:"initialized"`
	// The cube is complete for whole hours in [From, To).
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// BackfillFloor is the oldest hour the backfill will fill (the hour of
	// the oldest raw event when the cube was initialized).
	BackfillFloor time.Time `json:"backfill_floor"`
	BackfillDone  bool      `json:"backfill_done"`
	HoursDone     int64     `json:"hours_done"`
	HoursTotal    int64     `json:"hours_total"`
}

func (s *Store) cubeLock(ctx context.Context, wait bool) (bool, error) {
	if s.dialect != DialectPostgres {
		return true, nil
	}
	if wait {
		return true, s.exec(ctx, `SELECT pg_advisory_xact_lock(?)`, cubeLockKey)
	}
	var ok bool
	if err := s.queryRow(ctx, `SELECT pg_try_advisory_xact_lock(?)`, cubeLockKey).Scan(&ok); err != nil {
		return false, err
	}
	return ok, nil
}

// ReportCubeCoverage returns the cube's watermark and backfill progress.
func (s *Store) ReportCubeCoverage(ctx context.Context) (ReportCubeCoverage, error) {
	var c ReportCubeCoverage
	rows, err := s.query(ctx, `SELECT key, value FROM report_cube_state`)
	if err != nil {
		return c, fmt.Errorf("read report cube state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return c, err
		}
		switch k {
		case "watermark":
			c.To = ParseTime(v)
			c.Initialized = true
		case "backfill_low":
			c.From = ParseTime(v)
		case "backfill_floor":
			c.BackfillFloor = ParseTime(v)
		}
	}
	if err := rows.Err(); err != nil {
		return c, err
	}
	if !c.Initialized {
		return c, nil
	}
	c.BackfillDone = !c.From.After(c.BackfillFloor)
	c.HoursDone = int64(c.To.Sub(c.From) / time.Hour)
	c.HoursTotal = int64(c.To.Sub(c.BackfillFloor) / time.Hour)
	if c.HoursTotal < c.HoursDone {
		c.HoursTotal = c.HoursDone
	}
	return c, nil
}

func (s *Store) setCubeState(ctx context.Context, key string, t time.Time) error {
	return s.exec(ctx, `INSERT INTO report_cube_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, FormatTime(t))
}

// cubeTarget is the newest hour boundary the roller may reach at now.
func cubeTarget(now time.Time) time.Time { return floorHour(now.UTC().Add(-rollupGrace)) }

// initCube records the first watermark (the current settled hour) and the
// backfill floor (the oldest raw event's hour).
func (s *Store) initCube(ctx context.Context, now time.Time) (ReportCubeCoverage, error) {
	target := cubeTarget(now)
	floor := target
	var first sql.NullString
	if err := s.queryRow(ctx, `SELECT MIN(created_at) FROM usage_event`).Scan(&first); err != nil {
		return ReportCubeCoverage{}, fmt.Errorf("find first usage event: %w", err)
	}
	if first.Valid && first.String != "" {
		if f := floorHour(ParseTime(first.String)); f.Before(floor) {
			floor = f
		}
	}
	for k, v := range map[string]time.Time{"backfill_floor": floor, "backfill_low": target, "watermark": target} {
		if err := s.setCubeState(ctx, k, v); err != nil {
			return ReportCubeCoverage{}, err
		}
	}
	return s.ReportCubeCoverage(ctx)
}

// RollReportCube rolls whole settled hours past the watermark into the cube,
// at most cubeForwardChunkHours per call. done reports the watermark reached
// the newest settled hour (or another replica holds the lock); call again
// until done. The first call initializes the cube without rolling anything:
// history arrives through BackfillReportCube.
func (s *Store) RollReportCube(ctx context.Context, now time.Time) (done bool, err error) {
	err = s.cubeTx(ctx, func(s *Store) error {
		ok, err := s.cubeLock(ctx, false)
		if err != nil || !ok {
			done = true
			return err
		}
		c, err := s.ReportCubeCoverage(ctx)
		if err != nil {
			return err
		}
		if !c.Initialized {
			_, err := s.initCube(ctx, now)
			done = true
			return err
		}
		target := cubeTarget(now)
		if !target.After(c.To) {
			done = true
			return nil
		}
		hours := min(cubeForwardChunkHours, int(target.Sub(c.To)/time.Hour))
		k, err := s.cubeChunk(ctx, c.To, hours, false)
		if err != nil {
			return err
		}
		next := c.To.Add(time.Duration(k) * time.Hour)
		if !next.Before(target) {
			next, done = target, true
		}
		if _, err := s.rollCubeHours(ctx, c.To, next); err != nil {
			return err
		}
		return s.setCubeState(ctx, "watermark", next)
	})
	return done, err
}

// BackfillReportCube fills at most maxHours of history below the cube's low
// frontier, newest first, and saves the new frontier. done reports the
// backfill reached its floor (or the cube is not initialized yet, or another
// replica holds the lock). Each call is one short transaction, so a restart
// resumes from the saved frontier.
func (s *Store) BackfillReportCube(ctx context.Context, maxHours int) (done bool, err error) {
	if maxHours < 1 {
		maxHours = 1
	}
	err = s.cubeTx(ctx, func(s *Store) error {
		ok, err := s.cubeLock(ctx, false)
		if err != nil || !ok {
			done = true
			return err
		}
		c, err := s.ReportCubeCoverage(ctx)
		if err != nil {
			return err
		}
		if !c.Initialized || c.BackfillDone {
			done = true
			return nil
		}
		// At most maxHours, fewer when they hold more than cubeChunkRows
		// raw events (a dense day becomes several transactions).
		hours := min(maxHours, int((c.From.Sub(c.BackfillFloor)+time.Hour-1)/time.Hour))
		k, err := s.cubeChunk(ctx, c.From, hours, true)
		if err != nil {
			return err
		}
		lo := c.From.Add(-time.Duration(k) * time.Hour)
		if !lo.After(c.BackfillFloor) {
			lo, done = c.BackfillFloor, true
		}
		if _, err := s.rollCubeHours(ctx, lo, c.From); err != nil {
			return err
		}
		return s.setCubeState(ctx, "backfill_low", lo)
	})
	return done, err
}

// --- reconcile ---------------------------------------------------------------

// CubeMismatch is one hour where the cube disagrees with the raw log.
type CubeMismatch struct {
	Hour time.Time `json:"hour"`
	Raw  CubeCheck `json:"raw"`
	Cube CubeCheck `json:"cube"`
}

// CubeCheck is the per-hour fingerprint reconcile compares.
type CubeCheck struct {
	Requests  int64 `json:"requests"`
	Errors    int64 `json:"errors"`
	TokensIn  int64 `json:"tokens_in"`
	TokensOut int64 `json:"tokens_out"`
	CostNano  int64 `json:"cost_nanousd"`
}

func scanChecks(rows *sql.Rows) (map[string]CubeCheck, error) {
	defer func() { _ = rows.Close() }()
	out := map[string]CubeCheck{}
	for rows.Next() {
		var b string
		var c CubeCheck
		if err := rows.Scan(&b, &c.Requests, &c.Errors, &c.TokensIn, &c.TokensOut, &c.CostNano); err != nil {
			return nil, err
		}
		out[FormatTime(ParseTime(b))] = c
	}
	return out, rows.Err()
}

// cubeRetentionFloor is the first hour whose raw events are all retained:
// reconcile must never rebuild a cube hour whose raw rows were purged.
func (s *Store) cubeRetentionFloor(ctx context.Context) (time.Time, error) {
	var v string
	err := s.queryRow(ctx, `SELECT started_at FROM reporting_coverage WHERE key = 'retention_before'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("read retention marker: %w", err)
	}
	return ceilHour(ParseTime(v)), nil
}

// ReconcileReportCube compares every cube hour in [from, to) (clamped to the
// cube's coverage and to retained raw history) with the raw log and returns
// the hours that differ. With repair, those hours are re-rolled in the same
// transaction (the returned list still shows what was wrong).
func (s *Store) ReconcileReportCube(ctx context.Context, from, to time.Time, repair bool) ([]CubeMismatch, error) {
	var out []CubeMismatch
	err := s.cubeTx(ctx, func(s *Store) error {
		if repair {
			if _, err := s.cubeLock(ctx, true); err != nil {
				return err
			}
		}
		c, err := s.ReportCubeCoverage(ctx)
		if err != nil || !c.Initialized {
			return err
		}
		floor, err := s.cubeRetentionFloor(ctx)
		if err != nil {
			return err
		}
		from, to := floorHour(from), ceilHour(to)
		for _, lo := range []time.Time{c.From, floor} {
			if from.Before(lo) {
				from = lo
			}
		}
		if to.After(c.To) {
			to = c.To
		}
		if !to.After(from) {
			return nil
		}
		bad, err := s.cubeMismatches(ctx, from, to)
		if err != nil {
			return err
		}
		out = bad
		if repair {
			for _, m := range bad {
				if _, err := s.rollCubeHours(ctx, m.Hour, m.Hour.Add(time.Hour)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return out, err
}

// ReconcileRecentReportCube re-checks the hours just behind the watermark and
// re-rolls any that disagree with the raw log (an event committed behind the
// watermark). It returns how many hours were rebuilt; another replica holding
// the lock makes it a no-op.
func (s *Store) ReconcileRecentReportCube(ctx context.Context) (int, error) {
	c, err := s.ReportCubeCoverage(ctx)
	if err != nil || !c.Initialized {
		return 0, err
	}
	if s.dialect == DialectPostgres {
		// Cheap skip when another replica is mid-roll: the repair would
		// only wait for it.
		var busy bool
		err := s.writeTx(ctx, func(s *Store) error {
			ok, err := s.cubeLock(ctx, false)
			busy = !ok
			return err
		})
		if err != nil || busy {
			return 0, err
		}
	}
	m, err := s.ReconcileReportCube(ctx, c.To.Add(-cubeReconcileSpan), c.To, true)
	return len(m), err
}

// retagCubeToken moves one API token's cube rows to a single team list, after
// ChangeTokenTeam rewrote that token's raw history. It rewrites the cube rows
// themselves rather than re-rolling from the raw log, so hours whose raw rows
// were already purged keep their totals. Runs in the caller's transaction.
func (s *Store) retagCubeToken(ctx context.Context, tokenID, teamIDs string) error {
	if tokenID == "" {
		return nil
	}
	if _, err := s.cubeLock(ctx, true); err != nil {
		return err
	}
	rows, err := s.query(ctx, `SELECT DISTINCT bucket FROM report_cube_hourly WHERE token_id = ? AND team_ids <> ? ORDER BY bucket`, tokenID, teamIDs)
	if err != nil {
		return fmt.Errorf("list token cube hours: %w", err)
	}
	var buckets []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			_ = rows.Close()
			return err
		}
		buckets = append(buckets, b)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	teamCol := -1
	for i, d := range cubeDims {
		if d.col == "team_ids" {
			teamCol = i
		}
	}
	sel := `SELECT bucket, ` + strings.Join(cubeDimCols(), ", ") + `, ` + strings.Join(cubeMeasureCols(), ", ") + ` FROM report_cube_hourly`
	const page = 168
	for start := 0; start < len(buckets); start += page {
		chunk := buckets[start:min(start+page, len(buckets))]
		args := append([]any{tokenID}, toArgs(chunk)...)
		where := ` WHERE token_id = ? AND bucket IN (` + placeholders(len(chunk)) + `)`
		rs, err := s.query(ctx, sel+where, args...)
		if err != nil {
			return fmt.Errorf("read token cube rows: %w", err)
		}
		cur, err := scanCubeRows(rs)
		if err != nil {
			return err
		}
		merged := map[string]*cubeRow{}
		var order []*cubeRow
		for _, r := range cur {
			r.dims[teamCol] = teamIDs
			k := r.bucket + "|" + r.key()
			if m, ok := merged[k]; ok {
				m.merge(r)
				continue
			}
			merged[k] = r
			order = append(order, r)
		}
		if err := s.exec(ctx, `DELETE FROM report_cube_hourly`+where, args...); err != nil {
			return fmt.Errorf("clear token cube rows: %w", err)
		}
		if err := s.insertCubeRows(ctx, order); err != nil {
			return err
		}
	}
	return nil
}
