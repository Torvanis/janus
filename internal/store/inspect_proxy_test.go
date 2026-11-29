package store

import (
	"context"
	"testing"
	"time"
)

func TestInspectProxyEventRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	old := &InspectProxyEvent{CreatedAt: time.Now().UTC().Add(-48 * time.Hour), UserID: "u1", Host: "api.anthropic.com"}
	ev := &InspectProxyEvent{
		UserID: "u1", TokenID: "t1", Host: "api.anthropic.com", Method: "POST", Path: "/v1/messages",
		Provider: "anthropic", Protocol: "messages", BillingMode: BillingModeSubscription, ClientApp: "claude-cli",
		RequestedModel: "claude-opus-5-5", Streaming: true, HTTPStatus: 200, TokensIn: 4312, TokensOut: 42,
		TokensCached: 4000, TokensCacheWrite5m: 300, UsageReported: true, FinishReason: "end_turn",
		CredentialKind: "oauth", CredentialFingerprint: "0123456789ab", ProviderAccountID: "acct",
		Decision: InspectDecisionBlock, PolicyReason: "secrets",
	}
	for _, e := range []*InspectProxyEvent{old, ev, {UserID: "u2", Host: "api.openai.com"}} {
		if err := s.InsertInspectProxyEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ListInspectProxyEvents(ctx, "u1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != ev.ID {
		t.Fatalf("got %d rows, first %+v", len(got), got[0])
	}
	g := got[0]
	if !g.Streaming || !g.UsageReported || g.TokensIn != 4312 || g.TokensCached != 4000 || g.TokensCacheWrite5m != 300 ||
		g.BillingMode != BillingModeSubscription || g.CredentialFingerprint != "0123456789ab" || g.RequestedModel != "claude-opus-5-5" ||
		g.Decision != InspectDecisionBlock || g.PolicyReason != "secrets" {
		t.Fatalf("row = %+v", g)
	}
	n, err := s.PurgeInspectProxyEvents(ctx, time.Now().UTC().Add(-24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("purged %d, %v", n, err)
	}
	all, _ := s.ListInspectProxyEvents(ctx, "", 0)
	if len(all) != 2 {
		t.Fatalf("after purge %d rows", len(all))
	}
}

func TestSecgwViolationSourceRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	rows := []*SecgwViolation{
		{RequestID: "ipe-1", UserID: "u1", ModelName: "claude-opus-5-5", Kind: "secrets", Action: SecgwActionBlocked, Source: SecgwSourceInspectProxy},
		{RequestID: "req-1", UsageEventID: "ue-1", UserID: "u1", ModelName: "gpt-5", Kind: "pii", Action: SecgwActionObserved},
	}
	if err := s.InsertSecgwViolations(ctx, rows); err != nil {
		t.Fatal(err)
	}
	got, err := s.ListSecgwViolations(ctx, SecgwViolationFilter{})
	if err != nil || len(got) != 2 {
		t.Fatalf("got %d rows, %v", len(got), err)
	}
	src := map[string]string{}
	for _, v := range got {
		src[v.RequestID] = v.Source
	}
	if src["ipe-1"] != SecgwSourceInspectProxy || src["req-1"] != "" {
		t.Fatalf("sources = %v", src)
	}
}

// TestInspectProxyCanonicalMigration replays the 0090 backfill on rows
// recorded the old way (raw User-Agent tokens, empty provider on side and
// refused calls) and checks the report then shows one Claude Code row and
// one Anthropic row, with filters matching the canonical ids.
func TestInspectProxyCanonicalMigration(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	add := func(n int, e InspectProxyEvent) {
		for i := 0; i < n; i++ {
			e := e
			if err := s.InsertInspectProxyEvent(ctx, &e); err != nil {
				t.Fatal(err)
			}
		}
	}
	const host = "api.anthropic.com"
	add(13, InspectProxyEvent{UserID: "u1", Host: host, Provider: "anthropic", ClientApp: "claude-cli", UserAgent: "claude-cli/2.1.327 (external, sdk-cli)"})
	add(12, InspectProxyEvent{UserID: "u1", Host: host, ClientApp: "claude-code", UserAgent: "claude-code/2.1.327"})
	add(11, InspectProxyEvent{UserID: "u1", Host: host, ClientApp: "claude-cli", UserAgent: "claude-cli/2.1.327 (external, sdk-cli)"})
	add(4, InspectProxyEvent{UserID: "u1", Host: host, Provider: "anthropic", ClientApp: "claude-cli", UserAgent: "claude-cli/2.1.327 (external, cli)"})
	add(2, InspectProxyEvent{UserID: "u1", Host: host, ClientApp: "Bun", UserAgent: "Bun/1.4.4"})
	add(1, InspectProxyEvent{UserID: "u1", Host: host, Provider: "anthropic", ClientApp: "curl", UserAgent: "curl/8.14.1"})
	add(3, InspectProxyEvent{UserID: "u2", Host: "chatgpt.com", ClientApp: "codex_exec", UserAgent: "codex_exec/0.50.0"})
	add(1, InspectProxyEvent{UserID: "u2", Host: "api.openai.com", Provider: "openai", ClientApp: "codex_cli_rs", UserAgent: "codex_cli_rs/0.50.0"})
	add(2, InspectProxyEvent{UserID: "u2", Host: "cloudcode-pa.googleapis.com", ClientApp: "GeminiCLI", UserAgent: "GeminiCLI/0.9.0 (linux; x64)"})
	add(1, InspectProxyEvent{UserID: "u2", Host: "llm.internal.example", ClientApp: "python-requests"})

	for _, stmt := range inspectProxyCanonicalMigration.stmt {
		if err := s.exec(ctx, stmt); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	sum, err := s.SummarizeInspectProxy(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	counts := func(gs []InspectProxyGroup) map[string]int64 {
		m := map[string]int64{}
		for _, g := range gs {
			m[g.Key] = g.Requests
		}
		return m
	}
	tools := counts(sum.ByClientApp)
	wantTools := map[string]int64{"claude-code": 40, "Bun": 2, "curl": 1, "codex": 4, "gemini-cli": 2, "python-requests": 1}
	if len(tools) != len(wantTools) {
		t.Fatalf("by tool = %v, want %v", tools, wantTools)
	}
	for k, v := range wantTools {
		if tools[k] != v {
			t.Fatalf("by tool = %v, want %v", tools, wantTools)
		}
	}
	providers := counts(sum.ByProvider)
	wantProviders := map[string]int64{"anthropic": 43, "openai": 4, "google": 2, "": 1}
	if len(providers) != len(wantProviders) {
		t.Fatalf("by provider = %v, want %v", providers, wantProviders)
	}
	for k, v := range wantProviders {
		if providers[k] != v {
			t.Fatalf("by provider = %v, want %v", providers, wantProviders)
		}
	}
	_, total, err := s.FilterInspectProxyEvents(ctx, InspectProxyFilter{ClientApp: "claude-code", Provider: "anthropic"})
	if err != nil || total != 40 {
		t.Fatalf("filtered claude-code/anthropic = %d, %v", total, err)
	}
	rows, _, _ := s.FilterInspectProxyEvents(ctx, InspectProxyFilter{ClientApp: "claude-code", Limit: 200})
	for _, r := range rows {
		if r.UserAgent != "claude-cli/2.1.327 (external, sdk-cli)" && r.UserAgent != "claude-code/2.1.327" && r.UserAgent != "claude-cli/2.1.327 (external, cli)" {
			t.Fatalf("raw User-Agent changed: %q", r.UserAgent)
		}
	}
}
