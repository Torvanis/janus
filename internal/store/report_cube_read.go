package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Read helpers over report_cube_hourly for the report planner (P1-2).
//
// ReportCubeTotals is the minimal hybrid reader: whole hours the cube covers
// come from the cube, the ragged edges and the hours after the watermark (or
// before the backfill frontier) come from usage_event through the same
// projection the roller uses, so both halves derive every value identically.

// CubeFilter narrows a cube read. Every field is ANDed; values within one
// dimension are ORed. reportUnknown ("(unknown)") matches the empty value.
type CubeFilter struct {
	UserID  string
	TeamIDs []string // rows whose recorded team list holds any of these
	// Dims maps a report dimension id (see cubeFilterColumns) to values.
	Dims map[string][]string
}

// cubeFilterColumns maps the report dimensions a cube read can filter on to
// cube columns. "model" and "team" have their own rules; calendar buckets
// (day/week/month) and "group" belong to the planner.
var cubeFilterColumns = map[string]string{
	"user":            "user_id",
	"service_token":   "service_token_id",
	"upstream":        "upstream_id",
	"requested_model": "requested_model_name",
	"modality":        "modality",
	"client_app":      "client_app",
	"error":           "error_code",
	"endpoint":        "endpoint_path",
	"model_family":    "model_family",
	"provider":        "provider",
	"hosting":         "hosting",
	"project":         "project",
	"cost_center":     "cost_center",
	"billing_source":  "billing_source",
	"cost_status":     "cost_status",
	"media_kind":      "media_kind",
}

// cubeWhere renders f over cube column names; it is valid both on
// report_cube_hourly and on the raw projection (cubeEventSQL), which uses the
// same names.
func (s *Store) cubeWhere(f CubeFilter) (string, []any, error) {
	where := []string{"1=1"}
	var args []any
	if f.UserID != "" {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}
	if len(f.TeamIDs) > 0 {
		c, a := s.cubeTeamAny(f.TeamIDs)
		where = append(where, c)
		args = append(args, a...)
	}
	dims := make([]string, 0, len(f.Dims))
	for d, v := range f.Dims {
		if len(v) > 0 {
			dims = append(dims, d)
		}
	}
	sort.Strings(dims)
	for _, dim := range dims {
		values, unknown := []any{}, false
		for _, v := range f.Dims[dim] {
			if v == reportUnknown {
				unknown = true
			} else if v != "" {
				values = append(values, v)
			}
		}
		var parts []string
		switch col, ok := cubeFilterColumns[dim]; {
		case ok:
			if len(values) > 0 {
				parts = append(parts, col+" IN ("+placeholders(len(values))+")")
				args = append(args, values...)
			}
			if unknown {
				parts = append(parts, col+" = ''")
			}
		case dim == "model":
			if len(values) > 0 {
				parts = append(parts, "model_id IN ("+placeholders(len(values))+")",
					"(model_id = '' AND model_name IN ("+placeholders(len(values))+"))")
				args = append(append(args, values...), values...)
			}
			if unknown {
				parts = append(parts, "(model_id = '' AND model_name = '')")
			}
		case dim == "status":
			codes := []any{}
			for _, v := range values {
				if n, err := strconv.Atoi(v.(string)); err == nil && strconv.Itoa(n) == v {
					codes = append(codes, n)
				}
			}
			if len(codes) > 0 {
				parts = append(parts, "http_status IN ("+placeholders(len(codes))+")")
				args = append(args, codes...)
			}
		case dim == "team":
			ids := []string{}
			for _, v := range values {
				ids = append(ids, v.(string))
			}
			if len(ids) > 0 {
				c, a := s.cubeTeamAny(ids)
				parts = append(parts, c)
				args = append(args, a...)
			}
			if unknown {
				parts = append(parts, "replace(team_ids, ',', '') = ''")
			}
		default:
			return "", nil, fmt.Errorf("cube filter: dimension %q is not served by the cube reader", dim)
		}
		if len(parts) == 0 {
			parts = []string{"1=0"}
		}
		where = append(where, "("+strings.Join(parts, " OR ")+")")
	}
	return strings.Join(where, " AND "), args, nil
}

// cubeTeamAny matches rows whose team_ids list holds any of ids as an exact
// token (PostgreSQL: array overlap, served by idx_report_cube_team_gin).
func (s *Store) cubeTeamAny(ids []string) (string, []any) {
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
		return "string_to_array(team_ids, ',') && ARRAY[" + placeholders(len(clean)) + "]::text[]", clean
	}
	parts := make([]string, len(clean))
	args := make([]any, len(clean))
	for i, id := range clean {
		parts[i] = "instr(',' || team_ids || ',', ?) > 0"
		args[i] = "," + id.(string) + ","
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// CubeHistogram is a merged latency or TTFB histogram (milliseconds). Count,
// Sum, Min and Max cover positive timings only.
type CubeHistogram struct {
	Count   int64                  `json:"count"`
	Sum     int64                  `json:"sum"`
	Min     int64                  `json:"min"`
	Max     int64                  `json:"max"`
	Buckets [cubeHistBuckets]int64 `json:"buckets"`
}

// CubePercentile is a histogram percentile estimate. The true nearest-rank
// value is guaranteed to lie in [Low, High]: the bounds of the bucket that
// holds the rank, tightened by the observed min and max.
type CubePercentile struct {
	Value float64 `json:"value"`
	Low   float64 `json:"low"`
	High  float64 `json:"high"`
}

// Percentile estimates the nearest-rank p-quantile (0 < p <= 1), the same
// rank the report engine's exact percentile uses. ok is false when empty.
func (h CubeHistogram) Percentile(p float64) (CubePercentile, bool) {
	if h.Count <= 0 || p <= 0 || p > 1 {
		return CubePercentile{}, false
	}
	rank := int64(math.Ceil(p * float64(h.Count)))
	if rank < 1 {
		rank = 1
	}
	var cum int64
	for i, n := range h.Buckets {
		if n == 0 || cum+n < rank {
			cum += n
			continue
		}
		lo := float64(CubeHistLower[i])
		hi := float64(h.Max)
		if i+1 < cubeHistBuckets {
			hi = float64(CubeHistLower[i+1] - 1)
		}
		if h.Min > 0 && float64(h.Min) > lo {
			lo = float64(h.Min)
		}
		if h.Max > 0 && float64(h.Max) < hi {
			hi = float64(h.Max)
		}
		if hi < lo {
			hi = lo
		}
		frac := (float64(rank-cum) - 0.5) / float64(n)
		v := lo * math.Pow(hi/lo, frac)
		return CubePercentile{Value: math.Round(v), Low: lo, High: hi}, true
	}
	return CubePercentile{}, false
}

// CubeTotals is an aggregate over a window: exact sums, counts and distinct
// users, plus approximate latency/TTFB distributions.
type CubeTotals struct {
	Requests           int64         `json:"requests"`
	Errors             int64         `json:"errors"`
	Stopped            int64         `json:"stopped"`
	Success            int64         `json:"success"`
	Complete           int64         `json:"complete"`
	TokensIn           int64         `json:"tokens_in"`
	TokensOut          int64         `json:"tokens_out"`
	TokensCached       int64         `json:"tokens_cached"`
	TokensCacheWrite5m int64         `json:"tokens_cache_write_5m"`
	TokensCacheWrite1h int64         `json:"tokens_cache_write_1h"`
	CostNano           int64         `json:"cost_nanousd"`
	QuotaDenials       int64         `json:"quota_denials"`
	SecurityBlocks     int64         `json:"security_blocks"`
	Fallbacks          int64         `json:"fallbacks"`
	EstimatedRequests  int64         `json:"estimated_requests"`
	MediaCount         int64         `json:"media_count"`
	MediaSeconds       float64       `json:"media_seconds"`
	ActiveUsers        int64         `json:"active_users"`
	Latency            CubeHistogram `json:"latency"`
	TTFB               CubeHistogram `json:"ttfb"`
	FirstAt            time.Time     `json:"first_at"`
	LastAt             time.Time     `json:"last_at"`
	// Provenance: hours [CubeFrom, CubeTo) came from the cube (zero when
	// none did); CubeRows cube rows and RawRows raw events were read.
	CubeFrom time.Time `json:"cube_from"`
	CubeTo   time.Time `json:"cube_to"`
	CubeRows int64     `json:"cube_rows"`
	RawRows  int64     `json:"raw_rows"`
}

func cubeMeasureIndex(col string) int {
	for i, m := range cubeSums {
		if m.col == col {
			return i
		}
	}
	for j, m := range cubeExtremes {
		if m.col == col {
			return len(cubeSums) + j
		}
	}
	panic("unknown cube measure " + col)
}

func (r *cubeRow) totals() CubeTotals {
	g := func(col string) int64 { return r.ints[cubeMeasureIndex(col)] }
	t := CubeTotals{
		Requests: g("request_count"), Errors: g("error_count"), Stopped: g("stopped_count"),
		Success: g("success_count"), Complete: g("complete_count"),
		TokensIn: g("tokens_in"), TokensOut: g("tokens_out"), TokensCached: g("tokens_cached"),
		TokensCacheWrite5m: g("tokens_cache_write_5m"), TokensCacheWrite1h: g("tokens_cache_write_1h"),
		CostNano: g("cost_nanousd"), QuotaDenials: g("quota_denials"), SecurityBlocks: g("security_blocks"),
		Fallbacks: g("fallbacks"), EstimatedRequests: g("estimated_requests"), MediaCount: g("media_count"),
		MediaSeconds: r.mediaS,
		Latency:      CubeHistogram{Count: g("lat_count"), Sum: g("lat_sum"), Min: g("lat_min"), Max: g("lat_max")},
		TTFB:         CubeHistogram{Count: g("ttfb_count"), Sum: g("ttfb_sum"), Min: g("ttfb_min"), Max: g("ttfb_max")},
	}
	for i := 0; i < cubeHistBuckets; i++ {
		t.Latency.Buckets[i] = g(fmt.Sprintf("lat_h%02d", i))
		t.TTFB.Buckets[i] = g(fmt.Sprintf("ttfb_h%02d", i))
	}
	if r.firstAt != "" {
		t.FirstAt = ParseTime(r.firstAt)
	}
	if r.lastAt != "" {
		t.LastAt = ParseTime(r.lastAt)
	}
	return t
}

// cubeTableAggSQL aggregates report_cube_hourly rows into one cubeRow's
// measure order, then a row count.
func cubeTableAggSQL() string {
	parts := []string{}
	for _, m := range cubeSums {
		parts = append(parts, "CAST(COALESCE(SUM("+m.col+"), 0) AS BIGINT)")
	}
	for _, m := range cubeExtremes {
		parts = append(parts, "CAST(COALESCE("+m.fn+"(CASE WHEN "+m.count+" > 0 THEN "+m.col+" END), 0) AS BIGINT)")
	}
	parts = append(parts, "COALESCE(SUM(media_seconds), 0)",
		"COALESCE(MIN(CASE WHEN first_at <> '' THEN first_at END), '')", "COALESCE(MAX(last_at), '')", "COUNT(*)")
	return strings.Join(parts, ", ")
}

func (s *Store) scanAggregate(ctx context.Context, q string, args ...any) (*cubeRow, int64, error) {
	r := newCubeRow()
	var n int64
	t := []any{}
	for i := range r.ints {
		t = append(t, &r.ints[i])
	}
	t = append(t, &r.mediaS, &r.firstAt, &r.lastAt, &n)
	if err := s.queryRow(ctx, q, args...).Scan(t...); err != nil {
		return nil, 0, err
	}
	return r, n, nil
}

// ReportCubeTotals aggregates [from, to) for the filter: cube for the whole
// hours it covers, raw log for the rest. Hours in which a filtered guarded
// dimension was capped (report_cube_guard.go) are read raw. On PostgreSQL
// every read runs in one read-only transaction with reportReadLimits.
func (s *Store) ReportCubeTotals(ctx context.Context, f CubeFilter, from, to time.Time) (CubeTotals, error) {
	var out CubeTotals
	err := s.reportReadTx(ctx, func(s *Store) error {
		var err error
		out, err = s.reportCubeTotals(ctx, f, from, to)
		return err
	})
	return out, err
}

func (s *Store) reportCubeTotals(ctx context.Context, f CubeFilter, from, to time.Time) (CubeTotals, error) {
	from, to = from.UTC(), to.UTC()
	pred, predArgs, err := s.cubeWhere(f)
	if err != nil {
		return CubeTotals{}, err
	}
	cov, err := s.ReportCubeCoverage(ctx)
	if err != nil {
		return CubeTotals{}, err
	}
	var cf, ct time.Time
	if cov.Initialized {
		cf, ct = ceilHour(from), floorHour(to)
		if cf.Before(cov.From) {
			cf = cov.From
		}
		if ct.After(cov.To) {
			ct = cov.To
		}
	}
	p := planPeriod{from: from, to: to}
	useCube := cov.Initialized && ct.After(cf)
	if useCube {
		p.cube = []timeRange{{cf, ct}}
		p.raw = mergeRanges([]timeRange{{from, cf}, {ct, to}})
		over, err := s.cubeOverflowHours(ctx, cf, ct)
		if err != nil {
			return CubeTotals{}, err
		}
		hours := map[string]bool{}
		for dim, v := range f.Dims {
			if col, ok := cubeGuardDims[dim]; ok && len(v) > 0 {
				for h := range over[col] {
					hours[h] = true
				}
			}
		}
		p = p.moveHoursToRaw(hours)
		useCube = len(p.cube) > 0
	} else if to.After(from) {
		p.raw = []timeRange{{from, to}}
	}

	acc := newCubeRow()
	var out CubeTotals
	userParts := []string{}
	userArgs := []any{}
	if useCube {
		args := append([]any{}, predArgs...)
		where := ` WHERE ` + rangesSQL("bucket", p.cube) + ` AND ` + pred
		r, n, err := s.scanAggregate(ctx, `SELECT `+cubeTableAggSQL()+` FROM report_cube_hourly`+where, args...)
		if err != nil {
			return CubeTotals{}, fmt.Errorf("cube totals: %w", err)
		}
		acc.merge(r)
		out.CubeFrom, out.CubeTo, out.CubeRows = cf, ct, n
		userParts = append(userParts, `SELECT user_id FROM report_cube_hourly`+where+` AND user_id <> ''`)
		userArgs = append(userArgs, args...)
	}
	for _, sg := range p.raw {
		src := `(` + s.cubeEventSQL("") + `) e WHERE ` + pred
		args := append([]any{FormatTime(sg.from), FormatTime(sg.to)}, predArgs...)
		r, n, err := s.scanAggregate(ctx, `SELECT `+cubeMeasureAggSQL()+`, COUNT(*) FROM `+src, args...)
		if err != nil {
			return CubeTotals{}, fmt.Errorf("raw tail totals: %w", err)
		}
		acc.merge(r)
		out.RawRows += n
		userParts = append(userParts, `SELECT user_id FROM `+src+` AND user_id <> ''`)
		userArgs = append(userArgs, args...)
	}
	t := acc.totals()
	t.CubeFrom, t.CubeTo, t.CubeRows, t.RawRows = out.CubeFrom, out.CubeTo, out.CubeRows, out.RawRows
	if len(userParts) > 0 {
		if err := s.queryRow(ctx, `SELECT COUNT(DISTINCT user_id) FROM (`+strings.Join(userParts, " UNION ")+`) x`, userArgs...).Scan(&t.ActiveUsers); err != nil {
			return CubeTotals{}, fmt.Errorf("cube distinct users: %w", err)
		}
	}
	return t, nil
}

// ReportCubeWatermark is the instant before which the cube is complete
// (zero, false before the roller first runs).
func (s *Store) ReportCubeWatermark(ctx context.Context) (time.Time, bool, error) {
	c, err := s.ReportCubeCoverage(ctx)
	return c.To, c.Initialized, err
}
