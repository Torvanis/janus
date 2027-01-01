package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// watchAndBlock puts two policies in force: the organization's mandatory one
// watches all personal data, a team's blocks Social Security numbers.
func (h *harness) watchAndBlock(t *testing.T, direction string) (org, team store.SecgwPolicy) {
	t.Helper()
	ctx := context.Background()
	group, err := h.store.CreateGroup(ctx, "finance")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, group.ID, []string{h.user.ID}); err != nil {
		t.Fatal(err)
	}
	add := func(p store.SecgwPolicy, b store.SecgwBinding) store.SecgwPolicy {
		if err := h.store.CreateSecgwPolicy(ctx, &p); err != nil {
			t.Fatal(err)
		}
		b.PolicyID = p.ID
		if err := h.store.CreateSecgwBinding(ctx, &b); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pii := func(mode, options string) []store.SecgwCheck {
		return []store.SecgwCheck{{Kind: store.SecgwCheckPII, Enabled: true, Mode: mode, Direction: direction, Options: json.RawMessage(options)}}
	}
	org = add(store.SecgwPolicy{Name: "Watch", Enabled: true, Mandatory: true, Checks: pii(store.SecgwModeObserve, `{}`)}, store.SecgwBinding{ScopeType: store.SecgwScopeOrg})
	team = add(store.SecgwPolicy{Name: "Finance", Enabled: true, Checks: pii(store.SecgwModeBlock, `{"classes":["ssn_us"]}`)},
		store.SecgwBinding{ScopeType: store.SecgwScopeGroup, ScopeID: group.ID})
	h.server.InvalidateConfigCache()
	return org, team
}

const (
	mailText = "Please write to ann@example.com about lunch."
	ssnText  = "My number is 536-22-1234."
)

func TestTeamBlockLeavesWhatTheOrganizationObserves(t *testing.T) {
	h := newHarness(t)
	org, team := h.watchAndBlock(t, store.SecgwDirectionBoth)
	for _, stream := range []bool{false, true} {
		for text, want := range map[string]int{mailText: http.StatusOK, ssnText: http.StatusForbidden} {
			if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody(text, stream)); rec.Code != want {
				t.Errorf("request %q, stream %v: HTTP %d, want %d", text, stream, rec.Code, want)
			}
		}
	}
	for text, want := range map[string]int{mailText: http.StatusOK, ssnText: http.StatusForbidden} {
		h.upstreamReply = `{"id":"c","choices":[{"index":0,"message":{"role":"assistant","content":"` + text + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
		if rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello", false)); rec.Code != want {
			t.Errorf("reply %q: HTTP %d, want %d", text, rec.Code, want)
		}
		h.streamFrames = []string{`data: {"choices":[{"index":0,"delta":{"content":"` + text + `"}}]}`, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, `data: [DONE]`}
		out := h.do(http.MethodPost, "/v1/chat/completions", chatBody("hello", true)).Body.String()
		if cut := strings.Contains(out, CodeSecurityBlocked); cut != (want == http.StatusForbidden) || strings.Contains(out, text) == cut {
			t.Errorf("streamed reply %q: cut %v: %s", text, cut, out)
		}
	}
	// Each finding is recorded with the policy that decided it.
	for _, v := range h.waitForViolations(t, 8) {
		stopped := v.Action == store.SecgwActionBlocked || v.Action == store.SecgwActionStreamCut
		switch v.RuleID {
		case "email":
			if v.PolicyID != org.ID || v.Action != store.SecgwActionObserved {
				t.Errorf("mail address: %s by %s", v.Action, v.PolicyID)
			}
		case "ssn_us":
			if v.PolicyID != team.ID || !stopped {
				t.Errorf("Social Security number: %s by %s", v.Action, v.PolicyID)
			}
		default:
			t.Errorf("found %s", v.RuleID)
		}
	}
}

// The same on a voice call.
func TestVoiceTreatsEachFindingByItsPolicy(t *testing.T) {
	g := newVoiceRig(t)
	g.h.watchAndBlock(t, store.SecgwDirectionBoth)
	eng, err := g.a.secgwEngine(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eff := eng.Resolve(secgw.Subject{UserID: g.h.user.ID, GroupIDs: mustGroups(t, g.h)})
	for text, ends := range map[string]bool{mailText + " ": false, ssnText + " ": true} {
		for _, who := range []voice.Speaker{voice.Caller, voice.Model} {
			guard, ended := &voiceGuard{eng: eng, eff: eff}, false
			for _, w := range strings.SplitAfter(text, " ") {
				_, v := guard.heard(&voice.Event{Transcripts: []voice.Transcript{{Speaker: who, Text: w}}})
				ended = ended || v != nil
			}
			if ended != ends || len(guard.found()) != 1 {
				t.Errorf("%s says %q: ended %v, want %v; found %d", who, text, ended, ends, len(guard.found()))
			}
		}
	}
}

func mustGroups(t *testing.T, h *harness) []string {
	t.Helper()
	ids, err := h.store.GroupIDsForUser(context.Background(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// Explain effective policy shows each policy's own mode and items.
func TestExplainShowsTheModeOfEachPolicy(t *testing.T) {
	h, sess := chatHarness(t)
	org, team := h.watchAndBlock(t, store.SecgwDirectionBoth)
	rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/secgw/effective?user_id="+h.user.ID, nil)
	var got struct {
		Checks []struct {
			Kind  string `json:"kind"`
			Parts []struct {
				PolicyID string          `json:"policy_id"`
				Mode     string          `json:"mode"`
				Options  json.RawMessage `json:"options"`
			} `json:"parts"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Checks) != 1 || len(got.Checks[0].Parts) != 2 {
		t.Fatalf("%v %s", err, rec.Body.String())
	}
	if p := got.Checks[0].Parts; p[0].PolicyID != team.ID || p[0].Mode != store.SecgwModeBlock || !strings.Contains(string(p[0].Options), "ssn_us") ||
		p[1].PolicyID != org.ID || p[1].Mode != store.SecgwModeObserve {
		t.Errorf("%s", rec.Body.String())
	}
}

// What the caller's policy redacts is still blocked when the policy of the
// model a router picks blocks it: that policy looks after the redaction.
func TestRoutedModelsBlockWinsOverARedaction(t *testing.T) {
	rig := newRoutingRig(t, store.RouterStatusLive)
	ctx := context.Background()
	pii := func(name, mode string, mandatory bool) store.SecgwPolicy {
		return store.SecgwPolicy{Name: name, Enabled: true, Mandatory: mandatory, Checks: []store.SecgwCheck{
			{Kind: store.SecgwCheckPII, Enabled: true, Mode: mode, Direction: store.SecgwDirectionIngress, Options: json.RawMessage(`{"classes":["email"]}`)}}}
	}
	rig.h.secgwPolicy(t, pii("org", store.SecgwModeRedact, true))
	const text = "Review this contract clause for ann@example.com"
	if rec := rig.chat(t, text, nil); rec.Code != http.StatusOK || countIn(rig.onprem.last(), "ann@example.com") != 0 {
		t.Fatalf("control: %d, sent %v", rec.Code, rig.onprem.last())
	}
	served, err := rig.h.store.ResolveModelForRequest(ctx, rig.onprem.name)
	if err != nil || served.Model == nil {
		t.Fatalf("%v %+v", err, served)
	}
	p := pii("model", store.SecgwModeBlock, false)
	if err := rig.h.store.CreateSecgwPolicy(ctx, &p); err != nil {
		t.Fatal(err)
	}
	if err := rig.h.store.CreateSecgwBinding(ctx, &store.SecgwBinding{PolicyID: p.ID, ScopeType: store.SecgwScopeModel, ScopeID: served.Model.ID}); err != nil {
		t.Fatal(err)
	}
	rig.h.server.InvalidateConfigCache()
	if rec := rig.chat(t, text, nil); rec.Code != http.StatusForbidden {
		t.Errorf("the model's policy blocks this, got %d", rec.Code)
	}
}
