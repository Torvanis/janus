package store

// Report-options timing at production scale. Opt-in: needs
// JANUS_ROLLUP_TEST_DATABASE_URL (loopback PostgreSQL) and
// JANUS_OPTIONS_SCALE_ROWS (e.g. 1300000). JANUS_OPTIONS_SCALE_SCHEMA keeps a
// seeded schema between runs (restart the server in between for a cold
// shared_buffers measurement); without it a throwaway schema is seeded.

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

func TestReportOptionsScale(t *testing.T) {
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	rows, _ := strconv.Atoi(os.Getenv("JANUS_OPTIONS_SCALE_ROWS"))
	if dsn == "" || rows <= 0 {
		t.Skip("JANUS_ROLLUP_TEST_DATABASE_URL / JANUS_OPTIONS_SCALE_ROWS not set")
	}
	ctx := context.Background()
	s := reportOptionsScaleStore(t, dsn, os.Getenv("JANUS_OPTIONS_SCALE_SCHEMA"))
	var have int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event`).Scan(&have); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if have < rows {
		reportOptionsScaleSeed(t, s, now, rows)
	} else if _, ok, _ := s.rollupWatermark(ctx); !ok {
		reportOptionsScaleRollup(t, s, now)
	}
	t.Logf("usage_event rows: %d", max(have, rows))

	org := reporting.Scope{Admin: true}
	all, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{})
	timed := func(name string, fn func() *ReportOptions) *ReportOptions {
		t.Helper()
		if strings.Contains(name, "uncached") {
			s.optionsCache = newReportOptionsCache()
		}
		start := time.Now()
		o := fn()
		t.Logf("%-34s %8.1f ms unavailable=%v", name, float64(time.Since(start).Microseconds())/1000, o.Unavailable)
		if len(o.Unavailable) != 0 {
			t.Errorf("%s: unavailable dimensions %v", name, o.Unavailable)
		}
		return o
	}
	// First call on this connection pool: cold plan + (after a server
	// restart) cold shared buffers.
	o := timed("org all dims (first, uncached)", func() *ReportOptions { return s.reportFilterOptions(ctx, org, all, now) })
	for _, dim := range []string{"user", "upstream", "endpoint", "model", "client_app"} {
		if len(o.Dimensions[dim]) == 0 {
			t.Errorf("no %s options", dim)
		}
	}
	timed("org all dims (again, uncached)", func() *ReportOptions { return s.reportFilterOptions(ctx, org, all, now) })
	team := reporting.Scope{TeamIDs: []string{"team-3"}}
	timed("team scope (uncached)", func() *ReportOptions { return s.reportFilterOptions(ctx, team, all, now) })
	self := reporting.Scope{UserID: "user-07"}
	timed("self scope (uncached)", func() *ReportOptions { return s.reportFilterOptions(ctx, self, all, now) })

	d := reporting.GetCatalog().Templates[1]
	d.Scope = "organization"
	admin := reportOptionsScaleAdmin(t, s)
	via := func(name string, req ReportOptionsRequest) {
		timed(name, func() *ReportOptions {
			o, err := s.ReportFilterOptions(ctx, admin, d, req)
			if err != nil {
				t.Fatal(err)
			}
			return o
		})
	}
	via("ReportFilterOptions miss", ReportOptionsRequest{})
	via("ReportFilterOptions hit", ReportOptionsRequest{})
	via("type-ahead dim=model q=gpt", ReportOptionsRequest{Dimensions: []string{"model"}, Q: "gpt"})
	via("type-ahead dim=upstream q=up-1", ReportOptionsRequest{Dimensions: []string{"upstream"}, Q: "up-1"})
}

func reportOptionsScaleStore(t *testing.T, dsn, schema string) *Store {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		t.Fatal("JANUS_ROLLUP_TEST_DATABASE_URL must be a loopback disposable database")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	keep := schema != ""
	if !keep {
		schema = "optscale_" + strings.ReplaceAll(strings.ToLower(NewID()), "-", "")[:16]
	}
	if _, err := admin.Exec(`CREATE SCHEMA IF NOT EXISTS ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !keep {
			_, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		}
		_ = admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	s, err := Open(context.Background(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func reportOptionsScaleAdmin(t *testing.T, s *Store) string {
	t.Helper()
	ctx := context.Background()
	u, _, err := s.UpsertUserFromIdentity(ctx, "optscale-admin", "optscale-admin@example.test", "Scale Admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// reportOptionsScaleSeed writes dev-like traffic: 2,000 template events with
// dev's cardinalities (≈24 users, 26 upstreams, 50 models, 31 endpoints,
// 16 client apps, 7 team lists; ≈60 rollup rows per hour), each with its
// reporting snapshot, then
// copies them in SQL into rows events spread over 85 days, inserted in time
// order like live traffic, and rolls everything up.
func reportOptionsScaleSeed(t *testing.T, s *Store, now time.Time, rows int) {
	t.Helper()
	ctx := context.Background()
	if err := s.exec(ctx, `TRUNCATE usage_event, reporting_usage_snapshot, usage_rollup, usage_rollup_state`); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(42))
	pick := func(prefix string, n int) string { return fmt.Sprintf("%s-%02d", prefix, rng.Intn(n)) }
	teams := []string{"", "team-1", "team-2", "team-3", "team-1,team-2", "team-4", "team-5,team-6"}
	const templates = 2000
	events := make([]*UsageEvent, 0, templates)
	for i := 0; i < templates; i++ {
		// Rollup-key columns follow one of 50 "personas" (dev's hourly
		// rollup holds ≈35 rows per hour); the other columns vary freely.
		k := rng.Intn(50)
		e := &UsageEvent{
			CreatedAt: now.Add(-time.Duration(i) * time.Second), UserID: fmt.Sprintf("user-%02d", k%24), TeamIDs: teams[k%len(teams)],
			UpstreamID: pick("up", 26), ModelID: fmt.Sprintf("mid-%02d", k), ModelName: fmt.Sprintf("gpt-model-%02d", k), RequestedModelName: fmt.Sprintf("alias-%02d", k%20),
			EndpointPath: pick("/v1/endpoint", 31), ClientApp: pick("app", 16), Modality: pick("modality", 4), HTTPMethod: "POST",
			HTTPStatus: 200, TokensIn: rng.Int63n(5000), TokensOut: rng.Int63n(2000),
			CostNano: rng.Int63n(1_000_000), Project: pick("project", 5), CostCenter: pick("cc", 4), ModelFamily: pick("family", 6),
			ModelProvider: pick("provider", 5), ModelHosting: pick("hosting", 3), GroupIDs: []string{pick("group", 8)},
		}
		if rng.Intn(100) < 3 {
			e.HTTPStatus = []int{429, 500, 499}[rng.Intn(3)]
			e.ErrorCode = pick("err", 6)
		}
		events = append(events, e)
	}
	if err := s.InsertUsageEvents(ctx, events, false); err != nil {
		t.Fatal(err)
	}
	cols := func(table string) []string {
		r, err := s.query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name=? AND table_schema=current_schema() ORDER BY ordinal_position`, table)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		out := []string{}
		for r.Next() {
			var c string
			if err := r.Scan(&c); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		return out
	}
	copies := (rows + templates - 1) / templates
	span := 85 * 24 * time.Hour
	start := time.Now()
	// m maps every copy to a new id and a time, ordered like live inserts.
	if err := s.exec(ctx, `CREATE TABLE optscale_map AS
		SELECT e.id AS tid, md5(e.id || ':' || g)::uuid::text AS nid,
			to_char((TIMESTAMP '`+now.Format("2006-01-02 15:04:05")+`' - ((g - 1) * `+strconv.Itoa(templates)+` + rn) * INTERVAL '`+strconv.FormatInt(int64(span/time.Microsecond)/int64(copies*templates), 10)+` microseconds'), 'YYYY-MM-DD"T"HH24:MI:SS.US"000Z"') AS ts
		FROM (SELECT id, row_number() OVER (ORDER BY id) AS rn FROM usage_event) e, generate_series(1, `+strconv.Itoa(copies)+`) g`); err != nil {
		t.Fatal(err)
	}
	ev := cols("usage_event")
	evSel := []string{}
	for _, c := range ev {
		switch c {
		case "id":
			evSel = append(evSel, "m.nid")
		case "created_at":
			evSel = append(evSel, "m.ts")
		default:
			evSel = append(evSel, "e."+c)
		}
	}
	sn := cols("reporting_usage_snapshot")
	snSel := []string{}
	for _, c := range sn {
		switch c {
		case "usage_id":
			snSel = append(snSel, "m.nid")
		case "recorded_at":
			snSel = append(snSel, "m.ts")
		default:
			snSel = append(snSel, "f."+c)
		}
	}
	if err := s.exec(ctx, `CREATE TABLE optscale_ev AS SELECT * FROM usage_event`); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `CREATE TABLE optscale_sn AS SELECT * FROM reporting_usage_snapshot`); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `TRUNCATE usage_event, reporting_usage_snapshot`); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `INSERT INTO usage_event (`+strings.Join(ev, ",")+`) SELECT `+strings.Join(evSel, ",")+`
		FROM optscale_map m JOIN optscale_ev e ON e.id = m.tid ORDER BY m.ts`); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `INSERT INTO reporting_usage_snapshot (`+strings.Join(sn, ",")+`) SELECT `+strings.Join(snSel, ",")+`
		FROM optscale_map m JOIN optscale_sn f ON f.usage_id = m.tid ORDER BY m.ts`); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `DROP TABLE optscale_map, optscale_ev, optscale_sn`); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d events + snapshots in %s", copies*templates, time.Since(start).Round(time.Second))
	reportOptionsScaleRollup(t, s, now)
}

func reportOptionsScaleRollup(t *testing.T, s *Store, now time.Time) {
	t.Helper()
	ctx := context.Background()
	start := time.Now()
	wm := floorHour(now)
	if err := s.foldRaw(ctx, now.Add(-400*24*time.Hour), wm, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.setRollupWatermark(ctx, wm); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"usage_event", "reporting_usage_snapshot", "usage_rollup"} {
		if err := s.exec(ctx, `VACUUM ANALYZE `+tb); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("rolled up and analyzed in %s", time.Since(start).Round(time.Second))
}
