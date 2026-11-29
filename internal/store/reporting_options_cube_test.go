package store

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// With the cube initialized, every option dimension comes from the cube plus
// the raw tail, unsampled, and offers the same values as the rollup/sample
// path (which reads every event when the window holds fewer than the sample
// size).
func TestReportOptionsFromCube(t *testing.T) {
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			rng := rand.New(rand.NewSource(7))
			pick := func(v ...string) string { return v[rng.Intn(len(v))] }
			if err := s.exec(ctx, `INSERT INTO group_member(group_id,user_id) VALUES('group-1','alice')`); err != nil {
				t.Fatal(err)
			}
			events := []*UsageEvent{}
			for i := 0; i < 400; i++ {
				u := pick("alice", "bob", "carol", "")
				e := &UsageEvent{ID: fmt.Sprintf("opt-%d", i), CreatedAt: now.Add(-time.Duration(2+rng.Intn(80*24)) * time.Hour), UserID: u,
					TeamIDs: pick("", "team-1", "team-1,team-2", "team-3"), UpstreamID: pick("up-1", "up-2", ""), ModelID: pick("model-a", ""),
					ModelName: pick("gpt-x", "my/openai/gpt-4o", ""), RequestedModelName: pick("alias-1", "Auto", ""), EndpointPath: pick("/v1/chat/completions", ""),
					Modality: pick("chat", "image"), ClientApp: pick("cli", "web", ""), HTTPStatus: []int{200, 429, 0, 499}[rng.Intn(4)], ErrorCode: pick("", "rate_limited"),
					SubscriptionID: pick("", "sub-1"), GroupIDs: [][]string{nil, {}, {"group-1"}, {"group-1", "group-2"}}[rng.Intn(4)], Project: pick("", "proj-a"),
					CostCenter: pick("", "cc-1"), ModelFamily: pick("gpt", ""), ModelProvider: pick("openai", "anthropic"), ModelHosting: pick("cloud", "local"),
					ServiceTokenID: pick("", "", "", "svc-1"), CostStatus: "priced"}
				events = append(events, e)
			}
			// Only in the raw tail after the cube's watermark.
			events = append(events, &UsageEvent{ID: "opt-tail", CreatedAt: now.Add(-2 * time.Minute), UserID: "alice", TeamIDs: "team-1", ClientApp: "tail-app", ModelName: "tail-model", HTTPStatus: 201})
			if err := s.InsertUsageEvents(ctx, events, false); err != nil {
				t.Fatal(err)
			}
			reportOptionsRollAll(t, s)
			cases := []struct {
				scope reporting.Scope
				q     string
			}{{reporting.Scope{Admin: true}, ""}, {reporting.Scope{UserID: "alice"}, ""}, {reporting.Scope{TeamIDs: []string{"team-2"}}, ""}, {reporting.Scope{Admin: true}, "a"}, {reporting.Scope{Admin: true}, "TAIL"}}
			read := func(scope reporting.Scope, q string) *ReportOptions {
				req, err := NormalizeReportOptionsRequest(ReportOptionsRequest{Q: q})
				if err != nil {
					t.Fatal(err)
				}
				return s.reportFilterOptions(ctx, scope, req, now)
			}
			before := map[int]*ReportOptions{}
			for i, c := range cases {
				before[i] = read(c.scope, c.q)
			}
			reportCubeBuild(t, s, now, time.Time{})
			// Prove the cube answers: the rollup and the raw history it
			// covers are gone (only the tail after the watermark remains).
			wm, _, _ := s.ReportCubeWatermark(ctx)
			for _, q := range []string{`DELETE FROM usage_rollup`, `DELETE FROM reporting_usage_snapshot WHERE usage_id IN (SELECT id FROM usage_event WHERE created_at < ?)`, `DELETE FROM usage_event WHERE created_at < ?`} {
				args := []any{}
				if strings.Contains(q, "?") {
					args = append(args, FormatTime(wm))
				}
				if err := s.exec(ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			for i, c := range cases {
				after := read(c.scope, c.q)
				// The per-dimension reads (PostgreSQL GROUPING SETS, SQLite
				// DISTINCTs) used past the tuple cap agree with the tuple read.
				old := reportOptionsCubeTupleCap
				reportOptionsCubeTupleCap = 1
				perDim := read(c.scope, c.q)
				reportOptionsCubeTupleCap = old
				for _, d := range reporting.GetCatalog().Dimensions {
					if a, b := strings.Join(reportOptionIDs(after, d.ID), "|"), strings.Join(reportOptionIDs(perDim, d.ID), "|"); a != b {
						t.Fatalf("%+v %s: tuple read %v per-dimension %v", c, d.ID, a, b)
					}
				}
				if len(after.Unavailable) > 0 {
					t.Fatalf("unavailable: %v", after.Unavailable)
				}
				for _, d := range reporting.GetCatalog().Dimensions {
					dim := d.ID
					if after.Sampled[dim] {
						t.Fatalf("%s sampled on the cube path", dim)
					}
					a, b := reportOptionIDs(before[i], dim), reportOptionIDs(after, dim)
					if dim == "model" {
						// The rollup path also offers the names of models that
						// have an id; the cube offers the report's key only.
						have := map[string]bool{}
						for _, v := range a {
							have[v] = true
						}
						for _, v := range b {
							if !have[v] {
								t.Fatalf("%+v model %q not offered by the fallback path %v", c, v, a)
							}
						}
						continue
					}
					if strings.Join(a, "|") != strings.Join(b, "|") {
						t.Fatalf("%+v %s: fallback %v cube %v", c, dim, a, b)
					}
				}
			}
			o := read(reporting.Scope{Admin: true}, "")
			if !strings.Contains(strings.Join(reportOptionIDs(o, "client_app"), "|"), "tail-app") {
				t.Fatal("raw tail value missing")
			}
		})
	}
}

// TestReportOptionsScalePostgres times builder options (all dimensions,
// 90 days, cold cache) on the fallback path and on the cube. Opt-in:
// JANUS_ROLLUP_TEST_DATABASE_URL plus JANUS_CUBE_SCALE_ROWS.
func TestReportOptionsScalePostgres(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("JANUS_CUBE_SCALE_ROWS"))
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") == "" || n == 0 {
		t.Skip("set JANUS_ROLLUP_TEST_DATABASE_URL and JANUS_CUBE_SCALE_ROWS")
	}
	t.Cleanup(func() { reportOptionsSkipCube = false })
	s := reportScaleStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	var have int64
	_ = s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event`).Scan(&have)
	if have == 0 {
		seedCubeScale(t, s, n, cubeNow)
		cubeRollAll(t, s, cubeNow, 24)
	}
	reportOptionsRollAll(t, s)
	_ = s.exec(ctx, `ANALYZE`)
	reportOptionsSkipCube = true
	req, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{})
	for _, scope := range []reporting.Scope{{Admin: true}, {UserID: "user-7"}, {TeamIDs: []string{"team-3"}}} {
		start := time.Now()
		o := s.reportFilterOptions(ctx, scope, req, now)
		t.Logf("fallback (rollup + sample) %+v: %v, unavailable %v, sampled %d dims", scope, time.Since(start).Round(time.Millisecond), o.Unavailable, len(o.Sampled))
	}
	reportOptionsSkipCube = false
	for _, q := range []string{"", "mid"} {
		for _, scope := range []reporting.Scope{{Admin: true}, {UserID: "user-7"}, {TeamIDs: []string{"team-3"}}} {
			r, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{Q: q})
			start := time.Now()
			o := s.reportFilterOptions(ctx, scope, r, time.Now().UTC())
			el := time.Since(start)
			if len(o.Unavailable) > 0 || len(o.Sampled) > 0 {
				t.Fatalf("cube path: unavailable %v sampled %v", o.Unavailable, o.Sampled)
			}
			t.Logf("cube %+v q=%q: %v (%d users, %d models, %d endpoints)", scope, q, el.Round(time.Millisecond), len(o.Dimensions["user"]), len(o.Dimensions["model"]), len(o.Dimensions["endpoint"]))
		}
	}
}
