package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

type ReportFilterOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Report builder filter options.
//
// The builder needs "values you could filter on", not an exact census of all
// history. Options are therefore read over a bounded recent window (default
// 90 days) from cheap sources, never from a full raw scan in the request:
//
//   - user, team, service_token, requested_model, status, model: the hourly
//     usage_rollup plus its raw tail (usageSource), so cost follows rollup
//     rows, not events;
//   - every dimension the rollup does not carry (upstream, modality,
//     client_app, billing_source, error, endpoint, group, model_family,
//     provider, hosting, project, cost_center) and the model IDs: the most
//     recent reportOptionsSampleRows events in the window and scope, read
//     through the time-ordered index, each joined to its snapshot row by
//     primary key;
//   - day, week, month: generated from the window.
//
// The rollup and sample reads run concurrently, each under its own budget,
// so one slow source degrades only its own dimensions.
//
// When the reporting cube is initialized and covers the window, every
// dimension instead comes from report_cube_hourly: one DISTINCT over all
// option columns (a few tens of thousands of tuples, split per dimension in
// Go; past reportOptionsCubeTupleCap PostgreSQL GROUPING SETS or one
// DISTINCT per dimension on SQLite), plus the raw tail after the cube's
// watermark (bounded like the sample), so nothing is sampled
// (reportOptionsFromCube). The rollup/sample path stays the fallback.
//
// Every list is capped (Limit, default 200) and can be narrowed server-side
// with a case-insensitive substring (Q) on value or label. Truncated[dim]
// tells the UI to offer "type to search"; Sampled[dim] says the list came
// from the recent sample and may omit values only seen earlier in the window.
// A failing source degrades its dimensions to Unavailable, never the request.
// Reads use the reporting read pool. Results are cached per resolved scope
// and parameters (stale-while-revalidate: after reportOptionsCacheTTL a hit
// is still served while one background read refreshes it), and the sample is
// cached per scope and window so type-ahead requests never re-read it.
const (
	ReportOptionsDefaultDays  = 90
	ReportOptionsMaxDays      = 366
	ReportOptionsDefaultLimit = 200
	ReportOptionsMaxLimit     = 1000
	ReportOptionsMaxQuery     = 100
	reportOptionsDistinctCap  = 10000
	reportOptionsCacheMax     = 512
	// The sample only feeds option lists: 10,000 recent events cover every
	// low-cardinality value in live traffic and cost well under a second on
	// a cold 1.3M-event database (50,000 cost 3-7 s on dev).
	reportOptionsSampleRows = 10000
	// Team scope filters the most recent reportOptionsSampleScan events of
	// the window by team in Go: team_ids has no index, so asking SQL for a
	// quiet team's last N events could read the whole window.
	reportOptionsSampleScan = 2 * reportOptionsSampleRows
	// A hit younger than reportOptionsCacheTTL is fresh; up to
	// reportOptionsStaleTTL it is served while one background read refreshes
	// it, so steady use never waits on the database.
	reportOptionsCacheTTL = 60 * time.Second
	reportOptionsStaleTTL = 15 * time.Minute
	// Each source (watermark, rollup, sample, labels) gets its own budget.
	reportOptionsBudget = 8 * time.Second
)

// ReportOptionsRequest bounds one options read. Zero values take defaults.
type ReportOptionsRequest struct {
	Days       int
	Limit      int
	Q          string
	Dimensions []string // empty: all catalog dimensions
}

// ReportOptions is the builder's filter vocabulary for one scope.
type ReportOptions struct {
	Dimensions  map[string][]ReportFilterOption `json:"dimensions"`
	Truncated   map[string]bool                 `json:"truncated"`
	Sampled     map[string]bool                 `json:"sampled"`
	Unavailable []string                        `json:"unavailable"`
	WindowStart time.Time                       `json:"window_start"`
	WindowEnd   time.Time                       `json:"window_end"`
	WindowDays  int                             `json:"window_days"`
	Limit       int                             `json:"limit"`
	Query       string                          `json:"q,omitempty"`
}

// NormalizeReportOptionsRequest applies defaults and rejects out-of-range values.
func NormalizeReportOptionsRequest(r ReportOptionsRequest) (ReportOptionsRequest, error) {
	if r.Days == 0 {
		r.Days = ReportOptionsDefaultDays
	}
	if r.Days < 1 || r.Days > ReportOptionsMaxDays {
		return r, fmt.Errorf("days must be between 1 and %d", ReportOptionsMaxDays)
	}
	if r.Limit == 0 {
		r.Limit = ReportOptionsDefaultLimit
	}
	if r.Limit < 1 || r.Limit > ReportOptionsMaxLimit {
		return r, fmt.Errorf("limit must be between 1 and %d", ReportOptionsMaxLimit)
	}
	r.Q = strings.TrimSpace(r.Q)
	if len(r.Q) > ReportOptionsMaxQuery {
		return r, fmt.Errorf("q must be at most %d characters", ReportOptionsMaxQuery)
	}
	known := map[string]bool{}
	for _, d := range reporting.GetCatalog().Dimensions {
		known[d.ID] = true
	}
	dims := []string{}
	for _, d := range r.Dimensions {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if !known[d] {
			return r, fmt.Errorf("unknown dimension %q", d)
		}
		dims = append(dims, d)
	}
	r.Dimensions = reportUnique(dims)
	return r, nil
}

// ReportFilterOptions returns bounded filter options for the caller's live
// reporting scope (ResolveReportScope runs on every call, cache hit or not).
func (s *Store) ReportFilterOptions(ctx context.Context, actorID string, d reporting.Definition, req ReportOptionsRequest) (*ReportOptions, error) {
	if err := reporting.Validate(d); err != nil {
		return nil, err
	}
	req, err := NormalizeReportOptionsRequest(req)
	if err != nil {
		return nil, err
	}
	scope, err := s.ResolveReportScope(ctx, actorID, d)
	if err != nil {
		return nil, err
	}
	key := reportOptionsCacheKey(scope, d, req)
	if s.optionsCache == nil {
		return s.reportFilterOptions(ctx, scope, req, time.Now().UTC()), nil
	}
	return s.optionsCache.results.load(ctx, s.logger(), key, func(ctx context.Context) *ReportOptions {
		return s.reportFilterOptions(ctx, scope, req, time.Now().UTC())
	})
}

func reportOptionsCacheKey(scope reporting.Scope, d reporting.Definition, r ReportOptionsRequest) string {
	b, _ := json.Marshal([]any{scope.Admin, scope.UserID, reportUnique(scope.TeamIDs), scope.HideCosts, d.GroupMode, r.Days, r.Limit, strings.ToLower(r.Q), r.Dimensions})
	return string(b)
}

// reportOptionSet collects distinct values for one dimension.
type reportOptionSet struct {
	ids     map[string]bool
	capped  bool // a source hit its distinct-value cap
	sampled bool
	failed  bool
}

// reportOptionsSampleDims lists every dimension the sample can answer: the
// ones the rollup does not carry, plus the rollup's own (used before the
// roller has run, and for model IDs).
var reportOptionsSampleDims = []string{"upstream", "modality", "client_app", "billing_source", "error", "endpoint", "group", "model_family", "provider", "hosting", "project", "cost_center", "model",
	"user", "team", "service_token", "requested_model", "status"}

func (s *Store) reportFilterOptions(ctx context.Context, scope reporting.Scope, req ReportOptionsRequest, now time.Time) *ReportOptions {
	rs := s.reader()
	start := now.Add(-time.Duration(req.Days) * 24 * time.Hour)
	dims := req.Dimensions
	if len(dims) == 0 {
		for _, d := range reporting.GetCatalog().Dimensions {
			dims = append(dims, d.ID)
		}
	}
	wanted := map[string]bool{}
	sets := map[string]*reportOptionSet{}
	for _, d := range dims {
		wanted[d] = true
		sets[d] = &reportOptionSet{ids: map[string]bool{}}
	}
	needle := strings.ToLower(req.Q)
	fail := func(err error, ds ...string) {
		if err == nil {
			return
		}
		s.logger().Warn("report options source failed", "dimensions", ds, "err", err)
		for _, d := range ds {
			if set := sets[d]; set != nil {
				set.failed = true
			}
		}
	}

	if !rs.reportOptionsFromCube(ctx, scope, start, now, dims, needle, sets) {
		sampleDims := map[string]bool{}
		for _, d := range []string{"upstream", "modality", "client_app", "billing_source", "error", "endpoint", "group", "model_family", "provider", "hosting", "project", "cost_center", "model"} {
			if wanted[d] {
				sampleDims[d] = true
			}
		}
		// Rollup-backed dimensions. Without a rollup watermark (the roller has
		// not run yet) usageSource would scan the whole window raw, so those
		// dimensions use the recent sample instead.
		wctx, wcancel := context.WithTimeout(ctx, reportOptionsBudget)
		_, haveRollup, err := rs.rollupWatermark(wctx)
		wcancel()
		if err != nil {
			s.logger().Warn("report options: rollup watermark unavailable; using recent sample", "err", err)
			haveRollup = false
		}
		rollupCols := map[string]string{"user": "user_id", "team": "team_ids", "service_token": "service_token_id", "requested_model": "requested_model_name", "status": "http_status", "model": "model_name"}
		rollupDims := []string{}
		for _, dim := range []string{"user", "team", "service_token", "requested_model", "status", "model"} {
			if !wanted[dim] {
				continue
			}
			if haveRollup {
				rollupDims = append(rollupDims, dim)
			} else {
				sampleDims[dim] = true
			}
		}

		// The sample and the rollup reads are independent: run them at once,
		// each under its own budget.
		var sample *reportOptionsSampleResult
		var wg sync.WaitGroup
		if len(sampleDims) > 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sample = s.reportOptionsSampleCached(ctx, scope, req.Days, start, now)
			}()
		}
		rollupVals, rollupCapped, rollupErrs := map[string][]string{}, map[string]bool{}, map[string]error{}
		if len(rollupDims) > 0 {
			rctx, rcancel := context.WithTimeout(ctx, reportOptionsBudget)
			// PostgreSQL answers every rollup dimension in one scan (GROUPING
			// SETS); SQLite runs one DISTINCT per dimension.
			var grouped map[string][]string
			var groupedCapped map[string]bool
			if len(rollupDims) > 1 && s.dialect == DialectPostgres {
				grouped, groupedCapped, err = rs.reportOptionsRollupGrouped(rctx, scope, start, now, rollupDims, rollupCols, needle)
				if err != nil {
					s.logger().Warn("report options: grouped rollup read failed; reading per dimension", "err", err)
					grouped = nil
				}
			}
			for _, dim := range rollupDims {
				var vals []string
				var capped bool
				var err error
				if grouped != nil {
					vals, capped = grouped[dim], groupedCapped[dim]
				} else {
					vals, capped, err = rs.reportOptionsRollupDistinct(rctx, scope, start, now, dim, rollupCols[dim], needle)
				}
				if err == nil && dim == "model" {
					vals, err = rs.reportOptionsModelIDs(rctx, vals)
				}
				rollupVals[dim], rollupCapped[dim], rollupErrs[dim] = vals, capped, err
			}
			rcancel()
		}
		wg.Wait()

		for _, dim := range rollupDims {
			if err := rollupErrs[dim]; err != nil {
				fail(err, dim)
				continue
			}
			set := sets[dim]
			set.capped = set.capped || rollupCapped[dim]
			for _, v := range rollupVals[dim] {
				if dim == "team" {
					ids := reportIDs(v)
					if len(ids) == 0 {
						set.ids[reportUnknown] = true
					}
					for _, id := range ids {
						set.ids[id] = true
					}
					continue
				}
				if v == "" {
					v = reportUnknown
				}
				set.ids[v] = true
			}
		}
		if len(sampleDims) > 0 {
			names := []string{}
			for d := range sampleDims {
				names = append(names, d)
			}
			sort.Strings(names)
			if sample.err != nil {
				fail(sample.err, names...)
			} else {
				for d := range sampleDims {
					for v := range sample.ids[d] {
						sets[d].ids[v] = true
					}
					if sample.full {
						sets[d].sampled = true
					}
				}
			}
		}
	}
	for _, dim := range []string{"day", "week", "month"} {
		if wanted[dim] {
			for _, v := range reportOptionsCalendar(dim, start, now) {
				sets[dim].ids[v] = true
			}
		}
	}

	ctx, lcancel := context.WithTimeout(ctx, reportOptionsBudget)
	defer lcancel()
	labels, err := rs.reportOptionLabels(ctx, sets)
	if err != nil {
		fail(err, "user", "team", "group", "model", "upstream", "service_token")
	}
	out := &ReportOptions{Dimensions: map[string][]ReportFilterOption{}, Truncated: map[string]bool{}, Sampled: map[string]bool{}, Unavailable: []string{},
		WindowStart: start, WindowEnd: now, WindowDays: req.Days, Limit: req.Limit, Query: req.Q}
	for _, dim := range dims {
		set := sets[dim]
		opts := []ReportFilterOption{}
		if set.failed {
			out.Unavailable = append(out.Unavailable, dim)
		} else {
			for id := range set.ids {
				label := id
				if names, ok := labels[dim]; ok && id != reportUnknown && id != "(none)" {
					label = names[id]
					if label == "" {
						label = "Unknown/deleted: " + id
					}
				}
				if needle != "" && !strings.Contains(strings.ToLower(id), needle) && !strings.Contains(strings.ToLower(label), needle) {
					continue
				}
				opts = append(opts, ReportFilterOption{ID: id, Label: label})
			}
		}
		sort.Slice(opts, func(i, j int) bool {
			li, lj := strings.ToLower(opts[i].Label), strings.ToLower(opts[j].Label)
			if li != lj {
				return li < lj
			}
			return opts[i].ID < opts[j].ID
		})
		if len(opts) > req.Limit {
			opts = opts[:req.Limit]
			out.Truncated[dim] = true
		}
		if set.capped {
			out.Truncated[dim] = true
		}
		if set.sampled {
			out.Sampled[dim] = true
		}
		out.Dimensions[dim] = opts
	}
	sort.Strings(out.Unavailable)
	return out
}

// reportOptionsLike is a case-insensitive substring pattern for LIKE … ESCAPE '!'.
func reportOptionsLike(needle string) string {
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(needle) + "%"
}

// reportOptionsMatch is the SQL type-ahead condition for one rollup column:
// a substring of the value, or for user and service-token IDs of the current
// name (and user email). team (comma lists) and status (integer) match
// everything here and are filtered on value and label afterwards.
func reportOptionsMatch(dim, col, needle string) (string, []any) {
	pat := reportOptionsLike(needle)
	switch dim {
	case "requested_model", "model":
		return "LOWER(" + col + ") LIKE ? ESCAPE '!'", []any{pat}
	case "user":
		return "(LOWER(user_id) LIKE ? ESCAPE '!' OR user_id IN (SELECT id FROM app_user WHERE LOWER(name) LIKE ? ESCAPE '!' OR LOWER(email) LIKE ? ESCAPE '!'))", []any{pat, pat, pat}
	case "service_token":
		return "(LOWER(service_token_id) LIKE ? ESCAPE '!' OR service_token_id IN (SELECT id FROM service_token WHERE LOWER(name) LIKE ? ESCAPE '!'))", []any{pat, pat}
	}
	return "1=1", nil
}

// reportOptionsRollupDistinct lists distinct values of one rollup column in
// the window and scope, at most reportOptionsDistinctCap (capped=true when
// cut). With a needle, string columns are filtered in SQL so type-ahead
// reaches values beyond the cap; user and service-token IDs also match on
// the current catalog name.
func (s *Store) reportOptionsRollupDistinct(ctx context.Context, scope reporting.Scope, start, end time.Time, dim, col, needle string) ([]string, bool, error) {
	src, args, err := s.usageSource(ctx, UsageScope{UserID: scope.UserID, TeamIDs: scope.TeamIDs, Start: start, End: end}, false)
	if err != nil {
		return nil, false, err
	}
	where := "1=1"
	if needle != "" {
		cond, condArgs := reportOptionsMatch(dim, col, needle)
		where = cond
		args = append(args, condArgs...)
	}
	rows, err := s.query(ctx, `SELECT DISTINCT `+col+` FROM `+src+` WHERE `+where+` LIMIT `+strconv.Itoa(reportOptionsDistinctCap+1), args...)
	if err != nil {
		return nil, false, fmt.Errorf("report options %s: %w", dim, err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return nil, false, err
		}
		switch x := v.(type) {
		case nil:
			out = append(out, "")
		case []byte:
			out = append(out, string(x))
		default:
			out = append(out, fmt.Sprint(x))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > reportOptionsDistinctCap {
		return out[:reportOptionsDistinctCap], true, nil
	}
	return out, false, nil
}

// reportOptionsRollupGrouped is reportOptionsRollupDistinct for several
// columns in one scan of the window (PostgreSQL GROUPING SETS). Each column
// keeps at most reportOptionsDistinctCap values.
func (s *Store) reportOptionsRollupGrouped(ctx context.Context, scope reporting.Scope, start, end time.Time, dims []string, cols map[string]string, needle string) (map[string][]string, map[string]bool, error) {
	src, args, err := s.usageSource(ctx, UsageScope{UserID: scope.UserID, TeamIDs: scope.TeamIDs, Start: start, End: end}, false)
	if err != nil {
		return nil, nil, err
	}
	sel, sets, having := []string{}, []string{}, []string{}
	for _, dim := range dims {
		c := cols[dim]
		if dim == "status" {
			c = "CAST(" + c + " AS TEXT)"
		}
		sel = append(sel, c+", GROUPING("+cols[dim]+")")
		sets = append(sets, "("+cols[dim]+")")
		if needle != "" {
			// Same matching as reportOptionsRollupDistinct, applied per set
			// after the single scan.
			cond, condArgs := reportOptionsMatch(dim, cols[dim], needle)
			having = append(having, "(GROUPING("+cols[dim]+")=0 AND "+cond+")")
			args = append(args, condArgs...)
		}
	}
	q := `SELECT ` + strings.Join(sel, ", ") + ` FROM ` + src + ` GROUP BY GROUPING SETS (` + strings.Join(sets, ", ") + `)`
	if len(having) > 0 {
		q += ` HAVING ` + strings.Join(having, " OR ")
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("report options rollup: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out, capped := map[string][]string{}, map[string]bool{}
	vals := make([]*string, len(dims))
	grouping := make([]int, len(dims))
	dest := []any{}
	for i := range dims {
		dest = append(dest, &vals[i], &grouping[i])
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		for i, dim := range dims {
			// GROUPING()=0 marks the set this row aggregates.
			if grouping[i] != 0 {
				continue
			}
			if len(out[dim]) >= reportOptionsDistinctCap {
				capped[dim] = true
				break
			}
			v := ""
			if vals[i] != nil {
				v = *vals[i]
			}
			out[dim] = append(out[dim], v)
			break
		}
	}
	return out, capped, rows.Err()
}

// reportOptionsModelIDs maps rollup model names to the model dimension's
// key: the catalog model IDs with that name, else the name itself (what
// reportDimension uses for events without a model_id).
func (s *Store) reportOptionsModelIDs(ctx context.Context, names []string) ([]string, error) {
	byName := map[string][]string{}
	uniq := reportUnique(names)
	for begin := 0; begin < len(uniq); begin += 500 {
		end := min(begin+500, len(uniq))
		rows, err := s.query(ctx, `SELECT id,name FROM model WHERE name IN (`+placeholders(end-begin)+`)`, toArgs(uniq[begin:end])...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				_ = rows.Close()
				return nil, err
			}
			byName[name] = append(byName[name], id)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	out := []string{}
	for _, n := range names {
		if ids := byName[n]; len(ids) > 0 {
			out = append(out, ids...)
		} else {
			out = append(out, n)
		}
	}
	return out, nil
}

// reportOptionsSampleResult is the value set of every reportOptionsSampleDims
// dimension in the recent sample of one scope and window. It is shared
// between requests and never mutated after it is built.
type reportOptionsSampleResult struct {
	ids  map[string]map[string]bool
	full bool // the sample limit was reached: older events were not read
	err  error
}

// reportOptionsSampleCached returns the scope's sample, read at most once per
// scope and window for all dimensions and requests (type-ahead included).
func (s *Store) reportOptionsSampleCached(ctx context.Context, scope reporting.Scope, days int, start, end time.Time) *reportOptionsSampleResult {
	read := func(ctx context.Context) *reportOptionsSampleResult {
		ctx, cancel := context.WithTimeout(ctx, reportOptionsBudget)
		defer cancel()
		return s.reader().reportOptionsSample(ctx, scope, start, end)
	}
	if s.optionsCache == nil {
		return read(ctx)
	}
	key, _ := json.Marshal([]any{scope.Admin, scope.UserID, reportUnique(scope.TeamIDs), days})
	v, err := s.optionsCache.samples.load(ctx, s.logger(), string(key), read)
	if err != nil {
		return &reportOptionsSampleResult{err: err}
	}
	return v
}

// reportOptionsSample reads the most recent reportOptionsSampleRows events in
// the window and scope (a backward range scan of created_at, or user_id +
// created_at for self scope) and collects every reportOptionsSampleDims
// value. Team scope reads the most recent reportOptionsSampleScan events and
// keeps the team's in Go. On PostgreSQL each event's snapshot row is fetched
// by primary key (LATERAL … OFFSET 0): a plain LEFT JOIN plans a hash join
// that sequentially reads the whole snapshot table (3.5-5 s at 1.3M rows).
func (s *Store) reportOptionsSample(ctx context.Context, scope reporting.Scope, start, end time.Time) *reportOptionsSampleResult {
	res := &reportOptionsSampleResult{ids: map[string]map[string]bool{}}
	for _, d := range reportOptionsSampleDims {
		res.ids[d] = map[string]bool{}
	}
	limit := reportOptionsSampleRows
	if len(scope.TeamIDs) > 0 {
		limit = reportOptionsSampleScan
	}
	inner := `SELECT id,team_ids,user_id,service_token_id,requested_model_name,http_status,upstream_id,modality,client_app,subscription_id,model_id,model_name,error_code,endpoint_path FROM usage_event WHERE created_at>=? AND created_at<?`
	args := []any{FormatTime(start), FormatTime(end)}
	if scope.UserID != "" {
		inner += ` AND user_id=?`
		args = append(args, scope.UserID)
	}
	inner += ` ORDER BY created_at DESC LIMIT ` + strconv.Itoa(limit)
	snap := `LEFT JOIN reporting_usage_snapshot f ON f.usage_id=u.id`
	if s.dialect == DialectPostgres {
		snap = `LEFT JOIN LATERAL (SELECT group_ids,groups_known,model_family,provider,hosting,project,cost_center FROM reporting_usage_snapshot s WHERE s.usage_id=u.id OFFSET 0) f ON TRUE`
	}
	q := `SELECT u.team_ids,u.user_id,u.service_token_id,u.requested_model_name,u.http_status,u.upstream_id,u.modality,u.client_app,u.subscription_id,u.model_id,u.model_name,u.error_code,u.endpoint_path,
		COALESCE(f.group_ids,'[]'),COALESCE(f.groups_known,0),COALESCE(f.model_family,''),COALESCE(f.provider,''),COALESCE(f.hosting,''),COALESCE(f.project,''),COALESCE(f.cost_center,'')
		FROM (` + inner + `) u ` + snap
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		res.err = fmt.Errorf("report options sample: %w", err)
		return res
	}
	defer func() { _ = rows.Close() }()
	n := 0
	add := func(dim, v string) {
		if v == "" {
			v = reportUnknown
		}
		res.ids[dim][v] = true
	}
	for rows.Next() {
		n++
		var teams, user, st, reqModel, upstream, modality, app, sub, modelID, modelName, errCode, endpoint, groups, family, provider, hosting, project, center string
		var status, groupsKnown int
		if err := rows.Scan(&teams, &user, &st, &reqModel, &status, &upstream, &modality, &app, &sub, &modelID, &modelName, &errCode, &endpoint,
			&groups, &groupsKnown, &family, &provider, &hosting, &project, &center); err != nil {
			res.err = fmt.Errorf("report options sample: %w", err)
			return res
		}
		teamIDs := reportIDs(teams)
		if len(scope.TeamIDs) > 0 && !reportIntersects(teamIDs, scope.TeamIDs) {
			continue
		}
		if len(teamIDs) == 0 {
			add("team", "")
		}
		for _, id := range teamIDs {
			add("team", id)
		}
		add("user", user)
		add("service_token", st)
		add("requested_model", reqModel)
		add("status", strconv.Itoa(status))
		add("upstream", upstream)
		add("modality", modality)
		add("client_app", app)
		add("billing_source", reportBillingSource(sub, modelName))
		if modelID == "" {
			modelID = modelName
		}
		add("model", modelID)
		add("error", errCode)
		add("endpoint", endpoint)
		add("model_family", family)
		add("provider", provider)
		add("hosting", hosting)
		add("project", project)
		add("cost_center", center)
		var g []string
		if groupsKnown == 0 || json.Unmarshal([]byte(groups), &g) != nil {
			add("group", reportUnknown)
		} else if ids := reportUnique(g); len(ids) == 0 {
			add("group", "(none)")
		} else {
			for _, id := range ids {
				add("group", id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		res.err = fmt.Errorf("report options sample: %w", err)
		return res
	}
	res.full = n >= limit
	return res
}

// reportOptionsCalendar lists the UTC day/week/month keys of the window in
// reportDimension's format.
func reportOptionsCalendar(dim string, start, end time.Time) []string {
	out := []string{}
	seen := map[string]bool{}
	for t := start.UTC(); !t.After(end); t = t.AddDate(0, 0, 1) {
		v := t
		if dim == "week" {
			v = v.AddDate(0, 0, -((int(v.Weekday()) + 6) % 7))
		}
		key := v.Format("2006-01-02")
		if dim == "month" {
			key = v.Format("2006-01")
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	if end.UTC().Format("2006-01-02") != start.UTC().Format("2006-01-02") {
		// The loop steps whole days from start; make sure today is present.
		v := end.UTC()
		if dim == "week" {
			v = v.AddDate(0, 0, -((int(v.Weekday()) + 6) % 7))
		}
		key := v.Format("2006-01-02")
		if dim == "month" {
			key = v.Format("2006-01")
		}
		if !seen[key] {
			out = append(out, key)
		}
	}
	return out
}

// reportOptionLabels resolves current names for ID dimensions, like
// reportLabels but on the read pool and only for the IDs being returned.
func (s *Store) reportOptionLabels(ctx context.Context, sets map[string]*reportOptionSet) (map[string]map[string]string, error) {
	tables := map[string]string{"user": "app_user", "team": "team", "group": "user_group", "model": "model", "upstream": "upstream", "service_token": "service_token"}
	out := map[string]map[string]string{}
	for dim, table := range tables {
		set := sets[dim]
		if set == nil {
			continue
		}
		out[dim] = map[string]string{}
		ids := []string{}
		for id := range set.ids {
			if id != reportUnknown && id != "(none)" {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		if dim == "model" {
			var err error
			if out[dim], err = s.reportModelNames(ctx, ids); err != nil {
				return out, err
			}
			continue
		}
		for begin := 0; begin < len(ids); begin += 500 {
			end := min(begin+500, len(ids))
			rows, err := s.query(ctx, `SELECT id,name FROM `+table+` WHERE id IN (`+placeholders(end-begin)+`)`, toArgs(ids[begin:end])...)
			if err != nil {
				return out, err
			}
			for rows.Next() {
				var id, name string
				if err := rows.Scan(&id, &name); err != nil {
					_ = rows.Close()
					return out, err
				}
				out[dim][id] = name
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

func (o *ReportOptions) clone() *ReportOptions {
	c := *o
	c.Dimensions = make(map[string][]ReportFilterOption, len(o.Dimensions))
	for k, v := range o.Dimensions {
		c.Dimensions[k] = append([]ReportFilterOption{}, v...)
	}
	c.Truncated = make(map[string]bool, len(o.Truncated))
	for k, v := range o.Truncated {
		c.Truncated[k] = v
	}
	c.Sampled = make(map[string]bool, len(o.Sampled))
	for k, v := range o.Sampled {
		c.Sampled[k] = v
	}
	c.Unavailable = append([]string{}, o.Unavailable...)
	return &c
}

// reportOptionsCache holds the computed options per resolved scope and
// request, and the raw sample per scope and window. Authorization is
// re-resolved before every lookup, so a hit never outlives a revoked grant;
// entries only hide new values for up to reportOptionsStaleTTL (refreshed
// after reportOptionsCacheTTL). Results with unavailable dimensions and
// failed samples are not cached.
type reportOptionsCache struct {
	results *reportOptionsTTLCache[*ReportOptions]
	samples *reportOptionsTTLCache[*reportOptionsSampleResult]
}

func newReportOptionsCache() *reportOptionsCache {
	return &reportOptionsCache{
		results: newReportOptionsTTLCache(func(v *ReportOptions) *ReportOptions { return v.clone() }, func(v *ReportOptions) bool { return len(v.Unavailable) == 0 }),
		// Samples are read-only once built: share them.
		samples: newReportOptionsTTLCache(func(v *reportOptionsSampleResult) *reportOptionsSampleResult { return v }, func(v *reportOptionsSampleResult) bool { return v.err == nil }),
	}
}

// reportOptionsTTLCache is a stale-while-revalidate cache with one shared
// computation per key: concurrent misses wait for the same read, a stale hit
// returns at once and starts at most one background refresh. Computations
// run detached from the caller's cancellation (bounded by their own
// budgets), so an abandoned request still warms the cache.
type reportOptionsTTLCache[T any] struct {
	mu       sync.Mutex
	entries  map[string]reportOptionsCacheEntry[T]
	inflight map[string]*reportOptionsFlight[T]
	clone    func(T) T
	keep     func(T) bool
}
type reportOptionsCacheEntry[T any] struct {
	at time.Time
	v  T
}
type reportOptionsFlight[T any] struct {
	done chan struct{}
	v    T
	ok   bool
}

func newReportOptionsTTLCache[T any](clone func(T) T, keep func(T) bool) *reportOptionsTTLCache[T] {
	return &reportOptionsTTLCache[T]{entries: map[string]reportOptionsCacheEntry[T]{}, inflight: map[string]*reportOptionsFlight[T]{}, clone: clone, keep: keep}
}

func (c *reportOptionsTTLCache[T]) load(ctx context.Context, log *slog.Logger, key string, compute func(context.Context) T) (T, error) {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if age := time.Since(e.at); age <= reportOptionsStaleTTL {
			if age > reportOptionsCacheTTL {
				c.startLocked(ctx, log, key, compute)
			}
			c.mu.Unlock()
			return c.clone(e.v), nil
		}
		delete(c.entries, key)
	}
	f := c.startLocked(ctx, log, key, compute)
	c.mu.Unlock()
	var zero T
	select {
	case <-f.done:
		if !f.ok {
			return zero, fmt.Errorf("report options: read failed")
		}
		return c.clone(f.v), nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// startLocked joins the key's running computation or starts one.
func (c *reportOptionsTTLCache[T]) startLocked(ctx context.Context, log *slog.Logger, key string, compute func(context.Context) T) *reportOptionsFlight[T] {
	if f := c.inflight[key]; f != nil {
		return f
	}
	f := &reportOptionsFlight[T]{done: make(chan struct{})}
	c.inflight[key] = f
	detached := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error("report options: read panicked", "panic", r)
			}
			c.mu.Lock()
			delete(c.inflight, key)
			if f.ok && c.keep(f.v) {
				c.putLocked(key, f.v)
			}
			c.mu.Unlock()
			close(f.done)
		}()
		f.v = compute(detached)
		f.ok = true
	}()
	return f
}

// get returns a fresh entry (tests).
func (c *reportOptionsTTLCache[T]) get(key string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Since(e.at) > reportOptionsCacheTTL {
		var zero T
		return zero, false
	}
	return c.clone(e.v), true
}

// put stores v unless it must not be cached (tests).
func (c *reportOptionsTTLCache[T]) put(key string, v T) {
	if !c.keep(v) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putLocked(key, v)
}

func (c *reportOptionsTTLCache[T]) putLocked(key string, v T) {
	if len(c.entries) >= reportOptionsCacheMax {
		for k, e := range c.entries {
			if time.Since(e.at) > reportOptionsStaleTTL {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= reportOptionsCacheMax {
			c.entries = map[string]reportOptionsCacheEntry[T]{}
		}
	}
	c.entries[key] = reportOptionsCacheEntry[T]{at: time.Now(), v: c.clone(v)}
}

// reportOptionsSkipCube forces the rollup/sample path (tests).
var reportOptionsSkipCube bool

// reportOptionsCubeCols maps option dimensions to cube columns.
var reportOptionsCubeCols = map[string][]string{
	"user": {"user_id"}, "team": {"team_ids"}, "service_token": {"service_token_id"}, "requested_model": {"requested_model_name"},
	"status": {"http_status"}, "model": {"model_id", "model_name"}, "upstream": {"upstream_id"}, "modality": {"modality"},
	"client_app": {"client_app"}, "billing_source": {"billing_source"}, "error": {"error_code"}, "endpoint": {"endpoint_path"},
	"group": {"group_ids", "groups_known"}, "model_family": {"model_family"}, "provider": {"provider"}, "hosting": {"hosting"},
	"project": {"project"}, "cost_center": {"cost_center"},
}

// reportOptionsCubeMatch is the SQL type-ahead condition for one dimension
// over cube columns. Dimensions whose label is a current catalog name
// (team, group, upstream) and status match everything here and are filtered
// on value and label afterwards.
func reportOptionsCubeMatch(dim, needle string) (string, []any) {
	pat := reportOptionsLike(needle)
	switch dim {
	case "user", "service_token", "requested_model":
		return reportOptionsMatch(dim, reportOptionsCubeCols[dim][0], needle)
	case "model":
		return "(LOWER(model_id) LIKE ? ESCAPE '!' OR LOWER(model_name) LIKE ? ESCAPE '!')", []any{pat, pat}
	case "team", "group", "upstream", "status":
		return "1=1", nil
	}
	return "LOWER(" + reportOptionsCubeCols[dim][0] + ") LIKE ? ESCAPE '!'", []any{pat}
}

// reportOptionsFromCube fills sets for every non-calendar dimension from the
// cube (whole hours from the window's first hour up to the watermark) and
// the raw tail after the watermark. It returns false, leaving sets
// untouched, when the cube does not cover the window or a read fails; the
// caller then uses the rollup/sample path.
func (s *Store) reportOptionsFromCube(ctx context.Context, scope reporting.Scope, start, end time.Time, dims []string, needle string, sets map[string]*reportOptionSet) bool {
	if reportOptionsSkipCube {
		return false
	}
	cov, err := s.ReportCubeCoverage(ctx)
	if err != nil || !cov.Initialized {
		return false
	}
	from := floorHour(start)
	if !cov.BackfillDone && cov.From.After(from) {
		return false
	}
	cubeDims := []string{}
	for _, d := range dims {
		if _, ok := reportOptionsCubeCols[d]; ok {
			cubeDims = append(cubeDims, d)
		}
	}
	if len(cubeDims) == 0 {
		return true
	}
	found := map[string]*reportOptionSet{}
	for _, d := range cubeDims {
		found[d] = &reportOptionSet{ids: map[string]bool{}}
	}
	if cov.To.After(from) {
		where := []string{"bucket >= ?", "bucket < ?"}
		args := []any{FormatTime(from), FormatTime(cov.To)}
		if scope.UserID != "" {
			where, args = append(where, "user_id = ?"), append(args, scope.UserID)
		}
		if len(scope.TeamIDs) > 0 {
			c, a := s.reportTeamAnyCol("team_ids", scope.TeamIDs)
			where, args = append(where, c), append(args, a...)
		}
		var tuples map[string][][]string
		var capped map[string]bool
		tuples, capped, err = s.reportOptionsCubeTuples(ctx, strings.Join(where, " AND "), args, cubeDims)
		switch {
		case err == nil:
		case !errors.Is(err, errReportOptionsTuples):
		case s.dialect == DialectPostgres && len(cubeDims) > 1:
			tuples, capped, err = s.reportOptionsCubeGrouped(ctx, strings.Join(where, " AND "), args, cubeDims, needle)
		default:
			tuples, capped, err = s.reportOptionsCubeDistinct(ctx, strings.Join(where, " AND "), args, cubeDims, needle)
		}
		if err != nil {
			s.logger().Warn("report options: cube read failed; using rollup and sample", "err", err)
			return false
		}
		for _, d := range cubeDims {
			found[d].capped = capped[d]
			for _, t := range tuples[d] {
				reportOptionsAddCube(found[d], d, t)
			}
		}
	}
	// Raw tail after the watermark (normally under an hour), bounded like
	// the sample; a full tail sample marks the dimensions sampled.
	tailFrom := cov.To
	if tailFrom.Before(start) {
		tailFrom = start
	}
	if end.After(tailFrom) {
		tail := s.reportOptionsSample(ctx, scope, tailFrom, end)
		if tail.err != nil {
			s.logger().Warn("report options: raw tail read failed; using rollup and sample", "err", tail.err)
			return false
		}
		for _, d := range cubeDims {
			for v := range tail.ids[d] {
				found[d].ids[v] = true
			}
			found[d].sampled = tail.full
		}
	}
	for d, set := range found {
		sets[d] = set
	}
	return true
}

// reportOptionsAddCube adds one cube tuple's option ids, as reportDimension
// would name them.
func reportOptionsAddCube(set *reportOptionSet, dim string, t []string) {
	if _, guarded := cubeGuardDims[dim]; guarded && len(t) > 0 && t[0] == cubeOtherValue {
		// A capped hour's placeholder, not a value (report_cube_guard.go).
		return
	}
	add := func(v string) {
		if v == "" {
			v = reportUnknown
		}
		set.ids[v] = true
	}
	switch dim {
	case "team":
		ids := reportIDs(t[0])
		if len(ids) == 0 {
			add("")
		}
		for _, id := range ids {
			add(id)
		}
	case "model":
		if t[0] != "" {
			add(t[0])
		} else {
			add(t[1])
		}
	case "group":
		var g []string
		if t[1] == "0" || json.Unmarshal([]byte(t[0]), &g) != nil {
			add(reportUnknown)
		} else if ids := reportUnique(g); len(ids) == 0 {
			add("(none)")
		} else {
			for _, id := range ids {
				add(id)
			}
		}
	default:
		add(t[0])
	}
}

func reportOptionsCubeSelect(dim string) []string {
	out := []string{}
	for _, c := range reportOptionsCubeCols[dim] {
		if planNumericCols[c] {
			out = append(out, "CAST("+c+" AS TEXT)")
		} else {
			out = append(out, c)
		}
	}
	return out
}

// reportOptionsCubeTupleCap bounds the distinct dimension tuples one
// options read fetches; beyond it the per-dimension reads run instead.
var reportOptionsCubeTupleCap = 200000

var errReportOptionsTuples = errors.New("report options: too many distinct cube tuples")

// reportOptionsCubeTuples reads the distinct combinations of every option
// column in one (parallel, hashed) scan and splits them per dimension in
// Go. The cube already keeps one row per combination and hour, so the
// distinct set is small (tens of thousands on a busy install); q= is applied
// by the caller on value and label.
func (s *Store) reportOptionsCubeTuples(ctx context.Context, where string, args []any, dims []string) (map[string][][]string, map[string]bool, error) {
	cols, sel := []string{}, []string{}
	pos := map[string]int{}
	for _, dim := range dims {
		for i, c := range reportOptionsCubeCols[dim] {
			if _, ok := pos[c]; !ok {
				pos[c] = len(cols)
				cols = append(cols, c)
				sel = append(sel, reportOptionsCubeSelect(dim)[i])
			}
		}
	}
	rows, done, err := s.reportRead(ctx, `SELECT DISTINCT `+strings.Join(sel, ", ")+` FROM report_cube_hourly WHERE `+where+` LIMIT `+strconv.Itoa(reportOptionsCubeTupleCap+1), args...)
	if err != nil {
		return nil, nil, fmt.Errorf("report options cube: %w", err)
	}
	defer done()
	out, capped := map[string][][]string{}, map[string]bool{}
	seen := map[string]map[string]bool{}
	for _, d := range dims {
		seen[d] = map[string]bool{}
	}
	vals := make([]string, len(cols))
	dest := make([]any, len(cols))
	for i := range vals {
		dest[i] = &vals[i]
	}
	n := 0
	for rows.Next() {
		if n++; n > reportOptionsCubeTupleCap {
			return nil, nil, errReportOptionsTuples
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		for _, d := range dims {
			t := make([]string, len(reportOptionsCubeCols[d]))
			for i, c := range reportOptionsCubeCols[d] {
				t[i] = vals[pos[c]]
			}
			k := strings.Join(t, "\x00")
			if seen[d][k] {
				continue
			}
			seen[d][k] = true
			if len(out[d]) >= reportOptionsDistinctCap {
				capped[d] = true
				continue
			}
			out[d] = append(out[d], t)
		}
	}
	return out, capped, rows.Err()
}

// reportOptionsCubeDistinct runs one DISTINCT per dimension (SQLite, or a
// single dimension), each capped at reportOptionsDistinctCap.
func (s *Store) reportOptionsCubeDistinct(ctx context.Context, where string, args []any, dims []string, needle string) (map[string][][]string, map[string]bool, error) {
	out, capped := map[string][][]string{}, map[string]bool{}
	for _, dim := range dims {
		w, a := where, append([]any{}, args...)
		if needle != "" {
			cond, condArgs := reportOptionsCubeMatch(dim, needle)
			w += " AND " + cond
			a = append(a, condArgs...)
		}
		sel := reportOptionsCubeSelect(dim)
		rows, err := s.query(ctx, `SELECT DISTINCT `+strings.Join(sel, ", ")+` FROM report_cube_hourly WHERE `+w+` LIMIT `+strconv.Itoa(reportOptionsDistinctCap+1), a...)
		if err != nil {
			return nil, nil, fmt.Errorf("report options cube %s: %w", dim, err)
		}
		for rows.Next() {
			t := make([]string, len(sel))
			dest := make([]any, len(sel))
			for i := range t {
				dest[i] = &t[i]
			}
			if err := rows.Scan(dest...); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if len(out[dim]) >= reportOptionsDistinctCap {
				capped[dim] = true
				continue
			}
			out[dim] = append(out[dim], t)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	return out, capped, nil
}

// reportOptionsCubeGrouped reads every dimension in one scan of the cube's
// window (PostgreSQL GROUPING SETS).
func (s *Store) reportOptionsCubeGrouped(ctx context.Context, where string, args []any, dims []string, needle string) (map[string][][]string, map[string]bool, error) {
	sel, sets, having := []string{}, []string{}, []string{}
	width := 0
	for _, dim := range dims {
		cols := reportOptionsCubeCols[dim]
		sel = append(sel, reportOptionsCubeSelect(dim)...)
		sel = append(sel, "GROUPING("+cols[0]+")")
		width += len(cols) + 1
		sets = append(sets, "("+strings.Join(cols, ", ")+")")
		if needle != "" {
			cond, condArgs := reportOptionsCubeMatch(dim, needle)
			having = append(having, "(GROUPING("+cols[0]+")=0 AND "+cond+")")
			args = append(args, condArgs...)
		}
	}
	q := `SELECT ` + strings.Join(sel, ", ") + ` FROM report_cube_hourly WHERE ` + where + ` GROUP BY GROUPING SETS (` + strings.Join(sets, ", ") + `)`
	if len(having) > 0 {
		q += ` HAVING ` + strings.Join(having, " OR ")
	}
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("report options cube: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out, capped := map[string][][]string{}, map[string]bool{}
	vals := make([]*string, width)
	grouping := make([]int, len(dims))
	dest := []any{}
	k := 0
	for i, dim := range dims {
		for range reportOptionsCubeCols[dim] {
			dest = append(dest, &vals[k])
			k++
		}
		dest = append(dest, &grouping[i])
		k++
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, nil, err
		}
		k := 0
		for i, dim := range dims {
			n := len(reportOptionsCubeCols[dim])
			if grouping[i] == 0 {
				if len(out[dim]) >= reportOptionsDistinctCap {
					capped[dim] = true
					break
				}
				t := make([]string, n)
				for j := range t {
					if v := vals[k+j]; v != nil {
						t[j] = *v
					}
				}
				out[dim] = append(out[dim], t)
				break
			}
			k += n + 1
		}
	}
	return out, capped, rows.Err()
}
