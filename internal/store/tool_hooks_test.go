package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestToolHookEventRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := &ToolHookEvent{CreatedAt: now.Add(-48 * time.Hour), UserID: "u1", Tool: ToolHookCodex, Event: "UserPromptSubmit", Decision: "allow"}
	ev := &ToolHookEvent{UserID: "u1", TokenID: "t1", Tool: ToolHookClaudeCode, Event: "PreToolUse", SessionID: "s1",
		Cwd: strings.Repeat("é", 400), ToolName: "Bash", Decision: InspectDecisionBlock, PolicyReason: "secrets", LatencyMs: 12,
		UserAgent: "axios/1.15.2"}
	svc := &ToolHookEvent{ServiceTokenID: "svc1", Tool: ToolHookCodex, Event: "PostToolUse", Decision: InspectDecisionError}
	for _, e := range []*ToolHookEvent{old, ev, svc} {
		if err := s.InsertToolHookEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if len(ev.Cwd) > toolHookCwdMax || !strings.HasPrefix(strings.Repeat("é", 400), ev.Cwd) {
		t.Fatalf("cwd cut to %d bytes, mid-rune or too long", len(ev.Cwd))
	}
	since := now.Add(-time.Hour)
	rows, total, err := s.FilterToolHookEvents(ctx, ToolHookFilter{Since: since, UserID: "u1"})
	if err != nil || total != 1 || rows[0].ID != ev.ID {
		t.Fatalf("filter by user: %d %v %v", total, rows, err)
	}
	g := rows[0]
	if g.Tool != ToolHookClaudeCode || g.ToolName != "Bash" || g.Decision != "block" || g.PolicyReason != "secrets" ||
		g.LatencyMs != 12 || g.SessionID != "s1" || g.UserAgent != "axios/1.15.2" {
		t.Fatalf("row = %+v", g)
	}
	if _, total, _ := s.FilterToolHookEvents(ctx, ToolHookFilter{Since: since, Tool: ToolHookCodex, Decision: "error"}); total != 1 {
		t.Fatalf("filter by tool and decision: %d", total)
	}
	if _, total, _ := s.FilterToolHookEvents(ctx, ToolHookFilter{ServiceTokenID: "svc1"}); total != 1 {
		t.Fatalf("filter by service token: %d", total)
	}
	tallies, err := s.SummarizeToolHooks(ctx, since)
	if err != nil || len(tallies) != 2 {
		t.Fatalf("tallies = %+v %v", tallies, err)
	}
	for _, tt := range tallies {
		if tt.Calls != 1 || tt.LastSeen.IsZero() {
			t.Fatalf("tally = %+v", tt)
		}
		if tt.Tool == ToolHookClaudeCode && (tt.Blocked != 1 || tt.People != 1) {
			t.Fatalf("claude tally = %+v", tt)
		}
		if tt.Tool == ToolHookCodex && (tt.Errors != 1 || tt.People != 0) {
			t.Fatalf("codex tally = %+v", tt)
		}
	}
	if used, err := s.ToolHooksInUse(ctx, since); err != nil || !used {
		t.Fatalf("in use: %v %v", used, err)
	}
	if used, _ := s.ToolHooksInUse(ctx, now.Add(time.Hour)); used {
		t.Fatal("in use in the future")
	}
	n, err := s.PurgeToolHookEvents(ctx, now.Add(-24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
}
