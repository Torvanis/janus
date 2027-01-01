package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// Chunked report execution (queue v2 + query planner).
//
// PlanReportRun splits a run into time windows (chunks); ExecuteReportChunk
// answers one window; MergeReportChunks combines the answers into the same
// Result one QueryReport call at plan time returns (byte-identical apart
// from GeneratedAt, which is the merge time).
//
// Plan. The run is planned once, as QueryReport would plan it at the plan
// time "now", with the cube coverage read then. Both are frozen into every
// chunk's period column (reportChunkHeader), so a resumed run (another
// replica, after a crash, hours later) answers from the same split even
// though the cube has advanced since. Each period's hours are walked in
// order and cut into windows at whole UTC hours: at the cube coverage edges
// (a chunk is cube-or-raw clean, except the one local-midnight hour per day
// that :30/:45 zones read raw) and when a window's estimated work reaches
// the target. The raw row cap (reportMaxRows raw requests per period) is
// checked here, before any chunk runs.
//
// Execute. A chunk asks, over its window only, the planner questions whose
// answers merge by addition: the period totals (with warning first-
// occurrence keys and quality counters) and their distinct (day, user) list,
// and for the current period every grouping the report and its section
// families read (reportGroupingSpecs) with, when a metric needs distinct
// users, the (group, user) list. The partial is each question's GROUP BY
// rows (reportChunkPartial). Calendar day labels are normalized to what the
// whole-period query would print, so rows of different chunks with the same
// group key are the same group.
//
// Merge. Rows of the same question and group key are merged across chunks
// (sums add, cost halves add, min/max/first/last and warning keys take the
// extreme, histograms add); the result is the exact row set the whole-period
// GROUP BY returns. QueryReport's own section and finalization code then
// runs over a planner whose questions are answered from that book. What is
// not in the book runs as SQL over the whole period, at merge:
//
//   - quota windows and budget periods (quotas section; narrow, subject-
//     filtered reads);
//   - the warning tie-break lookup (one indexed raw read per cube key);
//   - adoption's eligible-user census and the label lookups (current
//     tables, not request history);
//   - retention (one row) and group_mode=current memberships;
//   - any answer a chunk dropped for being larger than
//     reportChunkAnswerLimit rows (typically a distinct-user list of a
//     high-cardinality grouping): merge asks that one question once for the
//     whole period instead of storing a huge partial.
//
// Raw engine. Exact precision, or no whole cube hour in the period, runs the
// raw engine, which needs every request in memory: one chunk whose partial is
// the finished Result (bounded by the raw row cap).

// reportChunkAnswerLimit bounds the rows one question may store in one
// chunk's partial; larger answers are recomputed once at merge.
var reportChunkAnswerLimit = 50000

// Calibrated costs (PostgreSQL 16, planner scale fixture of 1.2M requests,
// TestReportExecutorScalePostgres: least-squares fit over 81 chunks of six
// report shapes, questions run 4 at a time). Each question scans the
// chunk's rows once.
var (
	// reportCubeRowSeconds is the time per cube row per question
	// (fit: 0.57 µs).
	reportCubeRowSeconds = 0.6e-6
	// reportRawRowSeconds is the time per raw request per question
	// (fit: 2.2 µs).
	reportRawRowSeconds = 2.2e-6
	// reportQuerySeconds is the fixed cost of one SQL read (fit: 5.2 ms).
	reportQuerySeconds = 0.005
	// reportRawEngineRowSeconds is the raw engine's time per request
	// (7-day exact run: 16 µs).
	reportRawEngineRowSeconds = 16e-6
	// reportMergeSeconds is the merge's fixed cost (0.26-0.62 s measured
	// for 30-day runs; whole-period reads and finalization).
	reportMergeSeconds = 0.3
)

// ReportPlanOptions tune chunk sizes. Zero values use the defaults.
type ReportPlanOptions struct {
	// TargetChunkSeconds is the estimated work per chunk (default 0.5 s:
	// every chunk repeats the report's questions, so smaller chunks cost
	// more in total; see TestReportExecutorScalePostgres).
	TargetChunkSeconds float64
	// MaxChunks bounds the chunks of one run (default 48): the target
	// grows for long, heavy runs.
	MaxChunks int
	// MaxWindow bounds one chunk's window (default 7 days); chunk count is
	// otherwise driven by estimated work.
	MaxWindow time.Duration
}

func (o ReportPlanOptions) withDefaults() ReportPlanOptions {
	if o.TargetChunkSeconds <= 0 {
		o.TargetChunkSeconds = 0.5
	}
	if o.MaxChunks <= 0 {
		o.MaxChunks = 48
	}
	if o.MaxWindow <= 0 {
		o.MaxWindow = 7 * 24 * time.Hour
	}
	if o.MaxWindow < time.Hour {
		o.MaxWindow = time.Hour
	}
	return o
}

// ReportRunPlan is the plan of one run.
type ReportRunPlan struct {
	// Engine is "planner" or "raw".
	Engine string
	// Chunks are numbered 0..n-1. EstimatedRows is the chunk's estimated
	// work in cube-row equivalents (cube rows, plus raw requests and fixed
	// query costs scaled by their calibrated cost), so progress and the
	// ETA advance with time rather than with request counts.
	Chunks []ReportChunk
	// EstimatedSeconds is the calibrated duration estimate.
	EstimatedSeconds float64
	// DataAsOf is the data cutoff of the run (requests before it count).
	DataAsOf time.Time
	// Requests per period: every matching request (cube hours plus raw
	// parts) and the raw part alone.
	CurrentRequests, PreviousRequests int64
	CurrentRaw, PreviousRaw           int64
}

// reportChunkHeader is stored in every chunk's period column:
//
//	<period>|<engine>|<now>|<cube from>|<cube to>
//
// with empty cube bounds when the cube was not initialized.
type reportChunkHeader struct {
	period string
	engine string
	now    time.Time
	cov    ReportCubeCoverage
}

func (h reportChunkHeader) encode() string {
	from, to := "", ""
	if h.cov.Initialized {
		from, to = FormatTime(h.cov.From), FormatTime(h.cov.To)
	}
	return strings.Join([]string{h.period, h.engine, FormatTime(h.now), from, to}, "|")
}

func parseReportChunkHeader(s string) (reportChunkHeader, error) {
	p := strings.Split(s, "|")
	if len(p) != 5 || (p[1] != reportEnginePlanner && p[1] != reportEngineRaw) || p[2] == "" {
		return reportChunkHeader{}, fmt.Errorf("report chunk %q was not planned by the planner executor", s)
	}
	h := reportChunkHeader{period: p[0], engine: p[1], now: ParseTime(p[2])}
	if p[3] != "" {
		h.cov = ReportCubeCoverage{Initialized: true, From: ParseTime(p[3]), To: ParseTime(p[4])}
	}
	return h, nil
}

// IsPlannedReportChunk reports whether a chunk's period column was written
// by PlanReportRun (other executors store a bare period name).
func IsPlannedReportChunk(period string) bool {
	_, err := parseReportChunkHeader(period)
	return err == nil
}

// IsPlannedReportPartial reports whether a chunk partial was written by
// ExecuteReportChunk.
func IsPlannedReportPartial(partial json.RawMessage) bool {
	var p struct {
		Header string `json:"header"`
	}
	return json.Unmarshal(partial, &p) == nil && IsPlannedReportChunk(p.Header)
}

// ReportChunkPeriod is the period name of a chunk planned by PlanReportRun
// ("current", "previous" or "all").
func ReportChunkPeriod(period string) string {
	name, _, _ := strings.Cut(period, "|")
	return name
}

// restrict narrows a planned period to [from, to). Chunk bounds inside cube
// ranges are whole hours, so cube ranges stay whole hours.
func (p planPeriod) restrict(from, to time.Time) planPeriod {
	if from.Before(p.from) {
		from = p.from
	}
	if to.After(p.to) {
		to = p.to
	}
	out := planPeriod{from: from, to: to}
	if out.empty() {
		return out
	}
	clip := func(in []timeRange) []timeRange {
		var res []timeRange
		for _, r := range in {
			a, b := r.from, r.to
			if a.Before(from) {
				a = from
			}
			if b.After(to) {
				b = to
			}
			if b.After(a) {
				res = append(res, timeRange{a, b})
			}
		}
		return res
	}
	out.cube, out.raw = clip(p.cube), clip(p.raw)
	for _, r := range out.cube {
		out.cubeHours += int(r.to.Sub(r.from) / time.Hour)
	}
	return out
}

// --- plan ----------------------------------------------------------------------

// PlanReportRun plans a run of d at now (see the package comment above).
// scope must come from ResolveReportScope. A planner run whose raw parts
// exceed the raw row cap fails here with ErrReportTooLarge.
func (s *Store) PlanReportRun(ctx context.Context, d reporting.Definition, scope reporting.Scope, now time.Time, opt ReportPlanOptions) (ReportRunPlan, error) {
	return s.planReportRun(ctx, d, scope, now, opt, nil)
}

// planReportRun is PlanReportRun; known, when set, holds EstimateRawRows at
// the same now (its raw counts are reused, and the run fits the cap).
func (s *Store) planReportRun(ctx context.Context, d reporting.Definition, scope reporting.Scope, now time.Time, opt ReportPlanOptions, known *ReportRawEstimate) (ReportRunPlan, error) {
	var plan ReportRunPlan
	if err := reporting.Validate(d); err != nil {
		return plan, err
	}
	if !scope.Admin && scope.UserID == "" && len(scope.TeamIDs) == 0 {
		return plan, fmt.Errorf("report scope denied")
	}
	opt = opt.withDefaults()
	s = s.reader()
	now = now.UTC()
	start, end, err := reporting.ResolvePeriod(d, now)
	if err != nil {
		return plan, err
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return plan, err
	}
	pl, err := s.newReportPlanner(ctx, d, scope, loc)
	if err != nil {
		return plan, err
	}
	cur, prev := pl.periods(start, end, now)
	plan.Engine, _ = pl.choose(cur, prev)
	plan.DataAsOf = cur.to
	if cur.empty() {
		plan.DataAsOf = start
		if now.Before(start) {
			plan.DataAsOf = now
		}
	}
	hdr := reportChunkHeader{engine: plan.Engine, now: now}
	if pl.cov.Initialized {
		hdr.cov = ReportCubeCoverage{Initialized: true, From: pl.cov.From, To: pl.cov.To}
	}
	if plan.Engine == reportEngineRaw {
		// One chunk: the raw engine loads every request. Count up to
		// the cap for progress; the engine refuses above it.
		whole := func(p planPeriod) planPeriod {
			p.raw, p.cube, p.cubeHours = []timeRange{{p.from, p.to}}, nil, 0
			return p
		}
		switch {
		case known != nil:
			plan.CurrentRaw = known.CurrentRaw
			if known.PreviousRaw != nil {
				plan.PreviousRaw = *known.PreviousRaw
			}
		default:
			if plan.CurrentRaw, err = pl.rawRows(ctx, whole(cur), int64(reportMaxRows)); err != nil {
				return plan, err
			}
			if d.Compare {
				if plan.PreviousRaw, err = pl.rawRows(ctx, whole(prev), int64(reportMaxRows)); err != nil {
					return plan, err
				}
			}
		}
		plan.CurrentRequests, plan.PreviousRequests = plan.CurrentRaw, plan.PreviousRaw
		rows := plan.CurrentRaw + plan.PreviousRaw
		plan.EstimatedSeconds = float64(rows)*reportRawEngineRowSeconds + reportMergeSeconds
		hdr.period = "all"
		chunkEnd := cur.to
		if chunkEnd.Before(start) {
			chunkEnd = start
		}
		plan.Chunks = []ReportChunk{{Seq: 0, Period: hdr.encode(), Start: start, End: chunkEnd, EstimatedRows: rows}}
		return plan, nil
	}
	for _, p := range []planPeriod{cur, prev} {
		if known != nil {
			break
		}
		n, err := pl.rawRows(ctx, p, int64(reportMaxRows))
		if err != nil {
			return plan, err
		}
		if n > int64(reportMaxRows) {
			return plan, reportRowCapError()
		}
	}
	periods := []struct {
		name string
		p    planPeriod
		main bool
	}{{"current", cur, true}}
	if d.Compare {
		periods = append(periods, struct {
			name string
			p    planPeriod
			main bool
		}{"previous", prev, false})
	}
	type slot struct {
		from, to time.Time
		inCube   bool
		work     float64
		cube     bool // reads cube rows
		raw      bool // reads raw rows
	}
	type periodSlots struct {
		name   string
		slots  []slot
		nQ     int
		header string
	}
	var all []periodSlots
	var total float64
	for _, per := range periods {
		hdr.period = per.name
		ps := periodSlots{name: per.name, nQ: len(pl.chunkQuestions(per.p, per.main)), header: hdr.encode()}
		if per.p.empty() {
			all = append(all, ps)
			continue
		}
		prof, err := pl.hourProfile(ctx, per.p)
		if err != nil {
			return plan, err
		}
		var region timeRange
		if len(per.p.cube) > 0 {
			region = timeRange{per.p.cube[0].from, per.p.cube[len(per.p.cube)-1].to}
		}
		for h := floorHour(per.p.from); h.Before(per.p.to); h = h.Add(time.Hour) {
			sl := slot{from: h, to: h.Add(time.Hour)}
			if sl.from.Before(per.p.from) {
				sl.from = per.p.from
			}
			if sl.to.After(per.p.to) {
				sl.to = per.p.to
			}
			sl.inCube = !h.Before(region.from) && h.Before(region.to)
			w := prof[h]
			var cubeRows, cubeReqs, rawReqs int64
			if w != nil {
				cubeRows, cubeReqs, rawReqs = w.cubeRows, w.cubeReqs, w.rawReqs
			}
			sl.cube, sl.raw = cubeRows > 0, rawReqs > 0
			sl.work = float64(ps.nQ) * (float64(cubeRows)*reportCubeRowSeconds + float64(rawReqs)*reportRawRowSeconds)
			total += sl.work
			if per.main {
				plan.CurrentRequests += cubeReqs + rawReqs
				plan.CurrentRaw += rawReqs
			} else {
				plan.PreviousRequests += cubeReqs + rawReqs
				plan.PreviousRaw += rawReqs
			}
			ps.slots = append(ps.slots, sl)
		}
		all = append(all, ps)
	}
	target := opt.TargetChunkSeconds
	if t := total / float64(opt.MaxChunks); t > target {
		target = t
	}
	var est float64
	for _, ps := range all {
		if len(ps.slots) == 0 {
			continue
		}
		var cur *ReportChunk
		var work float64
		var cube, raw bool
		flush := func() {
			if cur == nil {
				return
			}
			parts := 0
			if cube {
				parts++
			}
			if raw {
				parts++
			}
			work += float64(ps.nQ*parts) * reportQuerySeconds
			est += work
			cur.EstimatedRows = int64(math.Ceil(work / reportCubeRowSeconds))
			plan.Chunks = append(plan.Chunks, *cur)
			cur, work, cube, raw = nil, 0, false, false
		}
		for i, sl := range ps.slots {
			if cur != nil && (sl.inCube != ps.slots[i-1].inCube || work+sl.work > target || sl.to.Sub(cur.Start) > opt.MaxWindow) {
				flush()
			}
			if cur == nil {
				cur = &ReportChunk{Seq: len(plan.Chunks), Period: ps.header, Start: sl.from}
			}
			cur.End = sl.to
			work += sl.work
			cube, raw = cube || sl.cube, raw || sl.raw
		}
		flush()
	}
	if len(plan.Chunks) == 0 {
		// Nothing to read (future or empty period): one empty chunk.
		hdr.period = "current"
		plan.Chunks = []ReportChunk{{Seq: 0, Period: hdr.encode(), Start: start, End: start}}
	}
	plan.EstimatedSeconds = est + reportMergeSeconds
	return plan, nil
}

// reportHourWork is one UTC hour's estimated reads.
type reportHourWork struct {
	cubeRows, cubeReqs, rawReqs int64
}

// hourProfile counts, per UTC hour of p, the cube rows and requests of its
// cube ranges and the raw requests of its raw ranges.
func (pl *reportPlanner) hourProfile(ctx context.Context, p planPeriod) (map[time.Time]*reportHourWork, error) {
	out := map[time.Time]*reportHourWork{}
	at := func(h string) *reportHourWork {
		t := floorHour(ParseTime(h))
		w := out[t]
		if w == nil {
			w = &reportHourWork{}
			out[t] = w
		}
		return w
	}
	if len(p.cube) > 0 {
		from, where, args := pl.cubeSource(p.cube)
		rows, done, err := pl.read(ctx, `SELECT src.bucket, COUNT(*), CAST(COALESCE(SUM(src.request_count), 0) AS BIGINT) FROM `+from+` WHERE `+where+` GROUP BY src.bucket`, args...)
		if err != nil {
			return nil, fmt.Errorf("report plan cube profile: %w", err)
		}
		for rows.Next() {
			var h string
			var n, reqs int64
			if err := rows.Scan(&h, &n, &reqs); err != nil {
				done()
				return nil, err
			}
			w := at(h)
			w.cubeRows += n
			w.cubeReqs += reqs
		}
		err = rows.Err()
		done()
		if err != nil {
			return nil, err
		}
	}
	if len(p.raw) > 0 {
		from, to := p.raw[0].from, p.raw[len(p.raw)-1].to
		pred := pl.s.reportPredicate(from, to, pl.scope, pl.d, pl.loc)
		rows, done, err := pl.read(ctx, `SELECT substr(u.created_at, 1, 13), COUNT(*)`+reportFactFrom+` WHERE `+pred.where+` AND `+rangesSQL("u.created_at", p.raw)+` GROUP BY substr(u.created_at, 1, 13)`, pred.args...)
		if err != nil {
			return nil, fmt.Errorf("report plan raw profile: %w", err)
		}
		for rows.Next() {
			var h string
			var n int64
			if err := rows.Scan(&h, &n); err != nil {
				done()
				return nil, err
			}
			at(h + ":00:00Z").rawReqs += n
		}
		err = rows.Err()
		done()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// chunkQuestions lists the mergeable questions a chunk of p answers.
func (pl *reportPlanner) chunkQuestions(p planPeriod, main bool) []planQuery {
	a := pl.allQuery(p)
	au := a
	au.users, au.usersOnly = true, true
	qs := []planQuery{a, au}
	specs := reportGroupingSpecs(pl.d)
	if !main {
		// A baseline period compared row by row answers the grouped
		// questions too (reporting_rowcompare.go).
		specs = nil
		if reportCompareGrouped(pl.d) {
			specs = reportCompareSpecs(pl.d)
		}
	}
	{
		for _, sp := range specs {
			q := pl.rowsQuery(p, sp[0], sp[1])
			qs = append(qs, q)
			if reportWantsUsers(sp[1]) {
				uq := q
				uq.users, uq.usersOnly = true, true
				qs = append(qs, uq)
			}
		}
	}
	seen := map[string]bool{}
	out := qs[:0]
	for _, q := range qs {
		k := planBookKey(q) + "#" + strconv.Itoa(int(q.need))
		if !seen[k] {
			seen[k] = true
			out = append(out, q)
		}
	}
	return out
}

// --- partials --------------------------------------------------------------------

// reportChunkPartial is one chunk's output (JSON, stored per chunk).
type reportChunkPartial struct {
	Version int `json:"v"`
	// Header is the chunk's period column (reportChunkHeader).
	Header string    `json:"header"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	// Result is the finished report (raw engine).
	Result *reporting.Result `json:"result,omitempty"`
	// Answers are the planner questions' rows over the window.
	Answers []reportChunkAnswer `json:"answers,omitempty"`
}

// reportChunkAnswer is one question's GROUP BY rows over a chunk window.
type reportChunkAnswer struct {
	// Key identifies the question over the whole period (planBookKey).
	Key  string   `json:"key"`
	Need planNeed `json:"need"`
	// CubeRows/RawRows are the source rows the question read.
	CubeRows int64 `json:"cube_rows"`
	RawRows  int64 `json:"raw_rows"`
	// Overflow: more than reportChunkAnswerLimit rows; merge recomputes
	// the question over the whole period.
	Overflow bool             `json:"overflow,omitempty"`
	Rows     []reportChunkRow `json:"rows,omitempty"`
}

// reportChunkRow is a planPartial: group values, local-day label, user id,
// part (cube or raw), counters (planAgg scan order, trailing zeros
// trimmed), first/last instants, histograms and warning keys.
type reportChunkRow struct {
	Vals  []string `json:"v,omitempty"`
	Day   string   `json:"d,omitempty"`
	User  string   `json:"u,omitempty"`
	Cube  bool     `json:"c,omitempty"`
	Agg   []int64  `json:"a,omitempty"`
	First string   `json:"f,omitempty"`
	Last  string   `json:"l,omitempty"`
	Lat   []int64  `json:"lh,omitempty"`
	TTFB  []int64  `json:"th,omitempty"`
	Warn  []string `json:"w,omitempty"`
}

func (a *planAgg) counters() []*int64 {
	return []*int64{&a.n, &a.errors, &a.success, &a.complete, &a.in, &a.out, &a.cached,
		&a.quota, &a.security, &a.fallback, &a.estimated, &a.latN, &a.ttfbN, &a.costHi, &a.costLo,
		&a.priced, &a.knownFree, &a.unpriced, &a.disabled, &a.statusUnknown,
		&a.groupsUnknown, &a.classUnknown, &a.incomplete,
		&a.latMin, &a.latMax, &a.ttfbMin, &a.ttfbMax,
		&a.runs, &a.runHi, &a.runLo, &a.runIn, &a.runOut}
}

func trimZeros(v []int64) []int64 {
	n := len(v)
	for n > 0 && v[n-1] == 0 {
		n--
	}
	if n == 0 {
		return nil
	}
	return v[:n]
}

func encodeChunkRow(pt *planPartial) reportChunkRow {
	r := reportChunkRow{Vals: pt.vals, Day: pt.day, User: pt.user, Cube: pt.cube, First: pt.agg.first, Last: pt.agg.last}
	c := pt.agg.counters()
	vals := make([]int64, len(c))
	for i, p := range c {
		vals[i] = *p
	}
	r.Agg = trimZeros(vals)
	r.Lat = trimZeros(append([]int64(nil), pt.agg.lat[:]...))
	r.TTFB = trimZeros(append([]int64(nil), pt.agg.ttfb[:]...))
	for _, k := range pt.warn {
		if k != "" {
			r.Warn = pt.warn[:]
			break
		}
	}
	return r
}

// sortChunkRows puts a chunk answer's rows in one canonical order (cube
// rows first, then by group values, day, user, and the encoded row as the
// final tie-break). The planner's GROUP BY has no ORDER BY, and PostgreSQL
// returns groups in whatever order the chosen plan and the tables' physical
// layout give (autovacuum, autoanalyze or a rewritten table change it), so
// without this a retried chunk returned the same rows in another order: a
// different partial for the same answer.
func sortChunkRows(rows []reportChunkRow) {
	if len(rows) < 2 {
		return
	}
	enc := make([]string, len(rows))
	for i := range rows {
		b, _ := json.Marshal(rows[i])
		enc[i] = string(b)
	}
	idx := make([]int, len(rows))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(x, y int) bool {
		a, b := &rows[idx[x]], &rows[idx[y]]
		if a.Cube != b.Cube {
			return a.Cube
		}
		if c := slices.Compare(a.Vals, b.Vals); c != 0 {
			return c < 0
		}
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		if a.User != b.User {
			return a.User < b.User
		}
		return enc[idx[x]] < enc[idx[y]]
	})
	out := make([]reportChunkRow, len(rows))
	for i, j := range idx {
		out[i] = rows[j]
	}
	copy(rows, out)
}

func decodeChunkRow(r reportChunkRow) (planPartial, error) {
	pt := planPartial{vals: r.Vals, day: r.Day, user: r.User, cube: r.Cube}
	c := pt.agg.counters()
	if len(r.Agg) > len(c) || len(r.Lat) > cubeHistBuckets || len(r.TTFB) > cubeHistBuckets || (r.Warn != nil && len(r.Warn) != len(pt.warn)) {
		return pt, errors.New("malformed report chunk row")
	}
	for i, v := range r.Agg {
		*c[i] = v
	}
	copy(pt.agg.lat[:], r.Lat)
	copy(pt.agg.ttfb[:], r.TTFB)
	copy(pt.warn[:], r.Warn)
	pt.agg.first, pt.agg.last = r.First, r.Last
	return pt, nil
}

// --- execute -----------------------------------------------------------------------

// ExecuteReportChunk answers one chunk planned by PlanReportRun. It only
// reads, and its output depends only on (d, scope, chunk) and the stored
// data, so a retried chunk returns the same partial. rows is the number of
// source rows (cube rows plus raw requests) it read.
func (s *Store) ExecuteReportChunk(ctx context.Context, d reporting.Definition, scope reporting.Scope, chunk ReportChunk) (json.RawMessage, int64, error) {
	hdr, err := parseReportChunkHeader(chunk.Period)
	if err != nil {
		return nil, 0, err
	}
	out := reportChunkPartial{Version: 1, Header: chunk.Period, Start: chunk.Start, End: chunk.End}
	if hdr.engine == reportEngineRaw {
		r, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: hdr.now, cov: hdr.covPtr()})
		if err != nil {
			return nil, 0, err
		}
		out.Result = r
		b, err := json.Marshal(out)
		return b, r.SourceRows, err
	}
	if err := reporting.Validate(d); err != nil {
		return nil, 0, err
	}
	if !scope.Admin && scope.UserID == "" && len(scope.TeamIDs) == 0 {
		return nil, 0, fmt.Errorf("report scope denied")
	}
	s = s.reader()
	start, end, err := reporting.ResolvePeriod(d, hdr.now)
	if err != nil {
		return nil, 0, err
	}
	loc, err := time.LoadLocation(d.Timezone)
	if err != nil {
		return nil, 0, err
	}
	pl, err := s.newReportPlannerWith(ctx, d, scope, loc, hdr.covPtr())
	if err != nil {
		return nil, 0, err
	}
	cur, prev := pl.periods(start, end, hdr.now)
	whole := cur
	switch hdr.period {
	case "current":
	case "previous":
		whole = prev
	default:
		return nil, 0, fmt.Errorf("report chunk period %q", hdr.period)
	}
	sub := whole.restrict(chunk.Start, chunk.End)
	questions := pl.chunkQuestions(whole, hdr.period == "current")
	out.Answers = make([]reportChunkAnswer, len(questions))
	errs := make([]error, len(questions))
	var rows int64
	var mu sync.Mutex
	jobs := make([]func(), len(questions))
	for i, q := range questions {
		jobs[i] = func() {
			a := reportChunkAnswer{Key: planBookKey(q), Need: q.need}
			sq := q
			sq.p = sub
			parts, st, err := pl.query(ctx, sq)
			if err != nil {
				errs[i] = err
				return
			}
			a.CubeRows, a.RawRows = st.cubeRows, st.rawRows
			if sq.time {
				pl.normalizeDays(parts, whole)
			}
			if len(parts) > reportChunkAnswerLimit {
				a.Overflow = true
			} else {
				a.Rows = make([]reportChunkRow, len(parts))
				for j := range parts {
					a.Rows[j] = encodeChunkRow(&parts[j])
				}
				sortChunkRows(a.Rows)
			}
			out.Answers[i] = a
			if i == 0 {
				mu.Lock()
				rows = st.cubeRows + st.rawRows
				mu.Unlock()
			}
		}
	}
	limit := 1
	if s.dialect == DialectPostgres {
		limit = reportPlannerParallel
	}
	reportRunJobs(jobs, limit)
	for _, err := range errs {
		if err != nil {
			return nil, 0, err
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, 0, err
	}
	return b, rows, nil
}

func (h reportChunkHeader) covPtr() *ReportCubeCoverage {
	c := h.cov
	return &c
}

// normalizeDays relabels each row's local day with the label the
// whole-period query prints: the day's local midnight, or the period start
// for its first day (calendarSQL).
func (pl *reportPlanner) normalizeDays(parts []planPartial, whole planPeriod) {
	cache := map[string]string{}
	for i := range parts {
		d := parts[i].day
		if d == "" {
			continue
		}
		if v, ok := cache[d]; ok {
			parts[i].day = v
			continue
		}
		l := ParseTime(d).In(pl.loc)
		mid := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, pl.loc).UTC()
		if mid.Before(whole.from) {
			mid = whole.from
		}
		v := FormatTime(mid)
		cache[d] = v
		parts[i].day = v
	}
}

// --- merge ---------------------------------------------------------------------------

// planBook answers planner questions from merged chunk partials.
type planBook struct {
	entries map[string][]*planBookEntry
}

type planBookEntry struct {
	need     planNeed
	rows     []planPartial
	st       planStats
	overflow bool
	chunks   int
}

// planBookKey identifies a question over a whole period.
func planBookKey(q planQuery) string {
	if q.extra != "" {
		return ""
	}
	return FormatTime(q.p.from) + "|" + FormatTime(q.p.to) + "|" + strings.Join(q.cols, ",") + "|" +
		strconv.FormatBool(q.time) + strconv.FormatBool(q.users) + strconv.FormatBool(q.usersOnly) + strconv.FormatBool(q.warn)
}

// answer returns the merged rows of a question whose stored measures cover
// q's; ok is false when the book lacks it (merge then runs SQL).
func (b *planBook) answer(q planQuery) ([]planPartial, planStats, bool) {
	key := planBookKey(q)
	if key == "" {
		return nil, planStats{}, false
	}
	for _, e := range b.entries[key] {
		if e.need&q.need == q.need && !e.overflow {
			return e.rows, e.st, true
		}
	}
	return nil, planStats{}, false
}

// planRowKey groups rows of one question across chunks.
func planRowKey(pt *planPartial) string {
	var sb strings.Builder
	if pt.cube {
		sb.WriteByte('c')
	} else {
		sb.WriteByte('r')
	}
	for _, v := range append(append([]string{}, pt.vals...), pt.day, pt.user) {
		sb.WriteString(strconv.Itoa(len(v)))
		sb.WriteByte(':')
		sb.WriteString(v)
	}
	return sb.String()
}

// MergeReportChunks combines the partials of every chunk of a run planned by
// PlanReportRun into its Result.
func (s *Store) MergeReportChunks(ctx context.Context, d reporting.Definition, scope reporting.Scope, partials []json.RawMessage) (*reporting.Result, error) {
	if len(partials) == 0 {
		return nil, errors.New("report merge: no partials")
	}
	var hdr reportChunkHeader
	book := &planBook{entries: map[string][]*planBookEntry{}}
	periodChunks := map[string]int{}
	type merged struct {
		e     *planBookEntry
		index map[string]int
	}
	byKey := map[string]*merged{}
	for i, raw := range partials {
		var p reportChunkPartial
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("report merge: chunk %d: %w", i, err)
		}
		h, err := parseReportChunkHeader(p.Header)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			hdr = h
		} else if h.engine != hdr.engine || !h.now.Equal(hdr.now) || h.cov != hdr.cov {
			return nil, errors.New("report merge: chunks were planned differently")
		}
		if h.engine == reportEngineRaw {
			if len(partials) != 1 || p.Result == nil {
				return nil, errors.New("report merge: raw-engine run must have one finished chunk")
			}
			return p.Result, nil
		}
		periodChunks[h.period]++
		for _, a := range p.Answers {
			id := h.period + "#" + a.Key + "#" + strconv.Itoa(int(a.Need))
			m := byKey[id]
			if m == nil {
				m = &merged{e: &planBookEntry{need: a.Need}, index: map[string]int{}}
				byKey[id] = m
				book.entries[a.Key] = append(book.entries[a.Key], m.e)
			}
			e := m.e
			e.chunks++
			e.st.cubeRows += a.CubeRows
			e.st.rawRows += a.RawRows
			if a.Overflow {
				e.overflow = true
			}
			if e.overflow {
				e.rows, m.index = nil, nil
				continue
			}
			for _, r := range a.Rows {
				pt, err := decodeChunkRow(r)
				if err != nil {
					return nil, err
				}
				k := planRowKey(&pt)
				if j, ok := m.index[k]; ok {
					e.rows[j].agg.merge(&pt.agg)
					e.rows[j].warn.min(pt.warn)
					continue
				}
				m.index[k] = len(e.rows)
				e.rows = append(e.rows, pt)
			}
		}
	}
	// An answer missing from any chunk of its period is recomputed.
	for id, m := range byKey {
		period, _, _ := strings.Cut(id, "#")
		if m.e.chunks != periodChunks[period] {
			m.e.overflow = true
		}
	}
	return s.queryReportAt(ctx, d, scope, reportRunOpts{now: hdr.now, generatedAt: time.Now().UTC(), cov: hdr.covPtr(), book: book, rawCapChecked: true})
}
