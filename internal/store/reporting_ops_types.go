package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Operations report families: security and safety, provider reliability
// (SLA), model migration impact and unused credentials.
//
// Engine agreement: the SLA and migration sections read only the report
// source (src.rows, src.window), so the planner, chunked and raw engines
// answer them alike (percentiles are histogram estimates on the planner,
// marked in Approx). The security and credential sections read their own
// small tables (secgw_violation aggregated in SQL; the credential
// inventory), never the request log, so every engine runs the same queries
// at the same frozen data cutoff.

// reportOrgAdmin refuses the admin-only families outside an administrator's
// whole-organization scope (reporting.Validate already requires the
// organization scope, which ResolveReportScope grants only to admins).
func reportOrgAdmin(scope reporting.Scope) error {
	if !scope.Admin || scope.UserID != "" || len(scope.TeamIDs) > 0 {
		return fmt.Errorf("security and credential reports are available to administrators for the whole organization")
	}
	return nil
}

// reportQueryEnd is the end of the interval a report reads: its period end,
// cut at the data cutoff.
func reportQueryEnd(r *reporting.Result) time.Time {
	if r.End.After(r.DataCutoff) {
		return r.DataCutoff
	}
	return r.End
}

// --- security and safety ---------------------------------------------------

// reportSecgwCheck names the check a finding came from. Child safety
// findings (the family policy) are content-safety rows with their own
// policy id; they are reported as their own check.
const reportSecgwCheck = `CASE WHEN policy_id = '` + SecgwFamilyPolicyID + `' THEN 'child_safety' ELSE kind END`

var reportSecgwCheckNames = map[string]string{
	"child_safety":                    "Child safety",
	string(SecgwCheckContentSafety):   "Content safety",
	string(SecgwCheckImageSafety):     "Image safety",
	string(SecgwCheckVideoSafety):     "Video safety",
	string(SecgwCheckPromptInjection): "Prompt injection",
	string(SecgwCheckPII):             "Personal data",
	string(SecgwCheckSecrets):         "Secrets",
	string(SecgwCheckTerms):           "Blocked terms",
	string(SecgwCheckShape):           "Request shape",
}

func reportSecgwCheckName(kind string) string {
	if n, ok := reportSecgwCheckNames[kind]; ok {
		return n
	}
	if kind == "" {
		return reportUnknown
	}
	return reportHumanize(kind)
}

// reportHumanize turns a lower-case slug ("sexual_content") into words
// ("Sexual content"); codes with capitals ("S1", "EMAIL") stay as they are.
func reportHumanize(slug string) string {
	if slug == "" || strings.ToLower(slug) != slug {
		return slug
	}
	text := strings.ReplaceAll(slug, "_", " ")
	return strings.ToUpper(text[:1]) + text[1:]
}

// Outcome columns of every security table, in order.
var reportSecgwValues = []reporting.Column{
	{Key: "findings", Label: "Findings", Unit: "count"},
	{Key: "blocked", Label: "Blocked", Unit: "count"},
	{Key: "redacted", Label: "Redacted", Unit: "count"},
	{Key: "observed", Label: "Observed only", Unit: "count"},
	{Key: "supported", Label: "Answered with support", Unit: "count"},
	{Key: "other_outcomes", Label: "Other outcomes", Unit: "count"},
}

type reportSecgwTally struct {
	dims map[string]string
	n    [6]int64
}

func (t *reportSecgwTally) add(action string, n int64) {
	t.n[0] += n
	switch action {
	case SecgwActionBlocked, SecgwActionStreamCut, "block":
		t.n[1] += n
	case SecgwActionRedacted:
		t.n[2] += n
	case SecgwActionObserved:
		t.n[3] += n
	case SecgwActionSupported:
		t.n[4] += n
	default:
		t.n[5] += n
	}
}

func (t *reportSecgwTally) values() map[string]*float64 {
	out := map[string]*float64{}
	for i, c := range reportSecgwValues {
		out[c.Key] = reportNumber(float64(t.n[i]))
	}
	return out
}

// reportSecgwFilter is the WHERE clause of a security section: the report
// interval, real findings (never the "checked" pass marker) and the
// person, service credential and model filters. Other filters cannot
// narrow findings; they are named in ignored.
func (s *Store) reportSecgwFilter(ctx context.Context, d reporting.Definition, from, to time.Time) (where string, args []any, ignored []string, err error) {
	clauses := []string{"created_at >= ?", "created_at < ?", "action <> ?"}
	args = []any{FormatTime(from), FormatTime(to), SecgwActionChecked}
	in := func(col string, values []string) {
		vals := []string{}
		for _, v := range values {
			if v == reportUnknown || v == "(none)" {
				v = ""
			}
			vals = append(vals, v)
		}
		vals = reportUnique(vals)
		clauses = append(clauses, col+" IN ("+placeholders(len(vals))+")")
		for _, v := range vals {
			args = append(args, v)
		}
	}
	keys := make([]string, 0, len(d.Filters))
	for k := range d.Filters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		values := d.Filters[k]
		switch k {
		case "user":
			in("user_id", values)
		case "service_token":
			in("service_token_id", values)
		case "model":
			// Findings record the name callers used; the report's model key
			// is the catalog id when there is one. The finding's request says
			// which model served it, whatever the model was called then.
			names, ids := append([]string(nil), values...), reportUnique(values)
			if err := s.scanIn(ctx, ids, func(scan func(...any) error) error {
				var name, display string
				if err := scan(&name, &display); err != nil {
					return err
				}
				names = append(names, name)
				if display != "" {
					names = append(names, display)
				}
				return nil
			}, `SELECT name, display_name FROM model WHERE id IN (`, ``); err != nil {
				return "", nil, nil, err
			}
			in("model_name", names)
			clauses[len(clauses)-1] = "(" + clauses[len(clauses)-1] + " OR EXISTS (SELECT 1 FROM usage_event e WHERE e.id = secgw_violation.usage_event_id AND e.model_id IN (" + placeholders(len(ids)) + ")))"
			args = append(args, toArgs(ids)...)
		default:
			ignored = append(ignored, k)
		}
	}
	return strings.Join(clauses, " AND "), args, ignored, nil
}

// reportSecgwTallies groups findings by exprs (and action) in SQL and folds
// each group into the tallies split returns for it (a finding naming two
// categories counts once in each). The result is in key order.
func (s *Store) reportSecgwTallies(ctx context.Context, exprs []string, where string, args []any, split func(keys []string) []map[string]string) ([]*reportSecgwTally, error) {
	ordinals := []string{}
	for i := range exprs {
		ordinals = append(ordinals, strconv.Itoa(i+1))
	}
	ordinals = append(ordinals, strconv.Itoa(len(exprs)+1))
	q := `SELECT ` + strings.Join(exprs, ", ") + `, action, COUNT(*) FROM secgw_violation WHERE ` + where + ` GROUP BY ` + strings.Join(ordinals, ", ")
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byKey := map[string]*reportSecgwTally{}
	for rows.Next() {
		keys := make([]string, len(exprs))
		dest := []any{}
		for i := range keys {
			dest = append(dest, &keys[i])
		}
		var action string
		var n int64
		dest = append(dest, &action, &n)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for _, dims := range split(keys) {
			k := reportDimsKey(dims)
			t := byKey[k]
			if t == nil {
				if len(byKey) >= reportMaxRows {
					return nil, fmt.Errorf("too many security groups; select a shorter period or narrower filters")
				}
				t = &reportSecgwTally{dims: dims}
				byKey[k] = t
			}
			t.add(action, n)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*reportSecgwTally, 0, len(keys))
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out, nil
}

// reportDimsKey is a stable key of a dimension map.
func reportDimsKey(dims map[string]string) string {
	keys := make([]string, 0, len(dims))
	for k := range dims {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(0)
		b.WriteString(dims[k])
		b.WriteByte(0)
	}
	return b.String()
}

// reportSecgwSection renders tallies as a table; byFindings sorts by
// findings (most first), otherwise the key order is kept.
func reportSecgwSection(id, title string, dims []reporting.Column, tallies []*reportSecgwTally, byFindings bool, notes ...string) reporting.Section {
	if byFindings {
		sort.SliceStable(tallies, func(i, j int) bool { return tallies[i].n[0] > tallies[j].n[0] })
	}
	rows := []reporting.Row{}
	for _, t := range tallies {
		rows = append(rows, reporting.Row{Dimensions: t.dims, Values: t.values()})
	}
	if len(rows) == 0 {
		notes = append(notes, "No security findings in this period.")
	}
	cols := append(append([]reporting.Column{}, dims...), reportSecgwValues...)
	return reporting.Section{ID: id, Title: title, Columns: cols, Rows: rows, Notes: notes}
}

// reportSecgwCategories splits a finding's rule id into its categories.
func reportSecgwCategories(rule string, termNames map[string]string) []string {
	out := []string{}
	for _, c := range strings.Split(rule, ",") {
		c = strings.TrimSpace(c)
		if n, ok := termNames[c]; ok {
			c = n
		} else {
			c = reportHumanize(c)
		}
		if c == "" {
			c = reportUnknown
		}
		out = append(out, c)
	}
	return reportUnique(out)
}

// reportSecurity adds the security and safety sections: Security Gateway
// findings (guardrail and classifier checks, child safety, image and video
// safety) by check, outcome, day, person, model and category. Counts and
// categories only: no matched text, prompts or replies are read.
func (s *Store) reportSecurity(ctx context.Context, r *reporting.Result, src reportSource, scope reporting.Scope) error {
	if err := reportOrgAdmin(scope); err != nil {
		return err
	}
	d := r.Definition
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return err
	}
	from, to := r.Start, reportQueryEnd(r)
	where, args, ignored, err := s.reportSecgwFilter(ctx, d, from, to)
	if err != nil {
		return err
	}
	if err := s.reportSecgwRetentionWarnings(ctx, r, from, to); err != nil {
		return err
	}
	common := []string{"Counts and categories only. Matched text, prompts and replies are never included."}
	if len(ignored) > 0 {
		common = append(common, "Only the person, service credential and model filters narrow these findings.")
	}
	one := func(keys []string, dim string, name func(string) string) []map[string]string {
		return []map[string]string{{dim: name(keys[0])}}
	}
	same := func(v string) string {
		if v == "" {
			return "(none)"
		}
		return v
	}
	termNames := map[string]string{}
	if rows, err := s.query(ctx, `SELECT id, name FROM secgw_term_list`); err == nil {
		for rows.Next() {
			var id, name string
			if rows.Scan(&id, &name) == nil {
				termNames[id] = name
			}
		}
		rows.Close()
	} else {
		return err
	}
	categories := func(keys []string) []map[string]string {
		out := []map[string]string{}
		for _, c := range reportSecgwCategories(keys[1], termNames) {
			out = append(out, map[string]string{"check": reportSecgwCheckName(keys[0]), "category": c})
		}
		return out
	}

	// Summary: findings, distinct requests and people, and the requests
	// the gateway blocked as the request log records them.
	var findings, requests, users int64
	if err := s.queryRow(ctx, `SELECT COUNT(*), COUNT(DISTINCT request_id), COUNT(DISTINCT CASE WHEN user_id <> '' THEN user_id END) FROM secgw_violation WHERE `+where, args...).Scan(&findings, &requests, &users); err != nil {
		return err
	}
	outcomes, err := s.reportSecgwTallies(ctx, []string{reportSecgwCheck}, where, args, func(k []string) []map[string]string { return one(k, "check", reportSecgwCheckName) })
	if err != nil {
		return err
	}
	total := &reportSecgwTally{}
	for _, t := range outcomes {
		for i := range t.n {
			total.n[i] += t.n[i]
		}
	}
	totals, _, err := src.totals(ctx, []string{"security_blocks"})
	if err != nil {
		return err
	}
	summary := total.values()
	summary["requests_with_findings"] = reportNumber(float64(requests))
	summary["users_affected"] = reportNumber(float64(users))
	summary["blocked_requests"] = totals["security_blocks"]
	r.Sections = append(r.Sections, reporting.Section{ID: "security_summary", Title: "Security and safety summary",
		Columns: append(append([]reporting.Column{}, reportSecgwValues...),
			reporting.Column{Key: "requests_with_findings", Label: "Requests with findings", Unit: "count"},
			reporting.Column{Key: "users_affected", Label: "People with findings", Unit: "count"},
			reporting.Column{Key: "blocked_requests", Label: "Requests blocked (request log)", Unit: "count"}),
		Rows:  []reporting.Row{{Dimensions: map[string]string{}, Values: summary}},
		Notes: append([]string{"A finding is one check that matched one request; a request can have several. Requests blocked comes from the request log and follows every report filter."}, common...)})

	r.Sections = append(r.Sections, reportSecgwSection("security_outcomes", "Outcomes by check", []reporting.Column{{Key: "check", Label: "Check"}}, outcomes, true, common...))

	// Over time: local calendar days need the minute when the report's
	// timezone is not a whole number of hours from UTC.
	width, layout := 13, "2006-01-02T15"
	for t := from; t.Before(to); t = t.Add(24 * time.Hour) {
		if _, off := t.In(loc).Zone(); off%3600 != 0 {
			width, layout = 16, "2006-01-02T15:04"
			break
		}
	}
	if _, off := to.In(loc).Zone(); off%3600 != 0 {
		width, layout = 16, "2006-01-02T15:04"
	}
	trend, err := s.reportSecgwTallies(ctx, []string{"substr(created_at, 1, " + strconv.Itoa(width) + ")", reportSecgwCheck}, where, args, func(k []string) []map[string]string {
		day := reportUnknown
		if at, err := time.Parse(layout, k[0]); err == nil {
			day = at.In(loc).Format("2006-01-02")
		}
		return []map[string]string{{"day": day, "check": reportSecgwCheckName(k[1])}}
	})
	if err != nil {
		return err
	}
	r.Sections = append(r.Sections, reportSecgwSection("security_trend", "Findings over time", []reporting.Column{{Key: "day", Label: "Day"}, {Key: "check", Label: "Check"}}, trend, false,
		append([]string{"Days use the report timezone."}, common...)...))

	people, err := s.reportSecgwTallies(ctx, []string{"user_id"}, where, args, func(k []string) []map[string]string { return one(k, "user", same) })
	if err != nil {
		return err
	}
	r.Sections = append(r.Sections, reportSecgwSection("security_users", "Findings by person", []reporting.Column{{Key: "user", Label: "Person"}}, people, true,
		append([]string{"(none) is traffic sent with a service credential."}, common...)...))

	models, err := s.reportSecgwTallies(ctx, []string{"model_name"}, where, args, func(k []string) []map[string]string { return one(k, "model_name", same) })
	if err != nil {
		return err
	}
	r.Sections = append(r.Sections, reportSecgwSection("security_models", "Findings by model", []reporting.Column{{Key: "model_name", Label: "Model"}}, models, true, common...))

	cats, err := s.reportSecgwTallies(ctx, []string{reportSecgwCheck, "rule_id"}, where, args, categories)
	if err != nil {
		return err
	}
	catNote := "A finding can name more than one category, so category rows can add up to more than the total."
	r.Sections = append(r.Sections, reportSecgwSection("security_categories", "Findings by category", []reporting.Column{{Key: "check", Label: "Check"}, {Key: "category", Label: "Category"}}, cats, true,
		append([]string{catNote}, common...)...))

	child, err := s.reportSecgwTallies(ctx, []string{reportSecgwCheck, "rule_id"}, where+` AND policy_id = ?`, append(append([]any{}, args...), SecgwFamilyPolicyID), func(k []string) []map[string]string {
		out := []map[string]string{}
		for _, c := range categories(k) {
			out = append(out, map[string]string{"category": c["category"]})
		}
		return out
	})
	if err != nil {
		return err
	}
	r.Sections = append(r.Sections, reportSecgwSection("security_child", "Child safety outcomes", []reporting.Column{{Key: "category", Label: "Category"}}, child, true,
		append([]string{"Child safety findings from people under a child safety profile. Answered with support means the person got a supportive reply and their parent was told.", catNote}, common...)...))

	media, err := s.reportSecgwTallies(ctx, []string{reportSecgwCheck, "rule_id"}, where+` AND kind IN (?, ?)`, append(append([]any{}, args...), string(SecgwCheckImageSafety), string(SecgwCheckVideoSafety)), categories)
	if err != nil {
		return err
	}
	r.Sections = append(r.Sections, reportSecgwSection("security_media", "Image and video safety outcomes", []reporting.Column{{Key: "check", Label: "Check"}, {Key: "category", Label: "Category"}}, media, true,
		append([]string{"Pictures and videos that models sent back, judged by category.", catNote}, common...)...))
	return nil
}

// --- provider reliability (SLA) --------------------------------------------

// reportSLAGroupings are the questions the SLA family asks the source; the
// planner prefetches them (reportSectionGroupings).
var reportSLAGroupings = [][2][]string{
	{{"upstream", reportHandledDim, "status"}, {"requests"}},
	{{"upstream", reportHandledDim}, {"requests", "latency_p95_ms"}},
	{{"upstream", "day", reportHandledDim, "status"}, {"requests"}},
	{{"upstream", "day", reportHandledDim}, {"requests", "latency_p95_ms"}},
}

// reportHandledDim is an internal dimension (not offered in the catalog):
// whether a request says anything about its provider. Janus's own refusals
// carry the id of the provider they were meant for, and a request the caller
// stopped neither succeeded nor failed.
const reportHandledDim = "provider_handled"

const (
	reportHandledYes = "yes"
	reportHandledNo  = "no"
)

// reportProviderHandled is false for a request Janus refused itself (policy
// codes: quota, rate limit, security, access), could not check (its own
// server_error) or that the caller stopped. A stream Janus cut after the
// provider answered keeps its 200 and stays in.
func reportProviderHandled(status int, code string) bool {
	if status == HTTPStatusStopped {
		return false
	}
	return status < 400 || (!strings.HasPrefix(code, "policy.") && code != "server_error")
}

type reportSLAGroup struct {
	dims                                      map[string]string
	requests, completed, serverErrors, errors float64
	p95                                       *float64
	approx                                    *reporting.Approx
}

// reportSLAGroups folds the (dims + status) request counts and the dims
// p95 rows into SLA groups, leaving out requests no provider handled: those
// without a provider and those reportProviderHandled rejects.
func reportSLAGroups(ctx context.Context, src reportSource, dims []string) ([]*reportSLAGroup, float64, error) {
	counts, err := src.rows(ctx, append(append([]string{}, dims...), reportHandledDim, "status"), []string{"requests"})
	if err != nil {
		return nil, 0, err
	}
	lat, err := src.rows(ctx, append(append([]string{}, dims...), reportHandledDim), []string{"requests", "latency_p95_ms"})
	if err != nil {
		return nil, 0, err
	}
	key := func(row reporting.Row) string {
		parts := []string{}
		for _, d := range dims {
			parts = append(parts, row.Dimensions[d])
		}
		return strings.Join(parts, "\x00")
	}
	groups := map[string]*reportSLAGroup{}
	var skipped float64
	for _, row := range counts {
		n := 0.
		if v := row.Values["requests"]; v != nil {
			n = *v
		}
		if row.Dimensions["upstream"] == reportUnknown || row.Dimensions[reportHandledDim] != reportHandledYes {
			skipped += n
			continue
		}
		k := key(row)
		g := groups[k]
		if g == nil {
			dd := map[string]string{}
			for _, d := range dims {
				dd[d] = row.Dimensions[d]
			}
			g = &reportSLAGroup{dims: dd}
			groups[k] = g
		}
		g.requests += n
		status, _ := strconv.Atoi(row.Dimensions["status"])
		if status != 0 {
			g.completed += n
		}
		if status >= 400 {
			g.errors += n
		}
		if status >= 500 {
			g.serverErrors += n
		}
	}
	for _, row := range lat {
		if row.Dimensions[reportHandledDim] != reportHandledYes {
			continue
		}
		if g := groups[key(row)]; g != nil {
			g.p95 = row.Values["latency_p95_ms"]
			if a, ok := row.Approx["latency_p95_ms"]; ok {
				a := a
				g.approx = &a
			}
		}
	}
	out := make([]*reportSLAGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return reportDimsKey(out[i].dims) < reportDimsKey(out[j].dims) })
	return out, skipped, nil
}

// row renders an SLA group against the targets.
func (g *reportSLAGroup) row(availTarget, latTarget float64) (reporting.Row, bool) {
	avail := reportRatio(g.completed-g.serverErrors, g.completed)
	values := map[string]*float64{
		"requests": reportNumber(g.requests), "completed_requests": reportNumber(g.completed), "server_errors": reportNumber(g.serverErrors),
		"errors": reportNumber(g.errors), "availability": avail, "error_rate": reportRatio(g.errors, g.completed), "latency_p95_ms": g.p95,
		"availability_breach": nil, "latency_breach": nil,
	}
	dims := map[string]string{}
	for k, v := range g.dims {
		dims[k] = v
	}
	availBad, latBad := false, false
	if avail != nil {
		availBad = *avail*100 < availTarget-1e-9
		values["availability_breach"] = reportFlag(availBad)
	}
	if g.p95 != nil {
		latBad = *g.p95 > latTarget
		values["latency_breach"] = reportFlag(latBad)
	}
	switch {
	case avail == nil && g.p95 == nil:
		dims["sla_status"] = "No finished requests"
	case availBad && latBad:
		dims["sla_status"] = "Below both targets"
	case availBad:
		dims["sla_status"] = "Availability below target"
	case latBad:
		dims["sla_status"] = "Latency over target"
	default:
		dims["sla_status"] = "Meets targets"
	}
	row := reporting.Row{Dimensions: dims, Values: values}
	if g.approx != nil {
		row.Approx = map[string]reporting.Approx{"latency_p95_ms": *g.approx}
	}
	return row, availBad || latBad
}

func reportFlag(b bool) *float64 {
	if b {
		return reportNumber(1)
	}
	return reportNumber(0)
}

var reportSLAColumns = []reporting.Column{
	{Key: "sla_status", Label: "Status"},
	{Key: "requests", Label: "Requests", Unit: "count"},
	{Key: "completed_requests", Label: "Finished requests", Unit: "count"},
	{Key: "server_errors", Label: "Server errors (5xx)", Unit: "count"},
	{Key: "errors", Label: "Errors (400 and above)", Unit: "count"},
	{Key: "availability", Label: "Availability", Unit: "ratio"},
	{Key: "error_rate", Label: "Error rate", Unit: "ratio"},
	{Key: "latency_p95_ms", Label: "95th-percentile latency", Unit: "ms"},
	{Key: "availability_breach", Label: "Availability below target (1 = yes)", Unit: "count"},
	{Key: "latency_breach", Label: "Latency over target (1 = yes)", Unit: "count"},
}

// reportProviderSLA adds availability, error rate and p95 latency per
// upstream (and per upstream and day) against the definition's targets.
func reportProviderSLA(ctx context.Context, r *reporting.Result, src reportSource) error {
	availTarget, latTarget := reporting.SLATargets(r.Definition)
	notes := []string{
		"Availability is the share of finished requests without a server error (HTTP 5xx). Error rate counts every status of 400 or more, including requests the caller got wrong. Requests that never finished are left out of both.",
		"Targets: availability " + strconv.FormatFloat(availTarget, 'f', -1, 64) + "%, 95th-percentile latency " + strconv.FormatFloat(latTarget, 'f', -1, 64) + " ms. Fast reports estimate the latency from hourly summaries and flag a breach from the estimate.",
	}
	groups, skipped, err := reportSLAGroups(ctx, src, []string{"upstream"})
	if err != nil {
		return err
	}
	if skipped > 0 {
		notes = append(notes, "Requests Janus refused itself (for example over a quota or blocked by a security check) and requests the caller stopped are left out: they say nothing about the provider.")
	}
	rows := []reporting.Row{}
	breaching := 0
	var completed, server float64
	for _, g := range groups {
		row, bad := g.row(availTarget, latTarget)
		if bad {
			breaching++
		}
		completed += g.completed
		server += g.serverErrors
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].Values["availability"], rows[j].Values["availability"]
		if (a == nil) != (b == nil) {
			return b == nil
		}
		return a != nil && *a < *b
	})
	days, _, err := reportSLAGroups(ctx, src, []string{"upstream", "day"})
	if err != nil {
		return err
	}
	if len(days) > reportMaxRows {
		return fmt.Errorf("too many provider days; select a shorter period")
	}
	dayRows := []reporting.Row{}
	breachDays := 0
	for _, g := range days {
		row, bad := g.row(availTarget, latTarget)
		if bad {
			breachDays++
		}
		delete(row.Values, "errors")
		delete(row.Values, "error_rate")
		dayRows = append(dayRows, row)
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "provider_sla_summary", Title: "Provider SLA summary",
		Columns: []reporting.Column{
			{Key: "availability_target", Label: "Availability target", Unit: "ratio"},
			{Key: "latency_p95_target_ms", Label: "95th-percentile latency target", Unit: "ms"},
			{Key: "upstreams", Label: "Providers", Unit: "count"},
			{Key: "upstreams_breaching", Label: "Providers missing a target", Unit: "count"},
			{Key: "breach_days", Label: "Provider days missing a target", Unit: "count"},
			{Key: "availability", Label: "Overall availability", Unit: "ratio"},
		},
		Rows: []reporting.Row{{Dimensions: map[string]string{}, Values: map[string]*float64{
			"availability_target": reportNumber(availTarget / 100), "latency_p95_target_ms": reportNumber(latTarget),
			"upstreams": reportNumber(float64(len(groups))), "upstreams_breaching": reportNumber(float64(breaching)),
			"breach_days": reportNumber(float64(breachDays)), "availability": reportRatio(completed-server, completed),
		}}},
		Notes: notes})
	if len(rows) == 0 {
		notes = append(notes, "No matching recorded requests in this interval.")
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "provider_sla", Title: "Provider SLA", Columns: append([]reporting.Column{{Key: "upstream", Label: "Provider"}}, reportSLAColumns...), Rows: rows, Notes: notes})
	dayCols := []reporting.Column{{Key: "upstream", Label: "Provider"}, {Key: "day", Label: "Day"}}
	for _, c := range reportSLAColumns {
		if c.Key != "errors" && c.Key != "error_rate" {
			dayCols = append(dayCols, c)
		}
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "provider_sla_days", Title: "Provider SLA by day", Columns: dayCols, Rows: dayRows,
		Notes: []string{"Days use the report timezone. Each day is measured against the same targets."}})
	return nil
}

// --- model migration impact --------------------------------------------------

var reportMigrationMetrics = []string{"requests", "cost_usd", "tokens_in", "tokens_out", "success_rate", "latency_p50_ms", "latency_p95_ms"}

var reportMigrationColumns = []reporting.Column{
	{Key: "phase", Label: "Period"},
	{Key: "model", Label: "Model"},
	{Key: "requests", Label: "Requests", Unit: "count"},
	{Key: "requests_per_day", Label: "Requests per day", Unit: "count"},
	{Key: "cost_usd", Label: "Recorded cost (USD)", Unit: "USD"},
	{Key: "cost_per_request_usd", Label: "Cost per request (USD)", Unit: "USD", PerUnit: true},
	{Key: "tokens_per_request", Label: "Tokens per request", Unit: "tokens"},
	{Key: "latency_p50_ms", Label: "Median latency", Unit: "ms"},
	{Key: "latency_p95_ms", Label: "95th-percentile latency", Unit: "ms"},
	{Key: "error_rate", Label: "Error rate", Unit: "ratio"},
}

type reportMigrationSide struct {
	values map[string]*float64
	approx map[string]reporting.Approx
}

// reportMigration compares the model moved from before the change date
// with the model moved to after it (and shows both models in both periods,
// so traffic left on the old model is visible).
func reportMigration(ctx context.Context, r *reporting.Result, src reportSource) error {
	from, to, at, ok := reporting.MigrationChange(r.Definition)
	changeCols := []reporting.Column{
		{Key: "cost_per_request_change", Label: "Cost per request change", Unit: "ratio"},
		{Key: "latency_p50_change_ms", Label: "Median latency change", Unit: "ms"},
		{Key: "latency_p95_change_ms", Label: "95th-percentile latency change", Unit: "ms"},
		{Key: "error_rate_change", Label: "Error rate change", Unit: "ratio"},
		{Key: "traffic_moved", Label: "Share of traffic on the new model after the change", Unit: "ratio"},
	}
	if !ok {
		r.Sections = append(r.Sections, reporting.Section{ID: "migration", Title: "Model migration impact", Columns: reportMigrationColumns, Rows: []reporting.Row{},
			Notes: []string{"Choose the model you moved from, the model you moved to and the change date to see this comparison."}})
		return nil
	}
	start, end := r.Start, reportQueryEnd(r)
	notes := []string{
		"Before: from the report start to the change date. After: from the change date to the report end. Per-day, per-request and rate values make periods of different lengths comparable.",
		"Fast reports estimate latency from hourly summaries.",
	}
	if !at.After(start) || !at.Before(end) {
		notes = append(notes, "The change date is outside the report period, so one side has no data. Choose a period that includes the change date.")
	}
	clip := func(t time.Time) time.Time {
		if t.Before(start) {
			return start
		}
		if t.After(end) {
			return end
		}
		return t
	}
	phases := []struct {
		name     string
		from, to time.Time
	}{{"Before", start, clip(at)}, {"After", clip(at), end}}
	side := map[string]reportMigrationSide{}
	rows := []reporting.Row{}
	for _, p := range phases {
		for _, model := range []string{from, to} {
			values := map[string]*float64{}
			approx := map[string]reporting.Approx{}
			for _, c := range reportMigrationColumns[2:] {
				values[c.Key] = nil
			}
			if p.to.After(p.from) {
				w, err := src.window(ctx, p.from, p.to, "organization", "", model)
				if err != nil {
					return err
				}
				m := w.metrics(reportMigrationMetrics)
				if w.approx != nil {
					for k, a := range w.approx(reportMigrationMetrics) {
						if k == "latency_p50_ms" || k == "latency_p95_ms" {
							approx[k] = a
						}
					}
				}
				n := *m["requests"]
				values["requests"] = m["requests"]
				values["requests_per_day"] = reportRatio(n, p.to.Sub(p.from).Hours()/24)
				values["cost_usd"] = m["cost_usd"]
				if m["cost_usd"] != nil {
					values["cost_per_request_usd"] = reportRatio(*m["cost_usd"], n)
				}
				values["tokens_per_request"] = reportRatio(*m["tokens_in"]+*m["tokens_out"], n)
				values["latency_p50_ms"] = m["latency_p50_ms"]
				values["latency_p95_ms"] = m["latency_p95_ms"]
				if sr := m["success_rate"]; sr != nil {
					values["error_rate"] = reportNumber(1 - *sr)
				}
			}
			row := reporting.Row{Dimensions: map[string]string{"phase": p.name, "model": model}, Values: values}
			if len(approx) > 0 {
				row.Approx = approx
			}
			side[p.name+"\x00"+model] = reportMigrationSide{values, approx}
			rows = append(rows, row)
		}
	}
	before, after := side["Before\x00"+from], side["After\x00"+to]
	diff := func(k string) (*float64, *reporting.Approx) {
		a, b := after.values[k], before.values[k]
		if a == nil || b == nil {
			return nil, nil
		}
		v := reportNumber(*a - *b)
		aa, aok := after.approx[k]
		ba, bok := before.approx[k]
		if !aok && !bok {
			return v, nil
		}
		if !aok {
			aa = reporting.Approx{Low: *a, High: *a}
		}
		if !bok {
			ba = reporting.Approx{Low: *b, High: *b}
		}
		return v, &reporting.Approx{Low: aa.Low - ba.High, High: aa.High - ba.Low}
	}
	change := map[string]*float64{}
	changeApprox := map[string]reporting.Approx{}
	if a, b := after.values["cost_per_request_usd"], before.values["cost_per_request_usd"]; a != nil && b != nil && *b > 0 {
		change["cost_per_request_change"] = reportNumber((*a - *b) / *b)
	} else {
		change["cost_per_request_change"] = nil
	}
	for _, k := range []string{"latency_p50", "latency_p95"} {
		v, a := diff(k + "_ms")
		change[k+"_change_ms"] = v
		if a != nil {
			changeApprox[k+"_change_ms"] = *a
		}
	}
	change["error_rate_change"], _ = diff("error_rate")
	moved, old := side["After\x00"+to].values["requests"], side["After\x00"+from].values["requests"]
	change["traffic_moved"] = nil
	if moved != nil && old != nil {
		change["traffic_moved"] = reportRatio(*moved, *moved+*old)
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "migration", Title: "Model migration impact", Columns: reportMigrationColumns, Rows: rows, Notes: notes})
	row := reporting.Row{Dimensions: map[string]string{}, Values: change}
	if len(changeApprox) > 0 {
		row.Approx = changeApprox
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "migration_change", Title: "Change after the migration", Columns: changeCols, Rows: []reporting.Row{row},
		Notes: []string{"Compares the new model after the change with the old model before it. Latency changes are in milliseconds; a negative value is faster. Rate changes are in percentage points."}})
	return nil
}

// --- unused credentials ------------------------------------------------------

type reportCredential struct {
	kind, id, name, owner string
	created, lastUsed     time.Time
}

// reportCredentials lists active API keys, service credentials and
// directory sync tokens not used for the definition's number of days (or
// never used), with owner, creation and last use. It is an inventory at the
// report's data cutoff: the period and filters do not narrow it.
func (s *Store) reportCredentials(ctx context.Context, r *reporting.Result, scope reporting.Scope) error {
	if err := reportOrgAdmin(scope); err != nil {
		return err
	}
	loc, err := time.LoadLocation(r.Definition.Timezone)
	if err != nil {
		return err
	}
	now := r.DataCutoff
	days := reporting.CredentialStaleDays(r.Definition)
	cutoff := now.AddDate(0, 0, -days)
	all := []reportCredential{}
	read := func(kind, q string, scan func(scan func(...any) error) (reportCredential, string, error)) error {
		rows, err := s.query(ctx, q)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, expires, err := scan(rows.Scan)
			if err != nil {
				return err
			}
			c.kind = kind
			if c.created.After(now) || (expires != "" && !ParseTime(expires).After(now)) {
				continue
			}
			all = append(all, c)
		}
		return rows.Err()
	}
	named := func(name, prefix, fallback string) string {
		if strings.TrimSpace(name) == "" {
			name = fallback
		}
		if prefix != "" {
			name += " · " + prefix + "…"
		}
		return name
	}
	if err := read("API key", `SELECT id, user_id, prefix, description, created_at, last_used_at FROM api_token WHERE kind = '' AND revoked_at = ''`, func(scan func(...any) error) (reportCredential, string, error) {
		var c reportCredential
		var prefix, desc, created, used string
		err := scan(&c.id, &c.owner, &prefix, &desc, &created, &used)
		c.name, c.created, c.lastUsed = named(desc, prefix, "API key"), ParseTime(created), reportOptTime(used)
		return c, "", err
	}); err != nil {
		return err
	}
	if err := read("Service credential", `SELECT id, name, prefix, created_by_user_id, created_at, last_used_at, expires_at FROM service_token WHERE revoked_at = ''`, func(scan func(...any) error) (reportCredential, string, error) {
		var c reportCredential
		var name, prefix, created, used, expires string
		err := scan(&c.id, &name, &prefix, &c.owner, &created, &used, &expires)
		c.name, c.created, c.lastUsed = named(name, prefix, "Service credential"), ParseTime(created), reportOptTime(used)
		return c, expires, err
	}); err != nil {
		return err
	}
	if err := read("Directory sync token", `SELECT id, name, prefix, created_at, last_used_at, expires_at FROM scim_token WHERE revoked_at = ''`, func(scan func(...any) error) (reportCredential, string, error) {
		var c reportCredential
		var name, prefix, created, used, expires string
		err := scan(&c.id, &name, &prefix, &created, &used, &expires)
		c.name, c.created, c.lastUsed = named(name, prefix, "Directory sync token"), ParseTime(created), reportOptTime(used)
		return c, expires, err
	}); err != nil {
		return err
	}
	type listed struct {
		c      reportCredential
		unused float64
	}
	stale := []listed{}
	never := 0
	for _, c := range all {
		if !c.lastUsed.IsZero() && !c.lastUsed.Before(cutoff) {
			continue
		}
		since := c.lastUsed
		if since.IsZero() {
			never++
			since = c.created
		}
		stale = append(stale, listed{c, math.Floor(now.Sub(since).Hours() / 24)})
	}
	if len(stale) > reportMaxRows {
		return fmt.Errorf("too many unused credentials to list")
	}
	sort.Slice(stale, func(i, j int) bool {
		a, b := stale[i], stale[j]
		if a.unused != b.unused {
			return a.unused > b.unused
		}
		if a.c.kind != b.c.kind {
			return a.c.kind < b.c.kind
		}
		if a.c.name != b.c.name {
			return a.c.name < b.c.name
		}
		return a.c.id < b.c.id
	})
	rows := []reporting.Row{}
	for _, x := range stale {
		c := x.c
		owner := c.owner
		if owner == "" {
			owner = "(none)"
		}
		last, status := "Never", "Never used"
		if !c.lastUsed.IsZero() {
			last = c.lastUsed.In(loc).Format("2006-01-02")
			status = "Not used in " + strconv.Itoa(days) + "+ days"
		}
		rows = append(rows, reporting.Row{
			Dimensions: map[string]string{"credential_type": c.kind, "credential_name": c.name, "user": owner, "created": c.created.In(loc).Format("2006-01-02"), "last_used": last, "status": status},
			Values:     map[string]*float64{"days_unused": reportNumber(x.unused), "age_days": reportNumber(math.Floor(now.Sub(c.created).Hours() / 24))},
		})
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "credentials_summary", Title: "Credential summary",
		Columns: []reporting.Column{
			{Key: "active_credentials", Label: "Active credentials", Unit: "count"},
			{Key: "unused_credentials", Label: "Not used in the set number of days", Unit: "count"},
			{Key: "never_used_credentials", Label: "Never used", Unit: "count"},
			{Key: "stale_days", Label: "Days without use", Unit: "count"},
		},
		Rows: []reporting.Row{{Dimensions: map[string]string{}, Values: map[string]*float64{
			"active_credentials": reportNumber(float64(len(all))), "unused_credentials": reportNumber(float64(len(stale) - never)),
			"never_used_credentials": reportNumber(float64(never)), "stale_days": reportNumber(float64(days)),
		}}},
		Notes: []string{"Revoked and expired credentials are left out. This list shows credentials as of the report time; the report period and filters do not change it."}})
	notes := []string{"Days since last use counts from creation for a credential never used. Consider revoking credentials nobody needs."}
	if len(rows) == 0 {
		notes = append(notes, "Every active credential was used recently.")
	}
	r.Sections = append(r.Sections, reporting.Section{ID: "credentials", Title: "Unused credentials",
		Columns: []reporting.Column{
			{Key: "credential_type", Label: "Type"}, {Key: "credential_name", Label: "Name"}, {Key: "user", Label: "Owner"},
			{Key: "created", Label: "Created"}, {Key: "last_used", Label: "Last used"}, {Key: "status", Label: "Status"},
			{Key: "days_unused", Label: "Days since last use", Unit: "count"}, {Key: "age_days", Label: "Age in days", Unit: "count"},
		},
		Rows: rows, Notes: notes})
	return nil
}

// reportOptTime parses an optional stored time ("" is zero).
func reportOptTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	return ParseTime(s)
}
