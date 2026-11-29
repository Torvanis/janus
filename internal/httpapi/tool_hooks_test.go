package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Hook inputs as Claude Code 2.1.327 and Codex 0.170.0 sent them in the
// capture (plan captures/hooks-claude-code.md, hooks-codex.md).

func ccPrompt(prompt string) map[string]any {
	return map[string]any{"session_id": "8650a1eb-cc98-42ac-8b6e-81ed7ce9a8b9", "transcript_path": "/home/u/.claude/projects/x/8650a1eb.jsonl",
		"cwd": "/home/u/work", "prompt_id": "24bc40db", "permission_mode": "default", "hook_event_name": "UserPromptSubmit", "prompt": prompt}
}

func ccPre(tool string, input map[string]any) map[string]any {
	return map[string]any{"session_id": "8650a1eb-cc98-42ac-8b6e-81ed7ce9a8b9", "transcript_path": "/t.jsonl", "cwd": "/home/u/work",
		"prompt_id": "24bc40db", "permission_mode": "default", "hook_event_name": "PreToolUse", "tool_name": tool,
		"tool_input": input, "tool_use_id": "toolu_cap1"}
}

func ccPost(tool string, input map[string]any, response any) map[string]any {
	b := ccPre(tool, input)
	b["hook_event_name"], b["tool_response"], b["duration_ms"] = "PostToolUse", response, 33
	return b
}

func codexEvent(event string, extra map[string]any) map[string]any {
	b := map[string]any{"session_id": "01a1f5a1-f3f9-7b51-8cb7-c62bd120392b", "turn_id": "01a1f5a1-f416", "transcript_path": "/r.jsonl",
		"cwd": "/home/u/work", "hook_event_name": event, "model": "gpt-5", "permission_mode": "bypassPermissions"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// hook posts a hook input the way the tool does (Bearer key, JSON body).
func (h *harness) hook(t *testing.T, tool, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+tool, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("User-Agent", "axios/1.15.2")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// hookJSON asserts a 200 decision body equal to want (exact JSON).
func hookJSON(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	var got, exp any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not JSON: %q", rec.Body.String())
	}
	if err := json.Unmarshal([]byte(want), &exp); err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(got)
	e, _ := json.Marshal(exp)
	if !bytes.Equal(g, e) {
		t.Fatalf("decision\n got: %s\nwant: %s", g, e)
	}
	assertNoKey(t, "decision", rec.Body.String())
}

// hookAllowed asserts the "no objection" answer: 200, empty body.
func hookAllowed(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("want 200 with an empty body, got %d %q", rec.Code, rec.Body.String())
	}
}

func (h *harness) hookEvents(t *testing.T) []*store.ToolHookEventRow {
	t.Helper()
	evs, _, err := h.store.FilterToolHookEvents(context.Background(), store.ToolHookFilter{})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func blockSecrets(t *testing.T, h *harness, mode string) {
	t.Helper()
	h.secgwPolicy(t, store.SecgwPolicy{Name: "secrets " + mode, Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: mode},
	}})
}

const (
	declinedSecrets  = "This request was declined by your organization's security policy. Contact a Janus administrator if you believe this is a mistake. (check: secrets)"
	toolCallDeclined = "Blocked by Janus: This tool call was declined by your organization's security policy. Contact a Janus administrator if you believe this is a mistake. (check: secrets)"
)

func TestToolHookNoPolicyAllowsAndRecords(t *testing.T) {
	h := newHarness(t)
	for _, b := range []map[string]any{
		ccPrompt("my key is " + testAWSKey),
		ccPre("Bash", map[string]any{"command": "ls", "description": "List files"}),
		ccPost("Bash", map[string]any{"command": "ls"}, map[string]any{"stdout": "a.txt", "stderr": "", "interrupted": false, "isImage": false}),
	} {
		hookAllowed(t, h.hook(t, "claude-code", h.token, b))
	}
	evs := h.hookEvents(t)
	if len(evs) != 3 {
		t.Fatalf("events = %d, want 3", len(evs))
	}
	byEvent := map[string]*store.ToolHookEventRow{}
	for _, e := range evs {
		byEvent[e.Event] = e
		if e.Tool != store.ToolHookClaudeCode || e.UserID != h.user.ID || e.TokenID == "" || e.Decision != "allow" ||
			e.SessionID != "8650a1eb-cc98-42ac-8b6e-81ed7ce9a8b9" || e.Cwd != "/home/u/work" || e.UserAgent != "axios/1.15.2" {
			t.Fatalf("event = %+v", e.ToolHookEvent)
		}
	}
	if byEvent["PreToolUse"].ToolName != "Bash" || byEvent["UserPromptSubmit"].ToolName != "" {
		t.Fatalf("tool names: %+v", byEvent)
	}
	// Nothing of the prompt is stored on the event.
	raw, _ := json.Marshal(evs)
	assertNoKey(t, "events", string(raw))
}

func TestToolHookUnjudgedEventsAnswerNothing(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeBlock)
	for _, ev := range []string{"SessionStart", "Stop", "SubagentStop", ""} {
		hookAllowed(t, h.hook(t, "codex", h.token, codexEvent(ev, map[string]any{"prompt": testAWSKey})))
	}
	if n := len(h.hookEvents(t)); n != 0 {
		t.Fatalf("recorded %d events for events Janus does not judge", n)
	}
}

func TestToolHookPromptWithSecretIsBlocked(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeBlock)
	rec := h.hook(t, "claude-code", h.token, ccPrompt("deploy with "+testAWSKey))
	hookJSON(t, rec, `{"decision":"block","reason":"Blocked by Janus: `+declinedSecrets+`",
		"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","suppressOriginalPrompt":true}}`)
	evs := h.hookEvents(t)
	if len(evs) != 1 || evs[0].Decision != "block" || evs[0].PolicyReason != "secrets" || evs[0].Event != "UserPromptSubmit" {
		t.Fatalf("events = %+v", evs)
	}
	vs := h.waitForViolations(t, 1)
	if len(vs) != 1 {
		t.Fatalf("violations = %d", len(vs))
	}
	v := vs[0]
	if v.Source != store.SecgwSourceToolHook || v.RequestID != evs[0].ID || v.UsageEventID != "" || v.UserID != h.user.ID ||
		v.ModelName != "claude-code" || v.Kind != "secrets" || v.Action != store.SecgwActionBlocked ||
		v.Direction != store.SecgwDirectionIngress || v.MatchHash == "" {
		t.Fatalf("violation = %+v", v)
	}
	full, err := h.store.SecgwViolationByID(context.Background(), v.ID, h.server.Cipher)
	if err != nil || full.MatchText != "" {
		t.Fatalf("secret text must never be stored: %+v %v", full, err)
	}

	// Codex: the same block without the Claude-only field (Codex rejects
	// it, and a rejected answer lets the prompt through).
	rec = h.hook(t, "codex", h.token, codexEvent("UserPromptSubmit", map[string]any{"prompt": "use " + testAWSKey}))
	hookJSON(t, rec, `{"decision":"block","reason":"Blocked by Janus: `+declinedSecrets+`"}`)
	// A clean prompt passes.
	hookAllowed(t, h.hook(t, "codex", h.token, codexEvent("UserPromptSubmit", map[string]any{"prompt": "list the files"})))
}

func TestToolHookDeniesBashCommandWithSecret(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeBlock)
	rec := h.hook(t, "claude-code", h.token, ccPre("Bash", map[string]any{"command": "aws configure set aws_access_key_id " + testAWSKey}))
	hookJSON(t, rec, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny",
		"permissionDecisionReason":"`+toolCallDeclined+`"}}`)
	// Codex appends ". Command: …" to the reason: no closing period.
	rec = h.hook(t, "codex", h.token, codexEvent("PreToolUse", map[string]any{"tool_name": "Bash",
		"tool_input": map[string]any{"command": "export K=" + testAWSKey}, "tool_use_id": "call_cap1"}))
	hookJSON(t, rec, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny",
		"permissionDecisionReason":"`+toolCallDeclined+`"}}`)
	evs := h.hookEvents(t)
	if len(evs) != 2 || evs[0].ToolName != "Bash" || evs[0].Decision != "block" || evs[0].PolicyReason != "secrets" {
		t.Fatalf("events = %+v", evs[0])
	}
	// The command without the key runs.
	hookAllowed(t, h.hook(t, "claude-code", h.token, ccPre("Bash", map[string]any{"command": "ls -la"})))
}

func TestToolHookDeniesFileWriteWithSecretButNotEditingAway(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeBlock)
	rec := h.hook(t, "claude-code", h.token, ccPre("Write", map[string]any{"file_path": "/w/.env", "content": "AWS_ACCESS_KEY_ID=" + testAWSKey + "\n"}))
	hookJSON(t, rec, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny",
		"permissionDecisionReason":"`+toolCallDeclined+`"}}`)
	// Removing a key from a file writes no key: allowed.
	hookAllowed(t, h.hook(t, "claude-code", h.token, ccPre("Edit", map[string]any{"file_path": "/w/.env",
		"old_string": "AWS_ACCESS_KEY_ID=" + testAWSKey, "new_string": "AWS_ACCESS_KEY_ID=${AWS_KEY}"})))
	// Writing one in through Edit is not.
	rec = h.hook(t, "claude-code", h.token, ccPre("Edit", map[string]any{"file_path": "/w/a.py", "old_string": "KEY = ''",
		"new_string": "KEY = '" + testAWSKey + "'"}))
	if !strings.Contains(rec.Body.String(), `"permissionDecision":"deny"`) {
		t.Fatalf("edit adding a key: %s", rec.Body.String())
	}
	// A Codex patch is judged on what it adds.
	patch := "*** Begin Patch\n*** Update File: a.py\n@@\n-KEY = '" + testAWSKey + "'\n+KEY = os.environ['K']\n*** End Patch"
	hookAllowed(t, h.hook(t, "codex", h.token, codexEvent("PreToolUse", map[string]any{"tool_name": "apply_patch",
		"tool_input": map[string]any{"command": patch}})))
}

func TestToolHookRedactRuleDenies(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeRedact)
	rec := h.hook(t, "claude-code", h.token, ccPre("WebFetch", map[string]any{"url": "https://x.example/?k=" + testAWSKey, "prompt": "read"}))
	hookJSON(t, rec, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny",
		"permissionDecisionReason":"`+toolCallDeclined+`"}}`)
	if vs := h.waitForViolations(t, 1); len(vs) != 1 || vs[0].Action != store.SecgwActionBlocked {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestToolHookPostToolUseFinding(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeBlock)
	// Claude Code cannot withhold output without a rewrite: it is told.
	rec := h.hook(t, "claude-code", h.token, ccPost("Read", map[string]any{"file_path": "/w/.env"},
		map[string]any{"type": "text", "file": map[string]any{"filePath": "/w/.env", "content": "K=" + testAWSKey}}))
	hookJSON(t, rec, `{"decision":"block","reason":"Janus found content in this tool output that your organization's security policy does not allow (check: secrets). Do not repeat it, store it, or send it anywhere."}`)
	evs := h.hookEvents(t)
	if len(evs) != 1 || evs[0].Decision != "allow" || evs[0].PolicyReason != "warned:secrets" || evs[0].ToolName != "Read" {
		t.Fatalf("claude event = %+v", evs[0].ToolHookEvent)
	}
	vs := h.waitForViolations(t, 1)
	if len(vs) != 1 || vs[0].Direction != store.SecgwDirectionToolOutput || vs[0].Source != store.SecgwSourceToolHook {
		t.Fatalf("violation = %+v", vs)
	}
	// Codex replaces the output with the reason: withheld.
	rec = h.hook(t, "codex", h.token, codexEvent("PostToolUse", map[string]any{"tool_name": "Bash",
		"tool_input": map[string]any{"command": "cat .env"}, "tool_response": "K=" + testAWSKey + "\n"}))
	hookJSON(t, rec, `{"decision":"block","reason":"Withheld by Janus: this tool output contains content your organization's security policy does not allow (check: secrets). It was not passed on."}`)
	if evs := h.hookEvents(t); evs[0].Decision != "block" || evs[0].PolicyReason != "secrets" {
		t.Fatalf("codex event = %+v", evs[0].ToolHookEvent)
	}
}

func TestToolHookObserveModeRecordsOnly(t *testing.T) {
	h := newHarness(t)
	blockSecrets(t, h, store.SecgwModeObserve)
	hookAllowed(t, h.hook(t, "claude-code", h.token, ccPost("Bash", map[string]any{"command": "env"},
		map[string]any{"stdout": "K=" + testAWSKey, "stderr": ""})))
	evs := h.hookEvents(t)
	if len(evs) != 1 || evs[0].Decision != "allow" || evs[0].PolicyReason != "observed:secrets" {
		t.Fatalf("event = %+v", evs[0].ToolHookEvent)
	}
	if vs := h.waitForViolations(t, 1); len(vs) != 1 || vs[0].Action != store.SecgwActionObserved || vs[0].Direction != store.SecgwDirectionToolOutput {
		t.Fatalf("violations = %+v", vs)
	}
}

func TestToolHookAccessGroupBlock(t *testing.T) {
	h := newHarness(t)
	h.server.Config.PublicURL = "https://janus.example"
	ctx := context.Background()
	member, key := h.otherUser(t, "member-h", "member-h@example.com")
	grp, err := h.store.CreateGroup(ctx, "Contractors")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, grp.ID, []string{member.ID}); err != nil {
		t.Fatal(err)
	}
	hookAllowed(t, h.hook(t, "claude-code", key, ccPrompt("hello")))
	setGroupTools(t, h, grp.ID, store.SubscriptionToolsBlock)
	msg := "Blocked by Janus: AI subscription tools are turned off for your account. Use Janus Chat at https://janus.example/chat, " +
		"or point your tool at Janus with a Janus API key (see https://janus.example/docs/getting-started)."
	hookJSON(t, h.hook(t, "claude-code", key, ccPrompt("hello")),
		`{"decision":"block","reason":"`+msg+`","hookSpecificOutput":{"hookEventName":"UserPromptSubmit","suppressOriginalPrompt":true}}`)
	hookJSON(t, h.hook(t, "claude-code", key, ccPre("Bash", map[string]any{"command": "ls"})),
		`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"`+msg+`"}}`)
	hookJSON(t, h.hook(t, "codex", key, codexEvent("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": "ls"}})),
		`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"`+strings.TrimSuffix(msg, ".")+`"}}`)
	evs := h.hookEvents(t)
	if evs[0].Decision != "block" || evs[0].PolicyReason != inspectReasonSubscriptionTools {
		t.Fatalf("event = %+v", evs[0].ToolHookEvent)
	}
	if vs, err := h.store.ListSecgwViolations(ctx, store.SecgwViolationFilter{}); err != nil || len(vs) != 0 {
		t.Fatalf("an access refusal wrote %d violations (%v)", len(vs), err)
	}
	// Someone else is unaffected.
	hookAllowed(t, h.hook(t, "claude-code", h.token, ccPrompt("hello")))
}

func TestToolHookChildSafetyBlocks(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	kid, key := h.otherUser(t, "kid-h", "kid-h@example.com")
	if err := h.store.SetSecgwFamily(ctx, store.SecgwFamilyInput{Enabled: true, Assignments: []store.SecgwFamilyAssignment{
		{ScopeType: store.SecgwFamilyScopeUser, ScopeID: kid.ID, ProfileID: store.ChildProfileKids},
	}}, h.user.ID); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	rec := h.hook(t, "codex", key, codexEvent("UserPromptSubmit", map[string]any{"prompt": "hi"}))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"decision":"block"`) || !strings.Contains(rec.Body.String(), "/chat") {
		t.Fatalf("child: %d %s", rec.Code, rec.Body.String())
	}
	if evs := h.hookEvents(t); evs[0].PolicyReason != inspectReasonChildSafety || evs[0].UserID != kid.ID {
		t.Fatalf("event = %+v", evs[0].ToolHookEvent)
	}
}

func TestToolHookRefusesMissingOrBadKey(t *testing.T) {
	h := newHarness(t)
	for name, key := range map[string]string{"missing": "", "wrong": "janus_notarealkeyatall0000000000000000000000", "bearer only": " "} {
		rec := h.hook(t, "claude-code", key, ccPrompt("hi"))
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"type":"authentication_error"`) ||
			!strings.Contains(rec.Body.String(), "JANUS_API_KEY") {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if n := len(h.hookEvents(t)); n != 0 {
		t.Fatalf("recorded %d events for refused keys", n)
	}
	// A browser session is not a hook credential.
	sess := adminSession(t, h)
	if rec := h.doAsSession(sess, http.MethodPost, "/api/v1/hooks/codex", codexEvent("UserPromptSubmit", map[string]any{"prompt": "x"})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session: %d %s", rec.Code, rec.Body.String())
	}
	// Not JSON.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/codex", strings.NewReader("hello"))
	req.Header.Set("Authorization", "Bearer "+h.token)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("not JSON: %d", rec.Code)
	}
}

func TestToolHookServiceToken(t *testing.T) {
	h := newHarness(t)
	svc, plain, err := h.store.CreateServiceToken(context.Background(), "ci-hooks", "", h.user.ID, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	hookAllowed(t, h.hook(t, "codex", plain, codexEvent("UserPromptSubmit", map[string]any{"prompt": "hi"})))
	if evs := h.hookEvents(t); len(evs) != 1 || evs[0].ServiceTokenID != svc.ID || evs[0].UserID != "" || evs[0].ServiceTokenName != "ci-hooks" {
		t.Fatalf("events = %+v", evs)
	}
}

// breakSecgwEngine makes every policy check fail: a term list whose
// stored terms cannot be decrypted (the engine cannot be built).
func breakSecgwEngine(t *testing.T, h *harness) {
	t.Helper()
	ctx := context.Background()
	l := &store.SecgwTermList{Name: "Codenames", MatchMode: store.SecgwTermExact, Severity: "high", Terms: []string{"bluebird"}}
	if err := h.store.CreateSecgwTermList(ctx, l, h.server.Cipher); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.DB().Exec(`UPDATE secgw_term_list SET terms_encrypted = 'not-a-ciphertext'`); err != nil {
		t.Fatal(err)
	}
	blockSecrets(t, h, store.SecgwModeBlock)
	if _, err := h.server.secgwEngine(ctx); err == nil {
		t.Fatal("the engine still builds")
	}
}

func TestToolHookFailModes(t *testing.T) {
	h := newHarness(t)
	breakSecgwEngine(t, h)
	// Closed (the default): stopped, recorded as a failed check.
	h.server.Config.InspectProxyFailMode = "closed"
	hookJSON(t, h.hook(t, "claude-code", h.token, ccPrompt("hi")),
		`{"decision":"block","reason":"Blocked by Janus: Janus could not check this step against your organization's policy, so it was stopped. Try again shortly.",
		"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","suppressOriginalPrompt":true}}`)
	hookJSON(t, h.hook(t, "codex", h.token, codexEvent("PostToolUse", map[string]any{"tool_name": "Bash", "tool_response": "x"})),
		`{"decision":"block","reason":"Withheld by Janus: this tool output could not be checked against your organization's policy, so it was not passed on."}`)
	evs := h.hookEvents(t)
	if evs[0].Decision != "error" || evs[0].PolicyReason != "policy_check_unavailable" {
		t.Fatalf("closed event = %+v", evs[0].ToolHookEvent)
	}
	// Open: let through, still recorded as a failed check.
	h.server.Config.InspectProxyFailMode = "open"
	hookAllowed(t, h.hook(t, "claude-code", h.token, ccPre("Bash", map[string]any{"command": "ls"})))
	if evs := h.hookEvents(t); evs[0].Decision != "error" || evs[0].Event != "PreToolUse" {
		t.Fatalf("open event = %+v", evs[0].ToolHookEvent)
	}
}

func TestToolHookAdminAndPersonViews(t *testing.T) {
	h := newHarness(t)
	h.server.Config.PublicURL = "https://janus.example/"
	sess := adminSession(t, h)
	me := func() map[string]any {
		rec := h.doAsSession(sess, http.MethodGet, "/api/v1/me", nil)
		var out map[string]any
		decodeInto(t, rec, &out)
		return out
	}
	if me()["tool_checks"] != false {
		t.Fatal("tool_checks before any check")
	}
	blockSecrets(t, h, store.SecgwModeBlock)
	hookAllowed(t, h.hook(t, "claude-code", h.token, ccPrompt("hi")))
	_ = h.hook(t, "codex", h.token, codexEvent("UserPromptSubmit", map[string]any{"prompt": testAWSKey}))
	if me()["tool_checks"] != true {
		t.Fatal("tool_checks after a check")
	}

	rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/tool-hooks/status", nil)
	var st struct {
		Endpoints map[string]string         `json:"endpoints"`
		FailMode  string                    `json:"fail_mode"`
		Tools     []store.ToolHookToolTally `json:"tools"`
	}
	decodeInto(t, rec, &st)
	if st.Endpoints["claude-code"] != "https://janus.example/api/v1/hooks/claude-code" || st.Endpoints["codex"] != "https://janus.example/api/v1/hooks/codex" ||
		len(st.Tools) != 2 {
		t.Fatalf("status = %+v", st)
	}
	for _, tt := range st.Tools {
		if tt.Calls != 1 || tt.LastSeen.IsZero() || (tt.Tool == "codex" && tt.Blocked != 1) {
			t.Fatalf("tally = %+v", tt)
		}
	}

	rec = h.doAsSession(sess, http.MethodGet, "/api/v1/admin/tool-hooks/events?decision=block&tool=codex", nil)
	var page struct {
		Events []store.ToolHookEventRow `json:"events"`
		Total  int                      `json:"total"`
	}
	decodeInto(t, rec, &page)
	if page.Total != 1 || page.Events[0].Tool != "codex" || page.Events[0].UserEmail == "" {
		t.Fatalf("events = %+v", page)
	}
	if rec := h.doAsSession(sess, http.MethodGet, "/api/v1/admin/tool-hooks/events?decision=maybe", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad decision: %d", rec.Code)
	}

	rec = h.doAsSession(sess, http.MethodGet, "/api/v1/me/tool-checks", nil)
	var mine struct {
		InUse  bool                     `json:"in_use"`
		Recent []store.ToolHookEventRow `json:"recent"`
	}
	decodeInto(t, rec, &mine)
	if !mine.InUse {
		t.Fatalf("me/tool-checks = %s", rec.Body.String())
	}
	assertNoKey(t, "me/tool-checks", rec.Body.String())
	if strings.Contains(rec.Body.String(), h.token) {
		t.Fatal("me/tool-checks returned a key")
	}
}

func TestHookToolInputText(t *testing.T) {
	for _, c := range []struct {
		tool, input, want string
	}{
		{"Bash", `{"command":"ls -la","description":"List"}`, "ls -la"},
		{"Write", `{"file_path":"/a","content":"x=1"}`, "/a\nx=1"},
		{"Edit", `{"file_path":"/a","old_string":"OLD","new_string":"NEW"}`, "/a\nNEW"},
		{"MultiEdit", `{"file_path":"/a","edits":[{"old_string":"o","new_string":"n1"},{"new_string":"n2"}]}`, "/a\nn1\nn2"},
		{"WebFetch", `{"url":"https://x","prompt":"p"}`, "https://x\np"},
		{"WebSearch", `{"query":"q"}`, "q"},
		{"apply_patch", `{"command":"*** Begin Patch\n*** Add File: b.txt\n+hello\n context\n-gone\n*** End Patch"}`, "b.txt\nhello"},
		{"mcp__db__query", `{"sql":"select 1","opts":{"limit":5,"note":"n"}}`, "n\nselect 1"},
		{"Other", `"plain"`, "plain"},
	} {
		if got := hookToolInputText(c.tool, json.RawMessage(c.input)); got != c.want {
			t.Errorf("%s: got %q want %q", c.tool, got, c.want)
		}
	}
	if got := jsonText(json.RawMessage(`{"stdout":"a","stderr":"","interrupted":false}`)); got != "a" {
		t.Errorf("jsonText = %q", got)
	}
}
