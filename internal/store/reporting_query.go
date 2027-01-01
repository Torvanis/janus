package store

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/torvanis/janus/internal/reporting"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// reportPlannerParallel bounds the planner's concurrent queries per report
// (PostgreSQL).
const reportPlannerParallel = 4

// reportMaxRows caps the rows a report may read. It is a variable only so a
// test can lower it.
var reportMaxRows = 250000

const reportUnknown = "(unknown)"

type reportFact struct {
	e                                                      *UsageEvent
	groups                                                 []string
	groupsKnown, classificationKnown                       bool
	family, provider, hosting, project, center, costStatus string
}
type reportAccumulator struct {
	facts []*reportFact
	dims  map[string]string
}

// QueryReport consumes a server-resolved scope, never Definition.Scope as authority.
// ResolveReportScope must be called for every run and download.
//
// The query planner (reporting_planner.go) answers from the hourly cube for
// whole hours plus the raw log for the rest; the raw engine (every matching
// request loaded) answers exact-precision reports and periods the cube does
// not cover yet. Result.Plan records which ran and why.
func (s *Store) QueryReport(ctx context.Context, d reporting.Definition, scope reporting.Scope) (*reporting.Result, error) {
	return s.queryReportAt(ctx, d, scope, reportRunOpts{now: time.Now().UTC()})
}

// reportRunOpts fixes what QueryReport otherwise reads at call time, so the
// chunked executor (reporting_chunked.go) can answer a run exactly as one
// QueryReport call at plan time would.
type reportRunOpts struct {
	// now is the data cutoff clock (QueryReport: the call time).
	now time.Time
	// generatedAt stamps Result.GeneratedAt; zero uses now.
	generatedAt time.Time
	// cov freezes the cube coverage; nil reads it.
	cov *ReportCubeCoverage
	// book answers planner questions from chunk partials; nil runs SQL.
	book *planBook
	// rawCapChecked skips the raw row cap (the plan already checked it).
	rawCapChecked bool
}

func (s *Store) queryReportAt(ctx context.Context, d reporting.Definition, scope reporting.Scope, opt reportRunOpts) (*reporting.Result, error) {
	if err := reporting.Validate(d); err != nil {
		return nil, err
	}
	if !scope.Admin && scope.UserID == "" && len(scope.TeamIDs) == 0 {
		return nil, fmt.Errorf("report scope denied")
	}
	// Report reads use the read-only pool on SQLite so a long scan never
	// holds the writer connection (read_pool.go).
	s = s.reader()
	now := opt.now
	start, end, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		return nil, err
	}
	queryEnd := end
	if queryEnd.After(now) {
		queryEnd = now
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, err
	}
	pl, err := s.newReportPlannerWith(ctx, d, scope, loc, opt.cov)
	if err != nil {
		return nil, err
	}
	pl.book = opt.book
	curPlan, prevPlan := pl.periods(start, end, now)
	engine, fallback := pl.choose(curPlan, prevPlan)
	plan := &reporting.QueryPlan{Engine: engine, Precision: reporting.PrecisionExact, Fallback: fallback, Periods: []reporting.PlanPeriod{}}
	if pl.cov.Initialized {
		wm := pl.cov.To
		plan.CubeWatermark = &wm
	}
	var src reportSource
	var prevSrc *planSource
	var facts []*reportFact
	if engine == reportEngineRaw {
		if facts, err = s.reportFacts(ctx, start, queryEnd, scope, d); err != nil {
			return nil, err
		}
		src = reportFactSource{facts: facts, loc: loc}
	} else {
		plan.Precision = reporting.PrecisionApproximate
		// The raw row cap bounds the raw parts only; cube hours are
		// already aggregated.
		for _, p := range []planPeriod{curPlan, prevPlan} {
			if opt.rawCapChecked {
				break
			}
			n, err := pl.rawRows(ctx, p, int64(reportMaxRows))
			if err != nil {
				return nil, err
			}
			if n > int64(reportMaxRows) {
				return nil, reportRowCapError()
			}
		}
		cur := pl.source(curPlan)
		src = cur
		if d.Compare {
			prevSrc = pl.source(prevPlan)
		}
		if s.dialect == DialectPostgres {
			jobs := cur.prefetch(ctx, true)
			if prevSrc != nil {
				jobs = append(jobs, prevSrc.prefetch(ctx, false)...)
			}
			reportRunJobs(jobs, reportPlannerParallel)
		}
	}
	sourceRows, err := src.count(ctx)
	if err != nil {
		return nil, err
	}
	generated := opt.generatedAt
	if generated.IsZero() {
		generated = now
	}
	r := &reporting.Result{Version: 1, Definition: d, Start: start, End: end, GeneratedAt: generated, DataCutoff: now, SourceRows: sourceRows, Warnings: []string{}, Sections: []reporting.Section{}}
	if end.After(now) {
		reportWarn(r, "Requested period is provisional: event timestamps are limited to data_cutoff; later-arriving records may change totals.")
	}
	r.Columns = reportColumns(d.Dimensions, d.Metrics)
	if r.Totals, r.TotalsApprox, err = src.totals(ctx, d.Metrics); err != nil {
		return nil, err
	}
	r.Rows, r.RowsTopN, err = reportGroupRows(ctx, src, d, reporting.MainTable, d.Dimensions, d.Metrics)
	if err != nil {
		return nil, err
	}
	if note := r.RowsTopN.Note(); note != "" {
		reportWarn(r, note)
	}
	warnings, err := src.warnings(ctx)
	if err != nil {
		return nil, err
	}
	for _, warning := range warnings {
		reportWarn(r, warning)
	}
	if d.GroupMode == "current" {
		reportWarn(r, "Groups represent a current-member cohort, not historical membership.")
	}
	retained, err := s.reportRetention(ctx)
	if err != nil {
		return nil, err
	}
	if start.Before(retained) {
		reportWarn(r, "Requested period precedes retention_before "+retained.Format(time.RFC3339)+"; retained records cannot establish complete coverage.")
	}
	var cmp *reportRowComparer
	if d.Compare {
		// Reliability describes interval coverage, not whether recorded spend
		// represents fully priced usage. Pricing confidence is warned separately.
		reliable := !start.Before(retained)
		r.ComparisonReliable = &reliable
		if !reliable {
			reportComparisonWarn(r, "Current period precedes retention_before; comparison coverage is incomplete.")
		}
		if end.After(now) {
			reliable = false
			reportComparisonWarn(r, "Current period is provisional; comparison coverage is incomplete at data_cutoff.")
		}
		ps, pe := reportPrevious(d, start, end)
		r.Comparison = &reporting.Comparison{CompareTo: reportCompareTo(d), Start: ps, End: pe, HighlightPercent: d.CompareHighlightPercent}
		if ps.Before(retained) {
			reliable = false
			reportComparisonWarn(r, "Previous period precedes retention_before "+retained.Format(time.RFC3339)+"; retained records cannot establish complete comparison coverage.")
		}
		if pe.After(now) {
			reliable = false
			reportComparisonWarn(r, "Previous period is provisional; event timestamps are limited to data_cutoff.")
			pe = now
		}
		// Every compared metric gets a previous value, including executive
		// headline metrics that are not among the definition's columns.
		compared := reportComparedMetrics(d)
		var totals map[string]*float64
		var warnings []string
		var base reportSource
		if engine == reportEngineRaw {
			var ok bool
			if !reportCompareGrouped(d) {
				totals, warnings, ok, err = s.reportPreviousTotals(ctx, ps, pe, scope, d, compared)
				if err != nil {
					return nil, err
				}
			}
			if !ok {
				// Calendar-bucket filters and per-row comparison need the
				// rows; they are already narrowed in SQL to the filters
				// (and counted by the pre-flight estimate).
				previous, err := s.reportFacts(ctx, ps, pe, scope, d)
				if err != nil {
					return nil, err
				}
				totals, warnings = reportMetrics(previous, compared), reportFactWarnings(previous)
				base = reportFactSource{facts: previous, loc: loc}
			}
		} else {
			if totals, r.PreviousTotalsApprox, err = prevSrc.totals(ctx, compared); err != nil {
				return nil, err
			}
			if warnings, err = prevSrc.warnings(ctx); err != nil {
				return nil, err
			}
			base = prevSrc
		}
		r.PreviousTotals = totals
		for _, warning := range warnings {
			reportComparisonWarn(r, "Previous period: "+warning)
		}
		if base != nil && reportCompareGrouped(d) {
			cmp = &reportRowComparer{base: base, shift: newReportBaselineShift(d, start, ps, loc), changes: *r.ComparisonReliable}
			if len(d.Dimensions) > 0 {
				unmatched, err := cmp.apply(ctx, d.Dimensions, d.Metrics, r.Rows)
				if err != nil {
					return nil, err
				}
				r.Columns = reporting.CompareColumns(r.Columns)
				if unmatched {
					reportWarn(r, reporting.CompareUnmatchedNote)
				}
			}
		}
	}
	if err := s.reportAnalysis(ctx, r, src, scope, cmp); err != nil {
		return nil, err
	}
	if err := s.reportLabels(ctx, r); err != nil {
		return nil, err
	}
	// Calculated columns read the finished values, after every engine's
	// merge, so raw, planner and chunked runs agree.
	reporting.ApplyCalculated(r)
	// Data as of: every request created before queryEnd is included (the
	// raw tail is read up to it; the cube serves only settled hours).
	asOf := queryEnd
	r.DataAsOf = &asOf
	if ps, ok := src.(*planSource); ok {
		plan.Periods = append(plan.Periods, planPeriodInfo("current", curPlan, ps.stats, ps.tot.last))
		if prevSrc != nil {
			plan.Periods = append(plan.Periods, planPeriodInfo("previous", prevPlan, prevSrc.stats, prevSrc.tot.last))
		}
	} else {
		cur := reporting.PlanPeriod{Period: "current", Start: start, End: queryEnd, RawRanges: 1, RawRows: int64(len(facts))}
		var last time.Time
		for _, f := range facts {
			if f.e.CreatedAt.After(last) {
				last = f.e.CreatedAt
			}
		}
		if !last.IsZero() {
			cur.LatestEventAt = &last
		}
		plan.Periods = append(plan.Periods, cur)
	}
	r.Plan = plan
	if scope.HideCosts {
		redacted := reporting.RedactCosts(*r)
		return &redacted, nil
	}
	return r, nil
}

// reportCompareTo is the definition's comparison baseline name.
func reportCompareTo(d reporting.Definition) string {
	if d.CompareTo == "" {
		return reporting.CompareToPrevious
	}
	return d.CompareTo
}

// reportFactSelect lists the only columns the report engine reads: the
// dimensions, measures and warning flags in reportDimension, reportMetrics,
// reportFactWarnings and reportAnalysis. Request metadata no report uses
// (client IP, forwarded-for, user agent, referer, security violations,
// throughput, routing detail) is never read.
const reportFactSelect = `u.id,u.created_at,u.user_id,u.service_token_id,u.team_ids,u.upstream_id,u.model_id,u.model_name,` +
	`u.requested_model_name,u.endpoint_path,u.modality,u.tokens_in,u.tokens_out,u.tokens_cached,u.token_accounting_method,` +
	`u.cost_nanousd,u.http_status,u.latency_ms,u.ttfb_ms,u.client_app,u.error_code,u.quota_violated,u.fallback_reason,` +
	`u.secgw_action,u.subscription_id,` +
	`COALESCE(f.group_ids,'[]'),COALESCE(f.groups_known,0),COALESCE(f.classification_known,0),COALESCE(f.model_family,''),` +
	`COALESCE(f.provider,''),COALESCE(f.hosting,''),COALESCE(f.project,''),COALESCE(f.cost_center,''),COALESCE(f.cost_status,'unknown')`

const reportFactFrom = ` FROM usage_event u LEFT JOIN reporting_usage_snapshot f ON f.usage_id=u.id`

func scanReportFact(scan func(...any) error) (*reportFact, error) {
	e := &UsageEvent{}
	f := &reportFact{e: e}
	var created, groups string
	var violated, g, c int
	if err := scan(&e.ID, &created, &e.UserID, &e.ServiceTokenID, &e.TeamIDs, &e.UpstreamID, &e.ModelID, &e.ModelName,
		&e.RequestedModelName, &e.EndpointPath, &e.Modality, &e.TokensIn, &e.TokensOut, &e.TokensCached, &e.AccountingMode,
		&e.CostNano, &e.HTTPStatus, &e.LatencyMs, &e.TTFBMs, &e.ClientApp, &e.ErrorCode, &violated, &e.FallbackReason,
		&e.SecgwAction, &e.SubscriptionID,
		&groups, &g, &c, &f.family, &f.provider, &f.hosting, &f.project, &f.center, &f.costStatus); err != nil {
		return nil, err
	}
	e.CreatedAt = ParseTime(created)
	e.QuotaViolated = violated == 1
	f.groupsKnown = g != 0
	f.classificationKnown = c != 0
	if err := json.Unmarshal([]byte(groups), &f.groups); err != nil {
		f.groupsKnown = false
		f.groups = nil
	}
	if !f.groupsKnown {
		f.groups = nil
	}
	return f, nil
}

func (s *Store) reportFacts(ctx context.Context, start, end time.Time, scope reporting.Scope, d reporting.Definition) ([]*reportFact, error) {
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, err
	}
	p := s.reportPredicate(start, end, scope, d, loc)
	rows, done, err := s.reportReadWith(ctx, reportReadLimits, `SELECT `+reportFactSelect+reportFactFrom+` WHERE `+p.where, p.args...)
	if err != nil {
		return nil, fmt.Errorf("read report facts (reporting migration required): %w", err)
	}
	defer done()
	out := []*reportFact{}
	for rows.Next() {
		// Every filter except calendar buckets is in the WHERE clause, so
		// the cap counts only rows that can be in the report.
		if len(out) >= reportMaxRows {
			rows.Close()
			return nil, fmt.Errorf("report exceeds %d source rows; select a shorter period or narrower user scope", reportMaxRows)
		}
		f, err := scanReportFact(rows.Scan)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, f)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if d.GroupMode == "current" {
		memberships := map[string][]string{}
		rows, err := s.query(ctx, `SELECT user_id,group_id FROM group_member ORDER BY user_id,group_id`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var u, g string
			if err := rows.Scan(&u, &g); err != nil {
				rows.Close()
				return nil, err
			}
			memberships[u] = append(memberships[u], g)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, f := range out {
			f.groups = memberships[f.e.UserID]
			f.groupsKnown = true
		}
	}
	if len(p.recheck) == 0 {
		return out, nil
	}
	// Calendar-bucket filters are only narrowed in SQL (a widened instant
	// range); the exact bucket depends on the report time zone's rules, so
	// it is decided here with the same function that groups rows.
	filtered := out[:0]
	for _, f := range out {
		ok := true
		for _, dim := range p.recheck {
			if !reportIntersects(reportDimension(f, dim, loc), d.Filters[dim]) {
				ok = false
				break
			}
		}
		if ok {
			filtered = append(filtered, f)
		}
	}
	return filtered, nil
}
func reportIDs(v string) []string { return reportUnique(strings.Split(v, ",")) }
func reportUnique(v []string) []string {
	m := map[string]bool{}
	out := []string{}
	for _, x := range v {
		x = strings.TrimSpace(x)
		if x != "" && !m[x] {
			m[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// reportBillingSource is who paid for a request: the organization, or the
// caller's own fixed-price vendor plan (my/<provider>/<model>), which Janus
// records at $0 but still counts.
func reportBillingSource(subscriptionID, model string) string {
	if subscriptionID == "" {
		return "organization"
	}
	parts := strings.SplitN(model, "/", 3)
	if len(parts) == 3 && parts[0] == "my" && parts[1] != "" {
		return "plan:" + parts[1]
	}
	return "plan"
}

func reportDimension(f *reportFact, dim string, loc *time.Location) []string {
	e := f.e
	v := ""
	switch dim {
	case "user":
		v = e.UserID
	case "team":
		if ids := reportIDs(e.TeamIDs); len(ids) > 0 {
			return ids
		}
	case "group":
		if !f.groupsKnown {
			return []string{reportUnknown}
		}
		if ids := reportUnique(f.groups); len(ids) > 0 {
			return ids
		}
		return []string{"(none)"}
	case "model":
		v = e.ModelID
		if v == "" {
			v = e.ModelName
		}
	case "upstream":
		v = e.UpstreamID
	case "requested_model":
		v = e.RequestedModelName
	case "modality":
		v = e.Modality
	case "model_family":
		v = f.family
	case "provider":
		v = f.provider
	case "hosting":
		v = f.hosting
	case "project":
		v = f.project
	case "cost_center":
		v = f.center
	case "client_app":
		v = e.ClientApp
	case "billing_source":
		v = reportBillingSource(e.SubscriptionID, e.ModelName)
	case "service_token":
		v = e.ServiceTokenID
	case "status":
		v = strconv.Itoa(e.HTTPStatus)
	case "error":
		v = e.ErrorCode
	case reportHandledDim:
		v = reportHandledNo
		if reportProviderHandled(e.HTTPStatus, e.ErrorCode) {
			v = reportHandledYes
		}
	case "endpoint":
		v = e.EndpointPath
	case "day", "week", "month":
		t := e.CreatedAt.In(loc)
		if dim == "week" {
			t = t.AddDate(0, 0, -((int(t.Weekday()) + 6) % 7))
		}
		if dim == "month" {
			v = t.Format("2006-01")
		} else {
			v = t.Format("2006-01-02")
		}
	}
	if v == "" {
		v = reportUnknown
	}
	return []string{v}
}
func reportAggregate(facts []*reportFact, dims, metrics []string, loc *time.Location) ([]reporting.Row, error) {
	buckets, err := reportBuckets(reportFactsFor(facts, metrics), dims, loc)
	if err != nil {
		return nil, err
	}
	out := []reporting.Row{}
	for _, a := range buckets {
		out = append(out, reporting.Row{Dimensions: a.dims, Values: reportMetrics(a.facts, metrics)})
	}
	return out, nil
}

// reportBuckets groups facts by dims, in key order.
func reportBuckets(facts []*reportFact, dims []string, loc *time.Location) ([]*reportAccumulator, error) {
	buckets := map[string]*reportAccumulator{}
	expanded := 0
	for _, f := range facts {
		combinations := [][]string{{}}
		for _, dim := range dims {
			next := [][]string{}
			for _, prefix := range combinations {
				for _, v := range reportDimension(f, dim, loc) {
					row := append(append([]string{}, prefix...), v)
					next = append(next, row)
					expanded++
					if expanded > reportMaxRows*10 {
						return nil, fmt.Errorf("report grouping expands beyond resource limit; select fewer dimensions or shorter period")
					}
				}
			}
			combinations = next
		}
		for _, values := range combinations {
			keyBytes, _ := json.Marshal(values)
			key := string(keyBytes)
			a := buckets[key]
			if a == nil {
				if len(buckets) >= reportMaxRows {
					return nil, fmt.Errorf("too many report groups; narrow period or dimensions")
				}
				a = &reportAccumulator{dims: map[string]string{}}
				for i, dim := range dims {
					a.dims[dim] = values[i]
				}
				buckets[key] = a
			}
			a.facts = append(a.facts, f)
		}
	}
	keys := []string{}
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*reportAccumulator, 0, len(keys))
	for _, k := range keys {
		out = append(out, buckets[k])
	}
	return out, nil
}
func reportMetrics(facts []*reportFact, metrics []string) map[string]*float64 {
	vals := map[string]*float64{}
	var nano, in, out, cached int64
	var errors, complete, success, quota, security, fallback, estimated, unpriced int
	known := true
	var requests, runs int
	var runNano, runIn, runOut int64
	users := map[string]bool{}
	lat, ttfb := []float64{}, []float64{}
	for _, f := range facts {
		e := f.e
		if (e.CostNano > 0 && nano > math.MaxInt64-e.CostNano) || (e.CostNano < 0 && nano < math.MinInt64-e.CostNano) {
			known = false
		} else {
			nano += e.CostNano
		}
		in += e.TokensIn
		out += e.TokensOut
		cached += e.TokensCached
		if IsInternalClientApp(e.ClientApp) {
			// A classifier run: its tokens and cost count, but it is not a
			// request, so it says nothing about success or speed.
			runs++
			runNano += e.CostNano
			runIn += e.TokensIn
			runOut += e.TokensOut
			continue
		}
		requests++
		if IsErrorStatus(e.HTTPStatus) {
			errors++
		}
		// A stopped request neither succeeded nor failed: it is left out
		// of the success rate.
		if e.HTTPStatus > 0 && e.HTTPStatus != HTTPStatusStopped {
			complete++
			if e.HTTPStatus < 400 {
				success++
			}
		}
		if e.UserID != "" {
			users[e.UserID] = true
		}
		if e.LatencyMs > 0 {
			lat = append(lat, float64(e.LatencyMs))
		}
		if e.TTFBMs > 0 {
			ttfb = append(ttfb, float64(e.TTFBMs))
		}
		if e.QuotaViolated {
			quota++
		}
		if e.SecgwAction == "block" || e.SecgwAction == "blocked" || e.SecgwAction == "stream_cut" {
			security++
		}
		if e.FallbackReason != "" {
			fallback++
		}
		if e.AccountingMode == "byte_count_fallback" || strings.Contains(e.AccountingMode, "estimat") {
			estimated++
		}
		if f.costStatus == "unpriced" {
			unpriced++
		}
	}
	for _, m := range metrics {
		var v *float64
		switch m {
		case "requests":
			v = reportNumber(float64(requests))
		case "tokens_in":
			v = reportNumber(float64(in))
		case "tokens_out":
			v = reportNumber(float64(out))
		case "tokens_cached":
			v = reportNumber(float64(cached))
		case "cost_usd":
			if known {
				v = reportNumber(float64(nano) / 1e9)
			}
		case "errors":
			v = reportNumber(float64(errors))
		case "success_rate":
			v = reportRatio(float64(success), float64(complete))
		case "cache_hit_rate":
			v = reportRatio(float64(cached), float64(in))
		case "active_users":
			v = reportNumber(float64(len(users)))
		case "latency_p50_ms":
			v = reportPercentile(lat, .5)
		case "latency_p95_ms":
			v = reportPercentile(lat, .95)
		case "ttfb_p95_ms":
			v = reportPercentile(ttfb, .95)
		case "quota_denials":
			v = reportNumber(float64(quota))
		case "security_blocks":
			v = reportNumber(float64(security))
		case "fallbacks":
			v = reportNumber(float64(fallback))
		case "estimated_requests":
			v = reportNumber(float64(estimated))
		case "unpriced_requests":
			v = reportNumber(float64(unpriced))
		case "classifier_runs":
			v = reportNumber(float64(runs))
		case "classifier_cost_usd":
			v = reportNumber(float64(runNano) / 1e9)
		case reportRunTokensIn:
			v = reportNumber(float64(runIn))
		case reportRunTokensOut:
			v = reportNumber(float64(runOut))
		}
		vals[m] = v
	}
	return vals
}
func reportNumber(v float64) *float64 { return &v }
func reportRatio(n, d float64) *float64 {
	if d <= 0 {
		return nil
	}
	return reportNumber(n / d)
}

// Nearest-rank percentiles of observed positive timings, never averages of percentiles.
func reportPercentile(v []float64, p float64) *float64 {
	if len(v) == 0 {
		return nil
	}
	sort.Float64s(v)
	return reportNumber(v[int(math.Ceil(p*float64(len(v))))-1])
}
func reportColumns(dims, metrics []string) []reporting.Column {
	out := []reporting.Column{}
	for _, d := range dims {
		out = append(out, reporting.Column{Key: d, Label: strings.ReplaceAll(d, "_", " ")})
	}
	catalog := reporting.GetCatalog()
	for _, m := range metrics {
		for _, c := range catalog.Metrics {
			if c.ID == m {
				out = append(out, reporting.Column{Key: m, Label: reportMetricLabel(m, c.Label), Unit: c.Unit})
			}
		}
	}
	return out
}
func reportMetricLabel(key, fallback string) string {
	if key == "cost_usd" {
		return "Recorded cost (USD)"
	}
	return fallback
}
func reportCostsKnown(facts []*reportFact) bool {
	for _, f := range facts {
		if !IsInternalClientApp(f.e.ClientApp) && f.costStatus != "priced" && f.costStatus != "known_free" {
			return false
		}
	}
	return true
}

func reportComparisonWarn(r *reporting.Result, w string) {
	for _, existing := range r.ComparisonWarnings {
		if existing == w {
			return
		}
	}
	r.ComparisonWarnings = append(r.ComparisonWarnings, w)
	reportWarn(r, w)
}

func reportWarn(r *reporting.Result, w string) {
	for _, v := range r.Warnings {
		if v == w {
			return
		}
	}
	r.Warnings = append(r.Warnings, w)
}

// ResolveReportScope checks live authorization; saved definitions convey no grant.
func (s *Store) ResolveReportScope(ctx context.Context, userID string, d reporting.Definition) (reporting.Scope, error) {
	deny := fmt.Errorf("report scope denied")
	u, err := s.UserByID(ctx, userID)
	if err != nil {
		return reporting.Scope{}, err
	}
	if !u.IsActive {
		return reporting.Scope{}, deny
	}
	switch d.Scope {
	case "self":
		return reporting.Scope{UserID: u.ID}, nil
	case "organization":
		if u.IsAdmin() {
			return reporting.Scope{Admin: true}, nil
		}
	case "team":
		team, err := s.TeamByID(ctx, d.TeamID)
		if err != nil {
			return reporting.Scope{}, err
		}
		if !team.ArchivedAt.IsZero() {
			return reporting.Scope{}, deny
		}
		if u.IsAdmin() {
			return reporting.Scope{Admin: true, TeamIDs: []string{team.ID}}, nil
		}
		role, err := s.TeamRole(ctx, team.ID, u.ID)
		if err != nil {
			return reporting.Scope{}, deny
		}
		if role == "leader" {
			return reporting.Scope{TeamIDs: []string{team.ID}}, nil
		}
	}
	return reporting.Scope{}, deny
}

// Labels decorate stable keys; neither joins nor missing current entities remove facts.
func (s *Store) reportLabels(ctx context.Context, r *reporting.Result) error {
	tables := map[string]string{"user": "app_user", "team": "team", "group": "user_group", "model": "model", "upstream": "upstream", "service_token": "service_token"}
	rowsets := [][]reporting.Row{r.Rows}
	for _, sec := range r.Sections {
		rowsets = append(rowsets, sec.Rows)
	}
	names := map[string]map[string]string{}
	dims := []string{"user", "team", "group", "model", "upstream", "service_token"}
	for _, dim := range dims {
		ids := []string{}
		for _, rows := range rowsets {
			for _, row := range rows {
				if id := row.Dimensions[dim]; id != "" && id != reportUnknown && id != "(none)" && !row.Other {
					ids = append(ids, id)
				}
			}
		}
		ids = reportUnique(ids)
		names[dim] = map[string]string{}
		if dim == "model" {
			var err error
			if names[dim], err = s.reportModelNames(ctx, ids); err != nil {
				return err
			}
			continue
		}
		for begin := 0; begin < len(ids); begin += 500 {
			end := begin + 500
			if end > len(ids) {
				end = len(ids)
			}
			args := []any{}
			for _, id := range ids[begin:end] {
				args = append(args, id)
			}
			rows, err := s.query(ctx, `SELECT id,name FROM `+tables[dim]+` WHERE id IN (`+placeholders(len(args))+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id, name string
				if err := rows.Scan(&id, &name); err != nil {
					rows.Close()
					return err
				}
				names[dim][id] = name
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
	}
	for _, rows := range rowsets {
		for _, row := range rows {
			for _, dim := range dims {
				if id, ok := row.Dimensions[dim]; ok {
					label := names[dim][id]
					if row.Other {
						label = "Other"
					}
					if label == "" {
						if id == reportUnknown || id == "(none)" {
							label = id
						} else {
							label = "Unknown/deleted: " + id
						}
					}
					row.Dimensions[dim+"_label"] = label
				}
			}
		}
	}
	decorate := func(cols []reporting.Column) []reporting.Column {
		out := []reporting.Column{}
		for _, col := range cols {
			out = append(out, col)
			if _, ok := tables[col.Key]; ok {
				out = append(out, reporting.Column{Key: col.Key + "_label", Label: col.Label + " name (current)"})
			}
		}
		return out
	}
	r.Columns = decorate(r.Columns)
	for i := range r.Sections {
		r.Sections[i].Columns = decorate(r.Sections[i].Columns)
	}
	return nil
}
func reportIntersects(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x != "" && x == y {
				return true
			}
		}
	}
	return false
}
