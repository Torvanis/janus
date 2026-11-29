package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// seedReportOps writes a week of requests (two providers, a model change
// on 4 March), Security Gateway findings and a credential inventory.
func seedReportOps(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(11))
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	change := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	events := []*UsageEvent{}
	for i := 0; i < 900; i++ {
		at := base.Add(time.Duration(rng.Intn(6*24*60)) * time.Minute)
		model := "model-a"
		if at.After(change) && rng.Intn(5) != 0 {
			model = "model-b"
		}
		up := []string{"up-1", "up-2", ""}[rng.Intn(3)]
		status := []int{200, 200, 200, 200, 200, 200, 200, 400, 429, 500}[rng.Intn(10)]
		if up == "up-2" && rng.Intn(4) == 0 {
			status = 503
		}
		if rng.Intn(50) == 0 {
			status = 0
		}
		e := &UsageEvent{ID: fmt.Sprintf("ops-%04d", i), CreatedAt: at, UserID: []string{"alice", "bob", ""}[rng.Intn(3)], UpstreamID: up,
			ModelID: model, ModelName: model, TokensIn: int64(rng.Intn(900)), TokensOut: int64(rng.Intn(400)), CostNano: int64(rng.Intn(2000000)),
			HTTPStatus: status, LatencyMs: 100 + rng.Intn(4000), CostStatus: "priced", ModelProvider: "openai", ModelFamily: "gpt", ModelHosting: "cloud"}
		if rng.Intn(12) == 0 {
			e.SecgwAction = "blocked"
		}
		if e.UserID == "" {
			e.ServiceTokenID = "st-used"
		}
		events = append(events, e)
	}
	if err := s.InsertUsageEvents(ctx, events, false); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `INSERT INTO secgw_term_list (id, name, match_mode, severity, terms_encrypted, created_at, updated_at) VALUES ('tl-1', 'Project names', 'word', 'high', 'x', ?, ?)`, FormatTime(base), FormatTime(base)); err != nil {
		t.Fatal(err)
	}
	type v struct{ user, model, policy, kind, rule, action string }
	kinds := []v{
		{"alice", "model-a", "p1", "content_safety", "violent_crimes,hate", "blocked"},
		{"bob", "model-b", "p1", "prompt_injection", "INJECTION", "observed"},
		{"alice", "model-b", "p1", "pii", "EMAIL", "redacted"},
		{"", "model-a", "p1", "secrets", "aws_access_key", "stream_cut"},
		{"bob", "model-b", SecgwFamilyPolicyID, "content_safety", "child_sexual_exploitation", "blocked"},
		{"bob", "model-b", SecgwFamilyPolicyID, "content_safety", "feeling_low", "supported"},
		{"alice", "model-b", "p1", "image_safety", "sexual_content,violence", "blocked"},
		{"alice", "model-a", "p1", "video_safety", "violence", "observed"},
		{"bob", "model-a", "p1", "terms", "tl-1", "blocked"},
		{"alice", "model-a", "p1", "content_safety", "", "checked"},
	}
	for i := 0; i < 200; i++ {
		k := kinds[rng.Intn(len(kinds))]
		at := base.Add(time.Duration(rng.Intn(6*24*60)) * time.Minute)
		if err := s.exec(ctx, `INSERT INTO secgw_violation (id, request_id, user_id, model_name, policy_id, kind, rule_id, severity, direction, action, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, 'high', 'ingress', ?, ?)`,
			fmt.Sprintf("v-%03d", i), fmt.Sprintf("req-%03d", i/2), k.user, k.model, k.policy, k.kind, k.rule, k.action, FormatTime(at)); err != nil {
			t.Fatal(err)
		}
	}
	day := func(n int) string { return FormatTime(base.AddDate(0, 0, n)) }
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO api_token (id, user_id, token_digest, prefix, description, created_at, last_used_at, revoked_at, kind) VALUES ('k-old', 'alice', 'd1', 'jk_aa', 'Laptop', ?, ?, '', '')`, []any{day(-200), day(-60)}},
		{`INSERT INTO api_token (id, user_id, token_digest, prefix, description, created_at, last_used_at, revoked_at, kind) VALUES ('k-new', 'bob', 'd2', 'jk_bb', 'CI', ?, ?, '', '')`, []any{day(-10), day(5)}},
		{`INSERT INTO api_token (id, user_id, token_digest, prefix, description, created_at, last_used_at, revoked_at, kind) VALUES ('k-never', 'bob', 'd3', 'jk_cc', '', ?, '', '', '')`, []any{day(-40)}},
		{`INSERT INTO api_token (id, user_id, token_digest, prefix, description, created_at, last_used_at, revoked_at, kind) VALUES ('k-revoked', 'bob', 'd4', 'jk_dd', 'Old', ?, '', ?, '')`, []any{day(-90), day(-1)}},
		{`INSERT INTO api_token (id, user_id, token_digest, prefix, description, created_at, last_used_at, revoked_at, kind) VALUES ('k-chat', 'bob', 'd5', 'jk_ee', 'Janus Chat', ?, '', '', 'chat')`, []any{day(-90)}},
		{`INSERT INTO service_token (id, name, token_digest, prefix, created_by_user_id, created_at, last_used_at, expires_at, revoked_at) VALUES ('st-used', 'Billing sync', 'd6', 'js_aa', 'alice', ?, ?, '', '')`, []any{day(-100), day(5)}},
		{`INSERT INTO service_token (id, name, token_digest, prefix, created_by_user_id, created_at, last_used_at, expires_at, revoked_at) VALUES ('st-idle', 'Nightly export', 'd7', 'js_bb', 'alice', ?, ?, '', '')`, []any{day(-300), day(-45)}},
		{`INSERT INTO service_token (id, name, token_digest, prefix, created_by_user_id, created_at, last_used_at, expires_at, revoked_at) VALUES ('st-expired', 'Old export', 'd8', 'js_cc', 'alice', ?, '', ?, '')`, []any{day(-300), day(-2)}},
		{`INSERT INTO scim_token (id, name, token_digest, prefix, created_at) VALUES ('scim-1', 'Okta', 'd9', 'scim_aa', ?)`, []any{day(-5)}},
	} {
		if err := s.exec(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
}

func reportOpsDefinitions() []reporting.Definition {
	out := []reporting.Definition{}
	for _, d := range reporting.GetCatalog().Templates {
		if !strings.Contains("security provider_sla migration credentials", d.Template) {
			continue
		}
		d.Scope, d.Period, d.Start, d.End = "organization", "custom", "2026-03-01T00:00:00Z", "2026-03-07T00:00:00Z"
		// Half-hour zones exercise the planner's local-midnight rule.
		d.Timezone = map[string]string{reporting.FamilySecurity: "Asia/Kolkata", reporting.FamilyProviderSLA: "Asia/Kolkata", reporting.FamilyMigration: "America/New_York"}[d.Template]
		if d.Timezone == "" {
			d.Timezone = "UTC"
		}
		switch d.Template {
		case reporting.FamilyProviderSLA:
			// A latency target no estimate can straddle: breach flags
			// must not depend on the engine's percentile precision.
			d.SLA = &reporting.SLATarget{AvailabilityPercent: 90, LatencyP95Ms: 1e6}
		case reporting.FamilyMigration:
			d.Migration = &reporting.MigrationSpec{FromModel: "model-a", ToModel: "model-b", ChangeAt: "2026-03-04T00:00:00Z"}
		}
		out = append(out, d)
	}
	return out
}

func reportOpsSection(t *testing.T, r *reporting.Result, id string) reporting.Section {
	t.Helper()
	for _, s := range r.Sections {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("section %s missing", id)
	return reporting.Section{}
}

// TestReportOpsTypesEngines runs the four operations report types on the raw
// engine (exact), the planner (hourly cube) and the chunked executor: the
// planner must match raw except for estimated latencies (inside their
// bounds), and chunked runs must match the planner byte for byte.
func TestReportOpsTypesEngines(t *testing.T) {
	if raceEnabled {
		t.Skip("pure single-goroutine query comparison; slow under -race")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportOps(t, s)
			now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
			reportCubeBuild(t, s, now, time.Time{})
			admin := reporting.Scope{Admin: true}
			rng := rand.New(rand.NewSource(3))
			defs := reportOpsDefinitions()
			if len(defs) != 4 {
				t.Fatalf("templates: %d", len(defs))
			}
			for _, d := range defs {
				planned, err := s.queryReportAt(ctx, d, admin, reportRunOpts{now: now})
				if err != nil {
					t.Fatalf("%s planner: %v", d.Template, err)
				}
				if planned.Plan.Engine != reportEnginePlanner {
					t.Fatalf("%s ran on %s", d.Template, planned.Plan.Engine)
				}
				exact := d
				exact.Precision = reporting.PrecisionExact
				raw, err := s.queryReportAt(ctx, exact, admin, reportRunOpts{now: now})
				if err != nil {
					t.Fatalf("%s raw: %v", d.Template, err)
				}
				if raw.Plan.Engine != reportEngineRaw {
					t.Fatalf("%s exact ran on %s", d.Template, raw.Plan.Engine)
				}
				chunked, plan, err := runChunked(t, s, d, admin, now, ReportPlanOptions{TargetChunkSeconds: 1e-12, MaxChunks: 6, MaxWindow: 31 * time.Hour}, rng)
				if err != nil {
					t.Fatalf("%s chunked: %v", d.Template, err)
				}
				if len(plan.Chunks) < 2 {
					t.Fatalf("%s: %d chunks", d.Template, len(plan.Chunks))
				}
				if a, b := reportExactJSON(t, planned), reportExactJSON(t, chunked); a != b {
					ca, cb := reportDiffContext(a, b)
					t.Fatalf("%s: chunked differs\nquery:   …%s…\nchunked: …%s…", d.Template, ca, cb)
				}
				got := *planned
				got.Sections = append([]reporting.Section(nil), planned.Sections...)
				reportAlignPercentiles(t, d.Template, raw, &got)
				for i, sec := range got.Sections {
					if sec.ID != "migration_change" {
						continue
					}
					w := raw.Sections[i].Rows[0].Values
					for k, a := range sec.Rows[0].Approx {
						if v := w[k]; v == nil || *v < a.Low-1e-9 || *v > a.High+1e-9 {
							t.Fatalf("%s: exact %v outside estimate %+v", k, w[k], a)
						}
						sec.Rows[0].Values[k] = w[k]
					}
				}
				raw.Definition = got.Definition
				if a, b := reportEquivalenceJSON(t, raw), reportEquivalenceJSON(t, &got); a != b {
					ca, cb := reportDiffContext(a, b)
					t.Fatalf("%s: raw and planner differ\nraw:     …%s…\nplanner: …%s…", d.Template, ca, cb)
				}
			}
		})
	}
}

// TestReportOpsTypesContent checks what each report type says.
func TestReportOpsTypesContent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedReportOps(t, s)
	now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	admin := reporting.Scope{Admin: true}
	defs := map[string]reporting.Definition{}
	for _, d := range reportOpsDefinitions() {
		d.Timezone = "UTC"
		defs[d.Template] = d
	}
	run := func(d reporting.Definition, scope reporting.Scope) *reporting.Result {
		t.Helper()
		r, err := s.queryReportAt(ctx, d, scope, reportRunOpts{now: now})
		if err != nil {
			t.Fatalf("%s: %v", d.Template, err)
		}
		return r
	}
	count := func(q string, args ...any) float64 {
		var n int64
		if err := s.queryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return float64(n)
	}

	// Security: counts only, the pass marker excluded, child safety and
	// media in their own tables, categories split.
	sec := run(defs[reporting.FamilySecurity], admin)
	sum := reportOpsSection(t, sec, "security_summary").Rows[0].Values
	if want := count(`SELECT COUNT(*) FROM secgw_violation WHERE action <> 'checked' AND created_at < ?`, "2026-03-07"); *sum["findings"] != want || want == 0 {
		t.Fatalf("findings %v want %v", *sum["findings"], want)
	}
	if want := count(`SELECT COUNT(*) FROM secgw_violation WHERE action = 'supported' AND created_at < ?`, "2026-03-07"); *sum["supported"] != want {
		t.Fatalf("supported %v want %v", *sum["supported"], want)
	}
	if sum["blocked_requests"] == nil || *sum["blocked_requests"] == 0 {
		t.Fatal("request-log blocks missing")
	}
	checks := map[string]bool{}
	for _, row := range reportOpsSection(t, sec, "security_outcomes").Rows {
		checks[row.Dimensions["check"]] = true
	}
	for _, c := range []string{"Child safety", "Content safety", "Image safety", "Video safety", "Prompt injection", "Personal data", "Secrets", "Blocked terms"} {
		if !checks[c] {
			t.Fatalf("check %s missing: %v", c, checks)
		}
	}
	cats := map[string]bool{}
	for _, row := range reportOpsSection(t, sec, "security_categories").Rows {
		cats[row.Dimensions["check"]+"/"+row.Dimensions["category"]] = true
	}
	for _, c := range []string{"Content safety/Violent crimes", "Content safety/Hate", "Image safety/Sexual content", "Image safety/Violence", "Blocked terms/Project names", "Personal data/EMAIL"} {
		if !cats[c] {
			t.Fatalf("category %s missing: %v", c, cats)
		}
	}
	for _, row := range reportOpsSection(t, sec, "security_child").Rows {
		if c := row.Dimensions["category"]; c != "Child sexual exploitation" && c != "Feeling low" {
			t.Fatalf("child safety row %v", row.Dimensions)
		}
	}
	for _, row := range reportOpsSection(t, sec, "security_media").Rows {
		if c := row.Dimensions["check"]; c != "Image safety" && c != "Video safety" {
			t.Fatalf("media row %v", row.Dimensions)
		}
	}
	var dayTotal float64
	for _, row := range reportOpsSection(t, sec, "security_trend").Rows {
		dayTotal += *row.Values["findings"]
	}
	if dayTotal != *sum["findings"] {
		t.Fatalf("trend %v total %v", dayTotal, *sum["findings"])
	}
	raw, _ := json.Marshal(sec)
	if strings.Contains(string(raw), "match_text") || strings.Contains(string(raw), "tl-1") {
		t.Fatal("finding detail leaked")
	}
	// A person filter narrows findings.
	alice := defs[reporting.FamilySecurity]
	alice.Filters = map[string][]string{"user": {"alice"}}
	if got, want := *reportOpsSection(t, run(alice, admin), "security_summary").Rows[0].Values["findings"], count(`SELECT COUNT(*) FROM secgw_violation WHERE action <> 'checked' AND user_id = 'alice' AND created_at < ?`, "2026-03-07"); got != want {
		t.Fatalf("filtered findings %v want %v", got, want)
	}

	// Admin only: a narrower scope is refused by validation and the store.
	for _, fam := range []string{reporting.FamilySecurity, reporting.FamilyCredentials} {
		d := defs[fam]
		d.Scope = "self"
		if _, err := s.queryReportAt(ctx, d, reporting.Scope{UserID: "alice"}, reportRunOpts{now: now}); err == nil {
			t.Fatalf("%s ran for a personal scope", fam)
		}
		if _, err := s.queryReportAt(ctx, defs[fam], reporting.Scope{Admin: true, TeamIDs: []string{"t"}}, reportRunOpts{now: now}); err == nil {
			t.Fatalf("%s ran for a team scope", fam)
		}
	}

	// Provider SLA: availability excludes client errors and unfinished
	// requests; requests without a provider are left out.
	sla := defs[reporting.FamilyProviderSLA]
	sla.SLA = &reporting.SLATarget{AvailabilityPercent: 95, LatencyP95Ms: 1e6}
	slaResult := run(sla, admin)
	ups := reportOpsSection(t, slaResult, "provider_sla").Rows
	if len(ups) != 2 {
		t.Fatalf("providers: %+v", ups)
	}
	for _, row := range ups {
		up := row.Dimensions["upstream"]
		finished := count(`SELECT COUNT(*) FROM usage_event WHERE upstream_id = ? AND http_status <> 0 AND created_at < ?`, up, "2026-03-07")
		server := count(`SELECT COUNT(*) FROM usage_event WHERE upstream_id = ? AND http_status >= 500 AND created_at < ?`, up, "2026-03-07")
		if *row.Values["availability"] != (finished-server)/finished {
			t.Fatalf("%s availability %v want %v", up, *row.Values["availability"], (finished-server)/finished)
		}
		breach := *row.Values["availability"]*100 < 95
		if (*row.Values["availability_breach"] == 1) != breach || (breach != strings.Contains(row.Dimensions["sla_status"], "below")) {
			t.Fatalf("%s breach flag %v status %q availability %v", up, *row.Values["availability_breach"], row.Dimensions["sla_status"], *row.Values["availability"])
		}
		if *row.Values["latency_breach"] != 0 {
			t.Fatal("latency breach under a huge target")
		}
	}
	if ups[0].Dimensions["upstream"] != "up-2" || *ups[0].Values["availability_breach"] != 1 {
		t.Fatalf("the failing provider should lead and breach: %+v", ups[0])
	}
	if n := len(reportOpsSection(t, slaResult, "provider_sla_days").Rows); n != 12 {
		t.Fatalf("provider days: %d", n)
	}
	// A tight latency target flags latency.
	sla.SLA.LatencyP95Ms = 1
	for _, row := range reportOpsSection(t, run(sla, admin), "provider_sla").Rows {
		if *row.Values["latency_breach"] != 1 {
			t.Fatalf("latency target ignored: %+v", row)
		}
	}

	// Migration: before/after split at the change date.
	mig := run(defs[reporting.FamilyMigration], admin)
	rows := reportOpsSection(t, mig, "migration").Rows
	if len(rows) != 4 || rows[0].Dimensions["phase"] != "Before" || rows[3].Dimensions["model"] != "model-b" {
		t.Fatalf("migration rows %+v", rows)
	}
	if want := count(`SELECT COUNT(*) FROM usage_event WHERE model_id = 'model-a' AND created_at < ?`, "2026-03-04"); *rows[0].Values["requests"] != want {
		t.Fatalf("before requests %v want %v", *rows[0].Values["requests"], want)
	}
	if *rows[1].Values["requests"] != 0 {
		t.Fatal("new model before the change")
	}
	change := reportOpsSection(t, mig, "migration_change").Rows[0].Values
	if change["traffic_moved"] == nil || *change["traffic_moved"] < .6 || change["cost_per_request_change"] == nil {
		t.Fatalf("migration change %v", change)
	}
	empty := defs[reporting.FamilyMigration]
	empty.Migration = nil
	if s := reportOpsSection(t, run(empty, admin), "migration"); len(s.Rows) != 0 || !strings.Contains(s.Notes[0], "Choose the model") {
		t.Fatalf("migration without settings: %+v", s)
	}

	// Credentials: unused or never used, active only.
	cred := run(defs[reporting.FamilyCredentials], admin)
	names := []string{}
	for _, row := range reportOpsSection(t, cred, "credentials").Rows {
		names = append(names, row.Dimensions["credential_name"]+"|"+row.Dimensions["status"]+"|"+row.Dimensions["user"])
	}
	if got := strings.Join(names, ","); got != "Laptop · jk_aa…|Not used in 30+ days|alice,Nightly export · js_bb…|Not used in 30+ days|alice,API key · jk_cc…|Never used|bob,Okta · scim_aa…|Never used|(none)" {
		t.Fatalf("credentials: %s", got)
	}
	cs := reportOpsSection(t, cred, "credentials_summary").Rows[0].Values
	if *cs["active_credentials"] != 6 || *cs["never_used_credentials"] != 2 || *cs["unused_credentials"] != 2 {
		t.Fatalf("credential summary %v", cs)
	}

	// Hidden costs: the operations sections survive without money.
	for _, d := range defs {
		r := run(d, reporting.Scope{Admin: true, HideCosts: true})
		raw, _ := json.Marshal(r)
		for _, money := range []string{"cost_usd", "cost_per_request"} {
			if strings.Contains(string(raw), money) {
				t.Fatalf("%s: %s leaked", d.Template, money)
			}
		}
		if len(r.Sections) < 2 {
			t.Fatalf("%s: sections dropped under hidden costs: %d", d.Template, len(r.Sections))
		}
	}
}
