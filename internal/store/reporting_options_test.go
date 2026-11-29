package store

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/reporting"
)

func reportOptionIDs(o *ReportOptions, dim string) []string {
	out := []string{}
	for _, v := range o.Dimensions[dim] {
		out = append(out, v.ID)
	}
	sort.Strings(out)
	return out
}

func reportOptionsRollAll(t *testing.T, s *Store) {
	t.Helper()
	for i := 0; i < 10000; i++ {
		done, err := s.RollupUsage(context.Background(), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if done {
			return
		}
	}
	t.Fatal("rollup did not finish")
}

// Options come from the rollup (plus a recent raw sample for dimensions it
// does not carry) over a bounded window, and both paths agree.
func TestReportOptionsBoundedWindowRollupAndSampleAgree(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	up, err := s.CreateUpstream(ctx, "opt-up", "openai_compatible", "https://api.example.com", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "opt-model", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	var m struct{ ID string }
	if err := s.queryRow(ctx, `SELECT id FROM model WHERE name='opt-model'`).Scan(&m.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, e := range []*UsageEvent{
		{UserID: "alice", TeamIDs: "team-a", ModelID: m.ID, ModelName: "opt-model", RequestedModelName: "alias-1", UpstreamID: up.ID, EndpointPath: "/v1/chat/completions", ClientApp: "cli", HTTPStatus: 200, CreatedAt: now.Add(-3 * time.Hour)},
		{UserID: "bob", TeamIDs: "team-a,team-b", ModelID: m.ID, ModelName: "opt-model", RequestedModelName: "alias-2", UpstreamID: up.ID, EndpointPath: "/v1/embeddings", HTTPStatus: 429, ErrorCode: "rate_limited", CreatedAt: now.Add(-10 * 24 * time.Hour)},
		// Outside the default 90-day window: never offered by default.
		{UserID: "carol", TeamIDs: "team-old", ModelName: "ancient-model", RequestedModelName: "ancient-alias", UpstreamID: "ancient-up", HTTPStatus: 200, CreatedAt: now.AddDate(0, 0, -200)},
	} {
		if err := s.InsertUsageEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	req, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{})
	org := reporting.Scope{Admin: true}
	check := func(o *ReportOptions, path string) {
		t.Helper()
		want := map[string]string{
			"user": "alice,bob", "team": "team-a,team-b", "model": m.ID, "requested_model": "alias-1,alias-2",
			"status": "200,429", "upstream": up.ID, "error": reportUnknown + ",rate_limited", "endpoint": "/v1/chat/completions,/v1/embeddings",
		}
		for dim, w := range want {
			if got := strings.Join(reportOptionIDs(o, dim), ","); got != w {
				t.Errorf("%s %s = %q, want %q", path, dim, got, w)
			}
		}
		if len(o.Unavailable) != 0 || len(o.Truncated) != 0 {
			t.Errorf("%s flags: %+v %+v", path, o.Unavailable, o.Truncated)
		}
		if len(o.Dimensions["day"]) < 90 || len(o.Dimensions["month"]) < 3 {
			t.Errorf("%s calendar: %d days %d months", path, len(o.Dimensions["day"]), len(o.Dimensions["month"]))
		}
		for _, v := range o.Dimensions["model"] {
			if v.Label != "opt-model" {
				t.Errorf("%s model label %+v", path, v)
			}
		}
	}
	check(s.reportFilterOptions(ctx, org, req, now), "sample")
	reportOptionsRollAll(t, s)
	if _, have, _ := s.rollupWatermark(ctx); !have {
		t.Fatal("no watermark")
	}
	check(s.reportFilterOptions(ctx, org, req, now), "rollup")

	// A wider window (within limits) reaches the old event.
	wide, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{Days: 366})
	if got := strings.Join(reportOptionIDs(s.reportFilterOptions(ctx, org, wide, now), "user"), ","); got != "alice,bob,carol" {
		t.Fatalf("366-day users %q", got)
	}

	// Scope is applied exactly as for reports: self sees only its own values,
	// team scope only events recorded with that team.
	self := s.reportFilterOptions(ctx, reporting.Scope{UserID: "alice"}, req, now)
	if got := strings.Join(reportOptionIDs(self, "user"), ","); got != "alice" || strings.Join(reportOptionIDs(self, "requested_model"), ",") != "alias-1" {
		t.Fatalf("self scope leaked: %+v", self.Dimensions)
	}
	team := s.reportFilterOptions(ctx, reporting.Scope{TeamIDs: []string{"team-b"}}, req, now)
	if got := strings.Join(reportOptionIDs(team, "user"), ","); got != "bob" || strings.Join(reportOptionIDs(team, "endpoint"), ",") != "/v1/embeddings" {
		t.Fatalf("team scope leaked: %+v", team.Dimensions)
	}
}

// Lists are capped with a truncated flag, and q searches server-side on value
// and current name, including values beyond the cap.
func TestReportOptionsLimitAndTypeAhead(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	var target string
	for i := 0; i < 30; i++ {
		u, _, err := s.UpsertUserFromIdentity(ctx, fmt.Sprintf("opt-%02d", i), fmt.Sprintf("opt%02d@example.test", i), fmt.Sprintf("Person %02d", i), false, false)
		if err != nil {
			t.Fatal(err)
		}
		if i == 27 {
			target = u.ID
			if err := s.exec(ctx, `UPDATE app_user SET name='Zebra Findme' WHERE id=?`, u.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.InsertUsageEvent(ctx, &UsageEvent{UserID: u.ID, ModelName: fmt.Sprintf("model-%02d", i), HTTPStatus: 200, CreatedAt: now.Add(-time.Duration(i+2) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	reportOptionsRollAll(t, s)
	req, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{Limit: 10, Dimensions: []string{"user", "requested_model", "model"}})
	o := s.reportFilterOptions(ctx, reporting.Scope{Admin: true}, req, now)
	if len(o.Dimensions["user"]) != 10 || !o.Truncated["user"] || len(o.Dimensions["model"]) != 10 || !o.Truncated["model"] || len(o.Dimensions) != 3 {
		t.Fatalf("limit: %d users truncated=%v", len(o.Dimensions["user"]), o.Truncated)
	}
	if o.Dimensions["user"][0].Label != "Person 00" {
		t.Fatalf("sorted by label: %+v", o.Dimensions["user"][0])
	}
	req.Q = "zebra find"
	o = s.reportFilterOptions(ctx, reporting.Scope{Admin: true}, req, now)
	if len(o.Dimensions["user"]) != 1 || o.Dimensions["user"][0].ID != target || o.Truncated["user"] || len(o.Dimensions["model"]) != 0 {
		t.Fatalf("type-ahead by name: %+v", o.Dimensions)
	}
	req.Q = "MODEL-2"
	o = s.reportFilterOptions(ctx, reporting.Scope{Admin: true}, req, now)
	if got := len(o.Dimensions["model"]); got != 10 || o.Truncated["model"] {
		t.Fatalf("model-2x: %d %v", got, o.Truncated)
	}
	req.Q = "100%_!"
	if o = s.reportFilterOptions(ctx, reporting.Scope{Admin: true}, req, now); len(o.Unavailable) != 0 || len(o.Dimensions["user"]) != 0 {
		t.Fatalf("LIKE metacharacters must be literal: %+v", o)
	}
}

// ReportFilterOptions re-resolves authorization on every call and caches the
// computed lists briefly per resolved scope and parameters.
func TestReportOptionsCachePerScope(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, _, err := s.UpsertUserFromIdentity(ctx, "opt-cache", "cache@example.test", "Cache", false, false)
	if err != nil {
		t.Fatal(err)
	}
	add := func(model string) {
		if err := s.InsertUsageEvent(ctx, &UsageEvent{UserID: u.ID, ModelName: model, CreatedAt: time.Now().Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	add("first-model")
	d := reporting.GetCatalog().Templates[1]
	d.Scope = "self"
	first, err := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	add("second-model")
	cached, err := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{})
	if err != nil || strings.Join(reportOptionIDs(cached, "model"), ",") != strings.Join(reportOptionIDs(first, "model"), ",") {
		t.Fatalf("expected cached result: %v %v", reportOptionIDs(cached, "model"), err)
	}
	// Callers get copies: mutating one never alters the cache.
	cached.Dimensions["model"] = nil
	again, _ := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{})
	if len(again.Dimensions["model"]) != 1 {
		t.Fatal("cache entry was mutated through a returned value")
	}
	// Type-ahead misses the result cache but reuses the scope's sample.
	searched, err := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{Q: "model"})
	if err != nil || strings.Join(reportOptionIDs(searched, "model"), ",") != "first-model" {
		t.Fatalf("type-ahead must reuse the cached sample: %v %v", reportOptionIDs(searched, "model"), err)
	}
	fresh, err := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{Days: 30})
	if err != nil || len(fresh.Dimensions["model"]) != 2 {
		t.Fatalf("a different window must miss the cache: %v %v", reportOptionIDs(fresh, "model"), err)
	}
	if err := s.exec(ctx, `UPDATE app_user SET is_active=0 WHERE id=?`, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{}); err == nil {
		t.Fatal("a cached entry outlived the revoked grant")
	}
	if _, err := s.ReportFilterOptions(ctx, u.ID, d, ReportOptionsRequest{Days: 400}); err == nil {
		t.Fatal("days beyond the limit accepted")
	}
}

// A failing source degrades its dimensions to unavailable; the builder still
// gets every other list (the old reader failed the whole request with a 500).
func TestReportOptionsDegradeNotFail(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	if err := s.InsertUsageEvent(ctx, &UsageEvent{UserID: "alice", UpstreamID: "up-1", CreatedAt: time.Now().Add(-3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	reportOptionsRollAll(t, s)
	if err := s.exec(ctx, `DROP TABLE usage_rollup`); err != nil {
		t.Fatal(err)
	}
	req, _ := NormalizeReportOptionsRequest(ReportOptionsRequest{})
	o := s.reportFilterOptions(ctx, reporting.Scope{Admin: true}, req, time.Now().UTC())
	if !strings.Contains(strings.Join(o.Unavailable, ","), "user") || strings.Join(reportOptionIDs(o, "upstream"), ",") != "up-1" {
		t.Fatalf("degrade: unavailable=%v upstream=%v", o.Unavailable, reportOptionIDs(o, "upstream"))
	}
	if s.optionsCache.results.put("k", o); func() bool { _, ok := s.optionsCache.results.get("k"); return ok }() {
		t.Fatal("degraded results must not be cached")
	}
}

// A stale entry is served at once while one background read refreshes it;
// concurrent misses share one read.
func TestReportOptionsStaleWhileRevalidate(t *testing.T) {
	c := newReportOptionsTTLCache(func(v int) int { return v }, func(v int) bool { return v >= 0 })
	ctx := context.Background()
	var mu sync.Mutex
	calls := 0
	release := make(chan struct{})
	compute := func(v int) func(context.Context) int {
		return func(context.Context) int {
			<-release
			mu.Lock()
			calls++
			mu.Unlock()
			return v
		}
	}
	var wg sync.WaitGroup
	got := make([]int, 5)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = c.load(ctx, slog.Default(), "k", compute(1))
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls != 1 || fmt.Sprint(got) != "[1 1 1 1 1]" {
		t.Fatalf("concurrent misses: calls=%d got=%v", calls, got)
	}
	// Age the entry past the TTL: the old value is served immediately and a
	// refresh replaces it.
	c.mu.Lock()
	c.entries["k"] = reportOptionsCacheEntry[int]{at: time.Now().Add(-2 * reportOptionsCacheTTL), v: 1}
	c.mu.Unlock()
	if v, err := c.load(ctx, slog.Default(), "k", compute(2)); err != nil || v != 1 {
		t.Fatalf("stale hit: %v %v", v, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if v, ok := c.get("k"); ok && v == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stale entry was not refreshed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Past the stale limit the caller waits for a new read; a result that
	// must not be cached (here: negative) is returned but not stored.
	c.mu.Lock()
	c.entries["k"] = reportOptionsCacheEntry[int]{at: time.Now().Add(-2 * reportOptionsStaleTTL), v: 1}
	c.mu.Unlock()
	if v, _ := c.load(ctx, slog.Default(), "k", compute(-1)); v != -1 {
		t.Fatalf("expired entry served: %v", v)
	}
	if _, ok := c.get("k"); ok {
		t.Fatal("uncacheable result stored")
	}
	// A cancelled caller returns, but the read still completes and warms
	// the cache.
	block := make(chan struct{})
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.load(cctx, slog.Default(), "late", func(context.Context) int { <-block; return 7 }); err == nil {
		t.Fatal("cancelled caller waited")
	}
	close(block)
	deadline = time.Now().Add(5 * time.Second)
	for {
		if v, ok := c.get("late"); ok && v == 7 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("abandoned read did not warm the cache")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
