package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// voiceMigration adds the record of each real-time voice call, and lets a
// Security Gateway policy refuse voice (speech is checked while it is
// spoken, so a policy that must check first cannot be applied to a call).
// Additive.
var voiceMigration = migration{name: "0109_voice_session", stmt: []string{
	`CREATE TABLE IF NOT EXISTS voice_session (
		id TEXT PRIMARY KEY,
		request_id TEXT NOT NULL DEFAULT '',
		usage_event_id TEXT NOT NULL DEFAULT '',
		user_id TEXT NOT NULL DEFAULT '',
		service_token_id TEXT NOT NULL DEFAULT '',
		token_id TEXT NOT NULL DEFAULT '',
		team_id TEXT NOT NULL DEFAULT '',
		model_id TEXT NOT NULL DEFAULT '',
		model_name TEXT NOT NULL DEFAULT '',
		managed_model_id TEXT NOT NULL DEFAULT '',
		upstream_id TEXT NOT NULL DEFAULT '',
		protocol TEXT NOT NULL DEFAULT '',
		replica TEXT NOT NULL DEFAULT '',
		started_at TEXT NOT NULL,
		seen_at TEXT NOT NULL,
		ended_at TEXT NOT NULL DEFAULT '',
		close_reason TEXT NOT NULL DEFAULT '',
		billed_ms BIGINT NOT NULL DEFAULT 0,
		tokens_in BIGINT NOT NULL DEFAULT 0,
		tokens_out BIGINT NOT NULL DEFAULT 0,
		tokens_cached BIGINT NOT NULL DEFAULT 0,
		cost_nanousd BIGINT NOT NULL DEFAULT 0,
		snapshot TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_voice_session_live ON voice_session (ended_at, seen_at)`,
	`CREATE INDEX IF NOT EXISTS idx_voice_session_started ON voice_session (started_at)`,
	`ALTER TABLE secgw_policy ADD COLUMN refuse_voice INTEGER NOT NULL DEFAULT 0`,
}, down: []string{
	`ALTER TABLE secgw_policy DROP COLUMN refuse_voice`,
	`DROP INDEX IF EXISTS idx_voice_session_started`,
	`DROP INDEX IF EXISTS idx_voice_session_live`,
	`DROP TABLE IF EXISTS voice_session`,
}}

// VoiceSessionStaleAfter is how long a call may go without its replica
// writing to it before it stops counting as running.
const VoiceSessionStaleAfter = 45 * time.Second

// VoiceSessionKeep is how long the record of a finished call is kept. The
// usage event, which the request log shows, follows the usual retention.
const VoiceSessionKeep = 30 * 24 * time.Hour

// VoiceSession is one real-time voice call.
type VoiceSession struct {
	ID             string
	RequestID      string
	UsageEventID   string
	UserID         string
	ServiceTokenID string
	TokenID        string
	TeamID         string
	ModelID        string
	ModelName      string
	ManagedModelID string
	UpstreamID     string
	Protocol       string
	Replica        string
	// ConversationID is the chat a call in Janus Chat belongs to.
	ConversationID string
	StartedAt      time.Time
	SeenAt         time.Time
	EndedAt        time.Time // zero while the call runs
	CloseReason    string    // VoiceClosing until the final figures are in
	// Usage so far.
	BilledMs     int64
	TokensIn     int64
	TokensOut    int64
	TokensCached int64
	CostNano     int64
	// Snapshot is the call's usage event as of SeenAt, so another replica
	// can record it when this one is lost.
	Snapshot string
}

const voiceSessionColumns = `id, request_id, usage_event_id, user_id, service_token_id, token_id, team_id, model_id, model_name, managed_model_id,
	upstream_id, protocol, replica, started_at, seen_at, ended_at, close_reason, billed_ms, tokens_in, tokens_out, tokens_cached, cost_nanousd, snapshot, conversation_id`

func scanVoiceSession(scan func(...any) error) (*VoiceSession, error) {
	var v VoiceSession
	var started, seen, ended string
	if err := scan(&v.ID, &v.RequestID, &v.UsageEventID, &v.UserID, &v.ServiceTokenID, &v.TokenID, &v.TeamID, &v.ModelID, &v.ModelName, &v.ManagedModelID,
		&v.UpstreamID, &v.Protocol, &v.Replica, &started, &seen, &ended, &v.CloseReason, &v.BilledMs, &v.TokensIn, &v.TokensOut, &v.TokensCached, &v.CostNano, &v.Snapshot, &v.ConversationID); err != nil {
		return nil, fmt.Errorf("scan voice session: %w", err)
	}
	v.StartedAt, v.SeenAt = ParseTime(started), ParseTime(seen)
	if ended != "" {
		v.EndedAt = ParseTime(ended)
	}
	return &v, nil
}

func (s *Store) voiceSessions(ctx context.Context, where string, args ...any) ([]*VoiceSession, error) {
	rows, err := s.query(ctx, `SELECT `+voiceSessionColumns+` FROM voice_session WHERE `+where+` ORDER BY started_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list voice sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []*VoiceSession{}
	for rows.Next() {
		v, err := scanVoiceSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// StartVoiceSession records a call that begins, unless its caller already has
// limit calls running on any replica; then it reports false and records
// nothing. A chat has one call at a time: ErrChatHasCall.
func (s *Store) StartVoiceSession(ctx context.Context, v *VoiceSession, limit int) (bool, error) {
	now := nowUTC()
	if v.ID == "" {
		v.ID = NewID()
	}
	v.StartedAt, v.SeenAt = now, now
	admitted := false
	err := s.writeTx(ctx, func(tx *Store) error {
		admitted = false
		// The caller's own row is the lock that puts two calls started at
		// once on two replicas in order.
		lock, who, id := `UPDATE app_user SET id = id WHERE id = ?`, `user_id`, v.UserID
		if v.ServiceTokenID != "" {
			lock, who, id = `UPDATE service_token SET id = id WHERE id = ?`, `service_token_id`, v.ServiceTokenID
		}
		if err := tx.exec(ctx, lock, id); err != nil {
			return err
		}
		if v.ConversationID != "" { // a chat has one owner, whose row is locked
			if busy, err := tx.ChatHasVoiceCall(ctx, v.ConversationID, ""); err != nil {
				return err
			} else if busy {
				return ErrChatHasCall
			}
		}
		var running int
		if err := tx.queryRow(ctx, `SELECT COUNT(*) FROM voice_session WHERE `+who+` = ? AND ended_at = '' AND close_reason = '' AND seen_at > ?`,
			id, FormatTime(now.Add(-VoiceSessionStaleAfter))).Scan(&running); err != nil {
			return fmt.Errorf("count voice sessions: %w", err)
		}
		if running >= limit {
			return nil
		}
		admitted = true
		return tx.exec(ctx, `INSERT INTO voice_session (`+voiceSessionColumns+`) VALUES (`+placeholders(24)+`)`,
			v.ID, v.RequestID, v.UsageEventID, v.UserID, v.ServiceTokenID, v.TokenID, v.TeamID, v.ModelID, v.ModelName, v.ManagedModelID,
			v.UpstreamID, v.Protocol, v.Replica, FormatTime(v.StartedAt), FormatTime(v.SeenAt), "", "", 0, 0, 0, 0, 0, v.Snapshot, v.ConversationID)
	})
	return admitted, err
}

// voiceChatMigration notes which chat a call belongs to. Additive.
var voiceChatMigration = migration{name: "0119_voice_session_chat", stmt: []string{
	`ALTER TABLE voice_session ADD COLUMN conversation_id TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE voice_session DROP COLUMN conversation_id`,
}}

// ErrChatHasCall refuses a second voice call in one chat.
var ErrChatHasCall = errors.New("a voice call is running in this chat")

// ChatHasVoiceCall reports whether a call other than except runs in a chat, on
// any replica.
func (s *Store) ChatHasVoiceCall(ctx context.Context, conversationID, except string) (bool, error) {
	n := 0
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM voice_session WHERE conversation_id = ? AND id <> ? AND ended_at = '' AND close_reason = '' AND seen_at > ?`,
		conversationID, except, FormatTime(nowUTC().Add(-VoiceSessionStaleAfter))).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("look for a voice call in the chat: %w", err)
	}
	return n > 0, nil
}

// VoiceClosing is the close reason of a call that is over but waits for the
// provider's final usage. It no longer counts among its caller's calls; its
// usage so far still counts toward quotas.
const VoiceClosing = "closing"

// CloseVoiceSession notes that a call is over.
func (s *Store) CloseVoiceSession(ctx context.Context, v *VoiceSession) error {
	return s.exec(ctx, `UPDATE voice_session SET close_reason = ? WHERE id = ? AND replica = ? AND ended_at = '' AND close_reason = ''`, VoiceClosing, v.ID, v.Replica)
}

// SaveVoiceSession writes a running call's usage so far, and the model that
// serves it, and shows that its replica is alive. open is false when another
// replica took this one for dead and records the call (ClaimVoiceSession).
func (s *Store) SaveVoiceSession(ctx context.Context, v *VoiceSession) (open bool, err error) {
	v.SeenAt = nowUTC()
	n, err := s.execCount(ctx, `UPDATE voice_session SET seen_at = ?, close_reason = ?, model_id = ?, model_name = ?, upstream_id = ?,
		billed_ms = ?, tokens_in = ?, tokens_out = ?, tokens_cached = ?, cost_nanousd = ?, snapshot = ?
		WHERE id = ? AND replica = ? AND ended_at = ''`,
		FormatTime(v.SeenAt), v.CloseReason, v.ModelID, v.ModelName, v.UpstreamID,
		v.BilledMs, v.TokensIn, v.TokensOut, v.TokensCached, v.CostNano, v.Snapshot, v.ID, v.Replica)
	return n > 0, err
}

// ClaimVoiceSession takes over the record of a call whose replica looks dead.
// Only one replica gets it, and only if the call showed no sign of life since
// it was read; from then on the first replica cannot write to it. A claimer
// that dies itself leaves a record that looks lost again.
func (s *Store) ClaimVoiceSession(ctx context.Context, v *VoiceSession, by string) (bool, error) {
	n, err := s.execCount(ctx, `UPDATE voice_session SET replica = ?, seen_at = ? WHERE id = ? AND ended_at = '' AND seen_at = ?`,
		voiceClaimed+by, FormatTime(nowUTC()), v.ID, FormatTime(v.SeenAt))
	return n > 0, err
}

// voiceClaimed marks the record of a call that another replica took over.
const voiceClaimed = "recovered by "

// EndVoiceSession marks a call as over. A call that has a usage event to
// write is only over once that event is in the log: until then the record
// stays open, and another replica writes the event from it.
func (s *Store) EndVoiceSession(ctx context.Context, id, usageEventID string) error {
	return s.exec(ctx, `UPDATE voice_session SET ended_at = ?, snapshot = '' WHERE id = ? AND ended_at = ''
		AND EXISTS (SELECT 1 FROM usage_event WHERE id = ?)`, FormatTime(nowUTC()), id, usageEventID)
}

// DropVoiceSession removes the record of a call that never began (the
// provider could not be reached).
func (s *Store) DropVoiceSession(ctx context.Context, id string) error {
	return s.exec(ctx, `DELETE FROM voice_session WHERE id = ? AND ended_at = ''`, id)
}

// RunningVoiceSessions lists the calls running on every replica. A call that
// has a final close reason is over: its usage is on its way to the quotas' own
// count and must not be counted here as well.
func (s *Store) RunningVoiceSessions(ctx context.Context) ([]*VoiceSession, error) {
	return s.voiceSessions(ctx, `ended_at = '' AND close_reason IN ('', ?) AND seen_at > ?`, VoiceClosing, FormatTime(nowUTC().Add(-VoiceSessionStaleAfter)))
}

// LostVoiceSessions lists calls whose replica stopped writing to them
// without ending them.
func (s *Store) LostVoiceSessions(ctx context.Context) ([]*VoiceSession, error) {
	return s.voiceSessions(ctx, `ended_at = '' AND seen_at <= ?`, FormatTime(nowUTC().Add(-VoiceSessionStaleAfter)))
}

// PruneVoiceSessions removes the records of calls that ended long ago.
func (s *Store) PruneVoiceSessions(ctx context.Context) (int64, error) {
	return s.execCount(ctx, `DELETE FROM voice_session WHERE ended_at <> '' AND ended_at < ?`, FormatTime(nowUTC().Add(-VoiceSessionKeep)))
}

// --- settings ----------------------------------------------------------------

// SettingVoice holds VoiceSetting as JSON.
const SettingVoice = "voice"

// Voice defaults and bounds.
const (
	DefaultVoiceMaxMinutes  = 60
	DefaultVoiceIdleMinutes = 5
	DefaultVoicePerCaller   = 2
	DefaultVoicePerReplica  = 50
	maxVoiceMinutes         = 24 * 60
)

// VoiceSetting is the administrator's limits on real-time voice calls.
type VoiceSetting struct {
	// MaxMinutes ends a call after this long. The provider's own limit
	// applies too.
	MaxMinutes int `json:"max_minutes"`
	// IdleMinutes ends a call in which nobody has spoken for this long.
	IdleMinutes int `json:"idle_minutes"`
	// PerCaller is how many calls one person (or service token) may have
	// at once, on all replicas together.
	PerCaller int `json:"per_caller"`
	// PerReplica is how many calls one gateway replica carries at once.
	PerReplica int `json:"per_replica"`
	// WebSearch and MCP let a session use tools that run at the provider.
	WebSearch bool `json:"web_search"`
	MCP       bool `json:"mcp"`
	// ChatGPTPlan lets people make calls on their own ChatGPT plan.
	// Experimental: OpenAI does not document that connection.
	ChatGPTPlan bool `json:"chatgpt_plan"`
}

// DefaultVoiceSetting is the setting with nothing saved.
func DefaultVoiceSetting() VoiceSetting {
	return VoiceSetting{MaxMinutes: DefaultVoiceMaxMinutes, IdleMinutes: DefaultVoiceIdleMinutes,
		PerCaller: DefaultVoicePerCaller, PerReplica: DefaultVoicePerReplica}
}

// Validate refuses values an administrator cannot mean.
func (v VoiceSetting) Validate() error {
	switch {
	case v.MaxMinutes < 1 || v.MaxMinutes > maxVoiceMinutes:
		return &ValidationError{Field: "max_minutes", Message: "The longest call must be between 1 and 1440 minutes"}
	case v.IdleMinutes < 1 || v.IdleMinutes > maxVoiceMinutes:
		return &ValidationError{Field: "idle_minutes", Message: "The idle cut-off must be between 1 and 1440 minutes"}
	case v.PerCaller < 1 || v.PerCaller > 1000:
		return &ValidationError{Field: "per_caller", Message: "Calls at once per person must be between 1 and 1000"}
	case v.PerReplica < 1 || v.PerReplica > 10000:
		return &ValidationError{Field: "per_replica", Message: "Calls at once per gateway replica must be between 1 and 10000"}
	}
	return nil
}

// VoiceSetting reads the limits (defaults when nothing is saved).
func (s *Store) VoiceSetting(ctx context.Context) (VoiceSetting, time.Time, error) {
	raw, updated, err := s.systemSetting(ctx, SettingVoice)
	if errors.Is(err, ErrNotFound) {
		return DefaultVoiceSetting(), time.Time{}, nil
	}
	if err != nil {
		return VoiceSetting{}, time.Time{}, err
	}
	out := DefaultVoiceSetting()
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return VoiceSetting{}, time.Time{}, fmt.Errorf("decode voice setting: %w", err)
	}
	return out, updated, nil
}

// PutVoiceSetting saves the limits.
func (s *Store) PutVoiceSetting(ctx context.Context, v VoiceSetting) error {
	if err := v.Validate(); err != nil {
		return err
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.putSystemSetting(ctx, SettingVoice, string(encoded))
}
