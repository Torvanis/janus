package store

// Frozen copy of the report engine before filters, scope and compare totals
// moved into SQL. The equivalence tests run it beside the current engine on
// the same fixture and require identical results. Test-only; do not call it
// from production code. One rule is newer than the copy: a classifier run is
// not a request (classifier_cost.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/torvanis/janus/internal/reporting"
	"strings"
	"time"
)

// queryReportLegacy is QueryReport as it was before SQL pushdown. It consumes a server-resolved scope, never Definition.Scope as authority.
// ResolveReportScope must be called for every run and download.
func (s *Store) queryReportLegacy(ctx context.Context, d reporting.Definition, scope reporting.Scope) (*reporting.Result, error) {
	if err := reporting.Validate(d); err != nil {
		return nil, err
	}
	if !scope.Admin && scope.UserID == "" && len(scope.TeamIDs) == 0 {
		return nil, fmt.Errorf("report scope denied")
	}
	now := time.Now().UTC()
	start, end, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		return nil, err
	}
	queryEnd := end
	if queryEnd.After(now) {
		queryEnd = now
	}
	facts, err := s.reportFactsLegacy(ctx, start, queryEnd, scope, d)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, err
	}
	r := &reporting.Result{Version: 1, Definition: d, Start: start, End: end, GeneratedAt: now, DataCutoff: now, SourceRows: reportRequestCount(facts), Warnings: []string{}, Sections: []reporting.Section{}}
	if end.After(now) {
		reportWarn(r, "Requested period is provisional: event timestamps are limited to data_cutoff; later-arriving records may change totals.")
	}
	r.Columns = reportColumns(d.Dimensions, d.Metrics)
	r.Totals = reportMetrics(facts, d.Metrics)
	r.Rows, err = reportAggregate(facts, d.Dimensions, d.Metrics, loc)
	if err != nil {
		return nil, err
	}
	for _, warning := range reportFactWarningsLegacy(facts) {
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
		if ps.Before(retained) {
			reliable = false
			reportComparisonWarn(r, "Previous period precedes retention_before "+retained.Format(time.RFC3339)+"; retained records cannot establish complete comparison coverage.")
		}
		if pe.After(now) {
			reliable = false
			reportComparisonWarn(r, "Previous period is provisional; event timestamps are limited to data_cutoff.")
			pe = now
		}
		previous, err := s.reportFactsLegacy(ctx, ps, pe, scope, d)
		if err != nil {
			return nil, err
		}
		r.PreviousTotals = reportMetrics(previous, reportComparedMetrics(d))
		for _, warning := range reportFactWarningsLegacy(previous) {
			reportComparisonWarn(r, "Previous period: "+warning)
		}
	}
	if err := s.reportAnalysisLegacy(ctx, r, facts, scope); err != nil {
		return nil, err
	}
	if err := s.reportLabels(ctx, r); err != nil {
		return nil, err
	}
	if scope.HideCosts {
		redacted := reporting.RedactCosts(*r)
		return &redacted, nil
	}
	return r, nil
}

func (s *Store) reportFactsLegacy(ctx context.Context, start, end time.Time, scope reporting.Scope, d reporting.Definition) ([]*reportFact, error) {
	// SQL identifiers below are constants. Client filters are applied as values only.
	cols := strings.Split(usageColumns, ",")
	for i := range cols {
		cols[i] = "u." + strings.TrimSpace(cols[i])
	}
	q := `SELECT ` + strings.Join(cols, ",") + `,COALESCE(f.group_ids,'[]'),COALESCE(f.groups_known,0),COALESCE(f.classification_known,0),COALESCE(f.model_family,''),COALESCE(f.provider,''),COALESCE(f.hosting,''),COALESCE(f.project,''),COALESCE(f.cost_center,''),COALESCE(f.cost_status,'unknown') FROM usage_event u LEFT JOIN reporting_usage_snapshot f ON f.usage_id=u.id WHERE u.created_at>=? AND u.created_at<?`
	args := []any{FormatTime(start), FormatTime(end)}
	if scope.UserID != "" {
		q += ` AND u.user_id=?`
		args = append(args, scope.UserID)
	}
	if clause, teamArgs := usageTeamClause(scope.TeamIDs); clause != "" {
		q += " AND " + clause
		args = append(args, teamArgs...)
	}
	q += ` ORDER BY u.created_at,u.id`
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read report facts (reporting migration required): %w", err)
	}
	out := []*reportFact{}
	seen := 0
	for rows.Next() {
		seen++
		if seen > reportMaxRows {
			rows.Close()
			return nil, fmt.Errorf("report exceeds %d source rows; select a shorter period or narrower user scope", reportMaxRows)
		}
		f := &reportFact{}
		var groups string
		var g, c int
		e, err := scanUsage(func(dest ...any) error {
			return rows.Scan(append(dest, &groups, &g, &c, &f.family, &f.provider, &f.hosting, &f.project, &f.center, &f.costStatus)...)
		})
		if err != nil {
			rows.Close()
			return nil, err
		}
		f.e = e
		f.groupsKnown = g != 0
		f.classificationKnown = c != 0
		if err = json.Unmarshal([]byte(groups), &f.groups); err != nil {
			f.groupsKnown = false
			f.groups = nil
		}
		if !f.groupsKnown {
			f.groups = nil
		}
		if len(scope.TeamIDs) > 0 && !reportIntersects(reportIDs(e.TeamIDs), scope.TeamIDs) {
			continue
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
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, err
	}
	filtered := make([]*reportFact, 0, len(out))
	for _, f := range out {
		ok := true
		for dim, wanted := range d.Filters {
			if len(wanted) > 0 && !reportIntersects(reportDimension(f, dim, loc), wanted) {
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

func reportFactWarningsLegacy(facts []*reportFact) []string {
	r := &reporting.Result{}
	for _, f := range facts {
		if len(f.groups) > 1 || len(reportIDs(f.e.TeamIDs)) > 1 {
			reportWarn(r, "Group/team rows overlap and are nonadditive; totals count each request once.")
		}
		if !f.groupsKnown {
			reportWarn(r, "Historical group membership is unknown for some requests; current membership was not inferred.")
		}
		if !f.classificationKnown {
			reportWarn(r, "Some historical model classification is unknown.")
		}
		if f.costStatus != "priced" && f.costStatus != "known_free" {
			reportWarn(r, "Recorded cost includes historical amounts, but pricing confidence is incomplete (unknown, disabled or unpriced requests). Recorded zero does not prove free usage.")
		}
		if f.e.HTTPStatus == 0 {
			reportWarn(r, "Status 0 is incomplete, not a successful response or an HTTP error.")
		}
	}
	return r.Warnings
}
