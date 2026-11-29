package store

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// TestReportingScale times reports over a PostgreSQL database seeded with
// about 1.2 million usage events: a quiet current 30 days (about 30,000
// events) and a previous 30 days holding a load-test spike, the shape that
// made compare reports fail on dev. It only runs when
// JANUS_REPORT_SCALE_DATABASE_URL names a disposable loopback database; the
// seed is written once and reused, so before/after runs see the same data.
func TestReportingScale(t *testing.T) {
	dsn := os.Getenv("JANUS_REPORT_SCALE_DATABASE_URL")
	if dsn == "" {
		t.Skip("JANUS_REPORT_SCALE_DATABASE_URL not set")
	}
	ctx := context.Background()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s.Dialect() != DialectPostgres {
		t.Skip("scale test is PostgreSQL only")
	}
	// The seed is anchored to a fixed instant so the custom periods below
	// cover the same rows on every run.
	anchor := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event WHERE id LIKE 'perf-%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		start := time.Now()
		ts := func(expr string) string {
			return `to_char((` + expr + `) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"000Z"')`
		}
		anchorSQL := `TIMESTAMPTZ '` + anchor.Format(time.RFC3339) + `'`
		insert := func(prefix string, count int, when string) {
			q := `INSERT INTO usage_event (id, created_at, user_id, team_ids, upstream_id, model_id, model_name, endpoint_path, modality,
  tokens_in, tokens_out, tokens_cached, cost_nanousd, http_status, latency_ms, ttfb_ms, client_app, error_code, secgw_action,
  client_user_agent, client_ip, x_forwarded_for, referer, secgw_violations)
SELECT '` + prefix + `' || g, ` + ts(when) + `, 'perf-user-' || (g % 50),
  CASE g % 5 WHEN 0 THEN 'team-a,team-b' WHEN 1 THEN 'team-b' WHEN 2 THEN 'team-c' ELSE '' END,
  'upstream-' || (g % 3), 'model-' || (g % 50), 'model-' || (g % 50), '/v1/chat/completions', CASE WHEN g % 10 = 0 THEN 'embeddings' ELSE 'chat' END,
  g % 4000, g % 900, g % 200, (g % 5000) * 1000, CASE WHEN g % 40 = 0 THEN 500 ELSE 200 END, 50 + g % 3000, 20 + g % 700,
  CASE g % 3 WHEN 0 THEN 'cli' ELSE 'web' END, CASE WHEN g % 40 = 0 THEN 'upstream_error' ELSE '' END, '',
  'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36', '10.0.0.' || (g % 250), '203.0.113.7, 10.0.0.1', 'https://example.test/app', 0
FROM generate_series(1, ` + strconv.Itoa(count) + `) g`
			if err := s.exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		// Previous 30 days: a 1.15M-row one-day spike plus background.
		insert("perf-spike-", 1150000, anchorSQL+` - interval '45 days' + (g % 86400) * interval '1 second'`)
		insert("perf-prev-", 30000, anchorSQL+` - interval '60 days' + (g % 2592000) * interval '1 second'`)
		// Current 30 days: background only.
		insert("perf-cur-", 30000, anchorSQL+` - interval '30 days' + (g % 2592000) * interval '1 second'`)
		if err := s.exec(ctx, `INSERT INTO reporting_usage_snapshot (`+reportingFactColumns+`)
SELECT id, created_at, CASE WHEN user_id < 'perf-user-2' THEN '["grp-1","grp-2"]' ELSE '["grp-1"]' END, 1, 'family', 'provider', 'cloud', '', '', 'priced', 1
FROM usage_event WHERE id LIKE 'perf-%'`); err != nil {
			t.Fatal(err)
		}
		if err := s.exec(ctx, `ANALYZE usage_event`); err != nil {
			t.Fatal(err)
		}
		if err := s.exec(ctx, `ANALYZE reporting_usage_snapshot`); err != nil {
			t.Fatal(err)
		}
		t.Logf("seeded in %s", time.Since(start).Round(time.Millisecond))
	}
	base := reporting.Definition{Version: 1, Template: "usage", Scope: "organization", Period: "custom", Timezone: "UTC", GroupMode: "historical",
		Dimensions: []string{"model"}, Metrics: []string{"requests", "cost_usd", "tokens_in", "errors", "active_users", "latency_p95_ms"}}
	current := func(d reporting.Definition) reporting.Definition {
		d.Start, d.End = anchor.AddDate(0, 0, -30).Format(time.RFC3339), anchor.Format(time.RFC3339)
		return d
	}
	spike := func(d reporting.Definition) reporting.Definition {
		d.Start, d.End = anchor.AddDate(0, 0, -60).Format(time.RFC3339), anchor.AddDate(0, 0, -30).Format(time.RFC3339)
		return d
	}
	cases := []struct {
		name  string
		d     reporting.Definition
		scope reporting.Scope
	}{
		{"30d current, no compare", current(base), reporting.Scope{Admin: true}},
		{"30d current, compare (previous has 1.18M rows)", func() reporting.Definition { d := current(base); d.Compare = true; return d }(), reporting.Scope{Admin: true}},
		{"30d current, compare, team scope", func() reporting.Definition { d := current(base); d.Compare = true; return d }(), reporting.Scope{TeamIDs: []string{"team-b"}}},
		{"30d spike, narrow filter model-7 (23.6k rows)", func() reporting.Definition {
			d := spike(base)
			d.Filters = map[string][]string{"model": {"model-7"}}
			return d
		}(), reporting.Scope{Admin: true}},
		{"30d spike, narrow filter model-7, compare", func() reporting.Definition {
			d := spike(base)
			d.Compare = true
			d.Filters = map[string][]string{"model": {"model-7"}}
			return d
		}(), reporting.Scope{Admin: true}},
		{"30d spike, no filter (1.18M rows)", spike(base), reporting.Scope{Admin: true}},
	}
	for _, c := range cases {
		for run := 0; run < 2; run++ { // first run warms the cache; both are logged
			start := time.Now()
			r, err := s.QueryReport(ctx, c.d, c.scope)
			elapsed := time.Since(start).Round(time.Millisecond)
			if err != nil {
				t.Logf("%-50s run %d: %8s  error: %v", c.name, run+1, elapsed, err)
				continue
			}
			prev := "-"
			if r.PreviousTotals != nil && r.PreviousTotals["requests"] != nil {
				prev = strconv.Itoa(int(*r.PreviousTotals["requests"]))
			}
			t.Logf("%-50s run %d: %8s  rows=%d previous=%s", c.name, run+1, elapsed, r.SourceRows, prev)
		}
	}
}
