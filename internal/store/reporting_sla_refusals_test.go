package store

import (
	"context"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// The provider reliability report judges a provider by the requests it
// handled: Janus's own refusals and requests the caller stopped carry its id
// but count nowhere, on every engine.
func TestProviderSLALeavesOutRefusedAndStoppedRequests(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		at := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
		events := []*UsageEvent{}
		add := func(n, status int, code string, latency int) {
			for i := range n {
				events = append(events, &UsageEvent{CreatedAt: at.Add(time.Duration(i) * time.Second), UserID: "u", UpstreamID: "up", ModelID: "m", ModelName: "m", HTTPStatus: status, ErrorCode: code, LatencyMs: latency, CostStatus: "priced"})
			}
		}
		add(4, 200, "", 5000)
		add(1, 200, "policy.quota_exceeded", 5000) // cut mid-stream: the provider answered
		add(4, 502, "upstream.unavailable", 5000)
		add(1, 500, "", 5000)
		add(90, 429, "policy.quota_exceeded", 1)
		add(20, 403, "policy.security_blocked", 1)
		add(5, 503, "server_error", 1)
		add(10, 499, "request.stopped", 60000)
		insertUsage(t, s, events...)

		check := func(t *testing.T, d reporting.Definition, engine string) {
			t.Helper()
			r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
			if err != nil {
				t.Fatal(err)
			}
			if r.Plan.Engine != engine {
				t.Fatalf("ran on %s, want %s", r.Plan.Engine, engine)
			}
			v := reportOpsSection(t, r, "provider_sla").Rows[0].Values
			for key, want := range map[string]float64{"requests": 10, "completed_requests": 10, "server_errors": 5, "errors": 5, "availability": .5, "error_rate": .5} {
				if v[key] == nil || *v[key] != want {
					t.Errorf("%s: %s = %v, want %v", engine, key, v[key], want)
				}
			}
			day := reportOpsSection(t, r, "provider_sla_days").Rows
			if len(day) != 1 || *day[0].Values["requests"] != 10 {
				t.Errorf("%s: days %+v", engine, day)
			}
			for _, p95 := range []*float64{v["latency_p95_ms"], day[0].Values["latency_p95_ms"]} {
				if p95 == nil || *p95 < 3000 || *p95 > 8000 {
					t.Errorf("%s: p95 %v, every answer took 5000 ms", engine, p95)
				}
			}
		}
		d := reportDefinition()
		d.Template, d.Dimensions, d.Metrics, d.Sections = "provider_sla", []string{"upstream"}, []string{"requests"}, []string{"provider_sla"}
		check(t, d, reportEngineRaw)
		cubeRollAll(t, s, at.AddDate(0, 1, 0), 24)
		check(t, d, reportEnginePlanner)
	})
}
