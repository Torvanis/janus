package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/store"
)

// Built-in tool checks: coding tools call Janus from their own hooks
// before a prompt reaches the model, before a tool runs and after it ran.
// Janus answers with the tool's own decision JSON. The same rules as the
// inspecting proxy apply: the person's group may turn subscription tools
// off, Child Safety always does, and the Security Gateway checks run on the
// prompt, the tool call's input and its output. Janus never rewrites
// anything; a check that would redact blocks.
//
// Wire shapes were captured with the real CLIs (Claude Code 2.1.327, Codex
// 0.170.0, Gemini CLI 0.70.0, Copilot CLI 1.0.114); see the plan's
// captures/hooks-<tool>.md. Cursor needs a Cursor account to run, so its
// shapes come from cursor.com/docs/hooks and the cursor-agent
// 2026.11.19 bundle; they are UNVERIFIED by a live capture.
// Claude Code sends the hook input as an HTTP POST (type "http" hooks); the
// other tools run command hooks, and the generated command pipes the input
// to this endpoint with curl. Copilot's camelCase inputs carry no event
// name, so the generated commands also name it in ?event=. These checks
// run on the person's computer: they back up the proxy, they do not
// replace it.

// Hook events Janus judges (Claude Code and Codex names).
const (
	hookUserPromptSubmit = "UserPromptSubmit"
	hookPreToolUse       = "PreToolUse"
	hookPostToolUse      = "PostToolUse"
)

// hookPhase is where a tool's hook event sits in a turn.
type hookPhase int

const (
	phaseNone hookPhase = iota
	// phasePrompt: the person's prompt, before it reaches the model.
	phasePrompt
	// phasePre: a tool call's input, before the tool runs.
	phasePre
	// phasePost: a tool's output (or a file's content), before the model
	// reads it.
	phasePost
	// phaseWritten: what the agent already wrote (Cursor afterFileEdit).
	// Nothing can be stopped any more; a finding is recorded.
	phaseWritten
)

// hookEventPhases maps each tool's own event names to the phase Janus
// judges. Other events are answered with no objection and not recorded.
var hookEventPhases = map[string]map[string]hookPhase{
	store.ToolHookClaudeCode: {hookUserPromptSubmit: phasePrompt, hookPreToolUse: phasePre, hookPostToolUse: phasePost},
	store.ToolHookCodex:      {hookUserPromptSubmit: phasePrompt, hookPreToolUse: phasePre, hookPostToolUse: phasePost},
	store.ToolHookGeminiCLI:  {"BeforeAgent": phasePrompt, "BeforeTool": phasePre, "AfterTool": phasePost},
	store.ToolHookCursor: {
		"beforeSubmitPrompt": phasePrompt, "beforeShellExecution": phasePre, "beforeMCPExecution": phasePre,
		"beforeReadFile": phasePost, "postToolUse": phasePost, "afterFileEdit": phaseWritten,
	},
	store.ToolHookCopilot: {"userPromptSubmitted": phasePrompt, "preToolUse": phasePre, "postToolUse": phasePost},
}

// toolHookBodyCap is the most of a hook body read (the /v1 in-memory body
// limit). A larger one is judged incomplete: blocked when a policy applies.
const toolHookBodyCap = 32 << 20

// toolHookCheckTimeout bounds one check, model-backed guards included. It
// stays under the 30 s hook timeout the generated settings use, so Janus
// answers (with its fail mode) before the tool gives up on it.
const toolHookCheckTimeout = 25 * time.Second

// Reasons recorded on tool_hook_event.policy_reason besides the check
// kinds and the access reasons the proxy uses.
const (
	hookReasonUnavailable = "policy_check_unavailable"
	// hookReasonWarnedPrefix marks a finding the tool could not withhold:
	// Claude Code and Cursor tool output the model still saw (it was told),
	// and what Cursor's agent already wrote to a file.
	hookReasonWarnedPrefix = "warned:"
)

// hookPayload is the part of a hook's JSON input Janus reads: the union of
// the tools' field names (snake_case for Claude Code, Codex, Gemini CLI and
// Cursor; camelCase for Copilot).
type hookPayload struct {
	SessionID      string          `json:"session_id"`
	SessionIDCamel string          `json:"sessionId"`
	ConversationID string          `json:"conversation_id"`
	Cwd            string          `json:"cwd"`
	WorkspaceRoots []string        `json:"workspace_roots"`
	HookEventName  string          `json:"hook_event_name"`
	Prompt         string          `json:"prompt"`
	ToolName       string          `json:"tool_name"`
	ToolNameCamel  string          `json:"toolName"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolArgs       json.RawMessage `json:"toolArgs"`
	ToolResponse   json.RawMessage `json:"tool_response"`
	ToolResult     json.RawMessage `json:"toolResult"`
	ToolOutput     json.RawMessage `json:"tool_output"`
	Command        string          `json:"command"`
	FilePath       string          `json:"file_path"`
	Content        string          `json:"content"`
	Edits          []struct {
		NewString string `json:"new_string"`
	} `json:"edits"`
}

// hookCall is one hook call in Janus's terms.
type hookCall struct {
	// event is the tool's own event name (recorded as is).
	event     string
	phase     hookPhase
	sessionID string
	cwd       string
	toolName  string
	// text is what the checks read.
	text string
	// mcp marks a Cursor MCP tool, whose output a hook can replace.
	mcp bool
	// skip: nothing to judge (Cursor's postToolUse for a file read, which
	// beforeReadFile already judged).
	skip bool
}

// normalizeHook turns a tool's hook input into a hookCall.
func normalizeHook(tool, event string, phase hookPhase, p hookPayload) hookCall {
	c := hookCall{event: event, phase: phase, sessionID: firstNonEmpty(p.SessionID, p.SessionIDCamel, p.ConversationID), cwd: p.Cwd}
	if c.cwd == "" && len(p.WorkspaceRoots) > 0 {
		c.cwd = p.WorkspaceRoots[0]
	}
	c.toolName = firstNonEmpty(p.ToolName, p.ToolNameCamel)
	input := p.ToolInput
	if len(input) == 0 {
		input = p.ToolArgs
	}
	switch tool {
	case store.ToolHookCursor:
		switch event {
		case "beforeShellExecution":
			c.toolName, c.text = "Shell", p.Command
			return c
		case "beforeMCPExecution":
			// tool_input is the parameters as a JSON string.
			c.toolName, c.mcp, c.text = "MCP:"+p.ToolName, true, jsonText(unwrapJSONString(p.ToolInput))
			return c
		case "beforeReadFile":
			c.toolName, c.text = "Read", p.Content
			return c
		case "afterFileEdit":
			parts := []string{p.FilePath}
			for _, e := range p.Edits {
				parts = append(parts, e.NewString)
			}
			c.toolName, c.text = "Write", joinNonEmpty(parts...)
			return c
		case "postToolUse":
			c.mcp = strings.HasPrefix(c.toolName, "MCP:")
			c.skip = c.toolName == "Read"
			c.text = jsonText(unwrapJSONString(p.ToolOutput))
			return c
		}
	case store.ToolHookCopilot:
		if phase == phasePost {
			var r struct {
				Text string `json:"textResultForLlm"`
			}
			if json.Unmarshal(p.ToolResult, &r) == nil && r.Text != "" {
				c.text = r.Text
			} else {
				c.text = jsonText(p.ToolResult)
			}
		}
	case store.ToolHookGeminiCLI:
		if phase == phasePost {
			// llmContent is what the model reads; returnDisplay repeats it
			// for the screen.
			var r struct {
				LLMContent json.RawMessage `json:"llmContent"`
				Error      json.RawMessage `json:"error"`
			}
			if json.Unmarshal(p.ToolResponse, &r) == nil && len(r.LLMContent) > 0 {
				c.text = joinNonEmpty(jsonText(r.LLMContent), jsonText(r.Error))
			} else {
				c.text = jsonText(p.ToolResponse)
			}
		}
	}
	switch phase {
	case phasePrompt:
		c.text = p.Prompt
	case phasePre:
		c.text = hookToolInputText(c.toolName, input)
	case phasePost:
		if c.text == "" && tool != store.ToolHookCopilot && tool != store.ToolHookGeminiCLI {
			c.text = jsonText(p.ToolResponse)
		}
	}
	return c
}

// hookWithholds reports whether a finding in a tool's output can be kept
// from the model. Claude Code cannot without a rewrite (Janus does not
// rewrite), Cursor only for MCP tools and file reads; a file Cursor's
// agent already wrote stays written.
func hookWithholds(tool string, c hookCall) bool {
	switch {
	case c.phase == phaseWritten, tool == store.ToolHookClaudeCode:
		return false
	case tool == store.ToolHookCursor:
		return c.event == "beforeReadFile" || c.mcp
	}
	return true
}

// hookVerdict is what Janus decided for one hook call.
type hookVerdict struct {
	block bool
	// warn is a finding in output the tool cannot withhold: the tool is
	// told (where it can be), the output stays.
	warn bool
	// message is the reason the tool shows (after "Blocked by Janus: "
	// where the tool shows a block).
	message string
	// kind names the check for tool-output wording ("secrets").
	kind string
	// access marks a refusal of the tool itself (group or Child Safety),
	// not a finding.
	access bool
}

func (s *Server) handleClaudeCodeHook(w http.ResponseWriter, r *http.Request) {
	s.handleToolHook(w, r, store.ToolHookClaudeCode)
}

func (s *Server) handleCodexHook(w http.ResponseWriter, r *http.Request) {
	s.handleToolHook(w, r, store.ToolHookCodex)
}

func (s *Server) handleGeminiCLIHook(w http.ResponseWriter, r *http.Request) {
	s.handleToolHook(w, r, store.ToolHookGeminiCLI)
}

func (s *Server) handleCursorHook(w http.ResponseWriter, r *http.Request) {
	s.handleToolHook(w, r, store.ToolHookCursor)
}

func (s *Server) handleCopilotHook(w http.ResponseWriter, r *http.Request) {
	s.handleToolHook(w, r, store.ToolHookCopilot)
}

// hookUnauthorized is the 401 a tool gets for a missing or refused key.
// Claude Code treats any non-2xx as a failed hook (blocking only with
// onFailure "block"); the generated curl commands turn a failed call into
// a block (or let it through when fail-open was chosen).
func hookUnauthorized(w http.ResponseWriter, r *http.Request, message string) {
	err := newError(http.StatusUnauthorized, CodeAuthentication, "authentication_error", message)
	WriteError(w, r, err)
}

func (s *Server) handleToolHook(w http.ResponseWriter, r *http.Request, tool string) {
	start := time.Now()
	ctx := r.Context()
	presented, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	presented = strings.TrimSpace(presented)
	if !ok || presented == "" {
		hookUnauthorized(w, r, "Janus needs your Janus API key: set JANUS_API_KEY where your tool runs.")
		return
	}
	principal, err := s.AuthenticateProxyCredential(ctx, presented)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status() == http.StatusUnauthorized {
			hookUnauthorized(w, r, "Janus did not accept the key in JANUS_API_KEY. Create a new key in Janus and set it again.")
			return
		}
		WriteError(w, r, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, toolHookBodyCap+1))
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("the hook input could not be read"))
		return
	}
	incomplete := len(raw) > toolHookBodyCap
	var p hookPayload
	if !incomplete {
		if err := json.Unmarshal(raw, &p); err != nil {
			WriteError(w, r, ErrInvalidRequest("the hook input is not JSON"))
			return
		}
	} else {
		// Too large to judge; the event name still decides the answer.
		p.HookEventName = sniffHookEvent(tool, raw)
	}
	event := p.HookEventName
	if event == "" {
		// Copilot's inputs carry no event name; the generated hook names it.
		event = r.URL.Query().Get("event")
	}
	phase := hookEventPhases[tool][event]
	if phase == phaseNone {
		// Other events carry nothing Janus judges: nothing to say.
		hookAllow(w)
		return
	}
	call := normalizeHook(tool, event, phase, p)
	if call.skip {
		writeHookAllow(w, tool, call)
		return
	}
	ev := &store.ToolHookEvent{
		ID: store.NewID(), UserID: principal.UserID, TokenID: principal.TokenID, ServiceTokenID: principal.ServiceTokenID,
		Tool: tool, Event: event, SessionID: hookTruncate(call.sessionID, 200), Cwd: call.cwd,
		ToolName: hookTruncate(call.toolName, 200), UserAgent: hookTruncate(r.UserAgent(), 300),
	}
	verdict := s.judgeToolHook(ctx, tool, ev, principal, call, incomplete)
	ev.LatencyMs = time.Since(start).Milliseconds()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inspectViolationRecordTimeout)
	if err := s.Store.InsertToolHookEvent(wctx, ev); err != nil {
		s.Logger.Error("tool hook: record event", "error", err.Error(), "event_id", ev.ID)
	}
	cancel()
	if !verdict.block && !verdict.warn {
		writeHookAllow(w, tool, call)
		return
	}
	WriteJSON(w, http.StatusOK, hookResponse(tool, call, verdict))
}

// judgeToolHook decides one hook call and fills the event's decision.
// Access first (a person whose group turned subscription tools off, or a
// child, may not use the tool at all), then the content checks. A check
// that cannot be made follows JANUS_INSPECT_PROXY_FAIL_MODE.
func (s *Server) judgeToolHook(ctx context.Context, tool string, ev *store.ToolHookEvent, principal inspectproxy.Principal, call hookCall, incomplete bool) hookVerdict {
	ev.Decision = store.InspectDecisionAllow
	access, err := inspectPolicy{s}.Access(ctx, inspectproxy.AccessRequest{EventID: ev.ID, Principal: principal})
	if err != nil {
		return s.hookCheckFailed(ctx, ev, err)
	}
	if access.Block {
		ev.Decision, ev.PolicyReason = store.InspectDecisionBlock, access.Reason
		return hookVerdict{block: true, message: access.Message, access: true}
	}
	body, err := hookCheckBody(call)
	if err != nil {
		return s.hookCheckFailed(ctx, ev, err)
	}
	cctx, cancel := context.WithTimeout(ctx, toolHookCheckTimeout)
	defer cancel()
	res, err := s.outsideContentCheck(cctx, outsideCheck{EventID: ev.ID, Principal: principal, Body: body, Incomplete: incomplete})
	if err != nil {
		return s.hookCheckFailed(ctx, ev, err)
	}
	s.recordOutsideViolations(ctx, store.SecgwSourceToolHook, ev.ID, principal, tool, res.Policy, res.Violations)
	d := res.Decision
	if !d.Block {
		ev.PolicyReason = d.Reason
		return hookVerdict{}
	}
	if (call.phase == phasePost || call.phase == phaseWritten) && !hookWithholds(tool, call) {
		// The output already reached the tool and stays in front of the
		// model (or the file is written); Janus says so rather than claim
		// a block.
		ev.PolicyReason = hookReasonWarnedPrefix + d.Reason
		return hookVerdict{warn: true, message: d.Message, kind: d.Reason}
	}
	ev.Decision, ev.PolicyReason = store.InspectDecisionBlock, d.Reason
	return hookVerdict{block: true, message: d.Message, kind: d.Reason}
}

// hookCheckFailed records a check that could not be made and applies the
// fail mode: closed blocks, open lets the step through.
func (s *Server) hookCheckFailed(ctx context.Context, ev *store.ToolHookEvent, err error) hookVerdict {
	s.Logger.WarnContext(ctx, "tool hook: policy check failed", "error", err.Error(), "event_id", ev.ID, "tool", ev.Tool)
	ev.Decision, ev.PolicyReason = store.InspectDecisionError, hookReasonUnavailable
	if s.Config != nil && s.Config.InspectProxyFailMode == "open" {
		return hookVerdict{}
	}
	return hookVerdict{block: true, message: "Janus could not check this step against your organization's policy, so it was stopped. Try again shortly.", kind: hookReasonUnavailable}
}

// hookAllow answers "no objection": 200 with an empty body. Claude Code
// reads that as success with no decision; the curl commands print nothing,
// which Codex, Gemini CLI and Copilot read the same way.
func hookAllow(w http.ResponseWriter) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

// writeHookAllow answers "no objection" in the tool's terms. Cursor
// blocks a permission step whose hook prints no valid answer, so it gets
// an explicit allow; the other tools get an empty body.
func writeHookAllow(w http.ResponseWriter, tool string, c hookCall) {
	if tool != store.ToolHookCursor {
		hookAllow(w)
		return
	}
	switch c.event {
	case "beforeSubmitPrompt":
		WriteJSON(w, http.StatusOK, map[string]any{"continue": true})
	case "beforeShellExecution", "beforeMCPExecution", "beforeReadFile":
		WriteJSON(w, http.StatusOK, map[string]any{"permission": "allow"})
	default:
		WriteJSON(w, http.StatusOK, map[string]any{})
	}
}

// hookResponse is the tool's own decision JSON for a block (or a warning
// about output the tool cannot withhold). The shapes are each tool's
// documented ones, confirmed against the real CLIs except Cursor (docs and
// the cursor-agent bundle only):
//   - Claude Code / Codex: UserPromptSubmit {"decision":"block","reason"}
//     (+ suppressOriginalPrompt for Claude Code; Codex rejects the field,
//     and a rejected answer lets the prompt through); PreToolUse
//     hookSpecificOutput.permissionDecision "deny" (Codex appends
//     ". Command: …", so its reason has no closing period); PostToolUse
//     {"decision":"block","reason"}: Codex replaces the output with the
//     reason, Claude Code adds it next to the output.
//   - Gemini CLI: {"decision":"deny","reason"} on all three. BeforeAgent
//     drops the prompt (no model call), BeforeTool sends the reason to the
//     model as the tool's error, AfterTool replaces the output with it.
//   - Copilot CLI: userPromptSubmitted {"decision":"block","reason"} (no
//     model call; the docs say config-file prompt hooks' output is dropped,
//     but 1.0.114 honours a block); preToolUse permissionDecision "deny"
//     (the model reads "Denied by preToolUse hook: <reason>"); postToolUse
//     modifiedResult replaces the output.
//   - Cursor: beforeSubmitPrompt {"continue":false,"user_message"};
//     beforeShellExecution / beforeMCPExecution / beforeReadFile
//     {"permission":"deny",…}; postToolUse can replace only an MCP tool's
//     output (updated_mcp_tool_output) and otherwise adds
//     additional_context; afterFileEdit takes no answer.
func hookResponse(tool string, c hookCall, v hookVerdict) map[string]any {
	prompt := "Blocked by Janus: " + v.message
	pre := "Blocked by Janus: " + strings.Replace(v.message, "This request", "This tool call", 1)
	post := postToolUseReason(tool, c, v)
	switch tool {
	case store.ToolHookGeminiCLI:
		switch c.phase {
		case phasePrompt:
			return map[string]any{"decision": "deny", "reason": prompt}
		case phasePre:
			return map[string]any{"decision": "deny", "reason": pre}
		}
		return map[string]any{"decision": "deny", "reason": post}
	case store.ToolHookCopilot:
		switch c.phase {
		case phasePrompt:
			return map[string]any{"decision": "block", "reason": prompt}
		case phasePre:
			return map[string]any{"permissionDecision": "deny", "permissionDecisionReason": pre}
		}
		return map[string]any{"modifiedResult": map[string]any{"resultType": "success", "textResultForLlm": post}}
	case store.ToolHookCursor:
		switch {
		case c.phase == phasePrompt:
			return map[string]any{"continue": false, "user_message": prompt}
		case c.phase == phasePre:
			return map[string]any{"permission": "deny", "user_message": pre, "agent_message": pre}
		case c.event == "beforeReadFile":
			return map[string]any{"permission": "deny", "user_message": post}
		case c.phase == phaseWritten:
			return map[string]any{}
		case v.block && c.mcp:
			return map[string]any{"updated_mcp_tool_output": map[string]any{"content": []any{map[string]any{"type": "text", "text": post}}}}
		}
		return map[string]any{"additional_context": post}
	}
	switch c.phase {
	case phasePrompt:
		out := map[string]any{"decision": "block", "reason": prompt}
		if tool == store.ToolHookClaudeCode {
			out["hookSpecificOutput"] = map[string]any{"hookEventName": hookUserPromptSubmit, "suppressOriginalPrompt": true}
		}
		return out
	case phasePre:
		if tool == store.ToolHookCodex {
			pre = strings.TrimRight(pre, ".")
		}
		return map[string]any{"hookSpecificOutput": map[string]any{
			"hookEventName": hookPreToolUse, "permissionDecision": "deny", "permissionDecisionReason": pre}}
	}
	return map[string]any{"decision": "block", "reason": post}
}

// postToolUseReason is what the model reads in place of (tools that
// withhold) or next to (tools that cannot) a tool's output a check flagged.
func postToolUseReason(tool string, c hookCall, v hookVerdict) string {
	check := ""
	if v.kind != "" && v.kind != hookReasonUnavailable {
		check = " (check: " + v.kind + ")"
	}
	withholds := hookWithholds(tool, c)
	what := "this tool output"
	if c.event == "beforeReadFile" {
		what = "this file"
	}
	switch {
	case v.kind == hookReasonUnavailable && withholds:
		return "Withheld by Janus: " + what + " could not be checked against your organization's policy, so it was not passed on."
	case v.kind == hookReasonUnavailable:
		return "Janus could not check this tool output against your organization's policy. Do not repeat it, store it, or send it anywhere."
	case v.access:
		return "Blocked by Janus: " + v.message
	case withholds:
		return "Withheld by Janus: " + what + " contains content your organization's security policy does not allow" + check + ". It was not passed on."
	}
	return "Janus found content in this tool output that your organization's security policy does not allow" + check +
		". Do not repeat it, store it, or send it anywhere."
}

// hookCheckBody is the hook's content as a chat body the Security Gateway
// reads: the prompt, a tool call's input and what an agent wrote as the
// person's message (direction ingress), a tool's output as a tool message
// (direction tool_output).
func hookCheckBody(c hookCall) ([]byte, error) {
	role := "user"
	if c.phase == phasePost {
		role = "tool"
	}
	return json.Marshal(map[string]any{"messages": []any{map[string]any{"role": role, "content": c.text}}})
}

// hookToolInputText renders a tool call's input as the text it will act
// on: the command a shell runs, the text a file write puts on disk, the
// address a fetch opens. Anything else (MCP tools, other tools) is every
// string in its arguments. Tool names are Claude Code's and Codex's,
// Gemini CLI's (run_shell_command, write_file, replace, web_fetch,
// google_web_search) and Copilot CLI's (bash, powershell, create, edit).
func hookToolInputText(toolName string, raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return jsonText(raw)
	}
	str := func(k string) string { v, _ := m[k].(string); return v }
	has := func(k string) bool { _, ok := m[k].(string); return ok }
	switch toolName {
	case "Bash", "PowerShell", "Monitor", "run_shell_command", "bash", "powershell", "Shell":
		if has("command") {
			return str("command")
		}
	case "Write", "write_file":
		return joinNonEmpty(str("file_path"), str("content"))
	case "Edit", "replace":
		// The text being written, not the text being replaced: a file that
		// already holds a finding must stay editable.
		return joinNonEmpty(str("file_path"), str("new_string"))
	case "create":
		if has("file_text") {
			return joinNonEmpty(str("path"), str("file_text"))
		}
	case "edit":
		if has("new_str") {
			return joinNonEmpty(str("path"), str("new_str"))
		}
	case "MultiEdit":
		parts := []string{str("file_path")}
		if edits, ok := m["edits"].([]any); ok {
			for _, e := range edits {
				if em, ok := e.(map[string]any); ok {
					s, _ := em["new_string"].(string)
					parts = append(parts, s)
				}
			}
		}
		return joinNonEmpty(parts...)
	case "NotebookEdit":
		return joinNonEmpty(str("notebook_path"), str("new_source"))
	case "WebFetch":
		return joinNonEmpty(str("url"), str("prompt"))
	case "WebSearch", "google_web_search":
		return str("query")
	case "web_fetch":
		return str("prompt")
	case "apply_patch":
		return patchAddedText(str("command"))
	}
	return jsonText(raw)
}

func joinNonEmpty(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n")
}

// unwrapJSONString turns a JSON string that itself holds JSON (Cursor's
// tool_input and tool_output) into that JSON; anything else stays as is.
func unwrapJSONString(raw json.RawMessage) json.RawMessage {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return raw
	}
	t := strings.TrimSpace(s)
	if strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		if json.Valid([]byte(t)) {
			return json.RawMessage(t)
		}
	}
	return raw
}

// patchAddedText keeps what a Codex apply_patch adds: the file headers and
// the "+" lines, not the context or the removed lines.
func patchAddedText(patch string) string {
	var out []string
	for _, line := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "*** Add File:"), strings.HasPrefix(line, "*** Update File:"), strings.HasPrefix(line, "*** Move to:"):
			out = append(out, strings.TrimSpace(line[strings.Index(line, ":")+1:]))
		case strings.HasPrefix(line, "+"):
			out = append(out, line[1:])
		}
	}
	if len(out) == 0 {
		return patch
	}
	return strings.Join(out, "\n")
}

// jsonText is every string in a JSON value, one per line, object keys in
// order (a plain string stays itself).
func jsonText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return string(raw)
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			if t != "" {
				out = append(out, t)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(t[k])
			}
		case float64:
			// Numbers carry no finding worth a check; skip.
		}
	}
	walk(v)
	return strings.Join(out, "\n")
}

// sniffHookEvent finds the tool's event name in a body too large to decode.
func sniffHookEvent(tool string, raw []byte) string {
	head := string(raw[:min(len(raw), 4096)])
	events := make([]string, 0, len(hookEventPhases[tool]))
	for ev := range hookEventPhases[tool] {
		events = append(events, ev)
	}
	sort.Strings(events)
	for _, ev := range events {
		if strings.Contains(head, `"hook_event_name":"`+ev+`"`) || strings.Contains(head, `"hook_event_name": "`+ev+`"`) {
			return ev
		}
	}
	return ""
}

func hookTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// --- Admin and person views -------------------------------------------------

// toolHookPaths are the endpoints each tool calls, under JANUS_PUBLIC_URL.
var toolHookPaths = map[string]string{
	store.ToolHookClaudeCode: "/api/v1/hooks/claude-code",
	store.ToolHookCodex:      "/api/v1/hooks/codex",
	store.ToolHookGeminiCLI:  "/api/v1/hooks/gemini-cli",
	store.ToolHookCursor:     "/api/v1/hooks/cursor",
	store.ToolHookCopilot:    "/api/v1/hooks/copilot",
}

func (s *Server) toolHookEndpoints() map[string]string {
	base := ""
	if s.Config != nil {
		base = strings.TrimRight(s.Config.PublicURL, "/")
	}
	out := map[string]string{}
	for tool, path := range toolHookPaths {
		out[tool] = base + path
	}
	return out
}

// handleToolHooksStatus reports where tools send their checks and each
// tool's last 30 days.
func (s *Server) handleToolHooksStatus(w http.ResponseWriter, r *http.Request) {
	since, err := inspectSince(r)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()).WithParam("since"))
		return
	}
	tools, err := s.Store.SummarizeToolHooks(r.Context(), since)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	failMode := "closed"
	publicURL := ""
	if s.Config != nil {
		failMode, publicURL = s.Config.InspectProxyFailMode, s.Config.PublicURL
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"endpoints":  s.toolHookEndpoints(),
		"public_url": publicURL,
		"fail_mode":  failMode,
		"since":      since.UTC(),
		"tools":      tools,
	})
}

// handleToolHookEvents lists built-in checks, newest first, filtered by
// person (a user id, or service:<id>), tool, event and decision.
func (s *Server) handleToolHookEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, err := inspectSince(r)
	if err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()).WithParam("since"))
		return
	}
	f := store.ToolHookFilter{Since: since, Tool: q.Get("tool"), Event: q.Get("event")}
	if person := q.Get("person"); person != "" {
		if id, ok := strings.CutPrefix(person, "service:"); ok {
			f.ServiceTokenID = id
		} else {
			f.UserID = person
		}
	}
	switch d := q.Get("decision"); d {
	case "", store.InspectDecisionAllow, store.InspectDecisionBlock, store.InspectDecisionError:
		f.Decision = d
	default:
		WriteError(w, r, ErrInvalidRequest("decision must be allow, block or error").WithParam("decision"))
		return
	}
	for name, dest := range map[string]*int{"limit": &f.Limit, "offset": &f.Offset} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				WriteError(w, r, ErrInvalidRequest(name+" must be a whole number").WithParam(name))
				return
			}
			*dest = n
		}
	}
	events, total, err := s.Store.FilterToolHookEvents(r.Context(), f)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"events": events, "total": total, "limit": f.Limit, "offset": f.Offset})
}

// toolHooksInUse reports whether the organization uses built-in checks:
// a tool sent one in the last 30 days.
func (s *Server) toolHooksInUse(ctx context.Context) bool {
	used, err := s.Store.ToolHooksInUse(ctx, time.Now().UTC().Add(-inspectActivityWindow))
	if err != nil {
		s.Logger.WarnContext(ctx, "tool hooks in use", "error", err.Error())
		return false
	}
	return used
}

// handleMyToolChecks is the person's view of built-in checks: whether the
// organization uses them, where tools send them, and the person's own
// last checks (so they can see their key works). It never returns a key.
func (s *Server) handleMyToolChecks(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	recent, _, err := s.Store.FilterToolHookEvents(r.Context(), store.ToolHookFilter{UserID: user.ID, Limit: inspectRecentLimit})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	publicURL := ""
	if s.Config != nil {
		publicURL = s.Config.PublicURL
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"in_use":     s.toolHooksInUse(r.Context()),
		"public_url": publicURL,
		"endpoints":  s.toolHookEndpoints(),
		"recent":     recent,
	})
}

func (s *Server) mountToolHookAdminRoutes(ar chi.Router) {
	ar.Get("/admin/tool-hooks/status", s.handleToolHooksStatus)
	ar.Get("/admin/tool-hooks/events", s.handleToolHookEvents)
}
