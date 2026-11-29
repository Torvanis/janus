package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// toolHookEventMigration adds the record of built-in tool checks: the
// prompt and tool hooks that coding tools (Claude Code, Codex) send to
// Janus before a prompt reaches the model, before a tool runs and after
// it ran. One row per hook call. Like inspect_proxy_event it is kept out
// of usage_event: no model call is made and nothing is billed. No prompt
// or tool content is stored here; a finding is a secgw_violation row with
// source "tool_hook" that points at this row through request_id, under the
// policy's capture settings.
var toolHookEventMigration = migration{name: "0091_tool_hook_event", stmt: []string{
	`CREATE TABLE IF NOT EXISTS tool_hook_event (
		id TEXT PRIMARY KEY,
		created_at TEXT NOT NULL,
		user_id TEXT NOT NULL DEFAULT '',
		token_id TEXT NOT NULL DEFAULT '',
		service_token_id TEXT NOT NULL DEFAULT '',
		tool TEXT NOT NULL DEFAULT '',
		event TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		cwd TEXT NOT NULL DEFAULT '',
		tool_name TEXT NOT NULL DEFAULT '',
		decision TEXT NOT NULL DEFAULT '',
		policy_reason TEXT NOT NULL DEFAULT '',
		latency_ms BIGINT NOT NULL DEFAULT 0,
		client_user_agent TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_tool_hook_event_time ON tool_hook_event(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_tool_hook_event_user_time ON tool_hook_event(user_id, created_at)`,
}, down: []string{
	`DROP TABLE IF EXISTS tool_hook_event`,
}}

// SecgwSourceToolHook marks a violation a tool's built-in check (a prompt
// or tool hook sent to /api/v1/hooks/…) found.
const SecgwSourceToolHook = "tool_hook"

// Tools that send built-in checks (ToolHookEvent.Tool).
const (
	ToolHookClaudeCode = "claude-code"
	ToolHookCodex      = "codex"
	ToolHookGeminiCLI  = "gemini-cli"
	ToolHookCursor     = "cursor"
	ToolHookCopilot    = "copilot"
)

// toolHookCwdMax bounds the stored working directory.
const toolHookCwdMax = 512

// ToolHookEvent is one built-in check a coding tool asked Janus for.
type ToolHookEvent struct {
	ID             string    `json:"id"`
	CreatedAt      time.Time `json:"created_at"`
	UserID         string    `json:"user_id"`
	TokenID        string    `json:"token_id"`
	ServiceTokenID string    `json:"service_token_id,omitempty"`
	// Tool is the tool that sent the check (ToolHook*).
	Tool string `json:"tool"`
	// Event is the hook event: UserPromptSubmit, PreToolUse, PostToolUse.
	Event     string `json:"event"`
	SessionID string `json:"session_id"`
	// Cwd is the tool's working directory, cut to 512 bytes.
	Cwd string `json:"cwd"`
	// ToolName is the tool call checked (Bash, Write, an MCP tool…);
	// empty for a prompt.
	ToolName string `json:"tool_name"`
	// Decision is allow, block or error (InspectDecision*). PolicyReason
	// is the blocking check kind or the refusal reason, never matched text.
	Decision     string `json:"decision"`
	PolicyReason string `json:"policy_reason,omitempty"`
	LatencyMs    int64  `json:"latency_ms"`
	UserAgent    string `json:"client_user_agent"`
}

const toolHookColumns = `id, created_at, user_id, token_id, service_token_id, tool, event, session_id, cwd, tool_name,
	decision, policy_reason, latency_ms, client_user_agent`

// InsertToolHookEvent records one built-in check.
func (s *Store) InsertToolHookEvent(ctx context.Context, e *ToolHookEvent) error {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = nowUTC()
	}
	e.Cwd = truncateBytes(e.Cwd, toolHookCwdMax)
	args := storableArgs([]any{e.ID, FormatTime(e.CreatedAt), e.UserID, e.TokenID, e.ServiceTokenID, e.Tool, e.Event,
		e.SessionID, e.Cwd, e.ToolName, e.Decision, e.PolicyReason, e.LatencyMs, e.UserAgent})
	if err := s.exec(ctx, `INSERT INTO tool_hook_event (`+toolHookColumns+`) VALUES (`+placeholders(len(args))+`)`, args...); err != nil {
		return fmt.Errorf("insert tool hook event: %w", err)
	}
	return nil
}

// truncateBytes cuts s to at most n bytes without splitting a UTF-8 rune.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

// ToolHookFilter narrows a listing of built-in checks. Empty fields match
// everything.
type ToolHookFilter struct {
	Since          time.Time
	UserID         string
	ServiceTokenID string
	Tool           string
	Event          string
	Decision       string
	Limit          int
	Offset         int
}

// ToolHookEventRow is a built-in check with the person (or service token)
// it belongs to, for listings.
type ToolHookEventRow struct {
	ToolHookEvent
	UserName         string `json:"user_name"`
	UserEmail        string `json:"user_email"`
	ServiceTokenName string `json:"service_token_name,omitempty"`
}

func (f ToolHookFilter) where() (string, []any) {
	var conds []string
	var args []any
	add := func(cond string, v any) {
		conds = append(conds, cond)
		args = append(args, v)
	}
	if !f.Since.IsZero() {
		add("e.created_at >= ?", FormatTime(f.Since))
	}
	if f.UserID != "" {
		add("e.user_id = ?", f.UserID)
	}
	if f.ServiceTokenID != "" {
		add("e.service_token_id = ?", f.ServiceTokenID)
	}
	if f.Tool != "" {
		add("e.tool = ?", f.Tool)
	}
	if f.Event != "" {
		add("e.event = ?", f.Event)
	}
	if f.Decision != "" {
		add("e.decision = ?", f.Decision)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// FilterToolHookEvents returns one page of built-in checks, newest first,
// with the person or service token named, and the total the filter
// matches. Limit is 1–200 (default 50).
func (s *Store) FilterToolHookEvents(ctx context.Context, f ToolHookFilter) ([]*ToolHookEventRow, int, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	where, args := f.where()
	var total int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM tool_hook_event e`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count tool hook events: %w", err)
	}
	cols := strings.Split(toolHookColumns, ",")
	for i, c := range cols {
		cols[i] = "e." + strings.TrimSpace(c)
	}
	q := `SELECT ` + strings.Join(cols, ", ") + `, COALESCE(u.name,''), COALESCE(u.email,''), COALESCE(st.name,'')
		FROM tool_hook_event e
		LEFT JOIN app_user u ON u.id = e.user_id
		LEFT JOIN service_token st ON st.id = e.service_token_id` + where +
		` ORDER BY e.created_at DESC, e.id DESC LIMIT ? OFFSET ?`
	rows, err := s.query(ctx, q, append(args, f.Limit, f.Offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("list tool hook events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []*ToolHookEventRow{}
	for rows.Next() {
		var r ToolHookEventRow
		e := &r.ToolHookEvent
		var created string
		if err := rows.Scan(&e.ID, &created, &e.UserID, &e.TokenID, &e.ServiceTokenID, &e.Tool, &e.Event, &e.SessionID,
			&e.Cwd, &e.ToolName, &e.Decision, &e.PolicyReason, &e.LatencyMs, &e.UserAgent,
			&r.UserName, &r.UserEmail, &r.ServiceTokenName); err != nil {
			return nil, 0, fmt.Errorf("scan tool hook event: %w", err)
		}
		e.CreatedAt = ParseTime(created)
		out = append(out, &r)
	}
	return out, total, rows.Err()
}

// ToolHookToolTally is the activity of one tool's built-in checks.
type ToolHookToolTally struct {
	Tool     string    `json:"tool"`
	Calls    int64     `json:"calls"`
	Blocked  int64     `json:"blocked"`
	Errors   int64     `json:"errors"`
	People   int64     `json:"people"`
	LastSeen time.Time `json:"last_seen"`
}

// SummarizeToolHooks tallies built-in checks since the given time, per
// tool, busiest first.
func (s *Store) SummarizeToolHooks(ctx context.Context, since time.Time) ([]ToolHookToolTally, error) {
	rows, err := s.query(ctx, `SELECT tool, COUNT(*),
		COALESCE(SUM(CASE WHEN decision = 'block' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN decision = 'error' THEN 1 ELSE 0 END), 0),
		COUNT(DISTINCT CASE WHEN user_id <> '' THEN user_id END),
		COALESCE(MAX(created_at), '')
		FROM tool_hook_event WHERE created_at >= ? GROUP BY tool ORDER BY COUNT(*) DESC, tool`, FormatTime(since))
	if err != nil {
		return nil, fmt.Errorf("summarize tool hooks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []ToolHookToolTally{}
	for rows.Next() {
		var t ToolHookToolTally
		var last string
		if err := rows.Scan(&t.Tool, &t.Calls, &t.Blocked, &t.Errors, &t.People, &last); err != nil {
			return nil, fmt.Errorf("scan tool hook tally: %w", err)
		}
		t.LastSeen = ParseTime(last)
		out = append(out, t)
	}
	return out, rows.Err()
}

// ToolHooksInUse reports whether any built-in check arrived since the
// given time: the organization uses them.
func (s *Store) ToolHooksInUse(ctx context.Context, since time.Time) (bool, error) {
	rows, err := s.query(ctx, `SELECT id FROM tool_hook_event WHERE created_at >= ? LIMIT 1`, FormatTime(since))
	if err != nil {
		return false, fmt.Errorf("tool hooks in use: %w", err)
	}
	defer func() { _ = rows.Close() }()
	found := rows.Next()
	return found, rows.Err()
}

// PurgeToolHookEvents deletes built-in checks older than before; they
// follow the usage retention window.
func (s *Store) PurgeToolHookEvents(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.runner(ctx).ExecContext(ctx, s.rebind(`DELETE FROM tool_hook_event WHERE created_at < ?`), FormatTime(before))
	if err != nil {
		return 0, fmt.Errorf("purge tool hook events: %w", err)
	}
	return res.RowsAffected()
}
