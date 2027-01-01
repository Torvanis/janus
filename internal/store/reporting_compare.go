package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Report fact warnings, in the order reportFactWarnings checks them on one
// request. Across requests they are listed by the first request (by
// created_at, then id) that raises each one, as when facts were read in
// that order.
var reportFactWarningTexts = [...]string{
	"Group/team rows overlap and are nonadditive; totals count each request once.",
	"Historical group membership is unknown for some requests; current membership was not inferred.",
	"Some historical model classification is unknown.",
	"Recorded cost includes historical amounts, but pricing confidence is incomplete (unknown, disabled or unpriced requests). Recorded zero does not prove free usage.",
	"Status 0 is incomplete, not a successful response or an HTTP error.",
}

// reportOrderedWarnings lists the raised warnings by their first-occurrence
// key; keys[i] == "" means warning i was not raised.
func reportOrderedWarnings(keys [len(reportFactWarningTexts)]string) []string {
	idx := []int{}
	for i, k := range keys {
		if k != "" {
			idx = append(idx, i)
		}
	}
	sort.SliceStable(idx, func(a, b int) bool { return keys[idx[a]] < keys[idx[b]] })
	out := []string{}
	for _, i := range idx {
		out = append(out, reportFactWarningTexts[i])
	}
	return out
}

// reportMultiTeam reports whether a team_ids list names more than one
// distinct team, without splitting or sorting it (len(reportIDs(v)) > 1).
func reportMultiTeam(v string) bool {
	if strings.IndexByte(v, ',') < 0 {
		return false
	}
	first := ""
	for v != "" {
		var tok string
		tok, v, _ = strings.Cut(v, ",")
		if tok = strings.TrimSpace(tok); tok == "" {
			continue
		}
		if first == "" {
			first = tok
		} else if tok != first {
			return true
		}
	}
	return false
}

// reportFactWarnings checks each request once. Facts arrive in no
// particular order, so it keeps the earliest request raising each warning.
func reportFactWarnings(facts []*reportFact) []string {
	var first [len(reportFactWarningTexts)]*reportFact
	for _, f := range facts {
		flags := [len(reportFactWarningTexts)]bool{
			len(f.groups) > 1 || reportMultiTeam(f.e.TeamIDs),
			!f.groupsKnown,
			!f.classificationKnown,
			f.costStatus != "priced" && f.costStatus != "known_free",
			f.e.HTTPStatus == 0,
		}
		for i, on := range flags {
			if on && (first[i] == nil || reportFactBefore(f, first[i])) {
				first[i] = f
			}
		}
	}
	var keys [len(reportFactWarningTexts)]string
	for i, f := range first {
		if f != nil {
			keys[i] = FormatTime(f.e.CreatedAt) + f.e.ID
		}
	}
	return reportOrderedWarnings(keys)
}

func reportFactBefore(a, b *reportFact) bool {
	if !a.e.CreatedAt.Equal(b.e.CreatedAt) {
		return a.e.CreatedAt.Before(b.e.CreatedAt)
	}
	return a.e.ID < b.e.ID
}

// reportExecutiveMetrics are the headline (KPI) metrics of the executive
// summary section, which readers show next to the definition's own totals.
var reportExecutiveMetrics = []string{"requests", "cost_usd", "active_users", "errors", "success_rate"}

// reportComparedMetrics lists every metric a reader compares with the prior
// period: the definition's metrics, then the executive headline metrics when
// the report renders the executive summary. Previous totals cover all of
// them, so no headline card is left without a prior-period value.
func reportComparedMetrics(d reporting.Definition) []string {
	out := append([]string{}, d.Metrics...)
	families := d.Sections
	if len(families) == 0 && d.Template != "" {
		families = []string{d.Template}
	}
	for _, family := range families {
		if family != "executive" {
			continue
		}
		for _, m := range reportExecutiveMetrics {
			if !containsString(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

// reportPreviousTotals computes the comparison period's totals for metrics
// and its fact warnings with one SQL aggregate over the same scope and
// filters as the report, instead of loading that period's rows. ok is false
// when a filter needs a Go recheck (calendar buckets); the caller then reads
// the rows.
func (s *Store) reportPreviousTotals(ctx context.Context, start, end time.Time, scope reporting.Scope, d reporting.Definition, metrics []string) (map[string]*float64, []string, bool, error) {
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, nil, false, err
	}
	p := s.reportPredicate(start, end, scope, d, loc)
	if len(p.recheck) > 0 {
		return nil, nil, false, nil
	}
	pg := s.dialect == DialectPostgres
	contains := func(hay, needle string) string {
		if pg {
			return "strpos(" + hay + ", '" + needle + "') > 0"
		}
		return "instr(" + hay + ", '" + needle + "') > 0"
	}
	key := "u.created_at || u.id"
	if pg {
		key = `(u.created_at || u.id) COLLATE "C"`
	}
	from := reportFactFrom
	// Warning flags, matching reportFactWarnings for rows Janus writes (see
	// reportPredicate for the team_ids and group_ids formats).
	overlap := "(COALESCE(f.groups_known, 0) <> 0 AND " + contains("COALESCE(f.group_ids, '[]')", reportJSONStringSep) + ")"
	groupsUnknown := "COALESCE(f.groups_known, 0) = 0"
	if d.GroupMode == "current" {
		from += " LEFT JOIN (SELECT user_id FROM group_member GROUP BY user_id HAVING COUNT(*) > 1) gm2 ON gm2.user_id = u.user_id"
		overlap = "gm2.user_id IS NOT NULL"
		groupsUnknown = "1=0"
	}
	overlap = "(" + overlap + " OR " + contains("u.team_ids", ",") + ")"
	text := func(expr string) string { return "CAST(COALESCE(" + expr + ", 0) AS TEXT)" }
	run := runSQL("u.client_app")
	req := "NOT (" + run + ")"
	q := `SELECT COUNT(CASE WHEN ` + req + ` THEN 1 END), ` +
		text("SUM(u.tokens_in)") + `, ` + text("SUM(u.tokens_out)") + `, ` + text("SUM(u.tokens_cached)") + `, ` +
		// Cost is summed in two parts that cannot overflow, then joined
		// exactly in Go.
		text("SUM(u.cost_nanousd / 1000000000)") + `, ` + text("SUM(u.cost_nanousd % 1000000000)") + `,
 COUNT(CASE WHEN ` + req + ` AND u.http_status >= 400 AND u.http_status <> 499 THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND u.http_status > 0 AND u.http_status <> 499 THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND u.http_status > 0 AND u.http_status <> 499 AND u.http_status < 400 THEN 1 END),
 COUNT(DISTINCT CASE WHEN ` + req + ` AND u.user_id <> '' THEN u.user_id END),
 COUNT(CASE WHEN ` + req + ` AND u.latency_ms > 0 THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND u.ttfb_ms > 0 THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND u.quota_violated = 1 THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND u.secgw_action IN ('block', 'blocked', 'stream_cut') THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND u.fallback_reason <> '' THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND (u.token_accounting_method = 'byte_count_fallback' OR ` + contains("u.token_accounting_method", "estimat") + `) THEN 1 END),
 COUNT(CASE WHEN ` + req + ` AND COALESCE(f.cost_status, 'unknown') = 'unpriced' THEN 1 END),
 MIN(CASE WHEN ` + overlap + ` THEN ` + key + ` END),
 MIN(CASE WHEN ` + groupsUnknown + ` THEN ` + key + ` END),
 MIN(CASE WHEN COALESCE(f.classification_known, 0) = 0 THEN ` + key + ` END),
 MIN(CASE WHEN COALESCE(f.cost_status, 'unknown') NOT IN ('priced', 'known_free') THEN ` + key + ` END),
 MIN(CASE WHEN u.http_status = 0 THEN ` + key + ` END),
 COUNT(CASE WHEN ` + run + ` THEN 1 END), ` +
		text("SUM(CASE WHEN "+run+" THEN u.cost_nanousd ELSE 0 END)")
	wantPercentiles := false
	for _, m := range metrics {
		if m == "latency_p50_ms" || m == "latency_p95_ms" || m == "ttfb_p95_ms" {
			wantPercentiles = true
		}
	}
	if pg && wantPercentiles {
		// percentile_disc is the nearest-rank percentile reportPercentile uses.
		q += `,
 percentile_disc(0.5) WITHIN GROUP (ORDER BY u.latency_ms) FILTER (WHERE u.latency_ms > 0 AND ` + req + `),
 percentile_disc(0.95) WITHIN GROUP (ORDER BY u.latency_ms) FILTER (WHERE u.latency_ms > 0 AND ` + req + `),
 percentile_disc(0.95) WITHIN GROUP (ORDER BY u.ttfb_ms) FILTER (WHERE u.ttfb_ms > 0 AND ` + req + `)`
	}
	q += from + ` WHERE ` + p.where
	var t reportTotals
	var in, out, cached, costHigh, costLow, runCost string
	var keys [len(reportFactWarningTexts)]sql.NullString
	var p50, p95, ttfb95 sql.NullInt64
	dest := []any{&t.requests, &in, &out, &cached, &costHigh, &costLow, &t.errors, &t.complete, &t.success, &t.users,
		&t.latencies, &t.ttfbs, &t.quota, &t.security, &t.fallback, &t.estimated, &t.unpriced,
		&keys[0], &keys[1], &keys[2], &keys[3], &keys[4], &t.runs, &runCost}
	if pg && wantPercentiles {
		dest = append(dest, &p50, &p95, &ttfb95)
	}
	if err := s.reportScanRow(ctx, q, p.args, dest...); err != nil {
		return nil, nil, false, fmt.Errorf("read comparison totals: %w", err)
	}
	for _, v := range []struct {
		text string
		into *int64
	}{{in, &t.in}, {out, &t.out}, {cached, &t.cached}, {runCost, &t.runNano}} {
		if *v.into, err = strconv.ParseInt(v.text, 10, 64); err != nil {
			return nil, nil, false, fmt.Errorf("read comparison totals: %w", err)
		}
	}
	high, okHigh := new(big.Int).SetString(costHigh, 10)
	low, okLow := new(big.Int).SetString(costLow, 10)
	if !okHigh || !okLow {
		return nil, nil, false, fmt.Errorf("read comparison totals: cost %q/%q", costHigh, costLow)
	}
	nano := high.Mul(high, big.NewInt(1000000000))
	nano.Add(nano, low)
	if t.costKnown = nano.IsInt64(); t.costKnown {
		t.nano = nano.Int64()
	}
	if wantPercentiles {
		if pg {
			t.latP50, t.latP95, t.ttfbP95 = reportNullNumber(p50), reportNullNumber(p95), reportNullNumber(ttfb95)
		} else {
			pct := func(col string, n int64, frac float64) (*float64, error) {
				if n == 0 {
					return nil, nil
				}
				var v int64
				err := s.queryRow(ctx, `SELECT u.`+col+reportFactFrom+` WHERE `+p.where+` AND `+req+` AND u.`+col+` > 0 ORDER BY u.`+col+` LIMIT 1 OFFSET ?`,
					append(append([]any{}, p.args...), int64(math.Ceil(frac*float64(n)))-1)...).Scan(&v)
				if err != nil {
					return nil, fmt.Errorf("read comparison percentile: %w", err)
				}
				return reportNumber(float64(v)), nil
			}
			if t.latP50, err = pct("latency_ms", t.latencies, .5); err != nil {
				return nil, nil, false, err
			}
			if t.latP95, err = pct("latency_ms", t.latencies, .95); err != nil {
				return nil, nil, false, err
			}
			if t.ttfbP95, err = pct("ttfb_ms", t.ttfbs, .95); err != nil {
				return nil, nil, false, err
			}
		}
	}
	var warnKeys [len(reportFactWarningTexts)]string
	for i, k := range keys {
		warnKeys[i] = k.String
	}
	return t.values(metrics), reportOrderedWarnings(warnKeys), true, nil
}

// reportTotals holds a period's measures already aggregated in SQL.
type reportTotals struct {
	requests, errors, complete, success, users, latencies, ttfbs int64
	quota, security, fallback, estimated, unpriced               int64
	in, out, cached, nano, runs, runNano                         int64
	costKnown                                                    bool
	latP50, latP95, ttfbP95                                      *float64
}

func reportNullNumber(v sql.NullInt64) *float64 {
	if !v.Valid {
		return nil
	}
	return reportNumber(float64(v.Int64))
}

// values renders the totals exactly as reportMetrics renders rows.
func (t reportTotals) values(metrics []string) map[string]*float64 {
	vals := map[string]*float64{}
	for _, m := range metrics {
		var v *float64
		switch m {
		case "requests":
			v = reportNumber(float64(t.requests))
		case "tokens_in":
			v = reportNumber(float64(t.in))
		case "tokens_out":
			v = reportNumber(float64(t.out))
		case "tokens_cached":
			v = reportNumber(float64(t.cached))
		case "cost_usd":
			if t.costKnown {
				v = reportNumber(float64(t.nano) / 1e9)
			}
		case "errors":
			v = reportNumber(float64(t.errors))
		case "success_rate":
			v = reportRatio(float64(t.success), float64(t.complete))
		case "cache_hit_rate":
			v = reportRatio(float64(t.cached), float64(t.in))
		case "active_users":
			v = reportNumber(float64(t.users))
		case "latency_p50_ms":
			v = t.latP50
		case "latency_p95_ms":
			v = t.latP95
		case "ttfb_p95_ms":
			v = t.ttfbP95
		case "quota_denials":
			v = reportNumber(float64(t.quota))
		case "security_blocks":
			v = reportNumber(float64(t.security))
		case "fallbacks":
			v = reportNumber(float64(t.fallback))
		case "estimated_requests":
			v = reportNumber(float64(t.estimated))
		case "unpriced_requests":
			v = reportNumber(float64(t.unpriced))
		case "classifier_runs":
			v = reportNumber(float64(t.runs))
		case "classifier_cost_usd":
			v = reportNumber(float64(t.runNano) / 1e9)
		}
		vals[m] = v
	}
	return vals
}
