package store

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/reporting"
)

// reportPredicate is the SQL form of a report's period, scope and filters
// over "usage_event u LEFT JOIN reporting_usage_snapshot f".
//
// Every filter is pushed into SQL so the row cap, the time spent and the
// memory used depend on the matching rows only. Most dimensions translate
// exactly. These rely on how Janus writes the rows (all IDs come from
// NewID, so they contain no commas, quotes or surrounding spaces):
//   - usage_event.team_ids is strings.Join(distinct team IDs, ",");
//   - reporting_usage_snapshot.group_ids is json.Marshal([]string) of
//     distinct group IDs.
//
// Calendar buckets (day, week, month) are the exception: SQL narrows to a
// widened instant range and recheck names the dimensions reportFacts must
// re-apply in Go with reportDimension, which follows the zone's rules.
type reportPredicate struct {
	where   string
	args    []any
	recheck []string
}

const reportJSONStringSep = `","`

// sqlContains renders "needle occurs in haystack" with a case-sensitive,
// pattern-free test (SQLite's LIKE ignores ASCII case; Go does not).
func (s *Store) sqlContains(haystack string) string {
	if s.dialect == DialectPostgres {
		return "strpos(" + haystack + ", ?) > 0"
	}
	return "instr(" + haystack + ", ?) > 0"
}

// reportTeamAnyCol matches rows whose team-list column col holds any of ids
// as an exact token. PostgreSQL uses an array overlap, which a GIN index on
// string_to_array(team_ids, ',') can serve.
func (s *Store) reportTeamAnyCol(col string, ids []string) (string, []any) {
	clean := []any{}
	for _, id := range ids {
		if id != "" && !strings.Contains(id, ",") {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return "1=0", nil
	}
	if s.dialect == DialectPostgres {
		return "string_to_array(" + col + ", ',') && ARRAY[" + placeholders(len(clean)) + "]::text[]", clean
	}
	parts := make([]string, len(clean))
	args := make([]any, len(clean))
	for i, id := range clean {
		parts[i] = s.sqlContains("',' || " + col + " || ','")
		args[i] = "," + id.(string) + ","
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

func (s *Store) reportPredicate(start, end time.Time, scope reporting.Scope, d reporting.Definition, loc *time.Location) reportPredicate {
	p := s.reportScopePredicate(reportRawCols, scope, d, loc)
	if p.where == "1=1" {
		p.where = "u.created_at >= ? AND u.created_at < ?"
	} else {
		p.where = "u.created_at >= ? AND u.created_at < ? AND " + p.where
	}
	p.args = append([]any{FormatTime(start), FormatTime(end)}, p.args...)
	return p
}

// reportCols names the SQL expressions a report predicate reads: the raw
// log (usage_event u LEFT JOIN reporting_usage_snapshot f) or the hourly
// cube (report_cube_hourly src).
type reportCols struct {
	user, serviceToken, upstream, requestedModel, modality, clientApp, errorCode, endpoint string
	family, provider, hosting, project, center                                             string
	modelID, modelName, status, teamIDs, groupsKnown, groupIDs, createdAt                  string
	// billing is the cube's billing_source column; "" derives the billing
	// source from subscription_id and model_name (raw log).
	billing string
}

var reportRawCols = reportCols{
	user: "u.user_id", serviceToken: "u.service_token_id", upstream: "u.upstream_id", requestedModel: "u.requested_model_name",
	modality: "u.modality", clientApp: "u.client_app", errorCode: "u.error_code", endpoint: "u.endpoint_path",
	family: "COALESCE(f.model_family, '')", provider: "COALESCE(f.provider, '')", hosting: "COALESCE(f.hosting, '')",
	project: "COALESCE(f.project, '')", center: "COALESCE(f.cost_center, '')",
	modelID: "u.model_id", modelName: "u.model_name", status: "u.http_status", teamIDs: "u.team_ids",
	groupsKnown: "COALESCE(f.groups_known, 0)", groupIDs: "COALESCE(f.group_ids, '[]')", createdAt: "u.created_at",
}

// reportCubeCols reads report_cube_hourly aliased src. createdAt is the
// hour bucket: calendar filters widen their range by a day, so every hour
// holding a matching request is kept, and the planner rechecks.
var reportCubeCols = reportCols{
	user: "src.user_id", serviceToken: "src.service_token_id", upstream: "src.upstream_id", requestedModel: "src.requested_model_name",
	modality: "src.modality", clientApp: "src.client_app", errorCode: "src.error_code", endpoint: "src.endpoint_path",
	family: "src.model_family", provider: "src.provider", hosting: "src.hosting", project: "src.project", center: "src.cost_center",
	modelID: "src.model_id", modelName: "src.model_name", status: "src.http_status", teamIDs: "src.team_ids",
	groupsKnown: "src.groups_known", groupIDs: "src.group_ids", createdAt: "src.bucket", billing: "src.billing_source",
}

// reportScopePredicate renders scope and filters (no period) over c.
func (s *Store) reportScopePredicate(c reportCols, scope reporting.Scope, d reporting.Definition, loc *time.Location) reportPredicate {
	where := []string{}
	args := []any{}
	add := func(clause string, a ...any) {
		where = append(where, clause)
		args = append(args, a...)
	}
	if scope.UserID != "" {
		add(c.user+" = ?", scope.UserID)
	}
	if len(scope.TeamIDs) > 0 {
		clause, a := s.reportTeamAnyCol(c.teamIDs, scope.TeamIDs)
		add(clause, a...)
	}
	dims := make([]string, 0, len(d.Filters))
	for dim, wanted := range d.Filters {
		if len(wanted) > 0 {
			dims = append(dims, dim)
		}
	}
	sort.Strings(dims) // stable SQL text for plan caching and tests
	p := reportPredicate{}
	for _, dim := range dims {
		clause, a, recheck := s.reportFilterClauseCols(c, dim, d.Filters[dim], d.GroupMode, loc)
		add(clause, a...)
		if recheck {
			p.recheck = append(p.recheck, dim)
		}
	}
	p.where = strings.Join(where, " AND ")
	if p.where == "" {
		p.where = "1=1"
	}
	p.args = args
	return p
}

// reportFilterClause renders one "dimension is any of wanted" filter with the
// exact semantics of reportIntersects(reportDimension(f, dim, loc), wanted).
// Values reportDimension can never produce ("" and values that cannot be a
// token of the dimension) are dropped rather than matched.
func (s *Store) reportFilterClause(dim string, wanted []string, groupMode string, loc *time.Location) (string, []any, bool) {
	return s.reportFilterClauseCols(reportRawCols, dim, wanted, groupMode, loc)
}

// reportFilterClauseCols is reportFilterClause over the columns c.
func (s *Store) reportFilterClauseCols(c reportCols, dim string, wanted []string, groupMode string, loc *time.Location) (string, []any, bool) {
	unknown := false
	values := []string{}
	for _, v := range wanted {
		if v == reportUnknown {
			unknown = true
		}
		if v != "" && utf8.ValidString(v) {
			values = append(values, v)
		}
	}
	anyOf := func(parts []string) string {
		if len(parts) == 0 {
			return "1=0"
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	in := func(col string, vals []string) (string, []any) {
		a := make([]any, len(vals))
		for i, v := range vals {
			a[i] = v
		}
		return col + " IN (" + placeholders(len(vals)) + ")", a
	}
	// column renders a plain text dimension whose empty value reads as
	// "(unknown)".
	column := func(col string) (string, []any, bool) {
		parts := []string{}
		args := []any{}
		if len(values) > 0 {
			c, a := in(col, values)
			parts = append(parts, c)
			args = append(args, a...)
		}
		if unknown {
			parts = append(parts, col+" = ''")
		}
		return anyOf(parts), args, false
	}
	switch dim {
	case "user":
		return column(c.user)
	case "upstream":
		return column(c.upstream)
	case "requested_model":
		return column(c.requestedModel)
	case "modality":
		return column(c.modality)
	case "client_app":
		return column(c.clientApp)
	case "service_token":
		return column(c.serviceToken)
	case "error":
		return column(c.errorCode)
	case "endpoint":
		return column(c.endpoint)
	case "model_family":
		return column(c.family)
	case "provider":
		return column(c.provider)
	case "hosting":
		return column(c.hosting)
	case "project":
		return column(c.project)
	case "cost_center":
		return column(c.center)
	case "model":
		// The model is model_id, or model_name when the id is empty.
		parts := []string{}
		args := []any{}
		if len(values) > 0 {
			clause, a := in(c.modelID, values)
			parts = append(parts, clause)
			args = append(args, a...)
			clause, a = in(c.modelName, values)
			parts = append(parts, "("+c.modelID+" = '' AND "+clause+")")
			args = append(args, a...)
		}
		if unknown {
			parts = append(parts, "("+c.modelID+" = '' AND "+c.modelName+" = '')")
		}
		return anyOf(parts), args, false
	case "status":
		codes := []any{}
		for _, v := range values {
			if n, err := strconv.Atoi(v); err == nil && strconv.Itoa(n) == v {
				codes = append(codes, n)
			}
		}
		if len(codes) == 0 {
			return "1=0", nil, false
		}
		return c.status + " IN (" + placeholders(len(codes)) + ")", codes, false
	case "billing_source":
		parts := []string{}
		args := []any{}
		if c.billing != "" {
			// The cube stores the derived value: an exact match is the
			// same test for every value the raw derivation accepts.
			for _, v := range values {
				switch {
				case v == "organization", v == "plan":
				case strings.HasPrefix(v, "plan:"):
					provider := strings.TrimPrefix(v, "plan:")
					if provider == "" || strings.Contains(provider, "/") {
						continue
					}
				default:
					continue
				}
				parts = append(parts, c.billing+" = ?")
				args = append(args, v)
			}
			return anyOf(parts), args, false
		}
		strpos := "instr"
		if s.dialect == DialectPostgres {
			strpos = "strpos"
		}
		for _, v := range values {
			switch {
			case v == "organization":
				parts = append(parts, "u.subscription_id = ''")
			case v == "plan":
				// A plan whose model is not my/<provider>/<model>.
				parts = append(parts, "(u.subscription_id <> '' AND NOT (substr(u.model_name, 1, 3) = 'my/' AND "+strpos+"(substr(u.model_name, 4), '/') > 1))")
			case strings.HasPrefix(v, "plan:"):
				provider := strings.TrimPrefix(v, "plan:")
				if provider == "" || strings.Contains(provider, "/") {
					continue
				}
				prefix := "my/" + provider + "/"
				parts = append(parts, "(u.subscription_id <> '' AND substr(u.model_name, 1, "+strconv.Itoa(utf8.RuneCountInString(prefix))+") = ?)")
				args = append(args, prefix)
			}
		}
		return anyOf(parts), args, false
	case "team":
		parts := []string{}
		args := []any{}
		ids := []string{}
		for _, v := range values {
			if !strings.Contains(v, ",") {
				ids = append(ids, v)
			}
		}
		if len(ids) > 0 {
			clause, a := s.reportTeamAnyCol(c.teamIDs, ids)
			parts = append(parts, clause)
			args = append(args, a...)
		}
		if unknown {
			parts = append(parts, "replace("+c.teamIDs+", ',', '') = ''")
		}
		return anyOf(parts), args, false
	case "group":
		parts := []string{}
		args := []any{}
		none := false
		for _, v := range wanted {
			if v == "(none)" {
				none = true
			}
		}
		if groupMode == "current" {
			// Current membership is always known: never "(unknown)".
			if len(values) > 0 {
				clause, a := in("gm.group_id", values)
				parts = append(parts, "EXISTS (SELECT 1 FROM group_member gm WHERE gm.user_id = "+c.user+" AND "+clause+")")
				args = append(args, a...)
			}
			if none {
				parts = append(parts, "NOT EXISTS (SELECT 1 FROM group_member gm WHERE gm.user_id = "+c.user+")")
			}
			return anyOf(parts), args, false
		}
		for _, v := range values {
			quoted, _ := json.Marshal(v)
			parts = append(parts, "("+c.groupsKnown+" <> 0 AND "+s.sqlContains(c.groupIDs)+")")
			args = append(args, string(quoted))
		}
		if unknown {
			parts = append(parts, c.groupsKnown+" = 0")
		}
		if none {
			parts = append(parts, "("+c.groupsKnown+" <> 0 AND "+c.groupIDs+" = '[]')")
		}
		return anyOf(parts), args, false
	case "day", "week", "month":
		parts := []string{}
		args := []any{}
		for _, v := range values {
			from, to, ok := reportBucketRange(dim, v, loc)
			if !ok {
				continue
			}
			parts = append(parts, "("+c.createdAt+" >= ? AND "+c.createdAt+" < ?)")
			args = append(args, FormatTime(from), FormatTime(to))
		}
		if len(parts) == 0 {
			return "1=0", nil, false
		}
		return anyOf(parts), args, true
	}
	// reportDimension reads any other dimension as "(unknown)".
	if unknown {
		return "1=1", nil, false
	}
	return "1=0", nil, false
}

// reportBucketRange returns an instant range that contains every instant
// whose calendar bucket in loc is value, widened by a day on each side so
// daylight-saving shifts can never push a matching instant outside it.
// ok is false for values reportDimension can never produce.
func reportBucketRange(dim, value string, loc *time.Location) (time.Time, time.Time, bool) {
	layout := "2006-01-02"
	if dim == "month" {
		layout = "2006-01"
	}
	t, err := time.ParseInLocation(layout, value, loc)
	if err != nil || t.Format(layout) != value {
		return time.Time{}, time.Time{}, false
	}
	from := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	var to time.Time
	switch dim {
	case "day":
		to = from.AddDate(0, 0, 1)
	case "week":
		to = from.AddDate(0, 0, 7)
	default:
		to = from.AddDate(0, 1, 0)
	}
	return from.Add(-24 * time.Hour), to.Add(24 * time.Hour), true
}
