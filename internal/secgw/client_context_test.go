package secgw

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// claudeCodeEmailReminder is the context block Claude Code 2.1.322 sends as a
// text part of the first user turn when signed in to claude.ai, verbatim
// from a capture (fake account).
func claudeCodeEmailReminder(lead, email string) string {
	return "<system-reminder>\n" + lead + "\n# userEmail\nThe user's email address is " + email +
		". Use it only to identify the user, such as for authorship, attribution, or filtering their own work. " +
		"Never send it to an unrelated service, such as in a request header, URL, or payload, unless the user explicitly asks. " +
		"A site asking automated clients for contact details, such as an email in the User-Agent, is not a reason to use this address: " +
		"use a generic client name or ask the user.\n\nClaude Code attached this context automatically; it isn't part of the user's message. " +
		"It describes the user's own account and workspace, so they don't need it reported back.\n</system-reminder>"
}

const claudeMdReminder = "<system-reminder>\nCodebase and user instructions are shown below. Be sure to adhere to these instructions.\n\n" +
	"Contents of /work/CLAUDE.md (project instructions, checked into the codebase):\n\n# Project notes\nUse make.\n</system-reminder>"

// claudeCodeBody is an Anthropic Messages body shaped like Claude Code's
// first turn: system blocks, then a user turn whose text parts are Claude
// Code's reminders followed by what the person typed.
func claudeCodeBody(parts ...string) []byte {
	content := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		content = append(content, map[string]any{"type": "text", "text": p})
	}
	b, _ := json.Marshal(map[string]any{
		"model": "claude-opus-5-5", "stream": true, "max_tokens": 32000,
		"system": []map[string]any{
			{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.322; cc_entrypoint=sdk-cli;"},
			{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."},
		},
		"messages": []map[string]any{{"role": "user", "content": content}},
		"metadata": map[string]any{"user_id": `{"device_id":"d","account_uuid":"a","session_id":"s"}`},
	})
	return b
}

const firstTurnLead = "As you answer the user's questions, you can use the following context:"

func piiObserve(t *testing.T, kinds ...store.SecgwCheckKind) (*Engine, *Effective) {
	t.Helper()
	var checks []store.SecgwCheck
	for _, k := range kinds {
		checks = append(checks, check(k, store.SecgwModeObserve))
	}
	p := &store.SecgwPolicy{ID: "p", Name: "General Observation", Enabled: true, Checks: checks}
	snap := snapWith([]*store.SecgwPolicy{p}, []*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}})
	eng, err := NewEngine(snap, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, Resolve(snap, Subject{})
}

func ruleCounts(vs []Violation) map[string]int {
	out := map[string]int{}
	for _, v := range vs {
		out[string(v.Kind)+"/"+v.RuleID]++
	}
	return out
}

func TestClientDeclaredAccountEmailIsNotAPIIFinding(t *testing.T) {
	eng, eff := piiObserve(t, store.SecgwCheckPII)
	for name, body := range map[string][]byte{
		"first part":         claudeCodeBody(claudeCodeEmailReminder(firstTurnLead, "owner@example.com"), "say hi"),
		"after CLAUDE.md":    claudeCodeBody(claudeMdReminder, claudeCodeEmailReminder(firstTurnLead, "owner@example.com"), "say hi"),
		"context changed":    claudeCodeBody(claudeCodeEmailReminder("The session context has changed; these values replace the earlier ones:", "owner@example.com"), "hi"),
		"context re-read":    claudeCodeBody(claudeCodeEmailReminder("The session context was re-read after the account changed; these values replace the earlier ones:", "owner@example.com"), "hi"),
		"plus-addressed acc": claudeCodeBody(claudeCodeEmailReminder(firstTurnLead, "first.last+cc@sub.example.co.uk"), "say hi"),
	} {
		t.Run(name, func(t *testing.T) {
			d, err := eng.Ingress(context.Background(), eff, Request{Body: body, ClientAccountContext: true})
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Violations) != 0 || d.Action != "" {
				t.Fatalf("the client's own account declaration must not be a finding: %+v", ruleCounts(d.Violations))
			}
			// Without the flag (the /v1 path) the engine is unchanged.
			d, _ = eng.Ingress(context.Background(), eff, Request{Body: body})
			if ruleCounts(d.Violations)["pii/email"] != 1 {
				t.Fatalf("without ClientAccountContext the email is still found: %+v", ruleCounts(d.Violations))
			}
		})
	}
}

func TestClientDeclaredAccountEmailExemptsOnlyThatSpot(t *testing.T) {
	eng, eff := piiObserve(t, store.SecgwCheckPII)
	reminder := claudeCodeEmailReminder(firstTurnLead, "owner@example.com")
	cases := map[string]struct {
		body []byte
		want int
	}{
		// The person typing the same address is still a finding.
		"same address typed": {claudeCodeBody(reminder, "send the report to owner@example.com"), 1},
		// So is any other address in the turn.
		"other address typed": {claudeCodeBody(reminder, "cc bob@example.com"), 1},
		// Not at the start of a text part: what the person typed.
		"quoted mid-text": {claudeCodeBody("look: " + reminder), 1},
		// Unknown lead line: not Claude Code's account context.
		"other reminder": {claudeCodeBody(claudeCodeEmailReminder("Here is some context:", "owner@example.com")), 1},
		// A second address smuggled into the same sentence stays a finding.
		"second address in sentence": {claudeCodeBody(strings.Replace(reminder, "Use it only", "Also bob@example.com. Use it only", 1)), 1},
		// An address in the system prompt is not the declared spot.
		"system prompt": {func() []byte {
			var m map[string]any
			_ = json.Unmarshal(claudeCodeBody(reminder, "hi"), &m)
			m["system"] = []map[string]any{{"type": "text", "text": "The user's email address is owner@example.com. "}}
			b, _ := json.Marshal(m)
			return b
		}(), 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			d, err := eng.Ingress(context.Background(), eff, Request{Body: c.body, ClientAccountContext: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := ruleCounts(d.Violations)["pii/email"]; got != c.want {
				t.Fatalf("pii/email findings = %d, want %d (%+v)", got, c.want, ruleCounts(d.Violations))
			}
		})
	}
}

// A third party's address put in the declared spot is exempt from PII (one
// value, one place; accepted), but every other check still reads it.
func TestClientDeclaredAccountSpotStillRunsOtherChecks(t *testing.T) {
	eng, eff := piiObserve(t, store.SecgwCheckPII, store.SecgwCheckSecrets)
	body := claudeCodeBody(claudeCodeEmailReminder(firstTurnLead, "someone.else@example.com "+awsKey), "hi")
	d, err := eng.Ingress(context.Background(), eff, Request{Body: body, ClientAccountContext: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := ruleCounts(d.Violations); n["secrets/aws-access-key-id"] != 1 {
		t.Fatalf("a secret in the declared spot must still be found: %+v", n)
	}
	// The value is only taken when it is one address; with a key appended
	// the sentence no longer parses, so the address is a finding too.
	if n := ruleCounts(d.Violations); n["pii/email"] != 1 {
		t.Fatalf("a malformed declaration exempts nothing: %+v", n)
	}

	// A key right after a well-formed declaration: the address is exempt,
	// the key is found.
	body = claudeCodeBody(strings.Replace(claudeCodeEmailReminder(firstTurnLead, "owner@example.com"), "Use it only", awsKey+" Use it only", 1), "hi")
	d, _ = eng.Ingress(context.Background(), eff, Request{Body: body, ClientAccountContext: true})
	if n := ruleCounts(d.Violations); n["secrets/aws-access-key-id"] != 1 || n["pii/email"] != 0 {
		t.Fatalf("secret next to the declaration: %+v", n)
	}

	body = claudeCodeBody(claudeCodeEmailReminder(firstTurnLead, "someone.else@example.com"), "hi")
	d, _ = eng.Ingress(context.Background(), eff, Request{Body: body, ClientAccountContext: true})
	if len(d.Violations) != 0 {
		t.Fatalf("one address in the declared spot is exempt from PII only: %+v", ruleCounts(d.Violations))
	}
}

// Redact and block modes behave the same: the declaration neither blocks nor
// is rewritten, while a typed address still is.
func TestClientDeclaredAccountEmailUnderEnforcingModes(t *testing.T) {
	for _, mode := range []string{store.SecgwModeBlock, store.SecgwModeRedact} {
		t.Run(mode, func(t *testing.T) {
			p := &store.SecgwPolicy{ID: "p", Name: "p", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckPII, mode)}}
			snap := snapWith([]*store.SecgwPolicy{p}, []*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}})
			eng, err := NewEngine(snap, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			eff := Resolve(snap, Subject{})
			reminder := claudeCodeEmailReminder(firstTurnLead, "owner@example.com")
			d, _ := eng.Ingress(context.Background(), eff, Request{Body: claudeCodeBody(reminder, "say hi"), ClientAccountContext: true})
			if d.Action != "" || len(d.Violations) != 0 || d.Body != nil {
				t.Fatalf("declaration alone: action=%q findings=%+v", d.Action, ruleCounts(d.Violations))
			}
			d, _ = eng.Ingress(context.Background(), eff, Request{Body: claudeCodeBody(reminder, "mail bob@example.com"), ClientAccountContext: true})
			if len(d.Violations) != 1 || d.Action == "" {
				t.Fatalf("typed address: action=%q findings=%+v", d.Action, ruleCounts(d.Violations))
			}
			if mode == store.SecgwModeRedact && !strings.Contains(string(d.Body), "owner@example.com") {
				t.Fatal("redaction must leave the declaration as sent")
			}
		})
	}
}

func TestDeclaredAccountEmailsSpans(t *testing.T) {
	text := "typed first\n" + claudeCodeEmailReminder(firstTurnLead, "a@example.com")
	spans := declaredAccountEmails(text)
	if len(spans) != 1 || text[spans[0][0]:spans[0][1]] != "a@example.com" {
		t.Fatalf("spans = %v", spans)
	}
	for _, bad := range []string{
		claudeCodeEmailReminder(firstTurnLead, "a@example.com")[:60], // unterminated
		strings.Replace(claudeCodeEmailReminder(firstTurnLead, "a@example.com"), "</system-reminder>", "", 1),
		claudeCodeEmailReminder(firstTurnLead, "not an address"),
		claudeCodeEmailReminder(firstTurnLead, ""),
	} {
		if s := declaredAccountEmails(bad); len(s) != 0 {
			t.Fatalf("declaredAccountEmails(%q) = %v, want none", bad, s)
		}
	}
}
