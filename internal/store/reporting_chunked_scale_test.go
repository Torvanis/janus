package store

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// TestReportExecutorScalePostgres times chunked runs on the planner scale
// fixture and fits the per-row and per-query costs the plan uses
// (reportCubeRowSeconds, reportRawRowSeconds, reportQuerySeconds). Opt-in:
// JANUS_ROLLUP_TEST_DATABASE_URL plus JANUS_CUBE_SCALE_ROWS (seeds when the
// schema is empty; JANUS_PLAN_SCALE_SCHEMA keeps it between runs).
func TestReportExecutorScalePostgres(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("JANUS_CUBE_SCALE_ROWS"))
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") == "" || n == 0 {
		t.Skip("set JANUS_ROLLUP_TEST_DATABASE_URL and JANUS_CUBE_SCALE_ROWS")
	}
	s := reportScaleStore(t)
	ctx := context.Background()
	now := cubeNow
	var have int64
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event`).Scan(&have)
	if have == 0 {
		seedCubeScale(t, s, n, now)
		cubeRollAll(t, s, now, 24)
		_ = s.exec(ctx, `ANALYZE report_cube_hourly`)
	}
	from, to := now.Add(-45*24*time.Hour).Add(17*time.Minute), now.Add(-15*24*time.Hour)
	week := now.Add(-10 * 24 * time.Hour).Truncate(time.Hour)
	base := func() reporting.Definition {
		return reporting.Definition{Version: 1, Template: "usage", Scope: "organization", Period: "custom",
			Start: from.Format(time.RFC3339), End: to.Format(time.RFC3339), Timezone: "UTC", GroupMode: "historical",
			Dimensions: []string{"model"}, Metrics: []string{"requests", "tokens_in", "cost_usd", "errors", "active_users", "latency_p95_ms"}}
	}
	cases := []struct {
		name string
		def  func() reporting.Definition
	}{
		{"30d unfiltered", base},
		{"30d compare", func() reporting.Definition { d := base(); d.Compare = true; return d }},
		{"30d day x model Asia/Kolkata", func() reporting.Definition {
			d := base()
			d.Dimensions, d.Timezone = []string{"day", "model"}, "Asia/Kolkata"
			return d
		}},
		{"30d sections", func() reporting.Definition {
			d := base()
			d.Sections = []string{"executive", "usage", "reliability", "governance"}
			return d
		}},
		{"30d day x user Kolkata, compare + 5 sections", func() reporting.Definition {
			d := base()
			d.Dimensions, d.Timezone, d.Compare = []string{"day", "user"}, "Asia/Kolkata", true
			d.Sections = []string{"executive", "usage", "reliability", "governance", "integrations"}
			return d
		}},
		{"7d approximate", func() reporting.Definition {
			d := base()
			d.Start, d.End = week.Format(time.RFC3339), week.Add(7*24*time.Hour).Format(time.RFC3339)
			return d
		}},
		{"7d exact", func() reporting.Definition {
			d := base()
			d.Start, d.End, d.Precision = week.Format(time.RFC3339), week.Add(7*24*time.Hour).Format(time.RFC3339), reporting.PrecisionExact
			return d
		}},
	}
	scope := reporting.Scope{Admin: true}
	// Observations for the fit: chunk time ~ a*cubeRows + b*rawRows + c*queries.
	var obs [][4]float64
	for _, c := range cases {
		d := c.def()
		at := time.Now().UTC()
		var single time.Duration
		var want *reporting.Result
		for i := 0; i < 2; i++ {
			began := time.Now()
			r, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: at})
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if el := time.Since(began); i == 0 || el < single {
				single = el
			}
			want = r
		}
		began := time.Now()
		plan, err := s.PlanReportRun(ctx, d, scope, at, ReportPlanOptions{})
		if err != nil {
			t.Fatal(err)
		}
		planTime := time.Since(began)
		var partials []json.RawMessage
		var execTime time.Duration
		for _, ch := range plan.Chunks {
			began := time.Now()
			p, _, err := s.ExecuteReportChunk(ctx, d, scope, ch)
			if err != nil {
				t.Fatal(err)
			}
			el := time.Since(began)
			execTime += el
			partials = append(partials, p)
			var part reportChunkPartial
			_ = json.Unmarshal(p, &part)
			var cube, raw, queries float64
			for _, a := range part.Answers {
				cube += float64(a.CubeRows)
				raw += float64(a.RawRows)
				if a.CubeRows > 0 {
					queries++
				}
				if a.RawRows > 0 {
					queries++
				}
			}
			if plan.Engine == reportEnginePlanner {
				obs = append(obs, [4]float64{cube, raw, queries, el.Seconds()})
			}
		}
		began = time.Now()
		var size int
		for _, p := range partials {
			var part reportChunkPartial
			_ = json.Unmarshal(p, &part)
			size += len(p)
		}
		decode := time.Since(began)
		began = time.Now()
		got, err := s.MergeReportChunks(ctx, d, scope, partials)
		if err != nil {
			t.Fatal(err)
		}
		mergeTime := time.Since(began)
		if a, b := reportExactJSON(t, want), reportExactJSON(t, got); a != b {
			ca, cb := reportDiffContext(a, b)
			t.Fatalf("%s: chunked differs\nquery:   …%s…\nchunked: …%s…", c.name, ca, cb)
		}
		total := planTime + execTime + mergeTime
		t.Logf("  partials %d KB, decoding them %v", size/1024, decode.Round(time.Millisecond))
		t.Logf("%-30s %8d req engine=%-7s single %7v | chunked %7v (plan %v, %d chunks %v, merge %v) | estimate %.2fs",
			c.name, got.SourceRows, plan.Engine, single.Round(time.Millisecond), total.Round(time.Millisecond), planTime.Round(time.Millisecond),
			len(plan.Chunks), execTime.Round(time.Millisecond), mergeTime.Round(time.Millisecond), plan.EstimatedSeconds)
	}
	// Least squares (3 unknowns, normal equations).
	var m [3][4]float64
	for _, o := range obs {
		for i := 0; i < 3; i++ {
			for j := 0; j < 3; j++ {
				m[i][j] += o[i] * o[j]
			}
			m[i][3] += o[i] * o[3]
		}
	}
	for i := 0; i < 3; i++ {
		p := m[i][i]
		if math.Abs(p) < 1e-12 {
			t.Logf("fit: singular (column %d)", i)
			return
		}
		for j := i; j < 4; j++ {
			m[i][j] /= p
		}
		for k := 0; k < 3; k++ {
			if k != i {
				f := m[k][i]
				for j := i; j < 4; j++ {
					m[k][j] -= f * m[i][j]
				}
			}
		}
	}
	t.Logf("fit over %d chunks: %.3g s/cube row, %.3g s/raw row, %.3g s/query (plan uses %.3g, %.3g, %.3g)",
		len(obs), m[0][3], m[1][3], m[2][3], reportCubeRowSeconds, reportRawRowSeconds, reportQuerySeconds)
}
