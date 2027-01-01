package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

// reportEquivalenceStores returns SQLite always and PostgreSQL too when
// JANUS_ROLLUP_TEST_DATABASE_URL names a disposable loopback database.
func reportEquivalenceStores(t *testing.T) map[string]*Store {
	t.Helper()
	out := map[string]*Store{"sqlite": newTestStore(t)}
	if os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL") != "" {
		out["postgres"] = newRollupStore(t)
	}
	return out
}

// reportEquivalenceBase is the start of the fixture: December 2025 through
// March 2026, so it spans a US daylight-saving change and month ends.
var reportEquivalenceBase = time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)

// seedReportEquivalence writes a varied fixture: several users, service
// tokens, multi-team and multi-group callers, missing snapshots, unknown
// classification, every cost status, stopped and incomplete statuses,
// personal plans and odd model names. It returns the number of events.
func seedReportEquivalence(t *testing.T, s *Store) int {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(42))
	pick := func(v ...string) string { return v[rng.Intn(len(v))] }
	users := []string{"alice", "bob", "carol", "dave", ""}
	teams := map[string]string{"alice": "team-1,team-2", "bob": "team-2", "carol": "team-3,team-1", "dave": "", "": ""}
	groups := map[string][]string{"alice": {"group-1", "group-2"}, "bob": {"group-3"}, "carol": {}, "dave": nil, "": nil}
	for _, m := range [][2]string{{"group-1", "alice"}, {"group-2", "alice"}, {"group-3", "bob"}, {"group-3", "dave"}} {
		if err := s.exec(ctx, `INSERT INTO group_member(group_id,user_id) VALUES(?,?)`, m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
	type model struct{ id, name string }
	models := []model{{"model-a", "gpt-x"}, {"model-b", "claude-y"}, {"", "my/openai/gpt-4o"}, {"", "my//odd/name"}, {"", "MY/openai/x"}, {"", ""}, {"model-c", "my/anthropic/c"}, {"", "plain"}}
	statuses := []int{200, 200, 200, 200, 200, 200, 201, 400, 429, 499, 500, 503}
	events := []*UsageEvent{}
	n := 3000
	for i := 0; i < n; i++ {
		u := users[rng.Intn(len(users))]
		m := models[rng.Intn(len(models))]
		// Minute resolution with a fixed seed gives some identical timestamps.
		at := reportEquivalenceBase.Add(time.Duration(rng.Intn(120*24*60)) * time.Minute)
		e := &UsageEvent{
			ID: fmt.Sprintf("evt-%05d", rng.Intn(1000000)) + fmt.Sprintf("-%d", i), CreatedAt: at, UserID: u, TeamIDs: teams[u],
			UpstreamID: pick("upstream-1", "upstream-2", ""), ModelID: m.id, ModelName: m.name,
			RequestedModelName: pick("gpt-x", "auto", ""), EndpointPath: pick("/v1/chat/completions", "/v1/embeddings", ""),
			Modality: pick("chat", "embeddings", "image", ""), TokensIn: int64(rng.Intn(5000)), TokensOut: int64(rng.Intn(2000)),
			TokensCached: int64(rng.Intn(300)), AccountingMode: pick("upstream_reported", "byte_count_fallback", "estimated_tokens", "ESTIMATED"),
			CostNano: int64(rng.Intn(3000000)), HTTPStatus: statuses[rng.Intn(len(statuses))], LatencyMs: rng.Intn(4) * rng.Intn(3000),
			TTFBMs: rng.Intn(3) * rng.Intn(900), ClientApp: pick("cli", "web", ""), ErrorCode: pick("", "", "rate_limited", "upstream_error"),
			QuotaViolated: rng.Intn(10) == 0, FallbackReason: pick("", "", "", "timeout"), SecgwAction: pick("", "allow", "block", "blocked", "stream_cut"),
			SubscriptionID: pick("", "", "sub-1"), GroupIDs: groups[u], Project: pick("", "proj-a", "proj-b"), CostCenter: pick("", "cc-1"),
			ModelFamily: pick("gpt", "claude"), ModelProvider: pick("openai", "anthropic"), ModelHosting: pick("cloud", "local"),
			CostStatus: pick("priced", "priced", "known_free"),
		}
		// Warning-raising traits are rare, so which warning comes first
		// differs between filters and periods.
		switch rng.Intn(60) {
		case 0:
			e.HTTPStatus = 0
		case 1:
			e.CostStatus = pick("unpriced", "disabled", "unknown")
		case 2:
			e.ModelFamily = ""
		case 3:
			e.ModelHosting = ""
		}
		if rng.Intn(15) == 0 {
			e.UserID, e.ServiceTokenID, e.TeamIDs, e.GroupIDs = "", pick("token-1", "token-2"), pick("", "team-2"), nil
		}
		// Classifier runs, on nobody or on a request (classifier_cost.go).
		if i%9 == 0 {
			e.ClientApp = []string{InternalClientApp, InternalRoutingClientApp, InternalInsightsClientApp}[i%3]
			if i%2 == 0 {
				e.RunModelID, e.RunModelName = "model-guard", "guard"
			} else {
				e.UserID, e.ServiceTokenID, e.TeamIDs, e.GroupIDs = "", "", "", nil
			}
		}
		events = append(events, e)
	}
	if err := s.InsertUsageEvents(ctx, events, false); err != nil {
		t.Fatal(err)
	}
	// Some requests have no snapshot row at all (pre-reporting history).
	for i, e := range events {
		if i%23 == 0 {
			if err := s.exec(ctx, `DELETE FROM reporting_usage_snapshot WHERE usage_id=?`, e.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	return n
}

// reportEquivalenceDomain lists every value each dimension takes in the
// fixture, as the legacy engine sees it.
func reportEquivalenceDomain(t *testing.T, s *Store) map[string][]string {
	t.Helper()
	d := reportDefinition()
	facts, err := s.reportFactsLegacy(context.Background(), reportEquivalenceBase, reportEquivalenceBase.AddDate(0, 5, 0), reporting.Scope{Admin: true}, d)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, dim := range strings.Fields("user team group model upstream requested_model modality model_family provider hosting client_app billing_source project cost_center service_token status error endpoint day week month") {
		seen := map[string]bool{}
		for _, f := range facts {
			for _, v := range reportDimension(f, dim, time.UTC) {
				seen[v] = true
			}
		}
		for v := range seen {
			out[dim] = append(out[dim], v)
		}
		sort.Strings(out[dim])
	}
	return out
}

func reportEquivalenceJSON(t *testing.T, r *reporting.Result) string {
	t.Helper()
	c := *r
	c.GeneratedAt, c.DataCutoff = time.Time{}, time.Time{}
	if c.Definition.Period != "custom" {
		c.Start, c.End = time.Time{}, time.Time{} // relative to the call's clock
	}
	// Planner metadata is not part of the legacy contract.
	c.DataAsOf, c.Plan, c.TotalsApprox, c.PreviousTotalsApprox = nil, nil, nil, nil
	reportStripRowCompare(&c)
	strip := func(rows []reporting.Row) []reporting.Row {
		out := make([]reporting.Row, len(rows))
		for i, row := range rows {
			row.Approx = nil
			out[i] = row
		}
		return out
	}
	c.Rows = strip(c.Rows)
	c.Sections = append([]reporting.Section(nil), c.Sections...)
	for i := range c.Sections {
		c.Sections[i].Rows = strip(c.Sections[i].Rows)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// reportStripRowCompare removes what the per-row comparison adds (the legacy
// engine predates it; reporting_rowcompare_test.go compares it across
// engines): comparison columns, values and estimates, the baseline
// description and the unmatched-groups disclosure. Rows are copied.
func reportStripRowCompare(c *reporting.Result) {
	c.Comparison = nil
	cols := func(in []reporting.Column) []reporting.Column {
		if in == nil {
			return nil
		}
		out := []reporting.Column{}
		for _, col := range in {
			if _, suffix := reporting.CompareBase(strings.TrimSuffix(col.Key, "_label")); suffix == "" {
				out = append(out, col)
			}
		}
		return out
	}
	rows := func(in []reporting.Row) []reporting.Row {
		if in == nil {
			return nil
		}
		out := make([]reporting.Row, len(in))
		for i, row := range in {
			vals := map[string]*float64{}
			for k, v := range row.Values {
				if _, suffix := reporting.CompareBase(k); suffix == "" {
					vals[k] = v
				}
			}
			var approx map[string]reporting.Approx
			for k, a := range row.Approx {
				if _, suffix := reporting.CompareBase(k); suffix == "" {
					if approx == nil {
						approx = map[string]reporting.Approx{}
					}
					approx[k] = a
				}
			}
			if row.Values == nil {
				vals = nil
			}
			row.Values, row.Approx = vals, approx
			out[i] = row
		}
		return out
	}
	notes := func(in []string) []string {
		if in == nil {
			return nil
		}
		out := []string{}
		for _, n := range in {
			if n != reporting.CompareUnmatchedNote {
				out = append(out, n)
			}
		}
		return out
	}
	c.Columns, c.Rows, c.Warnings = cols(c.Columns), rows(c.Rows), notes(c.Warnings)
	c.Sections = append([]reporting.Section(nil), c.Sections...)
	for i := range c.Sections {
		c.Sections[i].Columns, c.Sections[i].Rows, c.Sections[i].Notes = cols(c.Sections[i].Columns), rows(c.Sections[i].Rows), notes(c.Sections[i].Notes)
		// A highlight threshold replaces the legacy 50% outlier rule.
		if c.Sections[i].ID == "comparison" && c.Definition.CompareHighlightPercent > 0 {
			c.Sections[i].Notes = nil
			for _, row := range c.Sections[i].Rows {
				for k := range row.Values {
					if strings.HasSuffix(k, "_outlier") {
						delete(row.Values, k)
					}
				}
			}
		}
	}
}

// reportPercentileMetrics are the metrics the planner estimates.
var reportPercentileMetrics = []string{"latency_p50_ms", "latency_p95_ms", "ttfb_p95_ms"}

// reportAlignPercentiles checks every estimated value of got against the
// exact legacy value (inside the estimate's bounds; null exactly when the
// legacy value is null), then copies the legacy value into got so the rest
// can be compared byte for byte. Comparison-section values derived from
// percentile totals are copied too. It returns the number of checks.
func reportAlignPercentiles(t *testing.T, label string, want, got *reporting.Result) int {
	t.Helper()
	checks := 0
	align := func(where string, w, g map[string]*float64, approx map[string]reporting.Approx) {
		for _, m := range reportPercentileMetrics {
			gv, ok := g[m]
			if !ok {
				continue
			}
			wv := w[m]
			a, marked := approx[m]
			switch {
			case wv == nil && gv == nil:
			case wv == nil || gv == nil:
				t.Fatalf("%s %s %s: exact %v estimate %v", label, where, m, wv, gv)
			case !marked:
				if *wv != *gv {
					t.Fatalf("%s %s %s: unmarked value %v differs from exact %v", label, where, m, *gv, *wv)
				}
			case *wv < a.Low || *wv > a.High || *gv < a.Low || *gv > a.High:
				t.Fatalf("%s %s %s: exact %v estimate %v outside [%v, %v]", label, where, m, *wv, *gv, a.Low, a.High)
			}
			g[m] = wv
			checks++
		}
	}
	align("totals", want.Totals, got.Totals, got.TotalsApprox)
	align("previous", want.PreviousTotals, got.PreviousTotals, got.PreviousTotalsApprox)
	if len(want.Rows) == len(got.Rows) {
		for i := range got.Rows {
			align("row", want.Rows[i].Values, got.Rows[i].Values, got.Rows[i].Approx)
		}
	}
	if len(want.Sections) == len(got.Sections) {
		for i := range got.Sections {
			ws, gs := want.Sections[i], got.Sections[i]
			if len(ws.Rows) != len(gs.Rows) {
				continue
			}
			for j := range gs.Rows {
				align("section "+gs.ID, ws.Rows[j].Values, gs.Rows[j].Values, gs.Rows[j].Approx)
				if gs.ID == "comparison" {
					for _, m := range reportPercentileMetrics {
						for _, k := range []string{m + "_relative_change", m + "_outlier"} {
							if _, ok := gs.Rows[j].Values[k]; ok {
								gs.Rows[j].Values[k] = ws.Rows[j].Values[k]
							}
						}
					}
				}
			}
		}
	}
	return checks
}

// reportEquivalenceDefinitions builds many definitions: every dimension
// alone, combinations, every filter kind (present, absent, unknown, none,
// empty, malformed values), every section family, compare on and off,
// historical and current groups, several time zones and periods.
func reportEquivalenceDefinitions(domain map[string][]string) []reporting.Definition {
	allMetrics := strings.Fields("requests tokens_in tokens_out tokens_cached cost_usd errors success_rate latency_p50_ms latency_p95_ms ttfb_p95_ms cache_hit_rate active_users quota_denials security_blocks fallbacks estimated_requests unpriced_requests classifier_runs classifier_cost_usd")
	dims := strings.Fields("user team group model upstream requested_model modality model_family provider hosting client_app billing_source project cost_center service_token status error endpoint day week month")
	periods := [][2]string{{"2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z"}, {"2026-03-01T00:00:00Z", "2026-03-20T00:00:00Z"}, {"2026-01-10T05:30:00Z", "2026-02-14T17:00:00Z"}}
	zones := []string{"UTC", "America/New_York", "Asia/Kolkata"}
	base := func(i int) reporting.Definition {
		p := periods[i%len(periods)]
		return reporting.Definition{Version: 1, Template: "usage", Scope: "organization", Period: "custom", Start: p[0], End: p[1], Timezone: zones[i%len(zones)], GroupMode: []string{"historical", "current"}[i%2], Metrics: allMetrics, Compare: i%3 != 2}
	}
	out := []reporting.Definition{}
	i := 0
	next := func() reporting.Definition { i++; return base(i) }
	for _, dim := range dims {
		d := next()
		d.Dimensions = []string{dim}
		out = append(out, d)
		values := domain[dim]
		filters := [][]string{{"(unknown)"}, {"(none)"}, {"does-not-exist"}, {""}, {"a,b"}, {" " + firstOr(values, "x")}}
		if len(values) > 0 {
			filters = append(filters, []string{values[0]}, []string{values[len(values)-1]}, []string{values[len(values)/2], "does-not-exist"})
		}
		if len(values) > 2 {
			filters = append(filters, values[:len(values)/2+1])
		}
		switch dim {
		case "billing_source":
			filters = append(filters, []string{"plan:openai"}, []string{"plan"}, []string{"organization"}, []string{"plan:"}, []string{"plan:anthropic", "organization"}, []string{"plan:OPENAI"})
		case "status":
			filters = append(filters, []string{"200", "0499"}, []string{"0"}, []string{"499", "500"}, []string{"+200"})
		case "model":
			filters = append(filters, []string{"gpt-x"}, []string{"plain", "model-a", "my//odd/name"})
		case "team":
			filters = append(filters, []string{"team-1"}, []string{"team-2", "team-3"}, []string{"TEAM-1"}, []string{"team-1,team-2"})
		case "group":
			filters = append(filters, []string{"group-1"}, []string{"group-3", "(none)"}, []string{"(unknown)", "group-2"})
		case "day":
			filters = append(filters, []string{"2026-02-03", "2026-03-08"}, []string{"2026-3-8"}, []string{"2026-03-09"})
		case "week":
			filters = append(filters, []string{"2026-02-02"}, []string{"2026-03-09"}, []string{"2026-02-03"})
		case "month":
			filters = append(filters, []string{"2026-02"}, []string{"2026-03", "2026-01"}, []string{"2026-2"})
		}
		for _, f := range filters {
			d := next()
			d.Dimensions = []string{dims[(i*7)%len(dims)]}
			d.Filters = map[string][]string{dim: f}
			out = append(out, d)
		}
	}
	// Combined filters and multi-dimension groupings.
	for k := 0; k < 40; k++ {
		d := next()
		d.Dimensions = []string{dims[k%len(dims)], dims[(k*5+3)%len(dims)]}
		if k%4 == 0 {
			d.Dimensions = append(d.Dimensions, "day")
		}
		a, b := dims[(k*3)%len(dims)], dims[(k*11+1)%len(dims)]
		d.Filters = map[string][]string{}
		if va := domain[a]; len(va) > 0 {
			d.Filters[a] = va[:(k%len(va))+1]
		}
		if vb := domain[b]; len(vb) > 1 && b != a {
			d.Filters[b] = vb[len(vb)/2:]
		}
		out = append(out, d)
	}
	// Every section family, with and without filters and a scenario.
	for _, family := range strings.Fields("executive usage adoption portfolio quotas reliability efficiency integrations governance data_quality") {
		for _, filtered := range []bool{false, true} {
			d := next()
			d.Sections = []string{family}
			d.Dimensions = []string{"model"}
			d.ScenarioDiscountPercent = 15
			if filtered {
				d.Filters = map[string][]string{"modality": {"chat", "(unknown)"}}
			}
			out = append(out, d)
		}
	}
	// Exact precision: allowed for periods of at most 7 days (the 5-day
	// window crosses the New York DST change); refused beyond.
	for k, p := range [][2]string{{"2026-03-05T00:00:00Z", "2026-03-10T00:00:00Z"}, {"2026-02-01T00:00:00Z", "2026-02-08T00:00:00Z"}, {"2026-02-01T00:00:00Z", "2026-02-20T00:00:00Z"}} {
		d := next()
		d.Start, d.End, d.Precision = p[0], p[1], reporting.PrecisionExact
		d.Dimensions = []string{[]string{"upstream", "day", "team"}[k]}
		d.Sections = []string{"reliability", "usage"}
		out = append(out, d)
	}
	// Comparison baselines: same period last year (the fixture has no data
	// a year earlier, so baseline totals are zero) and custom baselines
	// inside the fixture (overlapping the current period, shorter, across
	// the New York DST change), with a highlight threshold.
	for k, b := range []struct{ to, start, end string }{
		{reporting.CompareToLastYear, "", ""},
		{reporting.CompareToCustom, "2025-12-15T00:00:00Z", "2026-01-15T00:00:00Z"},
		{reporting.CompareToCustom, "2026-02-20T05:30:00Z", "2026-03-12T17:00:00Z"},
		{reporting.CompareToPrevious, "", ""},
	} {
		d := next()
		d.Compare, d.CompareTo, d.CompareStart, d.CompareEnd = true, b.to, b.start, b.end
		d.CompareHighlightPercent = []float64{0, 10, 25, 200}[k]
		d.Dimensions = [][]string{{"team"}, {"model", "day"}, {"week"}, {"month", "user"}}[k]
		d.Sections = [][]string{nil, {"executive"}, {"usage", "reliability"}, {"adoption"}}[k]
		out = append(out, d)
	}
	// Relative periods; their compare windows use calendar arithmetic.
	for _, p := range []string{"last_7_days", "last_30_days", "previous_month"} {
		d := next()
		d.Period, d.Start, d.End = p, "", ""
		d.Dimensions = []string{"team"}
		out = append(out, d)
	}
	return out
}

func firstOr(v []string, fallback string) string {
	if len(v) == 0 {
		return fallback
	}
	return v[0]
}

func TestReportingEquivalenceWithLegacyEngine(t *testing.T) {
	if raceEnabled {
		// Pure query-equivalence matrix with no concurrency: under -race it takes
		// 7+ minutes. The FIPS CI job (no -race) runs it in full.
		t.Skip("equivalence matrix runs in the non-race (FIPS) job")
	}
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seedReportEquivalence(t, s)
			domain := reportEquivalenceDomain(t, s)
			defs := reportEquivalenceDefinitions(domain)
			scopes := []reporting.Scope{{Admin: true}, {UserID: "alice"}, {UserID: "bob", HideCosts: true}, {TeamIDs: []string{"team-1"}}, {Admin: true, TeamIDs: []string{"team-2"}}, {TeamIDs: []string{"team-3", "team-2"}}, {TeamIDs: []string{"TEAM-1", ""}}}
			compared, nonEmpty, withCompare := 0, 0, 0
			orders := map[string]bool{}
			for i, d := range defs {
				for j, scope := range scopes {
					if (i+j)%3 != 0 && j != 0 {
						continue // keep the matrix bounded; every definition runs at org scope
					}
					want, wantErr := s.queryReportLegacy(ctx, d, scope)
					got, gotErr := s.QueryReport(ctx, d, scope)
					if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && wantErr.Error() != gotErr.Error()) {
						t.Fatalf("definition %d scope %+v: error mismatch: legacy=%v new=%v\n%+v", i, scope, wantErr, gotErr, d)
					}
					if wantErr != nil {
						continue
					}
					if a, b := reportEquivalenceJSON(t, want), reportEquivalenceJSON(t, got); a != b {
						ca, cb := reportDiffContext(a, b)
						t.Fatalf("definition %d scope %+v: results differ\nlegacy: …%s…\nnew:    …%s…\ndef: %+v", i, scope, ca, cb, d)
					}
					compared++
					orders[strings.Join(want.Warnings, "|")] = true
					if want.SourceRows > 0 {
						nonEmpty++
					}
					if want.PreviousTotals != nil && want.PreviousTotals["requests"] != nil && *want.PreviousTotals["requests"] > 0 {
						withCompare++
					}
				}
			}
			t.Logf("%s: %d definitions, %d comparisons, %d non-empty, %d with non-empty previous period, %d distinct warning lists", name, len(defs), compared, nonEmpty, withCompare, len(orders))
			if compared < 300 || nonEmpty < 150 || withCompare < 50 || len(orders) < 20 {
				t.Fatalf("fixture too thin: compared=%d nonEmpty=%d withCompare=%d warningLists=%d", compared, nonEmpty, withCompare, len(orders))
			}
		})
	}
}

// reportDiffContext shows both results around the first differing byte.
func reportDiffContext(a, b string) (string, string) {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	from := max(0, i-600)
	return a[from:min(len(a), i+600)], b[from:min(len(b), i+600)]
}
