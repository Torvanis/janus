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

// reportPrevious is the comparison (baseline) period of [start, end): see
// reporting.ResolveBaseline.
func reportPrevious(d reporting.Definition, start, end time.Time) (time.Time, time.Time) {
	return reporting.ResolveBaseline(d, start, end)
}

func (s *Store) reportAnalysis(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope, cmp *reportRowComparer) error {
	d := r.Definition
	q, err := src.quality(ctx)
	if err != nil {
		return err
	}
	counts := map[string]*float64{"priced_requests": reportNumber(q.priced), "known_free_requests": reportNumber(q.knownFree), "unpriced_requests": reportNumber(q.unpriced), "disabled_cost_requests": reportNumber(q.disabled), "unknown_cost_requests": reportNumber(q.costUnknown)}
	r.Sections = append(r.Sections, reportStatSection("cost_coverage", "Recorded cost confidence", counts, "Cost totals sum original integer nanodollar records, including legacy history. Missing price confidence does not erase recorded spend; zero recorded cost is not evidence that a request was free."))
	if err := reportClassifierRuns(ctx, r, src); err != nil {
		return err
	}
	families := d.Sections
	if len(families) == 0 && d.Template != "" {
		families = []string{d.Template}
	}
	add := func(id, title string, dims, metrics []string, notes ...string) error {
		rows, top, err := reportGroupRows(ctx, src, d, id, dims, metrics)
		if err != nil {
			return err
		}
		if len(dims) == 0 && len(rows) == 0 {
			rows = []reporting.Row{{Dimensions: map[string]string{}, Values: reportMetrics(nil, metrics)}}
		}
		if len(rows) == 0 {
			notes = append(notes, "No matching recorded requests in this interval.")
		}
		if note := top.Note(); note != "" {
			notes = append(notes, note)
		}
		cols := reportColumns(dims, metrics)
		if cmp != nil && len(dims) > 0 {
			unmatched, err := cmp.apply(ctx, dims, metrics, rows)
			if err != nil {
				return err
			}
			if unmatched {
				notes = append(notes, reporting.CompareUnmatchedNote)
			}
			cols = reporting.CompareColumns(cols)
		}
		r.Sections = append(r.Sections, reporting.Section{ID: id, Title: title, Columns: cols, Rows: rows, Notes: notes, TopN: top})
		return nil
	}
	for _, family := range families {
		var err error
		switch family {
		case "executive":
			err = add("executive", "Executive summary", nil, reportExecutiveMetrics, "Observed request records only. Costs are original recorded amounts, not repriced at today's rates.")
			if err == nil {
				err = add("executive_users", "User mix", []string{"user"}, []string{"requests", "cost_usd"}, "Stable identity keys; deleted identities remain represented.")
			}
			if err == nil {
				err = add("executive_models", "Model mix", []string{"model"}, []string{"requests", "cost_usd"}, "All observed models, including deleted and unknown catalog entries.")
			}
		case "usage":
			err = add("usage", "Usage over time", []string{"day"}, []string{"requests", "tokens_in", "tokens_out", "cost_usd", "active_users"}, "Half-open interval; calendar buckets use the report timezone.")
		case "adoption":
			err = s.reportAdoption(ctx, r, src, scope)
			if err == nil {
				err = add("adoption_users", "Observed user activity", []string{"user"}, []string{"requests", "tokens_in", "tokens_out"}, "Activity is historical; the eligible population in the summary is a current active-user census, not a historical roster.")
			}
		case "portfolio":
			for _, dim := range []string{"modality", "model_family", "provider", "hosting", "model"} {
				if err = add("portfolio_"+dim, "Portfolio by "+strings.ReplaceAll(dim, "_", " "), []string{dim}, []string{"requests", "cost_usd", "tokens_in", "tokens_out"}, "Classification comes from recorded snapshots; missing taxonomy stays unknown, never guessed from names."); err != nil {
					break
				}
			}
		case "quotas":
			err = add("quotas", "Observed quota denials", []string{"team"}, []string{"requests", "quota_denials"}, "Observed denials are not a quota utilization ratio. Quota policy history is reported separately.")
			if err == nil {
				err = s.reportQuotas(ctx, r, src, scope)
			}
			if err == nil {
				err = s.reportBudgets(ctx, r, src, scope)
			}
		case "reliability":
			err = add("reliability", "Provider reliability", []string{"upstream"}, []string{"requests", "errors", "success_rate", "latency_p50_ms", "latency_p95_ms", "ttfb_p95_ms", "fallbacks"}, "Errors are HTTP status >=400; status 0 is excluded from success-rate denominators. Nearest-rank percentiles use positive per-request timings, not bucket averages.")
			if err == nil {
				err = add("reliability_errors", "Observed error codes", []string{"error"}, []string{"requests", "errors"}, "Error codes are aggregates, not causal diagnoses.")
			}
		case "efficiency":
			err = add("efficiency", "Cache and output efficiency", []string{"model"}, []string{"requests", "tokens_in", "tokens_out", "tokens_cached", "cache_hit_rate", "cost_usd", "errors", "fallbacks"}, "Cache ratio = cached / input. Input tokens include cached tokens and cache writes, as providers bill them. Observed failures and fallbacks do not include invisible retry-attempt spend.")
			totals, _, terr := src.totals(ctx, []string{"tokens_in", "tokens_out", "tokens_cached", "cost_usd"})
			if terr != nil {
				return terr
			}
			ratio := reportRatio(*totals["tokens_out"], *totals["tokens_in"])
			r.Sections = append(r.Sections, reportStatSection("efficiency_ratios", "Output ratio", map[string]*float64{"output_input_ratio": ratio}, "Output/input token ratio; null when no input tokens are observed."))
		case "integrations":
			for _, dim := range []string{"client_app", "service_token", "endpoint"} {
				if err = add("integrations_"+dim, "Integration by "+strings.ReplaceAll(dim, "_", " "), []string{dim}, []string{"requests", "errors", "latency_p95_ms", "cost_usd"}, "Only attributed traffic inside the authorized scope; no credentials, request payloads or IP addresses."); err != nil {
					break
				}
			}
		case "governance":
			err = add("governance", "Observed governance signals", []string{"user"}, []string{"requests", "quota_denials", "security_blocks", "errors", "fallbacks"}, "Recorded quota, security-block and error counts only. No payloads, credentials or IP addresses; no causal attribution.")
		case "data_quality":
			err = s.reportQuality(ctx, r, src, q)
		case "forecast":
			err = s.reportForecast(ctx, r, src, scope)
		case "chargeback":
			err = s.reportChargeback(ctx, r, src)
		case reporting.FamilySecurity:
			err = s.reportSecurity(ctx, r, src, scope)
		case reporting.FamilyProviderSLA:
			err = reportProviderSLA(ctx, r, src)
		case reporting.FamilyMigration:
			err = reportMigration(ctx, r, src)
		case reporting.FamilyCredentials:
			err = s.reportCredentials(ctx, r, scope)
		default:
			return fmt.Errorf("unsupported report analysis family %q", family)
		}
		if err != nil {
			return err
		}
	}
	if d.ScenarioDiscountPercent > 0 {
		totals, _, err := src.totals(ctx, []string{"cost_usd"})
		if err != nil {
			return err
		}
		cost := totals["cost_usd"]
		var hypothetical, savings *float64
		if cost != nil && q.costsKnown() {
			hypothetical = reportNumber(*cost * (1 - d.ScenarioDiscountPercent/100))
			savings = reportNumber(*cost * d.ScenarioDiscountPercent / 100)
		}
		r.Sections = append(r.Sections, reportStatSection("scenario", "Hypothetical discount scenario", map[string]*float64{"recorded_cost_usd": cost, "discount_percent": reportNumber(d.ScenarioDiscountPercent), "hypothetical_cost_usd": hypothetical, "hypothetical_savings_usd": savings}, "Hypothetical uniform discount on recorded spend, not retroactive repricing, a quote, or an enforcement change. Incomplete cost data makes the scenario unavailable."))
	}
	if d.Compare && r.PreviousTotals != nil {
		complete := r.ComparisonReliable != nil && *r.ComparisonReliable
		if !complete {
			reportWarn(r, "Comparison coverage is incomplete; recorded totals remain visible but changes/outlier flags are unavailable.")
		}
		values := map[string]*float64{}
		threshold := float64(reporting.DefaultCompareHighlightPercent) / 100
		note := "Outlier rule: absolute relative change >=50% against a positive prior value. Zero, unknown or incompletely retained baselines yield null. This is a descriptive threshold, not an AI causal explanation."
		if d.CompareHighlightPercent > 0 {
			threshold = d.CompareHighlightPercent / 100
			note = "Outlier rule: absolute relative change >=" + strconv.FormatFloat(d.CompareHighlightPercent, 'f', -1, 64) + "% (the report's highlight threshold) against a positive prior value. Zero, unknown or incompletely retained baselines yield null. This is a descriptive threshold, not an AI causal explanation."
		}
		compared := reportComparedMetrics(d)
		current, _, err := src.totals(ctx, compared)
		if err != nil {
			return err
		}
		for _, m := range compared {
			a, b := current[m], r.PreviousTotals[m]
			values[m+"_relative_change"] = nil
			values[m+"_outlier"] = nil
			if complete && a != nil && b != nil && *b > 0 {
				delta := (*a - *b) / *b
				values[m+"_relative_change"] = reportNumber(delta)
				flag := 0.
				if delta >= threshold || delta <= -threshold {
					flag = 1
				}
				values[m+"_outlier"] = reportNumber(flag)
			}
		}
		r.Sections = append(r.Sections, reportStatSection("comparison", "Rule-based comparison", values, note))
	}
	return nil
}
func reportStatSection(id, title string, values map[string]*float64, notes ...string) reporting.Section {
	keys := []string{}
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	cols := []reporting.Column{}
	for _, k := range keys {
		unit := "count"
		switch {
		case strings.HasSuffix(k, "_outlier"):
			unit = "count"
		case strings.Contains(k, "ratio") || strings.Contains(k, "utilization") || strings.Contains(k, "change"):
			unit = "ratio"
		case strings.Contains(k, "percent"):
			unit = "percent"
		case strings.Contains(k, "usd"):
			unit = "USD"
		}
		cols = append(cols, reporting.Column{Key: k, Label: strings.ReplaceAll(k, "_", " "), Unit: unit})
	}
	return reporting.Section{ID: id, Title: title, Columns: cols, Rows: []reporting.Row{{Dimensions: map[string]string{}, Values: values}}, Notes: notes}
}
func (s *Store) reportAdoption(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope) error {
	q := `SELECT u.id FROM app_user u WHERE u.is_active=1`
	args := []any{}
	if scope.UserID != "" {
		q += ` AND u.id=?`
		args = append(args, scope.UserID)
	}
	if len(scope.TeamIDs) > 0 {
		q += ` AND EXISTS(SELECT 1 FROM team_member m JOIN team t ON t.id=m.team_id WHERE m.user_id=u.id AND t.archived_at='' AND m.team_id IN (` + placeholders(len(scope.TeamIDs)) + `))`
		for _, id := range scope.TeamIDs {
			args = append(args, id)
		}
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return err
	}
	eligible := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		eligible[id] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	seen, err := src.users(ctx)
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for id := range seen {
		if eligible[id] {
			active[id] = true
		}
	}
	r.Sections = append(r.Sections, reportStatSection("adoption", "Current-census adoption", map[string]*float64{"eligible_users_current": reportNumber(float64(len(eligible))), "active_eligible_users": reportNumber(float64(len(active))), "adoption_ratio_current_census": reportRatio(float64(len(active)), float64(len(eligible)))}, "Denominator: currently active users in the authorized scope, not a reconstructed historical census. Numerator: those eligible users with matching recorded activity after report filters; filters narrow activity, not census eligibility."))
	return nil
}
func (s *Store) reportQuality(ctx context.Context, r *reporting.Result, src reportSource, q reportQualityCounts) error {
	values := map[string]*float64{}
	earliest := q.earliest
	values["unknown_group_requests"] = reportNumber(q.groupsUnknown)
	values["unknown_classification_requests"] = reportNumber(q.classUnknown)
	values["incomplete_requests"] = reportNumber(q.incomplete)
	values["disabled_cost_requests"] = reportNumber(q.disabled)
	values["unknown_cost_requests"] = reportNumber(q.costStatusUnknown)
	totals, _, err := src.totals(ctx, []string{"requests", "estimated_requests", "unpriced_requests"})
	if err != nil {
		return err
	}
	for k, v := range totals {
		values[k] = v
	}
	notes := []string{"Snapshot absence is historical unknown. Current memberships and taxonomy do not backfill facts. Earliest retained event is not proof of complete historical coverage."}
	if earliest.IsZero() {
		notes = append(notes, "No matching retained events; coverage start unavailable.")
	} else {
		notes = append(notes, "Earliest matching retained event: "+earliest.Format(time.RFC3339))
	}
	rows, err := s.query(ctx, `SELECT key,started_at FROM reporting_coverage ORDER BY key`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			rows.Close()
			return err
		}
		notes = append(notes, "Coverage marker "+key+": "+value)
		if key == "retention_before" && r.Start.Before(ParseTime(value)) {
			reportWarn(r, "Requested period precedes retention_before "+value+"; retained records cannot establish complete coverage.")
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	r.Sections = append(r.Sections, reportStatSection("data_quality", "Data quality and retained coverage", values, notes...))
	return nil
}

// Policy and budget visibility must be wholly contained in the server scope.
func reportSubjectVisible(kind, id string, scope reporting.Scope) bool {
	if scope.Admin && scope.UserID == "" && len(scope.TeamIDs) == 0 {
		return true
	}
	if scope.UserID != "" {
		return kind == "user" && id == scope.UserID
	}
	return kind == "team" && reportIntersects([]string{id}, scope.TeamIDs)
}
func reportSubjectMatches(f *reportFact, kind, id string) bool {
	switch kind {
	case "organization", "all":
		return true
	case "user":
		return f.e.UserID == id
	case "team":
		return reportIntersects(reportIDs(f.e.TeamIDs), []string{id})
	case "group":
		return f.groupsKnown && reportIntersects(f.groups, []string{id})
	case "service_token":
		return f.e.ServiceTokenID == id
	}
	return false
}
func (s *Store) reportQuotas(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope) error {
	history, err := s.ListReportQuotaHistory(ctx, r.Start, r.End)
	if err != nil {
		return err
	}
	retained, err := s.reportRetention(ctx)
	if err != nil {
		return err
	}
	visible := []ReportQuotaVersion{}
	for _, v := range history {
		if reportSubjectVisible(v.Policy.SubjectType, v.Policy.SubjectID, scope) {
			visible = append(visible, v)
		}
	}
	r.Sections = append(r.Sections, reportStatSection("quota_history_coverage", "Recorded quota history", map[string]*float64{"recorded_policy_versions": reportNumber(float64(len(visible)))}, "Only recorded versions; no current policy is invented for earlier periods. Baselines apply only from their effective timestamp."))
	if len(visible) == 0 {
		reportWarn(r, "No visible quota history for this interval; historical limits and utilization are unavailable.")
		return nil
	}
	section := reporting.Section{ID: "quota_windows", Title: "Historical quota windows", Notes: []string{"Every overlapping UTC calendar window is shown. Rolling windows are evaluated at the policy/report endpoint. Utilization is null unless the complete window is retained, inside the report, unfiltered and covered by the same historical policy. Values are observations, not live enforcement state."}, Columns: []reporting.Column{{Key: "quota", Label: "Quota"}, {Key: "policy_version", Label: "Policy version"}, {Key: "window_start", Label: "Window start"}, {Key: "window_end", Label: "Window end"}, {Key: "metric", Label: "Metric"}, {Key: "limit", Label: "Limit (metric units; USD for cost)"}, {Key: "observed", Label: "Observed window usage"}, {Key: "utilization", Label: "Utilization", Unit: "ratio"}}}
	for _, v := range visible {
		if v.Deleted {
			continue
		}
		q := v.Policy
		from, to := r.Start, r.End
		if v.EffectiveFrom.After(from) {
			from = v.EffectiveFrom
		}
		if !v.EffectiveTo.IsZero() && v.EffectiveTo.Before(to) {
			to = v.EffectiveTo
		}
		if !from.Before(to) {
			continue
		}
		rolling := strings.HasPrefix(q.Window, "rolling_")
		at := from
		if rolling {
			at = to
		}
		ws, we, err := reportQuotaBounds(q.Window, at)
		if err != nil {
			reportWarn(r, err.Error())
			continue
		}
		if rolling {
			we = to
		}
		for ws.Before(to) {
			if len(section.Rows) >= reportMaxRows {
				return fmt.Errorf("too many quota windows; select a shorter period")
			}
			limit := float64(q.Limit)
			unit := 1.0
			switch {
			case IsCostMetric(q.Metric):
				unit = 1e9 // nano-USD
			case IsTimeMetric(q.Metric):
				unit = 60 // seconds, set and shown in minutes
			}
			limit /= unit
			values := map[string]*float64{"limit": reportNumber(limit), "observed": nil, "utilization": nil}
			complete := !ws.Before(r.Start) && !we.After(r.End) && !ws.Before(v.EffectiveFrom) && (v.EffectiveTo.IsZero() || !we.After(v.EffectiveTo)) && !ws.Before(retained) && len(r.Definition.Filters) == 0 && r.Definition.GroupMode != "current"
			if complete && (IsMediaMetric(q.Metric) || q.Metric == MetricRequests) {
				used, err := s.reportLogQuotaUsage(ctx, q, ws, we, r.DataCutoff)
				if err != nil {
					return err
				}
				values["observed"] = reportNumber(used / unit)
				values["utilization"] = reportRatio(used/unit, limit)
			} else if complete {
				w, err := src.window(ctx, ws, we, q.SubjectType, q.SubjectID, q.ModelID)
				if err != nil {
					return err
				}
				value := reportQuotaObserved(w, q.Metric)
				values["observed"] = value
				if value != nil {
					values["utilization"] = reportRatio(*value, limit)
				}
			} else {
				reportWarn(r, "Some quota windows lack complete policy/usage coverage; utilization is null rather than a broad-range/current-limit ratio.")
			}
			section.Rows = append(section.Rows, reporting.Row{Dimensions: map[string]string{"quota": v.QuotaID, "policy_version": v.ID, "window_start": ws.Format(time.RFC3339Nano), "window_end": we.Format(time.RFC3339Nano), "metric": q.Metric}, Values: values})
			if rolling {
				break
			}
			ws, we, err = reportQuotaBounds(q.Window, we)
			if err != nil {
				return err
			}
		}
	}
	if len(section.Rows) > 0 {
		r.Sections = append(r.Sections, section)
	}
	return nil
}

// reportQuotaObserved is what a quota counts in a window: a token quota leaves
// out the tokens of classifier runs, as the quota engine does.
func reportQuotaObserved(w reportWindow, metric string) *float64 {
	runs := map[string]string{MetricTokensIn: reportRunTokensIn, MetricTokensOut: reportRunTokensOut}[metric]
	if runs == "" {
		return w.metrics([]string{metric})[metric]
	}
	v := w.metrics([]string{metric, runs})
	if v[metric] == nil || v[runs] == nil {
		return v[metric]
	}
	return reportNumber(*v[metric] - *v[runs])
}

// reportLogQuotaUsage is what a media or request quota counts in [from, to),
// from the request log, with the subject recorded on each request: the images,
// video, sound or transcription of its subject and model, or the requests
// without the refused ones and the further calls of a Chat reply (the hourly
// report table does not tell those apart).
func (s *Store) reportLogQuotaUsage(ctx context.Context, q Quota, from, to, cutoff time.Time) (float64, error) {
	expr, kind, ok := quotaMetricSQL(q.Metric)
	if !ok {
		return 0, fmt.Errorf("unsupported quota metric %q", q.Metric)
	}
	if !cutoff.IsZero() && cutoff.Before(to) {
		to = cutoff
	}
	where, args := `created_at >= ? AND created_at < ?`, []any{FormatTime(from), FormatTime(to)}
	if kind != "" {
		where, args = where+` AND media_kind = ?`, append(args, kind)
	}
	switch q.SubjectType {
	case "organization", "all":
	case "user":
		where, args = where+` AND user_id = ?`, append(args, q.SubjectID)
	case "service_token":
		where, args = where+` AND service_token_id = ?`, append(args, q.SubjectID)
	case "team":
		c, a := s.reportTeamAnyCol("team_ids", []string{q.SubjectID})
		where, args = where+` AND `+c, append(args, a...)
	case "group":
		quoted, err := json.Marshal(q.SubjectID)
		if err != nil {
			return 0, err
		}
		where += ` AND EXISTS (SELECT 1 FROM reporting_usage_snapshot f WHERE f.usage_id = usage_event.id AND f.groups_known <> 0 AND ` + s.sqlContains("f.group_ids") + `)`
		args = append(args, string(quoted))
	default:
		where += ` AND 1=0`
	}
	if q.ModelID != "" {
		where, args = where+` AND (model_id = ? OR managed_model_id = ? OR served_managed_model_id = ?)`, append(args, q.ModelID, q.ModelID, q.ModelID)
	}
	var used int64
	if err := s.queryRow(ctx, `SELECT `+expr+` FROM usage_event WHERE `+where, args...).Scan(&used); err != nil {
		return 0, fmt.Errorf("sum quota usage: %w", err)
	}
	return float64(used), nil
}
func (s *Store) reportRetention(ctx context.Context) (time.Time, error) {
	rows, err := s.query(ctx, `SELECT started_at FROM reporting_coverage WHERE key='retention_before'`)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	var at time.Time
	if rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return at, err
		}
		var err error
		at, err = time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return at, fmt.Errorf("invalid retention coverage marker: %w", err)
		}
	}
	return at, rows.Err()
}

// Kept local to avoid the quota -> store import cycle. Mirrors quota/window.go.
func reportQuotaBounds(window string, now time.Time) (time.Time, time.Time, error) {
	n := now.UTC()
	start := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	switch window {
	case WindowDaily:
		return start, start.AddDate(0, 0, 1), nil
	case WindowWeekly:
		start = start.AddDate(0, 0, -((int(n.Weekday()) + 6) % 7))
		return start, start.AddDate(0, 0, 7), nil
	case WindowMonthly:
		start = time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0), nil
	case WindowRolling24:
		return n.Add(-24 * time.Hour), n.Add(24 * time.Hour), nil
	case WindowRolling7:
		return n.AddDate(0, 0, -7), n.AddDate(0, 0, 7), nil
	case WindowRolling30:
		return n.AddDate(0, 0, -30), n.AddDate(0, 0, 30), nil
	}
	return time.Time{}, time.Time{}, fmt.Errorf("unsupported historical quota window %q", window)
}
func reportBudgetRemaining(amount int64, facts []*reportFact) *float64 {
	remaining := amount
	for _, f := range facts {
		cost := f.e.CostNano
		if (cost < 0 && remaining > math.MaxInt64+cost) || (cost > 0 && remaining < math.MinInt64+cost) {
			return nil
		}
		remaining -= cost
	}
	return reportNumber(float64(remaining) / 1e9)
}
func (s *Store) reportBudgets(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope) error {
	retained, err := s.reportRetention(ctx)
	if err != nil {
		return err
	}
	budgets, err := s.ListReportBudgets(ctx)
	if err != nil {
		return err
	}
	section := reporting.Section{ID: "budgets", Title: "Reporting-only budgets", Columns: []reporting.Column{{Key: "budget", Label: "Budget"}, {Key: "amount_usd", Label: "Budget", Unit: "USD"}, {Key: "spent_usd", Label: "Recorded spend", Unit: "USD"}, {Key: "remaining_usd", Label: "Remaining", Unit: "USD"}, {Key: "utilization", Label: "Utilization", Unit: "ratio"}, {Key: "projected_usd", Label: "Simple elapsed-day projection", Unit: "USD"}}, Notes: []string{"Reporting-only budgets are not enforcement rules. Spend/remaining are available only for complete budget-to-date coverage without narrowing filters. Projection is an elapsed-day run rate on recorded spend, not a prediction or repricing; fewer than one elapsed day or no requests yields null."}}
	for _, b := range budgets {
		if !reportSubjectVisible(b.Scope, b.SubjectID, scope) || !b.Start.Before(r.End) || !b.End.After(r.Start) {
			continue
		}
		at := b.End
		if r.GeneratedAt.Before(at) {
			at = r.GeneratedAt
		}
		amount := float64(b.AmountNano) / 1e9
		values := map[string]*float64{"amount_usd": reportNumber(amount), "spent_usd": nil, "remaining_usd": nil, "utilization": nil, "projected_usd": nil}
		if !b.Start.Before(r.Start) && !b.Start.Before(retained) && at.After(b.Start) && !at.After(r.End) && len(r.Definition.Filters) == 0 {
			w, err := src.window(ctx, b.Start, at, b.Scope, b.SubjectID, "")
			if err != nil {
				return err
			}
			spent := w.metrics([]string{"cost_usd"})["cost_usd"]
			values["spent_usd"] = spent
			if !w.costsKnown {
				reportWarn(r, "Budget remaining/utilization/projection unavailable: incomplete pricing confidence.")
			}
			if spent != nil && w.costsKnown {
				values["remaining_usd"] = w.remaining(b.AmountNano)
				values["utilization"] = reportRatio(*spent, amount)
				days := at.Sub(b.Start).Hours() / 24
				if days >= 1 && w.n > 0 {
					values["projected_usd"] = reportNumber(*spent * (b.End.Sub(b.Start).Hours() / 24) / days)
				} else {
					reportWarn(r, "Budget projection unavailable: insufficient elapsed history.")
				}
			}
		} else {
			reportWarn(r, "Budget period exceeds complete unfiltered report coverage; spend, remaining and projection are unavailable.")
		}
		section.Rows = append(section.Rows, reporting.Row{Dimensions: map[string]string{"budget": b.ID, "budget_label": b.Name, "start": b.Start.Format(time.RFC3339), "end": b.End.Format(time.RFC3339)}, Values: values})
	}
	if len(section.Rows) > 0 {
		r.Sections = append(r.Sections, section)
	}
	return nil
}
