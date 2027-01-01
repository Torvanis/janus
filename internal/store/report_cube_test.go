package store

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Report cube tests run on SQLite and, with JANUS_ROLLUP_TEST_DATABASE_URL
// (a loopback disposable PostgreSQL), on PostgreSQL too (newRollupStore).

var cubeNow = time.Date(2026, 11, 20, 10, 37, 12, 0, time.UTC)

// seedCubeEvents writes n events spread over [now-span, now) with every
// cube dimension varied, deterministic per seed, and returns them as stored.
func seedCubeEvents(t *testing.T, s *Store, now time.Time, span time.Duration, n int, seed int64) []*UsageEvent {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	pick := func(v []string) string { return v[rng.Intn(len(v))] }
	users := []string{"", "u1", "u2", "u3", "u4", "u5"}
	teams := []string{"", "team1", "team2", "team1,team2", "team3"}
	models := [][2]string{{"mid-1", "m-one"}, {"mid-2", "m-two"}, {"", "ghost-model"}, {"mid-4", "my/openai/gpt-x"}, {"", "my/"}}
	statuses := []int{0, 200, 200, 200, 200, 429, 499, 500, 503}
	events := make([]*UsageEvent, 0, n)
	for i := 0; i < n; i++ {
		m := models[rng.Intn(len(models))]
		e := &UsageEvent{
			CreatedAt:          now.Add(-time.Duration(rng.Int63n(int64(span)))).Truncate(time.Microsecond),
			UserID:             pick(users),
			ServiceTokenID:     pick([]string{"", "", "", "svc1", "svc2"}),
			TokenID:            pick([]string{"", "tokA", "tokB", "tokC"}),
			TeamIDs:            pick(teams),
			ModelID:            m[0],
			ModelName:          m[1],
			RequestedModelName: pick([]string{"", "alias-x", "alias-y"}),
			UpstreamID:         pick([]string{"up1", "up2", ""}),
			Modality:           pick([]string{"chat", "embeddings", "image"}),
			EndpointPath:       pick([]string{"/v1/chat/completions", "/v1/embeddings", "/v1/images/generations"}),
			ClientApp:          pick([]string{"", "hermes", "curl", "hérmes ✓|1:x", InternalClientApp}),
			HTTPStatus:         statuses[rng.Intn(len(statuses))],
			SubscriptionID:     pick([]string{"", "", "sub1"}),
			TokensIn:           rng.Int63n(5000),
			TokensOut:          rng.Int63n(800),
			TokensCached:       rng.Int63n(100),
			TokensCacheWrite5m: rng.Int63n(20),
			TokensCacheWrite1h: rng.Int63n(10),
			CostNano:           rng.Int63n(3_000_000) - 1000,
			LatencyMs:          rng.Intn(4) * int(math.Exp(rng.Float64()*12)),
			TTFBMs:             rng.Intn(3) * int(math.Exp(rng.Float64()*9)),
			QuotaViolated:      rng.Intn(10) == 0,
			SecgwAction:        pick([]string{"", "", "", "block", "blocked", "stream_cut", "redact"}),
			FallbackReason:     pick([]string{"", "", "", "upstream_error"}),
			AccountingMode:     pick([]string{"", "usage", "byte_count_fallback", "text_estimate", "Estimated"}),
			MediaKind:          pick([]string{"", "", "image", "video"}),
			MediaCount:         rng.Int63n(3),
			MediaSeconds:       float64(rng.Intn(40)) / 4,
			ModelFamily:        pick([]string{"", "gpt", "claude"}),
			ModelProvider:      pick([]string{"", "openai", "anthropic"}),
			ModelHosting:       pick([]string{"", "cloud", "local"}),
			Project:            pick([]string{"", "p1", "p2"}),
			CostCenter:         pick([]string{"", "cc1"}),
			CostStatus:         pick([]string{"priced", "known_free", "unpriced", "disabled", "unknown", "bogus"}),
			ErrorCode:          pick([]string{"", "", "upstream_error", "quota_exceeded"}),
		}
		switch rng.Intn(3) {
		case 0:
			e.GroupIDs = nil
		case 1:
			e.GroupIDs = []string{}
		default:
			e.GroupIDs = []string{pick([]string{"g1", "g2"})}
		}
		events = append(events, e)
	}
	if err := s.InsertUsageEvents(context.Background(), events, false); err != nil {
		t.Fatal(err)
	}
	return events
}

// cubeSeedN shrinks a cube fixture under -race (inserts and rolls run ~40x
// slower there); the write, roll, reconcile and concurrency paths still run
// in full, on fewer rows.
func cubeSeedN(n int) int {
	if raceEnabled {
		return max(n/6, 40)
	}
	return n
}

// cubeRollAll runs the forward roller and the backfill to completion.
func cubeRollAll(t *testing.T, s *Store, now time.Time, step int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; ; i++ {
		done, err := s.RollReportCube(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if i > 10000 {
			t.Fatal("roller never finished")
		}
	}
	for i := 0; ; i++ {
		done, err := s.BackfillReportCube(ctx, step)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if i > 10000 {
			t.Fatal("backfill never finished")
		}
	}
}

type cubeOracle struct {
	t        CubeTotals
	lat, ttf []int64
}

func cubeEventDim(e *UsageEvent, dim string) []string {
	v := ""
	switch dim {
	case "user":
		v = e.UserID
	case "team":
		if ids := reportIDs(e.TeamIDs); len(ids) > 0 {
			return ids
		}
	case "model":
		v = e.ModelID
		if v == "" {
			v = e.ModelName
		}
	case "billing_source":
		v = reportBillingSource(e.SubscriptionID, e.ModelName)
	case "status":
		v = strconv.Itoa(e.HTTPStatus)
	case "provider":
		v = e.ModelProvider
	case "cost_status":
		v = e.CostStatus
		switch v {
		case "known_free", "priced", "unpriced", "disabled", "unknown":
		default:
			v = "unknown"
		}
	case "client_app":
		v = e.ClientApp
	case "endpoint":
		v = e.EndpointPath
	case "error":
		v = e.ErrorCode
	case "upstream":
		v = e.UpstreamID
	default:
		panic(dim)
	}
	if v == "" {
		v = reportUnknown
	}
	return []string{v}
}

func cubeOracleFor(events []*UsageEvent, f CubeFilter, from, to time.Time) cubeOracle {
	var o cubeOracle
	users := map[string]bool{}
	for _, e := range events {
		if e.CreatedAt.Before(from) || !e.CreatedAt.Before(to) {
			continue
		}
		if f.UserID != "" && e.UserID != f.UserID {
			continue
		}
		if len(f.TeamIDs) > 0 && !reportIntersects(reportIDs(e.TeamIDs), f.TeamIDs) {
			continue
		}
		ok := true
		for dim, want := range f.Dims {
			if !reportIntersects(cubeEventDim(e, dim), want) {
				ok = false
			}
		}
		if !ok {
			continue
		}
		t := &o.t
		t.Requests++
		if IsErrorStatus(e.HTTPStatus) {
			t.Errors++
		}
		if e.HTTPStatus == 499 {
			t.Stopped++
		}
		if e.HTTPStatus > 0 && e.HTTPStatus != 499 {
			t.Complete++
			if e.HTTPStatus < 400 {
				t.Success++
			}
		}
		t.TokensIn += e.TokensIn
		t.TokensOut += e.TokensOut
		t.TokensCached += e.TokensCached
		t.TokensCacheWrite5m += e.TokensCacheWrite5m
		t.TokensCacheWrite1h += e.TokensCacheWrite1h
		t.CostNano += e.CostNano
		if e.QuotaViolated {
			t.QuotaDenials++
		}
		if e.SecgwAction == "block" || e.SecgwAction == "blocked" || e.SecgwAction == "stream_cut" {
			t.SecurityBlocks++
		}
		if e.FallbackReason != "" {
			t.Fallbacks++
		}
		if e.AccountingMode == "byte_count_fallback" || strings.Contains(e.AccountingMode, "estimat") {
			t.EstimatedRequests++
		}
		t.MediaCount += e.MediaCount
		t.MediaSeconds += e.MediaSeconds
		if e.UserID != "" {
			users[e.UserID] = true
		}
		if e.LatencyMs > 0 {
			o.lat = append(o.lat, int64(e.LatencyMs))
			t.Latency.Count++
			t.Latency.Sum += int64(e.LatencyMs)
		}
		if e.TTFBMs > 0 {
			o.ttf = append(o.ttf, int64(e.TTFBMs))
			t.TTFB.Count++
			t.TTFB.Sum += int64(e.TTFBMs)
		}
	}
	o.t.ActiveUsers = int64(len(users))
	return o
}

func nearestRank(v []int64, p float64) int64 {
	s := append([]int64{}, v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(math.Ceil(p*float64(len(s))))-1]
}

func checkCubeTotals(t *testing.T, label string, got CubeTotals, want cubeOracle) {
	t.Helper()
	w := want.t
	type pair struct {
		name string
		g, w int64
	}
	for _, p := range []pair{
		{"requests", got.Requests, w.Requests}, {"errors", got.Errors, w.Errors}, {"stopped", got.Stopped, w.Stopped},
		{"success", got.Success, w.Success}, {"complete", got.Complete, w.Complete},
		{"tokens_in", got.TokensIn, w.TokensIn}, {"tokens_out", got.TokensOut, w.TokensOut},
		{"tokens_cached", got.TokensCached, w.TokensCached}, {"cw5m", got.TokensCacheWrite5m, w.TokensCacheWrite5m},
		{"cw1h", got.TokensCacheWrite1h, w.TokensCacheWrite1h}, {"cost", got.CostNano, w.CostNano},
		{"quota", got.QuotaDenials, w.QuotaDenials}, {"security", got.SecurityBlocks, w.SecurityBlocks},
		{"fallbacks", got.Fallbacks, w.Fallbacks}, {"estimated", got.EstimatedRequests, w.EstimatedRequests},
		{"media_count", got.MediaCount, w.MediaCount}, {"active_users", got.ActiveUsers, w.ActiveUsers},
		{"lat_count", got.Latency.Count, w.Latency.Count}, {"lat_sum", got.Latency.Sum, w.Latency.Sum},
		{"ttfb_count", got.TTFB.Count, w.TTFB.Count}, {"ttfb_sum", got.TTFB.Sum, w.TTFB.Sum},
	} {
		if p.g != p.w {
			t.Errorf("%s: %s = %d, raw %d", label, p.name, p.g, p.w)
		}
	}
	if math.Abs(got.MediaSeconds-w.MediaSeconds) > 1e-6 {
		t.Errorf("%s: media_seconds = %v, raw %v", label, got.MediaSeconds, w.MediaSeconds)
	}
	var hn int64
	for _, n := range got.Latency.Buckets {
		hn += n
	}
	if hn != got.Latency.Count {
		t.Errorf("%s: latency buckets sum %d != count %d", label, hn, got.Latency.Count)
	}
	for _, c := range []struct {
		name string
		h    CubeHistogram
		raw  []int64
		p    float64
	}{{"latency p50", got.Latency, want.lat, .5}, {"latency p95", got.Latency, want.lat, .95}, {"ttfb p95", got.TTFB, want.ttf, .95}} {
		est, ok := c.h.Percentile(c.p)
		if len(c.raw) == 0 {
			if ok {
				t.Errorf("%s: %s estimate on empty data", label, c.name)
			}
			continue
		}
		exact := float64(nearestRank(c.raw, c.p))
		if !ok || exact < est.Low || exact > est.High || est.Value < est.Low || est.Value > est.High {
			t.Errorf("%s: %s exact %v outside estimate %+v", label, c.name, exact, est)
		}
		// Half-octave buckets: the bound is at most ~41%% of the low edge.
		if est.High > 2 && (est.High-est.Low) > 0.42*est.Low+1 {
			t.Errorf("%s: %s bucket too wide %+v", label, c.name, est)
		}
	}
}

var cubeFilters = []CubeFilter{
	{},
	{UserID: "u2"},
	{TeamIDs: []string{"team1"}},
	{Dims: map[string][]string{"model": {"mid-2", "ghost-model"}}},
	{Dims: map[string][]string{"billing_source": {"plan:openai", "organization"}}},
	{Dims: map[string][]string{"status": {"500", "499"}}},
	{Dims: map[string][]string{"provider": {"openai", reportUnknown}, "cost_status": {"unknown", "unpriced"}}},
	{Dims: map[string][]string{"team": {reportUnknown, "team3"}}},
	{UserID: "u1", Dims: map[string][]string{"client_app": {"hermes"}, "error": {reportUnknown}}},
}

func TestReportCubeMatchesRaw(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; the SQLite engine is ~35x slower under -race (the non-race jobs run it)")
	}
	s := newRollupStore(t)
	ctx := context.Background()
	events := seedCubeEvents(t, s, cubeNow, 72*time.Hour, 3000, 7)
	cubeRollAll(t, s, cubeNow, 5)
	c, err := s.ReportCubeCoverage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Initialized || !c.BackfillDone || !c.To.Equal(time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)) || c.HoursDone != c.HoursTotal || c.HoursDone < 72 {
		t.Fatalf("coverage %+v", c)
	}
	rng := rand.New(rand.NewSource(3))
	windows := [][2]time.Time{{cubeNow.Add(-80 * time.Hour), cubeNow.Add(time.Hour)}}
	for i := 0; i < 6; i++ {
		a := cubeNow.Add(-time.Duration(rng.Int63n(int64(72 * time.Hour))))
		b := a.Add(time.Duration(rng.Int63n(int64(40 * time.Hour))))
		windows = append(windows, [2]time.Time{a, b})
	}
	for wi, w := range windows {
		for fi, f := range cubeFilters {
			got, err := s.ReportCubeTotals(ctx, f, w[0], w[1])
			if err != nil {
				t.Fatal(err)
			}
			checkCubeTotals(t, fmt.Sprintf("window %d filter %d", wi, fi), got, cubeOracleFor(events, f, w[0], w[1]))
			if wi == 0 && fi == 0 && (got.CubeRows == 0 || got.RawRows == 0) {
				t.Errorf("full window should mix cube and raw tail: %+v", got)
			}
		}
	}
	if m, err := s.ReconcileReportCube(ctx, time.Time{}, cubeNow, false); err != nil || len(m) != 0 {
		t.Fatalf("reconcile after roll: %v %+v", err, m)
	}
	if _, _, err := s.cubeWhere(CubeFilter{Dims: map[string][]string{"day": {"2026-11-20"}}}); err == nil {
		t.Fatal("planner-only dimension accepted by cube reader")
	}
}

func cubeSnapshot(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.query(context.Background(), `SELECT bucket, `+strings.Join(cubeDimCols(), ", ")+`, `+strings.Join(cubeMeasureCols(), ", ")+` FROM report_cube_hourly ORDER BY bucket, dim_key`)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := scanCubeRows(rows)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = fmt.Sprint(r.bucket, r.dims, r.ints, r.mediaS, r.firstAt, r.lastAt)
	}
	// The stored key (computed in SQL on PostgreSQL) is the Go key.
	keys, err := s.query(context.Background(), `SELECT dim_key FROM report_cube_hourly ORDER BY bucket, dim_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = keys.Close() }()
	for i := 0; keys.Next(); i++ {
		var k string
		if err := keys.Scan(&k); err != nil {
			t.Fatal(err)
		}
		if k != rs[i].key() {
			t.Fatalf("row %d: stored dim_key %s, Go key %s (%v)", i, k, rs[i].key(), rs[i].dims)
		}
	}
	return out
}

func TestReportCubeLateEventsAndIdempotentReroll(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	events := seedCubeEvents(t, s, cubeNow, 24*time.Hour, cubeSeedN(800), 11)
	cubeRollAll(t, s, cubeNow, 6)
	before := cubeSnapshot(t, s)
	c, _ := s.ReportCubeCoverage(ctx)
	// Re-rolling every hour twice changes nothing.
	for i := 0; i < 2; i++ {
		if err := s.writeTx(ctx, func(s *Store) error {
			_, err := s.rollCubeHours(ctx, c.From, c.To)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if after := cubeSnapshot(t, s); fmt.Sprint(after) != fmt.Sprint(before) || len(before) == 0 {
		t.Fatalf("re-roll changed the cube: %d rows before, %d after", len(before), len(after))
	}
	// An event committed behind the watermark.
	late := seedCubeEvents(t, s, cubeNow.Add(-2*time.Hour), 30*time.Minute, 3, 12)
	events = append(events, late...)
	window := [2]time.Time{cubeNow.Add(-6 * time.Hour), cubeNow}
	got, _ := s.ReportCubeTotals(ctx, CubeFilter{}, window[0], window[1])
	if want := cubeOracleFor(events, CubeFilter{}, window[0], window[1]); got.Requests == want.t.Requests {
		t.Fatal("late events should be invisible to the cube before reconcile")
	}
	n, err := s.ReconcileRecentReportCube(ctx)
	if err != nil || n == 0 || n > 2 {
		t.Fatalf("reconcile rebuilt %d hours: %v", n, err)
	}
	for fi, f := range cubeFilters {
		got, err := s.ReportCubeTotals(ctx, f, window[0], window[1])
		if err != nil {
			t.Fatal(err)
		}
		checkCubeTotals(t, fmt.Sprintf("after reconcile filter %d", fi), got, cubeOracleFor(events, f, window[0], window[1]))
	}
	if n, err := s.ReconcileRecentReportCube(ctx); err != nil || n != 0 {
		t.Fatalf("second reconcile rebuilt %d: %v", n, err)
	}
	// Later passes advance the watermark over new hours only.
	more := seedCubeEvents(t, s, cubeNow.Add(3*time.Hour), 3*time.Hour, cubeSeedN(200), 13)
	events = append(events, more...)
	cubeRollAll(t, s, cubeNow.Add(3*time.Hour), 6)
	got, _ = s.ReportCubeTotals(ctx, CubeFilter{}, cubeNow.Add(-30*time.Hour), cubeNow.Add(4*time.Hour))
	checkCubeTotals(t, "after advance", got, cubeOracleFor(events, CubeFilter{}, cubeNow.Add(-30*time.Hour), cubeNow.Add(4*time.Hour)))
}

func TestReportCubeConcurrentWorkers(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	events := seedCubeEvents(t, s, cubeNow, 48*time.Hour, cubeSeedN(1500), 21)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				if _, err := s.RollReportCube(ctx, cubeNow); err != nil {
					errs <- err
					return
				}
				if _, err := s.BackfillReportCube(ctx, 2); err != nil {
					errs <- err
					return
				}
				if c, err := s.ReportCubeCoverage(ctx); err == nil && c.Initialized && c.BackfillDone && !c.To.Before(cubeTarget(cubeNow)) {
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	cubeRollAll(t, s, cubeNow, 2) // whatever a busy lock skipped
	w := [2]time.Time{cubeNow.Add(-50 * time.Hour), cubeNow.Add(time.Hour)}
	got, err := s.ReportCubeTotals(ctx, CubeFilter{}, w[0], w[1])
	if err != nil {
		t.Fatal(err)
	}
	checkCubeTotals(t, "concurrent", got, cubeOracleFor(events, CubeFilter{}, w[0], w[1]))
	if m, err := s.ReconcileReportCube(ctx, time.Time{}, cubeNow, false); err != nil || len(m) != 0 {
		t.Fatalf("double counting: %v %+v", err, m)
	}
}

func TestReportCubeBackfillResumes(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	events := seedCubeEvents(t, s, cubeNow, 30*time.Hour, cubeSeedN(900), 31)
	if done, err := s.RollReportCube(ctx, cubeNow); err != nil || !done {
		t.Fatalf("init: %v %v", done, err)
	}
	c, _ := s.ReportCubeCoverage(ctx)
	if !c.Initialized || c.HoursDone != 0 || c.HoursTotal < 30 || c.BackfillDone {
		t.Fatalf("after init %+v", c)
	}
	w := [2]time.Time{cubeNow.Add(-31 * time.Hour), cubeNow.Add(time.Hour)}
	prev := c.HoursDone
	for step := 0; ; step++ {
		done, err := s.BackfillReportCube(ctx, 4)
		if err != nil {
			t.Fatal(err)
		}
		c, _ = s.ReportCubeCoverage(ctx)
		if c.HoursDone <= prev && !done {
			t.Fatalf("no progress at step %d: %+v", step, c)
		}
		prev = c.HoursDone
		// Mid-backfill reads stay exact: hours below the frontier come
		// from the raw log.
		if step%3 == 0 {
			got, err := s.ReportCubeTotals(ctx, CubeFilter{TeamIDs: []string{"team2"}}, w[0], w[1])
			if err != nil {
				t.Fatal(err)
			}
			checkCubeTotals(t, fmt.Sprintf("backfill step %d", step), got, cubeOracleFor(events, CubeFilter{TeamIDs: []string{"team2"}}, w[0], w[1]))
		}
		if done {
			break
		}
	}
	if !c.BackfillDone || c.HoursDone != c.HoursTotal {
		t.Fatalf("final %+v", c)
	}
	// A second store handle (a restarted replica) sees the saved state.
	if done, err := s.BackfillReportCube(ctx, 4); err != nil || !done {
		t.Fatalf("resume after done: %v %v", done, err)
	}
}

func TestReportCubeTokenRetagAndPurge(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	events := seedCubeEvents(t, s, cubeNow, 48*time.Hour, cubeSeedN(1200), 41)
	cubeRollAll(t, s, cubeNow, 6)
	// move_history: raw rewrite plus the cube retag, in one transaction.
	if err := s.writeTx(ctx, func(s *Store) error {
		if err := s.exec(ctx, `UPDATE usage_event SET team_ids = ? WHERE token_id = ? AND team_ids <> ?`, "teamZ", "tokA", "teamZ"); err != nil {
			return err
		}
		return s.retagCubeToken(ctx, "tokA", "teamZ")
	}); err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.TokenID == "tokA" {
			e.TeamIDs = "teamZ"
		}
	}
	w := [2]time.Time{cubeNow.Add(-49 * time.Hour), cubeNow.Add(time.Hour)}
	for _, f := range []CubeFilter{{TeamIDs: []string{"teamZ"}}, {TeamIDs: []string{"team1"}}, {}} {
		got, _ := s.ReportCubeTotals(ctx, f, w[0], w[1])
		checkCubeTotals(t, fmt.Sprint("retag ", f.TeamIDs), got, cubeOracleFor(events, f, w[0], w[1]))
	}
	if m, err := s.ReconcileReportCube(ctx, time.Time{}, cubeNow, false); err != nil || len(m) != 0 {
		t.Fatalf("reconcile after retag: %v %+v", err, m)
	}

	// Retention purge keeps the cube: whole purged hours still report.
	cut := cubeNow.Add(-24*time.Hour - 20*time.Minute)
	old := [2]time.Time{floorHour(cubeNow.Add(-47 * time.Hour)), floorHour(cut)}
	before, _ := s.ReportCubeTotals(ctx, CubeFilter{}, old[0], old[1])
	if _, err := s.PurgeUsageEvents(ctx, cut); err != nil {
		t.Fatal(err)
	}
	after, _ := s.ReportCubeTotals(ctx, CubeFilter{}, old[0], old[1])
	if before.Requests == 0 || after.Requests != before.Requests || after.CostNano != before.CostNano || after.ActiveUsers != before.ActiveUsers {
		t.Fatalf("purge changed cube history: before %+v after %+v", before, after)
	}
	// Reconcile and repair never rebuild purged hours from the (now empty) raw log.
	if _, err := s.ReconcileReportCube(ctx, time.Time{}, cubeNow, true); err != nil {
		t.Fatal(err)
	}
	again, _ := s.ReportCubeTotals(ctx, CubeFilter{}, old[0], old[1])
	if again.Requests != before.Requests {
		t.Fatalf("reconcile wiped purged hours: %d -> %d", before.Requests, again.Requests)
	}
}

func TestCubeHistogramPercentile(t *testing.T) {
	if CubeHistLower[0] != 1 || CubeHistLower[1] != 2 || CubeHistLower[2] != 3 || CubeHistLower[cubeHistBuckets-1] != 1<<20 {
		t.Fatalf("bounds %v", CubeHistLower)
	}
	for i := 1; i < cubeHistBuckets; i++ {
		if CubeHistLower[i] <= CubeHistLower[i-1] {
			t.Fatalf("bounds not increasing at %d: %v", i, CubeHistLower)
		}
	}
	rng := rand.New(rand.NewSource(5))
	for trial := 0; trial < 200; trial++ {
		var h CubeHistogram
		var vals []int64
		for i := 0; i < 1+rng.Intn(500); i++ {
			v := int64(1 + math.Exp(rng.Float64()*15))
			vals = append(vals, v)
			idx := cubeHistBuckets - 1
			for j := 1; j < cubeHistBuckets; j++ {
				if v < CubeHistLower[j] {
					idx = j - 1
					break
				}
			}
			h.Buckets[idx]++
			h.Count++
			h.Sum += v
			if h.Min == 0 || v < h.Min {
				h.Min = v
			}
			if v > h.Max {
				h.Max = v
			}
		}
		for _, p := range []float64{.01, .5, .9, .95, .99, 1} {
			est, ok := h.Percentile(p)
			exact := float64(nearestRank(vals, p))
			if !ok || exact < est.Low || exact > est.High {
				t.Fatalf("p%v exact %v estimate %+v", p, exact, est)
			}
		}
	}
}

// TestReportCubeScalePostgres measures backfill and read time at scale.
// Opt-in: JANUS_ROLLUP_TEST_DATABASE_URL plus JANUS_CUBE_SCALE_ROWS (e.g.
// 1200000). Events are spread over 60 days with a one-day spike holding most
// of them, like the dev load-test history.
func TestReportCubeScalePostgres(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("JANUS_CUBE_SCALE_ROWS"))
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") == "" || n == 0 {
		t.Skip("set JANUS_ROLLUP_TEST_DATABASE_URL and JANUS_CUBE_SCALE_ROWS")
	}
	s := newRollupStore(t)
	ctx := context.Background()
	now := cubeNow
	seedCubeScale(t, s, n, now)

	start := time.Now()
	cubeRollAll(t, s, now, 24)
	backfill := time.Since(start)
	c, _ := s.ReportCubeCoverage(ctx)
	var cubeRows int64
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM report_cube_hourly`).Scan(&cubeRows)
	_ = s.exec(ctx, `ANALYZE report_cube_hourly`)
	t.Logf("backfill %d hours in %v (%.0f events/s); cube rows %d (%.1f%% of raw)", c.HoursDone, backfill.Round(time.Millisecond),
		float64(n)/backfill.Seconds(), cubeRows, 100*float64(cubeRows)/float64(n))
	start = time.Now()
	for {
		done, err := s.RollupUsage(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	var rollupRows int64
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM usage_rollup`).Scan(&rollupRows)
	t.Logf("for comparison usage_rollup: %d rows, rolled in %v", rollupRows, time.Since(start).Round(time.Millisecond))

	from, to := now.Add(-45*24*time.Hour).Add(17*time.Minute), now.Add(-15*24*time.Hour)
	for _, f := range []CubeFilter{{}, {UserID: "user-7"}, {TeamIDs: []string{"team-3"}}, {Dims: map[string][]string{"model": {"mid-4"}}}} {
		start = time.Now()
		got, err := s.ReportCubeTotals(ctx, f, from, to)
		if err != nil {
			t.Fatal(err)
		}
		cubeTime := time.Since(start)
		pred, args, _ := s.cubeWhere(f)
		start = time.Now()
		raw, rawN, err := s.scanAggregate(ctx, `SELECT `+cubeMeasureAggSQL()+`, COUNT(*) FROM (`+s.cubeEventSQL("")+`) e WHERE `+pred,
			append([]any{FormatTime(from), FormatTime(to)}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var users int64
		_ = s.queryRow(ctx, `SELECT COUNT(DISTINCT user_id) FROM (`+s.cubeEventSQL("")+`) e WHERE `+pred+` AND user_id <> ''`,
			append([]any{FormatTime(from), FormatTime(to)}, args...)...).Scan(&users)
		rawTime := time.Since(start)
		rt := raw.totals()
		if got.Requests != rt.Requests || got.CostNano != rt.CostNano || got.TokensIn != rt.TokensIn || got.ActiveUsers != users || got.Latency.Count != rt.Latency.Count {
			t.Errorf("30-day totals differ: cube %+v raw %+v users %d", got, rt, users)
		}
		p95, _ := got.Latency.Percentile(.95)
		t.Logf("30-day window filter %+v: %d requests (%d raw rows read by the raw path); cube+tail %v (%d cube rows, %d tail rows) vs raw %v; p95 latency ~%v ms [%v, %v]",
			f, got.Requests, rawN, cubeTime.Round(time.Microsecond), got.CubeRows, got.RawRows, rawTime.Round(time.Microsecond), p95.Value, p95.Low, p95.High)
	}
}

// seedCubeScale writes n events over the 60 days before now with a one-day
// spike 40 days ago (JANUS_CUBE_SCALE_SHAPE picks the dimension shape).
func seedCubeScale(t *testing.T, s *Store, n int, now time.Time) {
	t.Helper()
	ctx := context.Background()
	start := time.Now()
	spike := n * 9 / 10
	// JANUS_CUBE_SCALE_SHAPE=independent draws every dimension from
	// co-prime moduli (worst case: almost every event is its own cube row).
	// The default correlates dimensions the way real traffic does: each of
	// 400 users has two API tokens, one team list, three favourite models;
	// endpoint, modality and upstream follow the model.
	shape := os.Getenv("JANUS_CUBE_SCALE_SHAPE")
	dims := `'user-' || (g % 400), CASE WHEN g % 400 < 10 THEN 'svc-' || (g % 5) ELSE '' END, 'tok-' || (g % 400) || '-' || ((g / 400) % 2),
		CASE (g % 400) % 4 WHEN 0 THEN '' WHEN 1 THEN 'team-' || (g % 7) ELSE 'team-' || (g % 7) || ',team-x' END,
		'up-' || (((g % 400) + (g / 400) % 3) % 12 % 3), 'mid-' || (((g % 400) + (g / 400) % 3) % 12), 'model-' || (((g % 400) + (g / 400) % 3) % 12),
		CASE WHEN ((g % 400) + (g / 400) % 3) % 12 = 5 THEN 'alias-1' ELSE '' END,
		CASE ((g % 400) + (g / 400) % 3) % 12 % 3 WHEN 0 THEN '/v1/chat/completions' WHEN 1 THEN '/v1/responses' ELSE '/v1/embeddings' END,
		CASE WHEN ((g % 400) + (g / 400) % 3) % 12 % 3 = 2 THEN 'embeddings' ELSE 'chat' END, CASE (g % 400) % 3 WHEN 0 THEN 'hermes' WHEN 1 THEN 'curl' ELSE '' END`
	sub := `CASE WHEN g % 400 % 13 = 0 THEN 'sub-1' ELSE '' END`
	snapshot := `'["g-' || (CAST(substr(user_id, 6) AS int) % 3) || '"]', 1, 'fam-' || (CAST(substr(model_id, 5) AS int) % 4)`
	if shape == "independent" {
		dims = `'user-' || (g % 400), CASE WHEN g % 11 = 0 THEN 'svc-' || (g % 5) ELSE '' END, 'tok-' || (g % 900),
		CASE g % 4 WHEN 0 THEN '' WHEN 1 THEN 'team-' || (g % 7) ELSE 'team-' || (g % 7) || ',team-x' END,
		'up-' || (g % 3), 'mid-' || (g % 12), 'model-' || (g % 12), CASE WHEN g % 5 = 0 THEN 'alias-' || (g % 3) ELSE '' END,
		CASE g % 3 WHEN 0 THEN '/v1/chat/completions' WHEN 1 THEN '/v1/responses' ELSE '/v1/embeddings' END,
		CASE WHEN g % 3 = 2 THEN 'embeddings' ELSE 'chat' END, CASE g % 4 WHEN 0 THEN 'hermes' WHEN 1 THEN 'curl' ELSE '' END`
		sub = `CASE WHEN g % 13 = 0 THEN 'sub-1' ELSE '' END`
		snapshot = `'["g-' || (length(id) % 3) || '"]', 1, 'fam-' || (length(id) % 4)`
	}
	// Base traffic over 60 days, then a spike day 40 days ago.
	seed := `INSERT INTO usage_event (id, created_at, user_id, service_token_id, token_id, team_ids, upstream_id, model_id, model_name,
		requested_model_name, endpoint_path, modality, client_app, http_status, tokens_in, tokens_out, tokens_cached, cost_nanousd,
		latency_ms, ttfb_ms, error_code, subscription_id, quota_violated, secgw_action, fallback_reason, token_accounting_method)
	SELECT 'scale-' || g, to_char((timestamp '` + now.Format("2006-01-02 15:04:05") + `' - (CAST($1 AS double precision) + random() * CAST($2 AS double precision)) * interval '1 second'), 'YYYY-MM-DD"T"HH24:MI:SS.US"000Z"'),
		` + dims + `,
		CASE WHEN g % 50 = 0 THEN 500 WHEN g % 97 = 0 THEN 429 WHEN g % 211 = 0 THEN 499 ELSE 200 END,
		(random() * 4000)::int, (random() * 900)::int, (random() * 100)::int, (random() * 2000000)::bigint,
		(exp(random() * 10))::int, (exp(random() * 8))::int, CASE WHEN g % 50 = 0 THEN 'upstream_error' ELSE '' END,
		` + sub + `, CASE WHEN g % 97 = 0 THEN 1 ELSE 0 END,
		CASE WHEN g % 301 = 0 THEN 'block' ELSE '' END, CASE WHEN g % 89 = 0 THEN 'upstream_error' ELSE '' END, 'usage'
	FROM generate_series(CAST($3 AS bigint), CAST($4 AS bigint)) g`
	if err := s.exec(ctx, seed, 0, 60*86400, 1, n-spike); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, seed, 40*86400, 86400, n-spike+1, n); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `INSERT INTO reporting_usage_snapshot (usage_id, recorded_at, group_ids, groups_known, model_family, provider, hosting, project, cost_center, cost_status, classification_known)
		SELECT id, created_at, `+snapshot+`, 'prov', 'cloud', '', '', 'priced', 1 FROM usage_event`); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d events (shape %q) in %v", n, shape, time.Since(start).Round(time.Millisecond))
}
