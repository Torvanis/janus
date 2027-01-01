package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// The model filter of the security report finds what was recorded under the
// name administrators gave the model, the name it had before a rename, and
// the provider's own name.
func TestSecurityReportModelFilterFollowsRenames(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		up, err := s.CreateUpstream(ctx, "prov", "openai_compatible", "https://api.example.com", "", "")
		if err != nil {
			t.Fatal(err)
		}
		m, other := seedEnabledModel(t, s, up.ID, "vendor/raw-name"), seedEnabledModel(t, s, up.ID, "other")
		if err := s.SetModelDisplayName(ctx, m.ID, "fable-5"); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
		find := func(event *UsageEvent, name string) {
			t.Helper()
			event.ID, event.CreatedAt, event.HTTPStatus = NewID(), at, 200
			insertUsage(t, s, event)
			if err := s.InsertSecgwViolations(ctx, []*SecgwViolation{{RequestID: event.ID, UsageEventID: event.ID, ModelName: name, Kind: string(SecgwCheckSecrets), RuleID: "aws", Action: SecgwActionBlocked, Severity: "high", Direction: "input", CreatedAt: at}}); err != nil {
				t.Fatal(err)
			}
		}
		find(&UsageEvent{ModelID: m.ID, ModelName: "fable-5"}, "fable-5")
		find(&UsageEvent{ModelID: m.ID, ModelName: "old-fable"}, "old-fable")
		find(&UsageEvent{ModelName: "vendor/raw-name"}, "vendor/raw-name")
		find(&UsageEvent{ModelID: other.ID, ModelName: "other"}, "other")
		d := reportDefinition()
		d.Template, d.Dimensions, d.Metrics, d.Sections = "security", []string{"day"}, []string{"requests", "security_blocks"}, []string{"security"}
		for id, want := range map[string]float64{m.ID: 3, other.ID: 1} {
			d.Filters = map[string][]string{"model": {id}}
			r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := *reportOpsSection(t, r, "security_summary").Rows[0].Values["findings"]; got != want {
				t.Errorf("%v findings, want %v", got, want)
			}
		}
	})
}

// Reports call a model what every other page calls it, and say the provider
// when two models have the same name.
func TestReportsNameModelsLikeTheConsole(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		at := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
		ids := map[string]string{}
		for provider, name := range map[string]string{"cheap": "llama-4", "dear": "llama-4", "third": "vendor/raw-name"} {
			up, err := s.CreateUpstream(ctx, provider, "openai_compatible", "https://"+provider+".example.com", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.UpsertDiscoveredModel(ctx, up.ID, name, []string{"chat"}); err != nil {
				t.Fatal(err)
			}
			m, err := s.ModelByUpstreamAndName(ctx, up.ID, name)
			if err != nil {
				t.Fatal(err)
			}
			ids[provider] = m.ID
			insertUsage(t, s, &UsageEvent{CreatedAt: at, UserID: "u", UpstreamID: up.ID, ModelID: m.ID, ModelName: name, HTTPStatus: 200})
		}
		if err := s.SetModelDisplayName(ctx, ids["third"], "fable-5"); err != nil {
			t.Fatal(err)
		}
		r, err := s.QueryReport(ctx, reportDefinition(), reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{ids["cheap"]: "llama-4 (cheap)", ids["dear"]: "llama-4 (dear)", ids["third"]: "fable-5"}
		if len(r.Rows) != 3 {
			t.Fatalf("%d rows", len(r.Rows))
		}
		for _, row := range r.Rows {
			if got := row.Dimensions["model_label"]; got != want[row.Dimensions["model"]] {
				t.Errorf("model shown as %q, want %q", got, want[row.Dimensions["model"]])
			}
		}
		var csv strings.Builder
		if err := reporting.Export(&csv, *r, "csv"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(csv.String(), "llama-4 (cheap)") || !strings.Contains(csv.String(), "llama-4 (dear)") {
			t.Errorf("the CSV does not tell the two models apart:\n%s", csv.String())
		}
	})
}

// The quotas report shows media limits in the unit people set them in, and
// what was used of them.
func TestQuotaReportCoversMediaLimits(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		quota := func(subject, id, metric string, limit int64) {
			t.Helper()
			if err := s.CreateQuota(ctx, &Quota{SubjectType: subject, SubjectID: id, Metric: metric, Limit: limit, Window: WindowDaily, BreachBehavior: BreachLetFinish}); err != nil {
				t.Fatal(err)
			}
		}
		quota("user", "u", MetricImageCostUSD, 5_000_000_000)
		quota("user", "u", MetricImageCount, 10)
		quota("user", "u", MetricRequests, 10)
		quota("user", "u", MetricVideoMinutes, 600)
		quota("team", "t1", MetricVideoCount, 4)
		quota("user", "u", MetricSoundMinutes, 60)
		day := floorHour(time.Now().UTC()).Truncate(24 * time.Hour)
		if err := s.exec(ctx, `UPDATE report_quota_history SET effective_from=?`, reportPolicyTime(day.AddDate(0, 0, -5))); err != nil {
			t.Fatal(err)
		}
		at := day.Add(-20 * time.Hour)
		insertUsage(t, s,
			&UsageEvent{CreatedAt: at, UserID: "u", TeamIDs: "t1", HTTPStatus: 200, Modality: "image", MediaKind: "image", MediaCount: 4, CostNano: 2_000_000_000},
			&UsageEvent{CreatedAt: at, UserID: "u", TeamIDs: "t1,t2", HTTPStatus: 200, Modality: "video", MediaKind: "video", MediaCount: 1, MediaSeconds: 150, CostNano: 1},
			&UsageEvent{CreatedAt: at, UserID: "v", TeamIDs: "t2", HTTPStatus: 200, Modality: "video", MediaKind: "video", MediaCount: 7, MediaSeconds: 900, CostNano: 1})
		d := reportDefinition()
		d.Start, d.End = day.AddDate(0, 0, -1).Format(time.RFC3339), day.Format(time.RFC3339)
		d.Template, d.Sections = "quotas", []string{"quotas"}
		r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string][3]float64{MetricImageCostUSD: {5, 2, .4}, MetricImageCount: {10, 4, .4}, MetricRequests: {10, 2, .2},
			MetricVideoMinutes: {10, 2.5, .25}, MetricVideoCount: {4, 1, .25}, MetricSoundMinutes: {1, 0, 0}}
		rows := reportOpsSection(t, r, "quota_windows").Rows
		if len(rows) != len(want) {
			t.Fatalf("%d quota windows, want %d", len(rows), len(want))
		}
		for _, row := range rows {
			metric := row.Dimensions["metric"]
			for i, key := range []string{"limit", "observed", "utilization"} {
				if v := row.Values[key]; v == nil || *v != want[metric][i] {
					t.Errorf("%s: %s = %v, want %v", metric, key, v, want[metric][i])
				}
			}
		}
	})
}

// The quotas report counts the requests the quota itself counts: not the ones
// Janus refused, nor the further calls of one Chat reply.
func TestQuotaReportCountsRequestsLikeTheQuota(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		for _, q := range []*Quota{{SubjectType: "user", SubjectID: "u"}, {SubjectType: "team", SubjectID: "t1"}, {SubjectType: "user", SubjectID: "u", ModelID: "alias"}} {
			q.Metric, q.Limit, q.Window, q.BreachBehavior = MetricRequests, 10, WindowDaily, BreachLetFinish
			if err := s.CreateQuota(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		day := floorHour(time.Now().UTC()).Truncate(24 * time.Hour)
		if err := s.exec(ctx, `UPDATE report_quota_history SET effective_from=?`, reportPolicyTime(day.AddDate(0, 0, -5))); err != nil {
			t.Fatal(err)
		}
		at := day.Add(-20 * time.Hour)
		for i := range 12 {
			e := &UsageEvent{CreatedAt: at.Add(time.Duration(i) * time.Second), UserID: "u", TeamIDs: "t1", ModelID: "m", ManagedModelID: "alias", HTTPStatus: 200, Modality: "chat"}
			switch {
			case i >= 7:
				e.ChatSubcall = true
			case i >= 3:
				e.HTTPStatus, e.ErrorCode, e.Refused, e.QuotaViolated = 429, "policy.quota_exceeded", true, true
			}
			insertUsage(t, s, e)
		}
		from := day.AddDate(0, 0, -1)
		if n, err := s.SumMetricSince(ctx, "user", "u", "", MetricRequests, from); err != nil || n != 3 {
			t.Fatalf("the quota counted %d (%v), want 3", n, err)
		}
		rollUsageAll(t, s, time.Now().UTC()) // the report may read the hourly table
		d := reportDefinition()
		d.Start, d.End = from.Format(time.RFC3339), day.Format(time.RFC3339)
		d.Template, d.Sections = "quotas", []string{"quotas"}
		r, err := s.QueryReport(ctx, d, reporting.Scope{Admin: true})
		if err != nil {
			t.Fatal(err)
		}
		rows := reportOpsSection(t, r, "quota_windows").Rows
		if len(rows) != 3 {
			t.Fatalf("%d quota windows, want 3", len(rows))
		}
		for _, row := range rows {
			if used, of := row.Values["observed"], row.Values["utilization"]; used == nil || of == nil || *used != 3 || *of != .3 {
				t.Errorf("the report shows %v requests, %v of the limit; want 3 and 0.3", used, of)
			}
		}
	})
}

// The hourly report summaries of a token whose requests are past retention
// move with it.
func TestMovingTokenHistoryMovesReportSummariesPastRetention(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		u, _, err := s.UpsertUserFromIdentity(ctx, "mv", "mv@example.test", "Mv", false, false)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.CreateTeam(ctx, "A", u.ID)
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.CreateTeam(ctx, "B", u.ID)
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := s.CreateTeamToken(ctx, u.ID, "ci", a.ID)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		insertUsage(t, s, &UsageEvent{CreatedAt: floorHour(now.AddDate(0, 0, -40)).Add(time.Minute), UserID: u.ID, TokenID: tok.ID, TeamIDs: a.ID, HTTPStatus: 200, CostNano: 1e9})
		cubeRollAll(t, s, now, 24)
		if _, err := s.PurgeUsageEvents(ctx, now.AddDate(0, 0, -30)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.ChangeTokenTeam(ctx, tok.ID, u.ID, b.ID, true); err != nil {
			t.Fatal(err)
		}
		var left, moved int
		if err := s.queryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN team_ids=? THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN team_ids=? THEN 1 ELSE 0 END),0) FROM report_cube_hourly WHERE token_id=?`, a.ID, b.ID, tok.ID).Scan(&left, &moved); err != nil {
			t.Fatal(err)
		}
		if left != 0 || moved != 1 {
			t.Errorf("%d summary rows still on the old team, %d on the new", left, moved)
		}
	})
}

// "Last 7 days" with exact percentiles also runs in the week the clocks go
// back, when seven days last 169 hours.
func TestExactSevenDayReportRunsWhenClocksGoBack(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, _, err := s.UpsertUserFromIdentity(ctx, "adm", "adm@example.test", "Adm", true, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reporting.Definition{Version: 1, Name: "Exact", Scope: "organization", Period: "last_7_days", Precision: "exact", Timezone: "America/New_York", GroupMode: "historical", Dimensions: []string{"model"}, Metrics: []string{"requests", "latency_p95_ms"}}
	run, err := s.enqueueReportAt(ctx, u.ID, "", d, time.Date(2026, 11, 3, 15, 0, 0, 0, time.UTC), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.QueryReport(ctx, run.Definition, reporting.Scope{Admin: true}); err != nil {
		t.Error(err)
	}
	// An eighth day, or 169 hours in any other week, is still too long.
	d.Period, d.Start, d.End = "custom", "2026-10-20T00:00:00-04:00", "2026-10-27T01:00:00-04:00"
	if err := reporting.Validate(d); err == nil {
		t.Error("seven days and an hour accepted")
	}
}

// Images billed per image report no output tokens: their output size is
// unknown, not 0.
func TestImageRequestsHaveNoOutputSize(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		now := time.Now().UTC()
		at := now.Add(-time.Hour)
		insertUsage(t, s,
			&UsageEvent{CreatedAt: at, UserID: "u", ModelID: "img", ModelName: "img", HTTPStatus: 200, Modality: "image", AccountingMode: "request_measured", LatencyMs: 4000, MediaKind: "image", MediaCount: 1},
			&UsageEvent{CreatedAt: at, UserID: "u", ModelID: "img2", ModelName: "img2", HTTPStatus: 200, Modality: "image", AccountingMode: "measured_unpriced", TokensIn: 12, LatencyMs: 4000},
			&UsageEvent{CreatedAt: at, UserID: "u", ModelID: "chat", ModelName: "chat", HTTPStatus: 200, Modality: "chat", AccountingMode: "upstream_reported", TokensIn: 5, TokensOut: 40})
		p, err := s.ModelPerformanceSeriesFor(context.Background(), UsageScope{Start: now.AddDate(0, 0, -1), End: now}, 30*time.Minute, 48, PerfSelect{Top: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Models) != 3 {
			t.Fatalf("%d models", len(p.Models))
		}
		for _, m := range p.Models {
			if (m.AvgOutputTokens != nil) != (m.ModelID == "chat") {
				t.Errorf("%s: output size %v", m.ModelID, m.AvgOutputTokens)
			}
		}
	})
}
