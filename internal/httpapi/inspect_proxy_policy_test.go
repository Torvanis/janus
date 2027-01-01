package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/store"
)

// claudeCodeTurn is an Anthropic Messages body shaped like Claude Code's:
// system blocks, an earlier turn, and a latest user turn whose tool_result
// carries what a tool read (a file with a key in it).
func claudeCodeTurn(toolOutput, userText string) []byte {
	b, _ := json.Marshal(map[string]any{
		"model": "claude-opus-5-5", "stream": true, "max_tokens": 32000,
		"system": []map[string]any{{"type": "text", "text": "You are Claude Code."}},
		"messages": []map[string]any{
			{"role": "user", "content": []map[string]any{{"type": "text", "text": "read config.env"}}},
			{"role": "assistant", "content": []map[string]any{{"type": "tool_use", "id": "toolu_1", "name": "Read", "input": map[string]any{"file_path": "config.env"}}}},
			{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "toolu_1", "content": []map[string]any{{"type": "text", "text": toolOutput}}},
				{"type": "text", "text": userText},
			}},
		},
	})
	return b
}

func (h *harness) inspectCheck(t *testing.T, body []byte) inspectproxy.PolicyDecision {
	t.Helper()
	dec, err := h.server.InspectProxyPolicy().Check(context.Background(), inspectproxy.PolicyRequest{
		EventID: "ipe-1", Principal: inspectproxy.Principal{UserID: h.user.ID, TokenID: "tok"},
		Host: "api.anthropic.com", Provider: "anthropic", Protocol: "messages", Model: "claude-opus-5-5", Body: body,
	})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	return dec
}

func assertNoKey(t *testing.T, where, s string) {
	t.Helper()
	if strings.Contains(s, testAWSKey) || strings.Contains(s, "aws-access-key-id") {
		t.Fatalf("%s leaks the match or rule id: %s", where, s)
	}
}

func TestInspectProxyPolicyNoPolicyAllows(t *testing.T) {
	h := newHarness(t)
	if dec := h.inspectCheck(t, claudeCodeTurn("AWS_KEY="+testAWSKey, "use it")); dec.Block || dec.Reason != "" {
		t.Fatalf("no policy must allow: %+v", dec)
	}
}

func TestInspectProxyPolicyBlocksToolResultSecretAndRecordsViolation(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "block secrets", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock},
	}})
	dec := h.inspectCheck(t, claudeCodeTurn("AWS_KEY="+testAWSKey, "deploy with this"))
	if !dec.Block || dec.Reason != "secrets" || !strings.Contains(dec.Message, "(check: secrets)") ||
		!strings.Contains(dec.Message, "declined by your organization's security policy") {
		t.Fatalf("decision = %+v", dec)
	}
	assertNoKey(t, "message", dec.Message+dec.Reason)
	vs := h.waitForViolations(t, 1)
	if len(vs) != 1 {
		t.Fatalf("violations = %d, want 1", len(vs))
	}
	v := vs[0]
	if v.Source != store.SecgwSourceInspectProxy || v.RequestID != "ipe-1" || v.UsageEventID != "" ||
		v.UserID != h.user.ID || v.ModelName != "claude-opus-5-5" || v.Kind != "secrets" ||
		v.Action != store.SecgwActionBlocked || v.Direction != store.SecgwDirectionToolOutput || v.MatchHash == "" {
		t.Fatalf("violation = %+v", v)
	}
	full, err := h.store.SecgwViolationByID(context.Background(), v.ID, h.server.Cipher)
	if err != nil || full.MatchText != "" {
		t.Fatalf("secret text must never be stored: %+v %v", full, err)
	}
	raw, _ := json.Marshal(vs)
	assertNoKey(t, "violation row", strings.ReplaceAll(string(raw), `"aws-access-key-id"`, ""))
}

func TestInspectProxyPolicyRedactRuleBlocks(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "redact pii", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeRedact},
	}})
	dec := h.inspectCheck(t, claudeCodeTurn("ok", "email bob@example.com the card 4111 1111 1111 1111"))
	if !dec.Block || dec.Reason != "pii" {
		t.Fatalf("a redact rule must block in the proxy: %+v", dec)
	}
	for _, v := range h.waitForViolations(t, 2) {
		if v.Action != store.SecgwActionBlocked || v.Source != store.SecgwSourceInspectProxy {
			t.Fatalf("violation = %+v, want action blocked from the proxy", v)
		}
	}
}

func TestInspectProxyPolicyObserveAllowsAndSaysWhat(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "observe", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeObserve},
	}})
	dec := h.inspectCheck(t, claudeCodeTurn("AWS_KEY="+testAWSKey, "go"))
	if dec.Block || dec.Reason != "observed:secrets" {
		t.Fatalf("decision = %+v", dec)
	}
	if vs := h.waitForViolations(t, 1); len(vs) != 1 || vs[0].Action != store.SecgwActionObserved {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestInspectProxyPolicyGroupBindingAndIncompleteBody(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	grp, err := h.store.CreateGroup(ctx, "Engineering")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, grp.ID, []string{h.user.ID}); err != nil {
		t.Fatal(err)
	}
	p := store.SecgwPolicy{Name: "eng", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock},
	}}
	if err := h.store.CreateSecgwPolicy(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := h.store.CreateSecgwBinding(ctx, &store.SecgwBinding{PolicyID: p.ID, ScopeType: store.SecgwScopeGroup, ScopeID: grp.ID}); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	if dec := h.inspectCheck(t, claudeCodeTurn("AWS_KEY="+testAWSKey, "go")); !dec.Block {
		t.Fatalf("a group-bound policy must apply to the member: %+v", dec)
	}
	dec, err := h.server.InspectProxyPolicy().Check(ctx, inspectproxy.PolicyRequest{
		EventID: "ipe-2", Principal: inspectproxy.Principal{UserID: h.user.ID}, Body: []byte(`{"model":"m"`), Incomplete: true,
	})
	if err != nil || !dec.Block || dec.Reason != "request_not_inspectable" {
		t.Fatalf("an uninspectable body under a policy must block: %+v %v", dec, err)
	}
}

// claudeCodeAccountTurn is Claude Code's first turn when signed in to
// claude.ai: its account-context reminder (which names the account's email)
// as one text part, then what the person typed.
func claudeCodeAccountTurn(email, typed string) []byte {
	reminder := "<system-reminder>\nAs you answer the user's questions, you can use the following context:\n# userEmail\n" +
		"The user's email address is " + email + ". Use it only to identify the user, such as for authorship, attribution, or filtering their own work.\n\n" +
		"Claude Code attached this context automatically; it isn't part of the user's message.\n</system-reminder>"
	b, _ := json.Marshal(map[string]any{
		"model": "claude-opus-5-5", "stream": true, "max_tokens": 32000,
		"system": []map[string]any{{"type": "text", "text": "You are Claude Code."}},
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{
			{"type": "text", "text": reminder}, {"type": "text", "text": typed},
		}}},
	})
	return b
}

// An org-wide observe policy with PII on used to record observed:pii on
// every Claude Code call: the email it declares for its own signed-in
// account. That declaration is not a finding; the same address typed by
// the person still is.
func TestInspectProxyPolicyClaudeCodeAccountEmailIsNotObserved(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "General Observation", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeObserve},
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeObserve},
	}})
	ctx := context.Background()
	if dec := h.inspectCheck(t, claudeCodeAccountTurn("subscriber@example.com", "say hi")); dec.Block || dec.Reason != "" {
		t.Fatalf("a clean Claude Code call must observe nothing: %+v", dec)
	}
	if vs, err := h.store.ListSecgwViolations(ctx, store.SecgwViolationFilter{}); err != nil || len(vs) != 0 {
		t.Fatalf("violations = %+v %v, want none", vs, err)
	}
	dec := h.inspectCheck(t, claudeCodeAccountTurn("subscriber@example.com", "mail it to subscriber@example.com"))
	if dec.Block || dec.Reason != "observed:pii" {
		t.Fatalf("the typed address must still be observed: %+v", dec)
	}
	vs := h.waitForViolations(t, 1)
	if len(vs) != 1 || vs[0].RuleID != "email" || vs[0].Source != store.SecgwSourceInspectProxy {
		t.Fatalf("violations = %+v", vs)
	}
}

// Under a PII redact policy (which blocks in the proxy) Claude Code's own
// account declaration must not block every call.
func TestInspectProxyPolicyClaudeCodeAccountEmailDoesNotBlock(t *testing.T) {
	h := newHarness(t)
	h.secgwPolicy(t, store.SecgwPolicy{Name: "redact pii", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeRedact},
	}})
	if dec := h.inspectCheck(t, claudeCodeAccountTurn("subscriber@example.com", "say hi")); dec.Block {
		t.Fatalf("the account declaration must not block: %+v", dec)
	}
	if dec := h.inspectCheck(t, claudeCodeAccountTurn("subscriber@example.com", "card 4111 1111 1111 1111")); !dec.Block || dec.Reason != "pii" {
		t.Fatalf("typed PII must still block: %+v", dec)
	}
}

// A WebSocket is refused only where a check covers the caller.
func TestInspectProxyPolicyAppliesToTheCallersItCovers(t *testing.T) {
	h := newHarness(t)
	applies := func() bool {
		t.Helper()
		ok, err := h.server.InspectProxyPolicy().(inspectproxy.UpgradePolicy).Applies(context.Background(), inspectproxy.Principal{UserID: h.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if applies() {
		t.Error("applies without any policy")
	}
	h.secgwPolicy(t, store.SecgwPolicy{Name: "watch secrets", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionIngress}}})
	if !applies() {
		t.Error("does not apply to a caller a policy covers")
	}
}
