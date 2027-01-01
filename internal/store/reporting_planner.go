package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Report query planner (P1-2).
//
// Plan. Each queried period [from, to) is split into
//
//	whole UTC hours inside the cube's coverage [From, To)  -> report_cube_hourly
//	the ragged head/tail, hours outside coverage, and      -> usage_event
//	(calendar reports only) hours that straddle a local
//	midnight in the report time zone
//
// The last rule keeps day/week/month exact in zones with a :30/:45 offset
// (Asia/Kolkata, Asia/Kathmandu, Australia/Adelaide, ...): such an hour holds
// requests of two local days, so it is read from the raw log, where each
// request keeps its instant. Whole-hour zones (DST included) never need it.
//
// Execution. Every question a report asks (the grouped rows, the totals, each
// section's grouping, the warnings, a quota window, a budget period) is one
// SQL GROUP BY per part: one over the cube's hour rows, one over the raw
// parts projected onto the cube's column names (cubeEventSQL, the roller's
// own projection), so both parts derive every value identically. Neither
// streams requests into Go; Go merges the partial aggregates:
//
//   - sums and counts add (cost as two int64 halves joined exactly);
//   - distinct users: user_id is added to the GROUP BY when a distinct-user
//     figure is needed, and Go unions the ids per group (bounded by users x
//     groups, never by requests);
//   - team and group lists are split in Go with reportDimension, like the raw
//     engine; group_mode=current maps user_id to today's memberships;
//   - calendar buckets: SQL labels each row with the start of its local day
//     (a nested CASE over the local midnights in the window, applied to the
//     cube's hour or the raw request's instant), and Go formats the label in
//     the report zone. Calendar filters are widened in SQL and rechecked on
//     the label in Go, as the raw engine rechecks each request;
//   - fact warnings keep first-occurrence order: the raw parts give
//     MIN(created_at || id) per warning; the cube gives the first instant
//     (first_at) and one indexed raw lookup at that instant restores the id.
//   - latency/TTFB percentiles come from the merged half-octave histograms
//     and are marked approximate with bounds that contain the exact
//     nearest-rank value (CubeHistogram.Percentile).
//
// Engine choice (reportPlanner.choose):
//   - precision "exact" -> raw engine (Validate limits it to 7-day periods;
//     the raw row cap applies to the whole period);
//   - no whole cube hour in any queried period (cube not initialized, short
//     window, history not backfilled yet) -> raw engine, exact;
//   - otherwise the planner. Its raw parts are capped at reportMaxRows per
//     period; the cube part has no row cap.
//
// Cardinality guard: hours in which a guarded column (endpoint, client app)
// was capped in the cube are read from the raw log when the report groups or
// filters by that column (rawHours in split, and a per-question check in
// query for groupings the definition does not list); see
// report_cube_guard.go.
//
// Retention: the cube outlives raw retention, so a planner report may count
// requests older than retention_before that the raw engine no longer sees.

// timeRange is a half-open interval [from, to).
type timeRange struct{ from, to time.Time }

func mergeRanges(in []timeRange) []timeRange {
	sort.Slice(in, func(i, j int) bool { return in[i].from.Before(in[j].from) })
	out := []timeRange{}
	for _, r := range in {
		if !r.to.After(r.from) {
			continue
		}
		if n := len(out); n > 0 && !r.from.After(out[n-1].to) {
			if r.to.After(out[n-1].to) {
				out[n-1].to = r.to
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// planPeriod is one queried interval split into cube hours and raw ranges.
type planPeriod struct {
	from, to  time.Time
	cube, raw []timeRange
	cubeHours int
}

func (p planPeriod) empty() bool { return !p.to.After(p.from) }

// reportPlanner holds what every query of one report needs.
type reportPlanner struct {
	s        *Store
	d        reporting.Definition
	scope    reporting.Scope
	loc      *time.Location
	cov      ReportCubeCoverage
	calendar bool
	cubePred reportPredicate // scope and filters over the cube
	recheck  []string
	members  map[string][]string // group_mode=current
	// book, when set, answers questions from chunk partials (the chunked
	// executor's merge); questions it lacks run as SQL.
	book *planBook
	// overflow holds the cube hours whose guarded column was capped, per
	// column (report_cube_guard.go); guarded lists the columns the
	// definition groups or filters by, and rawHours the hours split sends
	// to the raw log for them.
	overflow map[string]map[string]bool
	guarded  map[string]bool
	rawHours map[string]bool
}

// reportPlannerTrace, when set (tests), receives each planner query and its
// duration.
var reportPlannerTrace func(sql string, d time.Duration)

const (
	reportEnginePlanner = "planner"
	reportEngineRaw     = "raw"
)

func (s *Store) newReportPlanner(ctx context.Context, d reporting.Definition, scope reporting.Scope, loc *time.Location) (*reportPlanner, error) {
	return s.newReportPlannerWith(ctx, d, scope, loc, nil)
}

// newReportPlannerWith plans with a frozen cube coverage (nil reads it).
func (s *Store) newReportPlannerWith(ctx context.Context, d reporting.Definition, scope reporting.Scope, loc *time.Location, frozen *ReportCubeCoverage) (*reportPlanner, error) {
	var cov ReportCubeCoverage
	if frozen != nil {
		cov = *frozen
	} else {
		var err error
		if cov, err = s.ReportCubeCoverage(ctx); err != nil {
			return nil, err
		}
	}
	pl := &reportPlanner{s: s, d: d, scope: scope, loc: loc, cov: cov}
	pl.cubePred = s.reportScopePredicate(reportCubeCols, scope, d, loc)
	pl.recheck = pl.cubePred.recheck
	pl.calendar = len(pl.recheck) > 0 || reportHasCalendar(d.Dimensions)
	families := d.Sections
	if len(families) == 0 && d.Template != "" {
		families = []string{d.Template}
	}
	for _, f := range families {
		if f == "usage" || f == "forecast" {
			pl.calendar = true
		}
		// A family grouping by calendar buckets (usage, provider SLA
		// days) needs the local-midnight rule like a calendar dimension.
		for _, sp := range reportSectionGroupings[f] {
			if reportHasCalendar(sp[0]) {
				pl.calendar = true
			}
		}
	}
	if err := pl.loadMembers(ctx); err != nil {
		return nil, err
	}
	if cov.Initialized {
		// Read fresh even for a frozen coverage: a capped hour must never
		// be answered from its bucketed cube rows.
		var err error
		if pl.overflow, err = s.cubeOverflowHours(ctx, cov.From, cov.To); err != nil {
			return nil, err
		}
	}
	pl.guarded = reportGuardCols(d)
	pl.rawHours = map[string]bool{}
	for col := range pl.guarded {
		for h := range pl.overflow[col] {
			pl.rawHours[h] = true
		}
	}
	return pl, nil
}

func reportHasCalendar(dims []string) bool {
	for _, d := range dims {
		if d == "day" || d == "week" || d == "month" {
			return true
		}
	}
	return false
}

// cleanHour reports every instant of [h, h+1h) falls on one local day.
func (pl *reportPlanner) cleanHour(h time.Time) bool {
	a, b := h.In(pl.loc), h.Add(time.Hour-time.Nanosecond).In(pl.loc)
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

// split plans [from, to).
func (pl *reportPlanner) split(from, to time.Time) planPeriod {
	p := planPeriod{from: from.UTC(), to: to.UTC()}
	if p.empty() {
		return p
	}
	var cube, raw []timeRange
	cf, ct := ceilHour(p.from), floorHour(p.to)
	if pl.cov.Initialized {
		if cf.Before(pl.cov.From) {
			cf = pl.cov.From
		}
		if ct.After(pl.cov.To) {
			ct = pl.cov.To
		}
	}
	if !pl.cov.Initialized || !ct.After(cf) {
		p.raw = []timeRange{{p.from, p.to}}
		return p
	}
	raw = append(raw, timeRange{p.from, cf}, timeRange{ct, p.to})
	for h := cf; h.Before(ct); h = h.Add(time.Hour) {
		if (pl.calendar && !pl.cleanHour(h)) || pl.rawHours[FormatTime(h)] {
			raw = append(raw, timeRange{h, h.Add(time.Hour)})
			continue
		}
		cube = append(cube, timeRange{h, h.Add(time.Hour)})
		p.cubeHours++
	}
	p.cube, p.raw = mergeRanges(cube), mergeRanges(raw)
	return p
}

// choose picks the engine for the periods; fallback says why raw answers.
func (pl *reportPlanner) choose(periods ...planPeriod) (engine, fallback string) {
	if pl.d.Precision == reporting.PrecisionExact {
		return reportEngineRaw, "exact precision requested"
	}
	for _, p := range periods {
		if p.cubeHours > 0 {
			return reportEnginePlanner, ""
		}
	}
	switch {
	case !pl.cov.Initialized:
		return reportEngineRaw, "reporting cube not initialized"
	default:
		return reportEngineRaw, "no whole hour of the period is in the reporting cube yet"
	}
}

// --- SQL sources -------------------------------------------------------------

// rangesSQL renders "col is in one of the ranges" with inline timestamps
// (FormatTime output only: digits and fixed punctuation).
func rangesSQL(col string, ranges []timeRange) string {
	parts := make([]string, len(ranges))
	for i, r := range ranges {
		parts[i] = "(" + col + " >= '" + FormatTime(r.from) + "' AND " + col + " < '" + FormatTime(r.to) + "')"
	}
	if len(parts) == 0 {
		return "1=0"
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// rawSource projects the raw requests of ranges that match the report's
// scope and filters onto the cube's column and measure names, one row per
// request, aliased src.
func (pl *reportPlanner) rawSource(ranges []timeRange) (string, []any) {
	from, to := ranges[0].from, ranges[len(ranges)-1].to
	pred := pl.s.reportPredicate(from, to, pl.scope, pl.d, pl.loc)
	inner := pl.s.cubeEventSQL(pred.where + " AND " + rangesSQL("u.created_at", ranges))
	sel := []string{"bucket", "created_at", "event_id"}
	sel = append(sel, cubeDimCols()...)
	for _, m := range cubeSums {
		sel = append(sel, m.expr+" AS "+m.col)
	}
	for _, m := range cubeExtremes {
		sel = append(sel, "CASE WHEN "+m.src+" > 0 THEN "+m.src+" ELSE 0 END AS "+m.col)
	}
	sel = append(sel, "created_at AS first_at", "created_at AS last_at")
	args := append([]any{FormatTime(from), FormatTime(to)}, pred.args...)
	return "(SELECT " + strings.Join(sel, ", ") + " FROM (" + inner + ") e) src", args
}

// cubeSource is the cube's hour rows of ranges matching scope and filters.
func (pl *reportPlanner) cubeSource(ranges []timeRange) (from, where string, args []any) {
	return "report_cube_hourly src", pl.cubeRangesSQL(ranges) + " AND " + pl.cubePred.where, append([]any{}, pl.cubePred.args...)
}

// cubeRangesSQL selects the hour buckets of ranges: one indexable range
// over all of them, minus the few hours between them (the local-midnight
// hours of :30/:45 zones) as a hashed NOT IN list. Long gaps keep the OR
// form.
func (pl *reportPlanner) cubeRangesSQL(ranges []timeRange) string {
	if len(ranges) <= 1 {
		return rangesSQL("src.bucket", ranges)
	}
	gaps := []string{}
	for i := 1; i < len(ranges); i++ {
		for h := ranges[i-1].to; h.Before(ranges[i].from); h = h.Add(time.Hour) {
			if len(gaps) >= 2000 {
				return rangesSQL("src.bucket", ranges)
			}
			gaps = append(gaps, "'"+FormatTime(h)+"'")
		}
	}
	return rangesSQL("src.bucket", []timeRange{{ranges[0].from, ranges[len(ranges)-1].to}}) +
		" AND " + pl.s.bytewise("src.bucket") + " NOT IN (" + strings.Join(gaps, ", ") + ")"
}

// calendarSQL labels col with the start instant of its local day within
// [from, to): a nested CASE over the local midnights in the window.
func (pl *reportPlanner) calendarSQL(col string, from, to time.Time) string {
	starts := []time.Time{from}
	l := from.In(pl.loc)
	for next := time.Date(l.Year(), l.Month(), l.Day()+1, 0, 0, 0, 0, pl.loc); next.Before(to); {
		if next.After(starts[len(starts)-1]) {
			starts = append(starts, next.UTC())
		}
		n := next.In(pl.loc)
		next = time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, pl.loc)
	}
	// Fixed-width timestamps compare bytewise; the "C" collation skips
	// locale-aware comparison, which dominates the cost on PostgreSQL.
	c := pl.s.bytewise(col)
	var build func(lo, hi int) string
	build = func(lo, hi int) string {
		if lo == hi {
			return "'" + FormatTime(starts[lo]) + "'"
		}
		mid := (lo + hi + 1) / 2
		return "CASE WHEN " + c + " < '" + FormatTime(starts[mid]) + "' THEN " + build(lo, mid-1) + " ELSE " + build(mid, hi) + " END"
	}
	return build(0, len(starts)-1)
}

// bytewise makes a text expression compare bytewise on PostgreSQL (it
// already does on SQLite).
func (s *Store) bytewise(expr string) string {
	if s.dialect == DialectPostgres {
		return "(" + expr + `) COLLATE "C"`
	}
	return expr
}

// read runs one planner query. On PostgreSQL it runs in its own read-only
// transaction with settings for wide aggregates over few groups: the
// optimizer cannot know that (model, user) has thousands of combinations,
// not tens of thousands, and otherwise sorts the full-width cube rows on
// disk; a hash aggregate is several times faster. JIT compilation of ~100
// aggregate expressions costs more than it saves at this size. done must be
// called after the rows are read.
func (pl *reportPlanner) read(ctx context.Context, q string, args ...any) (*sql.Rows, func(), error) {
	return pl.s.reportRead(ctx, q, args...)
}

// reportRead is reportPlanner.read for any reporting aggregate read.
func (s *Store) reportRead(ctx context.Context, q string, args ...any) (*sql.Rows, func(), error) {
	return s.reportReadWith(ctx, reportPlannerLimits, q, args...)
}

// --- partial aggregates ------------------------------------------------------

// planAgg is a mergeable aggregate over requests.
type planAgg struct {
	n, errors, success, complete, in, out, cached        int64
	quota, security, fallback, estimated, latN, ttfbN    int64
	costHi, costLo                                       int64
	priced, knownFree, unpriced, disabled, statusUnknown int64
	groupsUnknown, classUnknown, incomplete              int64
	latMin, latMax, ttfbMin, ttfbMax                     int64
	lat, ttfb                                            [cubeHistBuckets]int64
	runs, runHi, runLo, runIn, runOut                    int64
	first, last                                          string
	users                                                map[string]bool
}

func (a *planAgg) merge(o *planAgg) {
	if o.latN > 0 {
		if a.latN == 0 || o.latMin < a.latMin {
			a.latMin = o.latMin
		}
		if a.latN == 0 || o.latMax > a.latMax {
			a.latMax = o.latMax
		}
	}
	if o.ttfbN > 0 {
		if a.ttfbN == 0 || o.ttfbMin < a.ttfbMin {
			a.ttfbMin = o.ttfbMin
		}
		if a.ttfbN == 0 || o.ttfbMax > a.ttfbMax {
			a.ttfbMax = o.ttfbMax
		}
	}
	a.n += o.n
	a.errors += o.errors
	a.success += o.success
	a.complete += o.complete
	a.in += o.in
	a.out += o.out
	a.cached += o.cached
	a.quota += o.quota
	a.security += o.security
	a.fallback += o.fallback
	a.estimated += o.estimated
	a.latN += o.latN
	a.ttfbN += o.ttfbN
	a.costHi += o.costHi
	a.costLo += o.costLo
	a.priced += o.priced
	a.knownFree += o.knownFree
	a.unpriced += o.unpriced
	a.disabled += o.disabled
	a.statusUnknown += o.statusUnknown
	a.groupsUnknown += o.groupsUnknown
	a.classUnknown += o.classUnknown
	a.incomplete += o.incomplete
	a.runs += o.runs
	a.runHi += o.runHi
	a.runLo += o.runLo
	a.runIn += o.runIn
	a.runOut += o.runOut
	for i := range a.lat {
		a.lat[i] += o.lat[i]
		a.ttfb[i] += o.ttfb[i]
	}
	if o.first != "" && (a.first == "" || o.first < a.first) {
		a.first = o.first
	}
	if o.last > a.last {
		a.last = o.last
	}
	if o.users != nil {
		if a.users == nil {
			a.users = map[string]bool{}
		}
		for u := range o.users {
			a.users[u] = true
		}
	}
}

// nano is the exact recorded cost; ok is false when it overflows int64.
func (a *planAgg) nano() (*big.Int, bool) {
	n := new(big.Int).Mul(big.NewInt(a.costHi), big.NewInt(1000000000))
	n.Add(n, big.NewInt(a.costLo))
	return n, n.IsInt64()
}

func (a *planAgg) costsKnown() bool { return a.n-a.priced-a.knownFree == 0 }

func (a *planAgg) histogram(lat bool) CubeHistogram {
	if lat {
		return CubeHistogram{Count: a.latN, Min: a.latMin, Max: a.latMax, Buckets: a.lat}
	}
	return CubeHistogram{Count: a.ttfbN, Min: a.ttfbMin, Max: a.ttfbMax, Buckets: a.ttfb}
}

// metrics renders values exactly as reportMetrics does, with percentiles
// estimated from the histograms and marked in approx.
func (a *planAgg) metrics(metrics []string) (map[string]*float64, map[string]reporting.Approx) {
	vals := map[string]*float64{}
	var approx map[string]reporting.Approx
	pct := func(m string, lat bool, p float64) *float64 {
		est, ok := a.histogram(lat).Percentile(p)
		if !ok {
			return nil
		}
		if approx == nil {
			approx = map[string]reporting.Approx{}
		}
		approx[m] = reporting.Approx{Low: est.Low, High: est.High}
		return reportNumber(est.Value)
	}
	for _, m := range metrics {
		var v *float64
		switch m {
		case "requests":
			v = reportNumber(float64(a.n))
		case "tokens_in":
			v = reportNumber(float64(a.in))
		case "tokens_out":
			v = reportNumber(float64(a.out))
		case "tokens_cached":
			v = reportNumber(float64(a.cached))
		case "cost_usd":
			if n, ok := a.nano(); ok {
				v = reportNumber(float64(n.Int64()) / 1e9)
			}
		case "errors":
			v = reportNumber(float64(a.errors))
		case "success_rate":
			v = reportRatio(float64(a.success), float64(a.complete))
		case "cache_hit_rate":
			v = reportRatio(float64(a.cached), float64(a.in))
		case "active_users":
			v = reportNumber(float64(len(a.users)))
		case "latency_p50_ms":
			v = pct(m, true, .5)
		case "latency_p95_ms":
			v = pct(m, true, .95)
		case "ttfb_p95_ms":
			v = pct(m, false, .95)
		case "quota_denials":
			v = reportNumber(float64(a.quota))
		case "security_blocks":
			v = reportNumber(float64(a.security))
		case "fallbacks":
			v = reportNumber(float64(a.fallback))
		case "estimated_requests":
			v = reportNumber(float64(a.estimated))
		case "unpriced_requests":
			v = reportNumber(float64(a.unpriced))
		case "classifier_runs":
			v = reportNumber(float64(a.runs))
		case "classifier_cost_usd":
			v = reportNumber(float64(a.runHi*1000000000+a.runLo) / 1e9)
		case reportRunTokensIn:
			v = reportNumber(float64(a.runIn))
		case reportRunTokensOut:
			v = reportNumber(float64(a.runOut))
		}
		vals[m] = v
	}
	return vals, approx
}

func reportWantsUsers(metrics []string) bool {
	for _, m := range metrics {
		if m == "active_users" {
			return true
		}
	}
	return false
}

// planNeed selects the measures a query aggregates: every aggregate costs
// a transition per cube row, so unneeded positions are constant zeros.
type planNeed uint32

const (
	needTokens  planNeed = 1 << iota // tokens in/out/cached
	needCost                         // recorded cost
	needStatus                       // errors, success, complete
	needFlags                        // quota, security, fallback, estimated
	needQuality                      // cost statuses, unknown groups/class, status 0, first/last
	needLat                          // latency count/min/max and histogram
	needTTFB                         // TTFB count/min/max and histogram
	needAll     = needTokens | needCost | needStatus | needFlags | needQuality
)

// planNeeds maps report metrics to measures (requests is always counted).
func planNeeds(metrics []string) planNeed {
	var n planNeed
	for _, m := range metrics {
		switch m {
		case "tokens_in", "tokens_out", "tokens_cached", "cache_hit_rate", reportRunTokensIn, reportRunTokensOut:
			n |= needTokens
		case "cost_usd", "classifier_cost_usd":
			n |= needCost
		case "errors", "success_rate":
			n |= needStatus
		case "quota_denials", "security_blocks", "fallbacks", "estimated_requests":
			n |= needFlags
		case "unpriced_requests":
			n |= needQuality
		case "latency_p50_ms", "latency_p95_ms":
			n |= needLat
		case "ttfb_p95_ms":
			n |= needTTFB
		}
	}
	return n
}

// planMeasureSQL aggregates source rows (cube names, alias src) into
// planAgg's scan order.
func (s *Store) planMeasureSQL(need planNeed) string {
	sum := func(expr string) string { return "CAST(COALESCE(SUM(" + expr + "), 0) AS BIGINT)" }
	// A classifier run counts for tokens and cost only (reportMetrics).
	run := runSQL("src.client_app")
	req := func(col string) string { return sum("CASE WHEN " + run + " THEN 0 ELSE src." + col + " END") }
	runs := func(expr string) string { return sum("CASE WHEN " + run + " THEN " + expr + " ELSE 0 END") }
	when := func(cond string) string {
		return sum("CASE WHEN " + cond + " AND NOT (" + run + ") THEN src.request_count ELSE 0 END")
	}
	parts := []string{req("request_count")}
	opt := func(on bool, exprs ...string) {
		for _, e := range exprs {
			if on {
				parts = append(parts, e)
			} else {
				parts = append(parts, "0")
			}
		}
	}
	opt(need&needStatus != 0, req("error_count"), req("success_count"), req("complete_count"))
	opt(need&needTokens != 0, sum("src.tokens_in"), sum("src.tokens_out"), sum("src.tokens_cached"))
	opt(need&needFlags != 0, req("quota_denials"), req("security_blocks"), req("fallbacks"), req("estimated_requests"))
	opt(need&needLat != 0, req("lat_count"))
	opt(need&needTTFB != 0, req("ttfb_count"))
	opt(need&needCost != 0, sum("src.cost_nanousd / 1000000000"), sum("src.cost_nanousd % 1000000000"))
	for _, st := range []string{"priced", "known_free", "unpriced", "disabled", "unknown"} {
		opt(need&needQuality != 0, when("src.cost_status = '"+st+"'"))
	}
	opt(need&needQuality != 0, when("src.groups_known = 0"), when("src.classification_known = 0"), when("src.http_status = 0"))
	for _, m := range cubeExtremes {
		on := need&needLat != 0
		if strings.HasPrefix(m.col, "ttfb") {
			on = need&needTTFB != 0
		}
		opt(on, "CAST(COALESCE("+m.fn+"(CASE WHEN src."+m.count+" > 0 AND NOT ("+run+") THEN src."+m.col+" END), 0) AS BIGINT)")
	}
	parts = append(parts, runs("src.request_count"))
	opt(need&needCost != 0, runs("src.cost_nanousd / 1000000000"), runs("src.cost_nanousd % 1000000000"))
	opt(need&needTokens != 0, runs("src.tokens_in"), runs("src.tokens_out"))
	if need&needQuality != 0 {
		parts = append(parts, "COALESCE(MIN(CASE WHEN src.first_at <> '' THEN "+s.bytewise("src.first_at")+" END), '')", "COALESCE(MAX("+s.bytewise("src.last_at")+"), '')")
	} else {
		parts = append(parts, "''", "''")
	}
	parts = append(parts, "COUNT(*)")
	if need&(needLat|needTTFB) != 0 {
		for i := 0; i < cubeHistBuckets; i++ {
			opt(need&needLat != 0, req(fmt.Sprintf("lat_h%02d", i)))
		}
		for i := 0; i < cubeHistBuckets; i++ {
			opt(need&needTTFB != 0, req(fmt.Sprintf("ttfb_h%02d", i)))
		}
	}
	return strings.Join(parts, ", ")
}

func (a *planAgg) scanTargets(rows *int64, need planNeed) []any {
	t := []any{&a.n, &a.errors, &a.success, &a.complete, &a.in, &a.out, &a.cached,
		&a.quota, &a.security, &a.fallback, &a.estimated, &a.latN, &a.ttfbN, &a.costHi, &a.costLo,
		&a.priced, &a.knownFree, &a.unpriced, &a.disabled, &a.statusUnknown,
		&a.groupsUnknown, &a.classUnknown, &a.incomplete,
		&a.latMin, &a.latMax, &a.ttfbMin, &a.ttfbMax,
		&a.runs, &a.runHi, &a.runLo, &a.runIn, &a.runOut, &a.first, &a.last, rows}
	if need&(needLat|needTTFB) != 0 {
		for i := range a.lat {
			t = append(t, &a.lat[i])
		}
		for i := range a.ttfb {
			t = append(t, &a.ttfb[i])
		}
	}
	return t
}

// planQuery is one GROUP BY question over a period.
type planQuery struct {
	p     planPeriod
	cols  []string // cube columns to group by
	time  bool     // group by local-day label
	users bool     // group by user_id
	need  planNeed
	// usersOnly lists the distinct groups (with user_id) without
	// aggregating measures: distinct users per group without carrying
	// ~50 aggregate states for every (group, user) pair.
	usersOnly bool
	// warn adds the first-occurrence key of each fact warning.
	warn bool
	// extra narrows both parts on src columns (quota/budget subjects).
	extra     string
	extraArgs []any
}

// planPartial is one GROUP BY row of one part.
type planPartial struct {
	vals []string
	day  string
	user string
	agg  planAgg
	cube bool
	warn planWarnKeys
}

// planStats counts what a query read.
type planStats struct{ cubeRows, rawRows int64 }

var planNumericCols = map[string]bool{"http_status": true, "groups_known": true, "classification_known": true}

func (pl *reportPlanner) query(ctx context.Context, q planQuery) ([]planPartial, planStats, error) {
	var out []planPartial
	var st planStats
	if q.p.empty() {
		return out, st, nil
	}
	if pl.book != nil {
		if rows, bst, ok := pl.book.answer(q); ok {
			return rows, bst, nil
		}
	}
	q.p = pl.guardPeriod(q.p, q.cols)
	run := func(cube bool) error {
		var from, where string
		var args []any
		var ranges []timeRange
		ranges = q.p.raw
		if cube {
			ranges = q.p.cube
		}
		if len(ranges) == 0 {
			return nil
		}
		if cube {
			from, where, args = pl.cubeSource(ranges)
		} else {
			from, args = pl.rawSource(ranges)
			where = "1=1"
		}
		if q.extra != "" {
			where += " AND " + q.extra
			args = append(args, q.extraArgs...)
		}
		if q.usersOnly {
			where += " AND NOT (" + runSQL("src.client_app") + ")"
		}
		groups := []string{}
		for _, c := range q.cols {
			if planNumericCols[c] {
				groups = append(groups, "CAST(src."+c+" AS TEXT)")
			} else {
				groups = append(groups, "src."+c)
			}
		}
		if q.time {
			col := "src.created_at"
			if cube {
				col = "src.bucket"
			}
			groups = append(groups, pl.calendarSQL(col, q.p.from, q.p.to))
		}
		if q.users {
			groups = append(groups, "src.user_id")
		}
		sqlText := "SELECT "
		if len(groups) > 0 {
			sqlText += strings.Join(groups, ", ") + ", "
		}
		switch {
		case q.usersOnly:
			sqlText += "COUNT(*) FROM " + from + " WHERE " + where
		case q.warn:
			mins, join := pl.warningSQL(pl.warningKey(cube))
			sqlText += pl.s.planMeasureSQL(q.need) + ", " + mins + " FROM " + from + join + " WHERE " + where
		default:
			sqlText += pl.s.planMeasureSQL(q.need) + " FROM " + from + " WHERE " + where
		}
		if len(groups) > 0 {
			ord := make([]string, len(groups))
			for i := range groups {
				ord[i] = strconv.Itoa(i + 1)
			}
			sqlText += " GROUP BY " + strings.Join(ord, ", ")
		}
		began := time.Now()
		rows, done, err := pl.read(ctx, sqlText, args...)
		if err != nil {
			return fmt.Errorf("report planner query: %w", err)
		}
		defer done()
		if reportPlannerTrace != nil {
			defer func() { reportPlannerTrace(sqlText, time.Since(began)) }()
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			pt := planPartial{vals: make([]string, len(q.cols))}
			var n int64
			t := []any{}
			for i := range pt.vals {
				t = append(t, &pt.vals[i])
			}
			if q.time {
				t = append(t, &pt.day)
			}
			if q.users {
				t = append(t, &pt.user)
			}
			if q.usersOnly {
				t = append(t, &n)
			} else {
				t = append(t, pt.agg.scanTargets(&n, q.need)...)
			}
			if q.warn && !q.usersOnly {
				for i := range pt.warn {
					t = append(t, &pt.warn[i])
				}
			}
			pt.cube = cube
			if err := rows.Scan(t...); err != nil {
				return err
			}
			if q.usersOnly {
				pt.agg.n = n
			}
			if n == 0 {
				continue
			}
			if cube {
				st.cubeRows += n
			} else {
				st.rawRows += n
			}
			if pl.d.GroupMode == "current" {
				pt.agg.groupsUnknown = 0
			}
			out = append(out, pt)
		}
		return rows.Err()
	}
	if err := run(true); err != nil {
		return nil, st, err
	}
	if err := run(false); err != nil {
		return nil, st, err
	}
	return out, st, nil
}

// guardPeriod moves to the raw part the cube hours of p in which a column
// of cols was capped and that split did not already send to the raw log
// (a grouping the definition does not list).
func (pl *reportPlanner) guardPeriod(p planPeriod, cols []string) planPeriod {
	var hours map[string]bool
	for _, c := range cols {
		if pl.guarded[c] || len(pl.overflow[c]) == 0 {
			continue
		}
		if hours == nil {
			hours = map[string]bool{}
		}
		for h := range pl.overflow[c] {
			hours[h] = true
		}
	}
	if len(hours) == 0 {
		return p
	}
	return p.moveHoursToRaw(hours)
}

// --- dimensions --------------------------------------------------------------

// planDimCols lists the cube columns a report dimension reads.
func (pl *reportPlanner) planDimCols(dim string) []string {
	switch dim {
	case "user":
		return []string{"user_id"}
	case "team":
		return []string{"team_ids"}
	case "group":
		if pl.d.GroupMode == "current" {
			return []string{"user_id"}
		}
		return []string{"group_ids", "groups_known"}
	case "model":
		return []string{"model_id", "model_name"}
	case "upstream":
		return []string{"upstream_id"}
	case "requested_model":
		return []string{"requested_model_name"}
	case "modality", "model_family", "provider", "hosting", "project", "cost_center", "client_app", "billing_source":
		return []string{dim}
	case "service_token":
		return []string{"service_token_id"}
	case "status":
		return []string{"http_status"}
	case "error":
		return []string{"error_code"}
	case reportHandledDim:
		return []string{"http_status", "error_code"}
	case "endpoint":
		return []string{"endpoint_path"}
	}
	return nil
}

// planFact rebuilds the fields reportDimension reads from a partial row.
type planFact struct {
	f       *reportFact
	billing string
}

func (pl *reportPlanner) fact(cols []string, pt *planPartial) planFact {
	e := &UsageEvent{}
	f := &reportFact{e: e}
	out := planFact{f: f}
	var groupIDs, groupsKnown string
	for i, c := range cols {
		v := pt.vals[i]
		switch c {
		case "user_id":
			e.UserID = v
		case "team_ids":
			e.TeamIDs = v
		case "group_ids":
			groupIDs = v
		case "groups_known":
			groupsKnown = v
		case "model_id":
			e.ModelID = v
		case "model_name":
			e.ModelName = v
		case "upstream_id":
			e.UpstreamID = v
		case "requested_model_name":
			e.RequestedModelName = v
		case "modality":
			e.Modality = v
		case "model_family":
			f.family = v
		case "provider":
			f.provider = v
		case "hosting":
			f.hosting = v
		case "project":
			f.project = v
		case "cost_center":
			f.center = v
		case "client_app":
			e.ClientApp = v
		case "billing_source":
			out.billing = v
		case "service_token_id":
			e.ServiceTokenID = v
		case "http_status":
			e.HTTPStatus, _ = strconv.Atoi(v)
		case "error_code":
			e.ErrorCode = v
		case "endpoint_path":
			e.EndpointPath = v
		}
	}
	if pt.user != "" && e.UserID == "" {
		e.UserID = pt.user
	}
	if pt.day != "" {
		e.CreatedAt = ParseTime(pt.day)
	}
	if pl.d.GroupMode == "current" {
		f.groups, f.groupsKnown = pl.members[e.UserID], true
	} else if groupsKnown != "" {
		f.groupsKnown = groupsKnown != "0"
		if err := json.Unmarshal([]byte(groupIDs), &f.groups); err != nil {
			f.groupsKnown, f.groups = false, nil
		}
		if !f.groupsKnown {
			f.groups = nil
		}
	}
	return out
}

func (pl *reportPlanner) dimension(pf planFact, dim string) []string {
	if dim == "billing_source" {
		if pf.billing == "" {
			return []string{reportUnknown}
		}
		return []string{pf.billing}
	}
	return reportDimension(pf.f, dim, pl.loc)
}

// keep applies the calendar filters SQL could only widen.
func (pl *reportPlanner) keep(pf planFact) bool {
	for _, dim := range pl.recheck {
		if !reportIntersects(pl.dimension(pf, dim), pl.d.Filters[dim]) {
			return false
		}
	}
	return true
}

// --- planSource ----------------------------------------------------------------

// planSource answers one period's questions through the planner. Results
// of prefetch (concurrent on PostgreSQL) are memoized and handed out once.
type planSource struct {
	pl      *reportPlanner
	p       planPeriod
	mu      sync.Mutex // guards tot, totNeed, stats, memo, warn
	tot     *planAgg
	totNeed planNeed
	stats   planStats
	memo    map[string]planRows
	warn    *planWarnResult
	// first-occurrence warning keys of the cube and raw parts (all)
	cubeKeys, rawKeys planWarnKeys
}

type planRows struct {
	buckets []*planBucket
	err     error
}

type planWarnResult struct {
	w   []string
	err error
}

func (pl *reportPlanner) source(p planPeriod) *planSource {
	return &planSource{pl: pl, p: p, memo: map[string]planRows{}}
}

// all aggregates the whole period, with the user set; cached. The first
// call also fetches what the definition's metrics need.
func (ps *planSource) all(ctx context.Context, need planNeed) (*planAgg, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.tot != nil && ps.totNeed&need == need {
		return ps.tot, nil
	}
	q := ps.pl.allQuery(ps.p)
	need |= q.need | ps.totNeed
	q.need = need
	parts, st, err := ps.pl.query(ctx, q)
	if err != nil {
		return nil, err
	}
	var cubeKeys, rawKeys planWarnKeys
	q.users, q.usersOnly = true, true
	users, _, err := ps.pl.query(ctx, q)
	if err != nil {
		return nil, err
	}
	tot := &planAgg{users: map[string]bool{}}
	for i := range parts {
		pt := &parts[i]
		if q.time && !ps.pl.keep(ps.pl.fact(nil, pt)) {
			continue
		}
		tot.merge(&pt.agg)
		if pt.cube {
			cubeKeys.min(pt.warn)
		} else {
			rawKeys.min(pt.warn)
		}
	}
	for i := range users {
		pt := &users[i]
		if pt.user != "" && (!q.time || ps.pl.keep(ps.pl.fact(nil, pt))) {
			tot.users[pt.user] = true
		}
	}
	ps.tot, ps.totNeed, ps.stats = tot, need, st
	ps.cubeKeys, ps.rawKeys = cubeKeys, rawKeys
	return tot, nil
}

func (ps *planSource) count(ctx context.Context) (int64, error) {
	t, err := ps.all(ctx, 0)
	if err != nil {
		return 0, err
	}
	return t.n, nil
}

func (ps *planSource) totals(ctx context.Context, metrics []string) (map[string]*float64, map[string]reporting.Approx, error) {
	t, err := ps.all(ctx, planNeeds(metrics))
	if err != nil {
		return nil, nil, err
	}
	v, a := t.metrics(metrics)
	return v, a, nil
}

func (ps *planSource) users(ctx context.Context) (map[string]bool, error) {
	t, err := ps.all(ctx, 0)
	if err != nil {
		return nil, err
	}
	return t.users, nil
}

func (ps *planSource) quality(ctx context.Context) (reportQualityCounts, error) {
	t, err := ps.all(ctx, 0)
	if err != nil {
		return reportQualityCounts{}, err
	}
	q := reportQualityCounts{
		groupsUnknown: float64(t.groupsUnknown), classUnknown: float64(t.classUnknown), incomplete: float64(t.incomplete),
		priced: float64(t.priced), knownFree: float64(t.knownFree), unpriced: float64(t.unpriced), disabled: float64(t.disabled),
		costUnknown:       float64(t.n - t.priced - t.knownFree - t.unpriced - t.disabled),
		costStatusUnknown: float64(t.statusUnknown),
	}
	if t.first != "" {
		q.earliest = ParseTime(t.first)
	}
	return q, nil
}

func planRowsKey(dims, metrics []string) string {
	return strings.Join(dims, ",") + "|" + strings.Join(metrics, ",")
}

// reportSectionGroupings lists the (dimensions, metrics) groupings each
// section family asks for (reportAnalysis), so the planner can fetch them
// concurrently. A grouping missing here is simply fetched on demand.
var reportSectionGroupings = map[string][][2][]string{
	"executive": {{nil, {"requests", "cost_usd", "active_users", "errors", "success_rate"}}, {{"user"}, {"requests", "cost_usd"}}, {{"model"}, {"requests", "cost_usd"}}},
	"usage":     {{{"day"}, {"requests", "tokens_in", "tokens_out", "cost_usd", "active_users"}}},
	"adoption":  {{{"user"}, {"requests", "tokens_in", "tokens_out"}}},
	"portfolio": {{{"modality"}, {"requests", "cost_usd", "tokens_in", "tokens_out"}}, {{"model_family"}, {"requests", "cost_usd", "tokens_in", "tokens_out"}},
		{{"provider"}, {"requests", "cost_usd", "tokens_in", "tokens_out"}}, {{"hosting"}, {"requests", "cost_usd", "tokens_in", "tokens_out"}}, {{"model"}, {"requests", "cost_usd", "tokens_in", "tokens_out"}}},
	"quotas":       {{{"team"}, {"requests", "quota_denials"}}},
	"reliability":  {{{"upstream"}, {"requests", "errors", "success_rate", "latency_p50_ms", "latency_p95_ms", "ttfb_p95_ms", "fallbacks"}}, {{"error"}, {"requests", "errors"}}},
	"efficiency":   {{{"model"}, {"requests", "tokens_in", "tokens_out", "tokens_cached", "cache_hit_rate", "cost_usd", "errors", "fallbacks"}}},
	"integrations": {{{"client_app"}, {"requests", "errors", "latency_p95_ms", "cost_usd"}}, {{"service_token"}, {"requests", "errors", "latency_p95_ms", "cost_usd"}}, {{"endpoint"}, {"requests", "errors", "latency_p95_ms", "cost_usd"}}},
	"governance":   {{{"user"}, {"requests", "quota_denials", "security_blocks", "errors", "fallbacks"}}},
	"provider_sla": reportSLAGroupings,
}

// prefetch runs the questions a report will ask concurrently (PostgreSQL
// only; SQLite has one writer and gains nothing) and memoizes the answers.
func (ps *planSource) prefetch(ctx context.Context, main bool) []func() {
	jobs := []func(){
		func() {
			// Totals, users and warning keys share one scan.
			w, err := ps.computeWarnings(ctx)
			ps.mu.Lock()
			ps.warn = &planWarnResult{w, err}
			ps.mu.Unlock()
		},
	}
	specs := reportGroupingSpecs(ps.pl.d)
	if !main {
		// The baseline period answers the grouped questions too when
		// its groups are compared row by row.
		if !reportCompareGrouped(ps.pl.d) {
			return jobs
		}
		specs = reportCompareSpecs(ps.pl.d)
	}
	for _, sp := range specs {
		dims, metrics := sp[0], sp[1]
		key := planRowsKey(dims, metrics)
		jobs = append(jobs, func() {
			buckets, err := ps.computeBuckets(ctx, dims, metrics)
			ps.mu.Lock()
			ps.memo[key] = planRows{buckets, err}
			ps.mu.Unlock()
		})
	}
	return jobs
}

// reportGroupingSpecs lists, once each, the (dimensions, metrics) groupings
// a report asks for: its own, then each section family's.
func reportGroupingSpecs(d reporting.Definition) [][2][]string {
	specs := [][2][]string{{d.Dimensions, d.Metrics}}
	families := d.Sections
	if len(families) == 0 && d.Template != "" {
		families = []string{d.Template}
	}
	for _, f := range families {
		specs = append(specs, reportSectionGroupings[f]...)
		specs = append(specs, reportFinanceGroupings(d, f)...)
	}
	out := [][2][]string{}
	seen := map[string]bool{}
	for _, sp := range specs {
		key := planRowsKey(sp[0], sp[1])
		if !seen[key] {
			seen[key] = true
			out = append(out, sp)
		}
	}
	return out
}

// reportRunJobs runs jobs with at most limit at a time.
func reportRunJobs(jobs []func(), limit int) {
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(j func()) {
			defer wg.Done()
			defer func() { <-sem }()
			j()
		}(j)
	}
	wg.Wait()
}

type planBucket struct {
	dims map[string]string
	agg  planAgg
}

func (ps *planSource) rows(ctx context.Context, dims, metrics []string) ([]reporting.Row, error) {
	buckets, err := ps.bucketsFor(ctx, dims, metrics)
	if err != nil {
		return nil, err
	}
	return planRenderRows(buckets, metrics), nil
}

// bucketsFor returns the memoized (prefetched) buckets or computes them.
func (ps *planSource) bucketsFor(ctx context.Context, dims, metrics []string) ([]*planBucket, error) {
	key := planRowsKey(dims, metrics)
	ps.mu.Lock()
	m, ok := ps.memo[key]
	delete(ps.memo, key) // callers decorate rows in place: hand out once
	ps.mu.Unlock()
	if ok {
		return m.buckets, m.err
	}
	return ps.computeBuckets(ctx, dims, metrics)
}

// planRenderRows renders buckets (in key order) as rows.
func planRenderRows(buckets []*planBucket, metrics []string) []reporting.Row {
	out := []reporting.Row{}
	for _, b := range buckets {
		vals, approx := b.agg.metrics(metrics)
		out = append(out, reporting.Row{Dimensions: b.dims, Values: vals, Approx: approx})
	}
	return out
}

// rowsQuery is the question computeBuckets asks for a grouping (its
// users-only twin sets users and usersOnly). The chunked executor asks the
// same questions per chunk (chunkQuestions), so a merged answer book feeds
// computeBuckets, and with it top_n's Other row, unchanged.
func (pl *reportPlanner) rowsQuery(p planPeriod, dims, metrics []string) planQuery {
	q := planQuery{p: p, need: planNeeds(metrics)}
	seen := map[string]bool{}
	for _, dim := range dims {
		for _, c := range pl.planDimCols(dim) {
			if !seen[c] {
				seen[c] = true
				q.cols = append(q.cols, c)
			}
		}
	}
	q.time = reportHasCalendar(dims) || len(pl.recheck) > 0
	return q
}

// allQuery is the question planSource.all asks first (its users-only twin
// sets users and usersOnly).
func (pl *reportPlanner) allQuery(p planPeriod) planQuery {
	return planQuery{p: p, time: len(pl.recheck) > 0, need: needAll | planNeeds(pl.d.Metrics), warn: true}
}

func (ps *planSource) computeBuckets(ctx context.Context, dims, metrics []string) ([]*planBucket, error) {
	pl := ps.pl
	wantUsers := reportWantsUsers(metrics)
	q := pl.rowsQuery(ps.p, dims, metrics)
	parts, _, err := pl.query(ctx, q)
	if err != nil {
		return nil, err
	}
	measured := len(parts)
	if wantUsers {
		uq := q
		uq.users, uq.usersOnly = true, true
		users, _, err := pl.query(ctx, uq)
		if err != nil {
			return nil, err
		}
		parts = append(parts, users...)
	}
	buckets := map[string]*planBucket{}
	expanded := 0
	for i := range parts {
		pt := &parts[i]
		userRow := i >= measured
		pf := pl.fact(q.cols, pt)
		if !pl.keep(pf) {
			continue
		}
		combinations := [][]string{{}}
		for _, dim := range dims {
			next := [][]string{}
			for _, prefix := range combinations {
				for _, v := range pl.dimension(pf, dim) {
					next = append(next, append(append([]string{}, prefix...), v))
					if userRow {
						continue
					}
					expanded++
					if expanded > reportMaxRows*10 {
						return nil, reportTooLarge("report grouping expands beyond resource limit; select fewer dimensions or shorter period")
					}
				}
			}
			combinations = next
		}
		for _, values := range combinations {
			keyBytes, _ := json.Marshal(values)
			key := string(keyBytes)
			b := buckets[key]
			if b == nil {
				if len(buckets) >= reportMaxRows {
					return nil, reportTooLarge("too many report groups; narrow period or dimensions")
				}
				b = &planBucket{dims: map[string]string{}}
				for i, dim := range dims {
					b.dims[dim] = values[i]
				}
				if wantUsers {
					b.agg.users = map[string]bool{}
				}
				buckets[key] = b
			}
			if !userRow {
				b.agg.merge(&pt.agg)
			} else if pt.user != "" {
				b.agg.users[pt.user] = true
			}
		}
	}
	keys := make([]string, 0, len(buckets))
	runsMatter := reportRunsMatter(metrics)
	for k, b := range buckets {
		if b.agg.n > 0 || runsMatter {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]*planBucket, 0, len(keys))
	for _, k := range keys {
		out = append(out, buckets[k])
	}
	return out, nil
}

// --- warnings ------------------------------------------------------------------

// warningKeySQL renders, per fact warning, MIN of key over flagged rows.
func (pl *reportPlanner) warningSQL(key string) (string, string) {
	pg := pl.s.dialect == DialectPostgres
	contains := func(hay, needle string) string {
		if pg {
			return "strpos(" + hay + ", '" + needle + "') > 0"
		}
		return "instr(" + hay + ", '" + needle + "') > 0"
	}
	join := ""
	overlap := "(src.groups_known <> 0 AND " + contains("src.group_ids", reportJSONStringSep) + ")"
	groupsUnknown := "src.groups_known = 0"
	if pl.d.GroupMode == "current" {
		join = " LEFT JOIN (SELECT user_id FROM group_member GROUP BY user_id HAVING COUNT(*) > 1) gm2 ON gm2.user_id = src.user_id"
		overlap = "gm2.user_id IS NOT NULL"
		groupsUnknown = "1=0"
	}
	overlap = "(" + overlap + " OR " + contains("src.team_ids", ",") + ")"
	flags := []string{overlap, groupsUnknown, "src.classification_known = 0", "src.cost_status NOT IN ('priced', 'known_free')", "src.http_status = 0"}
	parts := make([]string, len(flags))
	for i, f := range flags {
		parts[i] = "COALESCE(MIN(CASE WHEN " + f + " THEN " + key + " END), '')"
	}
	return strings.Join(parts, ", "), join
}

// warningKey is the first-occurrence key: the cube's first instant, or the
// raw request's created_at || id.
func (pl *reportPlanner) warningKey(cube bool) string {
	if cube {
		return pl.s.bytewise("src.first_at")
	}
	return pl.s.bytewise("src.created_at || src.event_id")
}

type planWarnKeys [len(reportFactWarningTexts)]string

func (k *planWarnKeys) min(o planWarnKeys) {
	for i := range k {
		if o[i] != "" && (k[i] == "" || o[i] < k[i]) {
			k[i] = o[i]
		}
	}
}

// warningParts reads per-part first-occurrence keys, rechecking calendar
// filters per local day. Cube keys are instants (first_at); raw keys are
// created_at || id.
func (pl *reportPlanner) warningParts(ctx context.Context, p planPeriod, cube bool) (planWarnKeys, error) {
	var keys planWarnKeys
	var from, where string
	var args []any
	ranges := p.raw
	if cube {
		ranges = p.cube
	}
	if len(ranges) == 0 {
		return keys, nil
	}
	if cube {
		from, where, args = pl.cubeSource(ranges)
	} else {
		from, args = pl.rawSource(ranges)
		where = "1=1"
	}
	mins, join := pl.warningSQL(pl.warningKey(cube))
	q := "SELECT "
	recheck := len(pl.recheck) > 0
	if recheck {
		col := "src.created_at"
		if cube {
			col = "src.bucket"
		}
		q += pl.calendarSQL(col, p.from, p.to) + ", "
	}
	q += mins + " FROM " + from + join + " WHERE " + where
	if recheck {
		q += " GROUP BY 1"
	}
	began := time.Now()
	rows, done, err := pl.read(ctx, q, args...)
	if err != nil {
		return keys, fmt.Errorf("report planner warnings: %w", err)
	}
	defer done()
	if reportPlannerTrace != nil {
		defer func() { reportPlannerTrace(q, time.Since(began)) }()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var day string
		var k planWarnKeys
		t := []any{}
		if recheck {
			t = append(t, &day)
		}
		for i := range k {
			t = append(t, &k[i])
		}
		if err := rows.Scan(t...); err != nil {
			return keys, err
		}
		if recheck && !pl.keep(pl.fact(nil, &planPartial{day: day})) {
			continue
		}
		keys.min(k)
	}
	return keys, rows.Err()
}

func (ps *planSource) warnings(ctx context.Context) ([]string, error) {
	ps.mu.Lock()
	w := ps.warn
	ps.warn = nil
	ps.mu.Unlock()
	if w != nil {
		return w.w, w.err
	}
	return ps.computeWarnings(ctx)
}

func (ps *planSource) computeWarnings(ctx context.Context) ([]string, error) {
	pl := ps.pl
	if _, err := ps.all(ctx, 0); err != nil {
		return nil, err
	}
	ps.mu.Lock()
	keys, cube := ps.rawKeys, ps.cubeKeys
	ps.mu.Unlock()
	var err error
	// A cube key is the first flagged instant; the raw log at that instant
	// gives the request id that orders ties. Purged raw rows keep the
	// instant alone.
	resolved := map[string]planWarnKeys{}
	for i, k := range cube {
		if k == "" {
			continue
		}
		at, ok := resolved[k]
		if !ok {
			t := ParseTime(k)
			sub := planPeriod{from: t, to: t.Add(time.Nanosecond), raw: []timeRange{{t, t.Add(time.Nanosecond)}}}
			if at, err = pl.warningParts(ctx, sub, false); err != nil {
				return nil, err
			}
			resolved[k] = at
		}
		if at[i] != "" {
			cube[i] = at[i]
		}
	}
	keys.min(cube)
	return reportOrderedWarnings(keys), nil
}

// --- windows -------------------------------------------------------------------

func (ps *planSource) window(ctx context.Context, from, to time.Time, kind, id, modelID string) (reportWindow, error) {
	pl := ps.pl
	if from.Before(ps.p.from) {
		from = ps.p.from
	}
	if to.After(ps.p.to) {
		to = ps.p.to
	}
	agg := &planAgg{}
	extra, args := []string{}, []any{}
	switch kind {
	case "organization", "all":
	case "user":
		extra, args = append(extra, "src.user_id = ?"), append(args, id)
	case "service_token":
		extra, args = append(extra, "src.service_token_id = ?"), append(args, id)
	case "team":
		c, a := pl.s.reportTeamAnyCol("src.team_ids", []string{id})
		extra, args = append(extra, c), append(args, a...)
	case "group":
		switch {
		case id == "":
			extra = append(extra, "1=0")
		case pl.d.GroupMode == "current":
			extra, args = append(extra, "EXISTS (SELECT 1 FROM group_member gm WHERE gm.user_id = src.user_id AND gm.group_id = ?)"), append(args, id)
		default:
			quoted, _ := json.Marshal(id)
			extra, args = append(extra, "(src.groups_known <> 0 AND "+pl.s.sqlContains("src.group_ids")+")"), append(args, string(quoted))
		}
	default:
		extra = append(extra, "1=0")
	}
	if modelID != "" {
		extra, args = append(extra, "src.model_id = ?"), append(args, modelID)
	}
	if to.After(from) {
		// Windows are never calendar-grouped: plan them without the
		// local-midnight rule.
		wp := *pl
		wp.calendar = false
		q := planQuery{p: wp.split(from, to), extra: strings.Join(append(extra, "1=1"), " AND "), extraArgs: args, need: needAll | needLat}
		parts, _, err := pl.query(ctx, q)
		if err != nil {
			return reportWindow{}, err
		}
		for i := range parts {
			agg.merge(&parts[i].agg)
		}
	}
	return reportWindow{
		n:          agg.n,
		costsKnown: agg.costsKnown(),
		metrics: func(m []string) map[string]*float64 {
			v, _ := agg.metrics(m)
			return v
		},
		approx: func(m []string) map[string]reporting.Approx {
			_, a := agg.metrics(m)
			return a
		},
		remaining: func(amount int64) *float64 {
			n, _ := agg.nano()
			r := new(big.Int).Sub(big.NewInt(amount), n)
			if !r.IsInt64() {
				return nil
			}
			return reportNumber(float64(r.Int64()) / 1e9)
		},
	}, nil
}

// --- raw cap and estimates -----------------------------------------------------

// rawRows counts the raw requests in p's raw ranges, stopping at limit+1.
func (pl *reportPlanner) rawRows(ctx context.Context, p planPeriod, limit int64) (int64, error) {
	if p.empty() || len(p.raw) == 0 {
		return 0, nil
	}
	from, to := p.raw[0].from, p.raw[len(p.raw)-1].to
	pred := pl.s.reportPredicate(from, to, pl.scope, pl.d, pl.loc)
	var n int64
	err := pl.s.reportScanRow(ctx, `SELECT COUNT(*) FROM (SELECT 1`+reportFactFrom+` WHERE `+pred.where+` AND `+rangesSQL("u.created_at", p.raw)+` LIMIT ?) x`,
		append(pred.args, limit+1), &n)
	if err != nil {
		return 0, fmt.Errorf("count raw report rows: %w", err)
	}
	return n, nil
}

// reportTooLargeError keeps the engine's message (the run lifecycle and
// the equivalence tests read it) and is errors.Is ErrReportTooLarge.
type reportTooLargeError struct{ msg string }

func (e *reportTooLargeError) Error() string { return e.msg }
func (e *reportTooLargeError) Unwrap() error { return ErrReportTooLarge }

func reportTooLarge(msg string) error { return &reportTooLargeError{msg: msg} }

func reportRowCapError() error {
	return reportTooLarge(fmt.Sprintf("report exceeds %d source rows; select a shorter period or narrower user scope", reportMaxRows))
}

// ReportRawEstimate is how many raw requests a report would read row by
// row (raw engine) or aggregate from the raw log (planner edges and tail),
// per period. Cube hours are not counted: they are not subject to the raw
// row cap. Counts stop at Limit+1.
type ReportRawEstimate struct {
	Engine      string `json:"engine"`
	CurrentRaw  int64  `json:"current_raw"`
	PreviousRaw *int64 `json:"previous_raw,omitempty"`
	CubeHours   int    `json:"cube_hours"`
	Limit       int64  `json:"limit"`
}

// EstimateRawRows plans the report as QueryReport would at now and counts
// the raw requests of the raw portions (the whole period for the raw
// engine). scope must come from ResolveReportScope.
func (s *Store) EstimateRawRows(ctx context.Context, d reporting.Definition, scope reporting.Scope, now time.Time) (ReportRawEstimate, error) {
	est := ReportRawEstimate{Limit: int64(reportMaxRows)}
	rs := s.reader()
	start, end, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		return est, err
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return est, err
	}
	pl, err := rs.newReportPlanner(ctx, d, scope, loc)
	if err != nil {
		return est, err
	}
	cur, prev := pl.periods(start, end, now)
	est.Engine, _ = pl.choose(cur, prev)
	if est.Engine == reportEngineRaw {
		// The raw engine reads the whole period.
		cur.raw, cur.cube = []timeRange{{cur.from, cur.to}}, nil
		prev.raw, prev.cube = []timeRange{{prev.from, prev.to}}, nil
	}
	est.CubeHours = cur.cubeHours + prev.cubeHours
	if est.CurrentRaw, err = pl.rawRows(ctx, cur, est.Limit); err != nil {
		return est, err
	}
	if d.Compare {
		n, err := pl.rawRows(ctx, prev, est.Limit)
		if err != nil {
			return est, err
		}
		est.PreviousRaw = &n
	}
	return est, nil
}

// periods plans the current and (with compare) previous period at now.
func (pl *reportPlanner) periods(start, end, now time.Time) (cur, prev planPeriod) {
	queryEnd := end
	if queryEnd.After(now) {
		queryEnd = now
	}
	cur = pl.split(start, queryEnd)
	if pl.d.Compare {
		ps, pe := reportPrevious(pl.d, start, end)
		if pe.After(now) {
			pe = now
		}
		prev = pl.split(ps, pe)
	}
	return cur, prev
}

// loadMembers reads today's group memberships (group_mode=current).
func (pl *reportPlanner) loadMembers(ctx context.Context) error {
	if pl.d.GroupMode != "current" || pl.members != nil {
		return nil
	}
	pl.members = map[string][]string{}
	rows, err := pl.s.query(ctx, `SELECT user_id,group_id FROM group_member ORDER BY user_id,group_id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var u, g string
		if err := rows.Scan(&u, &g); err != nil {
			return err
		}
		pl.members[u] = append(pl.members[u], g)
	}
	return rows.Err()
}

// planPeriodInfo renders a period's source breakdown for Result.Plan.
func planPeriodInfo(name string, p planPeriod, st planStats, last string) reporting.PlanPeriod {
	out := reporting.PlanPeriod{Period: name, Start: p.from, End: p.to, CubeHours: p.cubeHours, CubeRows: st.cubeRows, RawRanges: len(p.raw), RawRows: st.rawRows}
	if last != "" {
		t := ParseTime(last)
		out.LatestEventAt = &t
	}
	return out
}
