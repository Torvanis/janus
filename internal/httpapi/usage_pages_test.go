package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/jobs"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

func (h *harness) getJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	rec := h.do(http.MethodGet, path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return decodeBody(t, rec)
}

// "Top teams" counts what was recorded for each team, not everything its
// members did, and names an unlisted team only to its members and
// administrators.
func TestTopTeamsCountTeamUsageAndHideUnlistedTeams(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.store.SetFeatureFlag(ctx, "leaderboards_enabled", true); err != nil {
		t.Fatal(err)
	}
	alice, _, err := h.store.UpsertUserFromIdentity(ctx, "sub-alice@example.com", "alice@example.com", "Alice", false, false)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for name, listed := range map[string]bool{"Paying": true, "Idle": true, "Hidden": false} {
		tm, err := h.store.CreateTeam(ctx, name, alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.UpdateTeamProfile(ctx, tm.ID, nil, &listed); err != nil {
			t.Fatal(err)
		}
		if err := h.store.AddTeamMember(ctx, tm.ID, alice.ID, "member", "manual", ""); err != nil {
			t.Fatal(err)
		}
		ids[name] = tm.ID
	}
	for team, out := range map[string]int64{ids["Paying"]: 1000, ids["Hidden"]: 300, "": 9000} {
		if err := h.store.InsertUsageEvent(ctx, &store.UsageEvent{CreatedAt: time.Now().UTC(), UserID: alice.ID, TeamIDs: team, ModelName: "test-model", TokensOut: out, HTTPStatus: 200}); err != nil {
			t.Fatal(err)
		}
	}
	top := func(email string) string {
		rec := h.doAsSession(h.sessionFor(t, email), http.MethodGet, "/api/v1/dashboard/global", nil)
		var p struct {
			TopTeams []struct {
				Label  string       `json:"label"`
				Totals store.Totals `json:"totals"`
			} `json:"top_teams"`
		}
		decodeInto(t, rec, &p)
		out := ""
		for _, r := range p.TopTeams {
			out += fmt.Sprintf("%s=%d ", r.Label, r.Totals.TokensOut)
		}
		return out
	}
	if got, want := top("outsider@example.com"), "Paying=1000 "; got != want {
		t.Errorf("someone outside the teams sees %q, want %q", got, want)
	}
	if got, want := top("alice@example.com"), "Paying=1000 Hidden=300 "; got != want {
		t.Errorf("a member sees %q, want %q", got, want)
	}
	rows, _ := h.getJSON(t, "/api/v1/dashboard/global")["top_teams"].([]any)
	if len(rows) != 2 {
		t.Errorf("an administrator sees %d teams, want 2", len(rows))
	}
}

// The Team page gets every member who used the team: it shows the others as
// "No activity".
func TestTeamPageListsEveryActiveMember(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	team, err := h.store.CreateTeam(ctx, "Big", h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		u, _, err := h.store.UpsertUserFromIdentity(ctx, fmt.Sprintf("sub-%d", i), fmt.Sprintf("p%d@example.com", i), "P", false, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.AddTeamMember(ctx, team.ID, u.ID, "member", "manual", ""); err != nil {
			t.Fatal(err)
		}
		if err := h.store.InsertUsageEvent(ctx, &store.UsageEvent{CreatedAt: time.Now().UTC().Add(-time.Minute), UserID: u.ID, TeamIDs: team.ID, ModelName: "test-model", TokensOut: 100, HTTPStatus: 200, CostNano: int64(1e9 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	if rows, _ := h.getJSON(t, "/api/v1/dashboard/team?range=week&team_id="+team.ID)["per_member"].([]any); len(rows) != 60 {
		t.Errorf("60 members used the team, the page gets %d", len(rows))
	}
}

// Headline figures and the chart below them cover the same days, for every
// range.
func TestDashboardTotalsAndChartCoverTheSameRange(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for d := range 100 {
		if err := h.store.InsertUsageEvent(ctx, &store.UsageEvent{CreatedAt: now.AddDate(0, 0, -d).Add(-time.Minute), UserID: h.user.ID, ModelName: "test-model", HTTPStatus: 200}); err != nil {
			t.Fatal(err)
		}
	}
	at := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339) }
	const day = 24 * time.Hour
	for query, want := range map[string]int64{
		"range=day": 1, "range=week": 7, "range=month": 30, "range=quarter": 90,
		"range=custom&start=" + at(3*day) + "&end=" + at(0):                  3,
		"range=custom&start=" + at(6*time.Hour) + "&end=" + at(0):            1,
		"range=custom&start=" + at(50*day) + "&end=" + at(10*day):            40,
		"range=custom&start=" + at(2000*day+time.Hour) + "&end=" + at(1*day): 99,
	} {
		var p struct {
			Totals store.Totals `json:"totals"`
			Series []struct {
				Totals store.Totals `json:"totals"`
			} `json:"series"`
		}
		rec := h.do(http.MethodGet, "/api/v1/dashboard/personal?"+query, nil)
		decodeInto(t, rec, &p)
		var chart int64
		for _, b := range p.Series {
			chart += b.Totals.Requests
		}
		if p.Totals.Requests != want || chart != want {
			t.Errorf("%s: headline %d, chart %d, want %d (%d points)", query, p.Totals.Requests, chart, want, len(p.Series))
		}
		if len(p.Series) > 370 {
			t.Errorf("%s: %d points", query, len(p.Series))
		}
	}
}

// Pages that list people, teams or models take the same number of
// statements however long the list is.
func TestListPagesDoNotQueryPerRow(t *testing.T) {
	h, sess := chatHarness(t)
	ctx := context.Background()
	add := func(from, to int) {
		t.Helper()
		for i := from; i < to; i++ {
			u, _, err := h.store.UpsertUserFromIdentity(ctx, fmt.Sprintf("sub-%d", i), fmt.Sprintf("p%d@example.com", i), "P", false, false)
			if err != nil {
				t.Fatal(err)
			}
			team, err := h.store.CreateTeam(ctx, fmt.Sprintf("team %d", i), u.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.store.AddTeamMember(ctx, team.ID, u.ID, "member", "manual", ""); err != nil {
				t.Fatal(err)
			}
			if err := h.store.InsertUsageEvent(ctx, &store.UsageEvent{CreatedAt: time.Now().UTC().Add(-time.Minute), UserID: u.ID, TeamIDs: team.ID, ModelName: "test-model", TokensOut: int64(i + 1), HTTPStatus: 200}); err != nil {
				t.Fatal(err)
			}
			mm, err := h.store.CreateManagedModel(ctx, fmt.Sprintf("alias-%d", i), "", h.model.ID, h.user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.CreateGrant(ctx, mm.ID, store.ModelKindManaged, "all_users", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	paths := []string{"/api/v1/admin/users?limit=50", "/api/v1/admin/teams", "/v1/models", "/api/v1/models", "/api/v1/chat/catalog", "/api/v1/admin/managed-models", "/api/v1/admin/service-tokens"}
	count := func(path string) int64 {
		least := int64(1 << 30)
		for range 3 { // the server's own background reads count too: take the quietest
			if path != "/api/v1/chat/catalog" { // resolves each model once per cache lifetime, as the proxy does
				h.server.InvalidateConfigCache()
			}
			least = min(least, h.store.CountStatements(func() {
				if path == "/v1/models" {
					h.getJSON(t, path)
				} else if rec := h.doAsSession(sess, http.MethodGet, path, nil); rec.Code != http.StatusOK {
					t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
				}
			}))
		}
		return least
	}
	add(0, 3)
	few := map[string]int64{}
	for _, p := range paths {
		count(p) // settle what the first call of a page writes
		few[p] = count(p)
	}
	add(3, 15)
	for _, p := range paths {
		count(p)
		if many := count(p); many > few[p]+5 { // 12 more of each
			t.Errorf("%s: %d statements for a short list, %d for a longer one", p, few[p], many)
		}
	}
	// And the figures are each person's and team's own.
	for path, key := range map[string]string{"/api/v1/admin/users?limit=50": "users", "/api/v1/admin/teams": "teams"} {
		raw, _ := json.Marshal(h.getJSON(t, path)[key])
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &rows); err != nil || len(rows) < 15 {
			t.Fatalf("%s: %d rows %v", path, len(rows), err)
		}
	}
}

// The Overview's model performance is read once a minute per range, whoever
// is looking; the headline figures stay live.
func TestOverviewPerformanceIsSharedBetweenRefreshes(t *testing.T) {
	h := newHarness(t)
	served := func() (performance string, requests any) {
		if err := h.store.InsertUsageEvent(context.Background(), &store.UsageEvent{CreatedAt: time.Now().UTC(), UserID: h.user.ID, ModelID: h.model.ID, ModelName: "test-model", TokensOut: 5, HTTPStatus: 200}); err != nil {
			t.Fatal(err)
		}
		p := h.getJSON(t, "/api/v1/admin/overview?range=month")
		raw, err := json.Marshal(p["model_performance"])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), p["totals"].(map[string]any)["request_count"]
	}
	first, one := served()
	again, two := served()
	if first != again {
		t.Error("a refresh read the model performance again")
	}
	if one != 1.0 || two != 2.0 {
		t.Errorf("headline requests %v then %v, want 1 then 2", one, two)
	}
}

// With the STIG profile on, refreshing an upstream does not hold a database
// transaction open while the provider answers.
func TestUpstreamRefreshHoldsNoTransactionDuringTheProviderCall(t *testing.T) {
	h := newHarness(t)
	promote(t, h)
	withSTIGProfile(t)
	ctx := context.Background()
	var during error
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// SQLite has one connection: a transaction would keep it.
		short, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, during = h.store.CountUsers(short)
		_, _ = w.Write([]byte(`{"data":[{"id":"listed"}]}`))
	}))
	defer provider.Close()
	key, err := h.server.Cipher.Encrypt("k")
	if err != nil {
		t.Fatal(err)
	}
	up, err := h.store.CreateUpstream(ctx, "slow", "openai_compatible", provider.URL, key, "k")
	if err != nil {
		t.Fatal(err)
	}
	rec := h.do(http.MethodPost, "/api/v1/admin/upstreams/"+up.ID+"/refresh", nil)
	if rec.Code != http.StatusOK || during != nil {
		t.Errorf("refresh %d %s; a database read during it: %v", rec.Code, rec.Body, during)
	}
	if _, err := h.store.ModelByUpstreamAndName(ctx, up.ID, "listed"); err != nil {
		t.Error(err)
	}
}

// A model name with a control character does not reach the request log, and a
// report that already holds one downloads in every format.
func TestReportDownloadsSurviveControlCharactersInModelNames(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "bad\x01name", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if e := h.waitForUsageEvents(1)[0]; e.ModelName != "badname" || e.RequestedModelName != "badname" {
		t.Errorf("recorded %q, requested %q", e.ModelName, e.RequestedModelName)
	}
	// A row from before.
	if _, err := h.store.DB().ExecContext(ctx, "UPDATE usage_event SET model_name = 'old' || char(2) || 'name'"); err != nil {
		t.Fatal(err)
	}
	d := reporting.Definition{Version: 1, Name: "Models", Scope: "organization", Period: "last_7_days", Timezone: "UTC", GroupMode: "historical", Dimensions: []string{"model"}, Metrics: []string{"requests"}}
	run, err := h.store.EnqueueReport(ctx, h.user.ID, "", d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.NewReportWorker(h.store, false, nil).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for _, f := range reporting.Formats() {
		if rr := reportingRequest(t, h, h.user, http.MethodGet, "/reports/runs/"+run.ID+"/download?format="+f, nil); rr.Code != http.StatusOK {
			t.Errorf("%s download: %d %s", f, rr.Code, rr.Body)
		}
	}
}
