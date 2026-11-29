package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// Hook inputs as Gemini CLI 0.70.0 and Copilot CLI 1.0.114 sent them in the
// capture (plan captures/hooks-gemini-cli.md, hooks-copilot.md), and as
// cursor.com/docs/hooks documents Cursor's (UNVERIFIED: Cursor needs an
// account to run, captures/hooks-cursor.md).

func geminiEvent(event string, extra map[string]any) map[string]any {
	b := map[string]any{"session_id": "fde6e64d-47c9-43b3-942f-802ef423a872", "transcript_path": "/home/u/.gemini/tmp/work/chats/s.jsonl",
		"cwd": "/home/u/work", "hook_event_name": event, "timestamp": "2026-11-19T22:55:22.265Z"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func copilotEvent(extra map[string]any) map[string]any {
	b := map[string]any{"sessionId": "a65c53e3-18e7-497c-b125-718c684cc3c5", "timestamp": 1795128963198, "cwd": "/home/u/work"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func cursorEvent(event string, extra map[string]any) map[string]any {
	b := map[string]any{"conversation_id": "conv-1", "generation_id": "gen-1", "model": "claude-4-sonnet", "hook_event_name": event,
		"cursor_version": "1.7.2", "workspace_roots": []any{"/home/u/work"}, "user_email": "u@example.com", "transcript_path": nil}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// hookAt posts a hook input with ?event= the way the generated command does.
func (h *harness) hookAt(t *testing.T, tool, event, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hooks/"+tool+"?event="+event, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("User-Agent", "curl/8.5.0")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func TestGeminiCLIHooks(t *testing.T) {
	h := newHarness(t)
	prompt := geminiEvent("BeforeAgent", map[string]any{"prompt": "list the files here"})
	pre := geminiEvent("BeforeTool", map[string]any{"tool_name": "run_shell_command", "tool_input": map[string]any{"command": "ls", "description": "list files"}})
	post := geminiEvent("AfterTool", map[string]any{"tool_name": "run_shell_command", "tool_input": map[string]any{"command": "ls"},
		"tool_response": map[string]any{"llmContent": "<untrusted_context>\nOutput: a.txt\n</untrusted_context>", "returnDisplay": "a.txt"}})
	for _, b := range []map[string]any{prompt, pre, post} {
		hookAllowed(t, h.hookAt(t, "gemini-cli", "", h.token, b))
	}
	evs := h.hookEvents(t)
	if len(evs) != 3 || evs[0].Tool != store.ToolHookGeminiCLI || evs[0].Event != "AfterTool" || evs[0].ToolName != "run_shell_command" ||
		evs[0].SessionID != "fde6e64d-47c9-43b3-942f-802ef423a872" || evs[0].Cwd != "/home/u/work" {
		t.Fatalf("events = %+v", evs[0].ToolHookEvent)
	}

	blockSecrets(t, h, store.SecgwModeBlock)
	hookJSON(t, h.hookAt(t, "gemini-cli", "", h.token, geminiEvent("BeforeAgent", map[string]any{"prompt": "key " + testAWSKey})),
		`{"decision":"deny","reason":"Blocked by Janus: `+declinedSecrets+`"}`)
	hookJSON(t, h.hookAt(t, "gemini-cli", "", h.token, geminiEvent("BeforeTool", map[string]any{"tool_name": "write_file",
		"tool_input": map[string]any{"file_path": "/w/.env", "content": "K=" + testAWSKey}})),
		`{"decision":"deny","reason":"`+toolCallDeclined+`"}`)
	hookJSON(t, h.hookAt(t, "gemini-cli", "", h.token, geminiEvent("AfterTool", map[string]any{"tool_name": "read_file",
		"tool_response": map[string]any{"llmContent": "K=" + testAWSKey, "returnDisplay": ""}})),
		`{"decision":"deny","reason":"Withheld by Janus: this tool output contains content your organization's security policy does not allow (check: secrets). It was not passed on."}`)
	evs = h.hookEvents(t)
	if evs[0].Decision != "block" || evs[0].PolicyReason != "secrets" || evs[1].Decision != "block" || evs[2].Event != "BeforeAgent" || evs[2].Decision != "block" {
		t.Fatalf("decisions = %+v / %+v / %+v", evs[0].ToolHookEvent, evs[1].ToolHookEvent, evs[2].ToolHookEvent)
	}
	// Events Janus does not judge get no answer.
	hookAllowed(t, h.hookAt(t, "gemini-cli", "", h.token, geminiEvent("SessionStart", map[string]any{"source": "startup"})))
}

func TestCopilotHooks(t *testing.T) {
	h := newHarness(t)
	// Copilot's camelCase inputs carry no event name: ?event= names it.
	prompt := copilotEvent(map[string]any{"prompt": "list the files here"})
	pre := copilotEvent(map[string]any{"toolCallId": "call_cap1", "toolName": "bash", "toolArgs": map[string]any{"command": "ls", "description": "list files"}})
	post := copilotEvent(map[string]any{"toolCallId": "call_cap1", "toolName": "bash", "toolArgs": map[string]any{"command": "ls"},
		"toolResult": map[string]any{"resultType": "success", "textResultForLlm": "a.txt\n<shellId: 0 completed with exit code 0>"}})
	hookAllowed(t, h.hookAt(t, "copilot", "userPromptSubmitted", h.token, prompt))
	hookAllowed(t, h.hookAt(t, "copilot", "preToolUse", h.token, pre))
	hookAllowed(t, h.hookAt(t, "copilot", "postToolUse", h.token, post))
	// No event at all: nothing to judge, nothing recorded.
	hookAllowed(t, h.hookAt(t, "copilot", "", h.token, prompt))
	evs := h.hookEvents(t)
	if len(evs) != 3 || evs[0].Tool != store.ToolHookCopilot || evs[0].Event != "postToolUse" || evs[0].ToolName != "bash" ||
		evs[0].SessionID != "a65c53e3-18e7-497c-b125-718c684cc3c5" || evs[2].Event != "userPromptSubmitted" {
		t.Fatalf("events = %+v", evs[0].ToolHookEvent)
	}

	blockSecrets(t, h, store.SecgwModeBlock)
	hookJSON(t, h.hookAt(t, "copilot", "userPromptSubmitted", h.token, copilotEvent(map[string]any{"prompt": "key " + testAWSKey})),
		`{"decision":"block","reason":"Blocked by Janus: `+declinedSecrets+`"}`)
	hookJSON(t, h.hookAt(t, "copilot", "preToolUse", h.token, copilotEvent(map[string]any{"toolName": "create",
		"toolArgs": map[string]any{"path": "/w/.env", "file_text": "K=" + testAWSKey}})),
		`{"permissionDecision":"deny","permissionDecisionReason":"`+toolCallDeclined+`"}`)
	// Editing a finding away stays possible: only new_str is checked.
	hookAllowed(t, h.hookAt(t, "copilot", "preToolUse", h.token, copilotEvent(map[string]any{"toolName": "edit",
		"toolArgs": map[string]any{"path": "/w/.env", "old_str": "K=" + testAWSKey, "new_str": "K="}})))
	hookJSON(t, h.hookAt(t, "copilot", "postToolUse", h.token, copilotEvent(map[string]any{"toolName": "bash",
		"toolResult": map[string]any{"resultType": "success", "textResultForLlm": "K=" + testAWSKey}})),
		`{"modifiedResult":{"resultType":"success","textResultForLlm":"Withheld by Janus: this tool output contains content your organization's security policy does not allow (check: secrets). It was not passed on."}}`)
	if evs := h.hookEvents(t); evs[0].Decision != "block" || evs[0].PolicyReason != "secrets" || evs[0].Event != "postToolUse" {
		t.Fatalf("post event = %+v", evs[0].ToolHookEvent)
	}
}

func TestCursorHooks(t *testing.T) {
	h := newHarness(t)
	// Cursor gets an explicit allow on the steps it gates.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeSubmitPrompt", map[string]any{"prompt": "hi", "attachments": []any{}})), `{"continue":true}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeShellExecution", map[string]any{"command": "ls", "cwd": "/home/u/work", "sandbox": false})),
		`{"permission":"allow"}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeMCPExecution", map[string]any{"tool_name": "query",
		"tool_input": `{"sql":"select 1"}`, "mcp_server_name": "db", "command": "npx db-mcp"})), `{"permission":"allow"}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeReadFile", map[string]any{"file_path": "/w/a.txt", "content": "hello"})),
		`{"permission":"allow"}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("afterFileEdit", map[string]any{"file_path": "/w/a.txt",
		"edits": []any{map[string]any{"old_string": "a", "new_string": "b"}}})), `{}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("postToolUse", map[string]any{"tool_name": "Shell",
		"tool_input": map[string]any{"command": "ls"}, "tool_output": `{"exitCode":0,"stdout":"a.txt"}`})), `{}`)
	// A file read's postToolUse was judged by beforeReadFile: not again.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("postToolUse", map[string]any{"tool_name": "Read", "tool_output": `{"content":"x"}`})), `{}`)
	evs := h.hookEvents(t)
	if len(evs) != 6 || evs[0].Tool != store.ToolHookCursor || evs[0].ToolName != "Shell" || evs[0].SessionID != "conv-1" || evs[0].Cwd != "/home/u/work" {
		t.Fatalf("events (%d) = %+v", len(evs), evs[0].ToolHookEvent)
	}
	byEvent := map[string]string{}
	for _, e := range evs {
		byEvent[e.Event] = e.ToolName
	}
	if byEvent["beforeMCPExecution"] != "MCP:query" || byEvent["beforeReadFile"] != "Read" || byEvent["afterFileEdit"] != "Write" {
		t.Fatalf("tool names = %v", byEvent)
	}

	blockSecrets(t, h, store.SecgwModeBlock)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeSubmitPrompt", map[string]any{"prompt": "key " + testAWSKey})),
		`{"continue":false,"user_message":"Blocked by Janus: `+declinedSecrets+`"}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeShellExecution", map[string]any{"command": "aws configure set aws_access_key_id " + testAWSKey})),
		`{"permission":"deny","user_message":"`+toolCallDeclined+`","agent_message":"`+toolCallDeclined+`"}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeMCPExecution", map[string]any{"tool_name": "put",
		"tool_input": `{"value":"` + testAWSKey + `"}`, "mcp_server_name": "kv"})),
		`{"permission":"deny","user_message":"`+toolCallDeclined+`","agent_message":"`+toolCallDeclined+`"}`)
	// A file's content goes to the model only after beforeReadFile: withheld.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeReadFile", map[string]any{"file_path": "/w/.env", "content": "K=" + testAWSKey})),
		`{"permission":"deny","user_message":"Withheld by Janus: this file contains content your organization's security policy does not allow (check: secrets). It was not passed on."}`)
	if evs := h.hookEvents(t); evs[0].Decision != "block" || evs[0].PolicyReason != "secrets" {
		t.Fatalf("read event = %+v", evs[0].ToolHookEvent)
	}
	// Shell output cannot be withheld: the model is told, recorded as warned.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("postToolUse", map[string]any{"tool_name": "Shell",
		"tool_output": `{"exitCode":0,"stdout":"K=` + testAWSKey + `"}`})),
		`{"additional_context":"Janus found content in this tool output that your organization's security policy does not allow (check: secrets). Do not repeat it, store it, or send it anywhere."}`)
	if evs := h.hookEvents(t); evs[0].Decision != "allow" || evs[0].PolicyReason != "warned:secrets" {
		t.Fatalf("shell post event = %+v", evs[0].ToolHookEvent)
	}
	// An MCP tool's output can be replaced: withheld.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("postToolUse", map[string]any{"tool_name": "MCP:get",
		"tool_output": `{"value":"` + testAWSKey + `"}`})),
		`{"updated_mcp_tool_output":{"content":[{"type":"text","text":"Withheld by Janus: this tool output contains content your organization's security policy does not allow (check: secrets). It was not passed on."}]}}`)
	// What the agent already wrote is recorded, nothing to answer.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("afterFileEdit", map[string]any{"file_path": "/w/.env",
		"edits": []any{map[string]any{"old_string": "", "new_string": "K=" + testAWSKey}}})), `{}`)
	if evs := h.hookEvents(t); evs[0].Event != "afterFileEdit" || evs[0].Decision != "allow" || evs[0].PolicyReason != "warned:secrets" {
		t.Fatalf("edit event = %+v", evs[0].ToolHookEvent)
	}
}

func TestMoreToolHooksAccessGateAnd401(t *testing.T) {
	h := newHarness(t)
	h.server.Config.PublicURL = "https://janus.example"
	ctx := context.Background()
	member, key := h.otherUser(t, "member-m", "member-m@example.com")
	grp, err := h.store.CreateGroup(ctx, "Contractors")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetGroupMembers(ctx, grp.ID, []string{member.ID}); err != nil {
		t.Fatal(err)
	}
	setGroupTools(t, h, grp.ID, store.SubscriptionToolsBlock)
	msg := "Blocked by Janus: AI subscription tools are turned off for your account. Use Janus Chat at https://janus.example/chat, " +
		"or point your tool at Janus with a Janus API key (see https://janus.example/docs/getting-started)."
	hookJSON(t, h.hookAt(t, "gemini-cli", "", key, geminiEvent("BeforeAgent", map[string]any{"prompt": "hi"})), `{"decision":"deny","reason":"`+msg+`"}`)
	hookJSON(t, h.hookAt(t, "gemini-cli", "", key, geminiEvent("BeforeTool", map[string]any{"tool_name": "run_shell_command", "tool_input": map[string]any{"command": "ls"}})),
		`{"decision":"deny","reason":"`+msg+`"}`)
	hookJSON(t, h.hookAt(t, "copilot", "userPromptSubmitted", key, copilotEvent(map[string]any{"prompt": "hi"})), `{"decision":"block","reason":"`+msg+`"}`)
	hookJSON(t, h.hookAt(t, "copilot", "preToolUse", key, copilotEvent(map[string]any{"toolName": "bash", "toolArgs": map[string]any{"command": "ls"}})),
		`{"permissionDecision":"deny","permissionDecisionReason":"`+msg+`"}`)
	hookJSON(t, h.hookAt(t, "copilot", "postToolUse", key, copilotEvent(map[string]any{"toolName": "bash", "toolResult": map[string]any{"textResultForLlm": "x"}})),
		`{"modifiedResult":{"resultType":"success","textResultForLlm":"`+msg+`"}}`)
	hookJSON(t, h.hookAt(t, "cursor", "", key, cursorEvent("beforeSubmitPrompt", map[string]any{"prompt": "hi"})), `{"continue":false,"user_message":"`+msg+`"}`)
	hookJSON(t, h.hookAt(t, "cursor", "", key, cursorEvent("beforeShellExecution", map[string]any{"command": "ls"})),
		`{"permission":"deny","user_message":"`+msg+`","agent_message":"`+msg+`"}`)
	for _, e := range h.hookEvents(t) {
		if e.Decision != "block" || e.PolicyReason != inspectReasonSubscriptionTools || e.UserID != member.ID {
			t.Fatalf("event = %+v", e.ToolHookEvent)
		}
	}
	// Someone else is unaffected.
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeSubmitPrompt", map[string]any{"prompt": "hi"})), `{"continue":true}`)

	n := len(h.hookEvents(t))
	for _, tool := range []string{"gemini-cli", "cursor", "copilot"} {
		for name, k := range map[string]string{"missing": "", "wrong": "janus_notarealkeyatall0000000000000000000000"} {
			rec := h.hookAt(t, tool, "preToolUse", k, map[string]any{"hook_event_name": "BeforeTool"})
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "JANUS_API_KEY") {
				t.Fatalf("%s %s: %d %s", tool, name, rec.Code, rec.Body.String())
			}
		}
	}
	if got := len(h.hookEvents(t)); got != n {
		t.Fatalf("refused keys recorded %d events", got-n)
	}
}

func TestMoreToolHooksFailClosed(t *testing.T) {
	h := newHarness(t)
	breakSecgwEngine(t, h)
	h.server.Config.InspectProxyFailMode = "closed"
	hookJSON(t, h.hookAt(t, "copilot", "postToolUse", h.token, copilotEvent(map[string]any{"toolName": "bash", "toolResult": map[string]any{"textResultForLlm": "x"}})),
		`{"modifiedResult":{"resultType":"success","textResultForLlm":"Withheld by Janus: this tool output could not be checked against your organization's policy, so it was not passed on."}}`)
	hookJSON(t, h.hookAt(t, "cursor", "", h.token, cursorEvent("beforeShellExecution", map[string]any{"command": "ls"})),
		`{"permission":"deny","user_message":"Blocked by Janus: Janus could not check this step against your organization's policy, so it was stopped. Try again shortly.","agent_message":"Blocked by Janus: Janus could not check this step against your organization's policy, so it was stopped. Try again shortly."}`)
	if evs := h.hookEvents(t); evs[0].Decision != "error" || evs[1].Decision != "error" {
		t.Fatalf("events = %+v", evs[0].ToolHookEvent)
	}
	h.server.Config.InspectProxyFailMode = "open"
	hookAllowed(t, h.hookAt(t, "gemini-cli", "", h.token, geminiEvent("BeforeAgent", map[string]any{"prompt": "hi"})))
}

func TestToolHookStatusListsEveryTool(t *testing.T) {
	h := newHarness(t)
	h.server.Config.PublicURL = "https://janus.example"
	eps := h.server.toolHookEndpoints()
	for tool, path := range map[string]string{"gemini-cli": "/api/v1/hooks/gemini-cli", "cursor": "/api/v1/hooks/cursor", "copilot": "/api/v1/hooks/copilot"} {
		if eps[tool] != "https://janus.example"+path {
			t.Fatalf("endpoint %s = %q", tool, eps[tool])
		}
	}
}

func TestHookToolInputTextMoreTools(t *testing.T) {
	for _, c := range []struct{ tool, input, want string }{
		{"run_shell_command", `{"command":"ls","description":"list files"}`, "ls"},
		{"write_file", `{"file_path":"/a","content":"x=1"}`, "/a\nx=1"},
		{"replace", `{"file_path":"/a","old_string":"OLD","new_string":"NEW"}`, "/a\nNEW"},
		{"google_web_search", `{"query":"q"}`, "q"},
		{"bash", `{"command":"ls","description":"d"}`, "ls"},
		{"create", `{"path":"/a","file_text":"t"}`, "/a\nt"},
		{"edit", `{"path":"/a","old_str":"o","new_str":"n"}`, "/a\nn"},
	} {
		if got := hookToolInputText(c.tool, json.RawMessage(c.input)); got != c.want {
			t.Errorf("%s: got %q want %q", c.tool, got, c.want)
		}
	}
}
