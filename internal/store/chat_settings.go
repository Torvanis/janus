package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// Janus Chat: per-conversation settings (pin, instructions, thinking
// effort, temporary) and the user's own chat preferences (instructions
// for every chat, default model).
//
// Instructions are user text and are stored as Cipher envelopes like
// message bodies (the store never sees plaintext). A temporary
// conversation is never listed or indexed and is purged by the reaper
// once idle for ChatTemporaryTTL.

// ChatTemporaryTTL is how long an idle temporary conversation is kept.
const ChatTemporaryTTL = 24 * time.Hour

// Chat reasoning effort values a conversation may hold; "" = model
// default, "none" = no reasoning. The SPA offers the ones the chosen model
// takes, and the proxy fits whatever is stored to the model that answers.
var ChatReasoningEfforts = []string{"", "none", "minimal", "low", "medium", "high", "xhigh", "max"}

var chatSettingsMigration = migration{name: "0059_chat_settings", stmt: []string{
	`ALTER TABLE chat_conversation ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE chat_conversation ADD COLUMN temporary INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE chat_conversation ADD COLUMN instructions_enc TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE chat_conversation ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE IF NOT EXISTS chat_user_setting (
		user_id TEXT PRIMARY KEY,
		instructions_enc TEXT NOT NULL DEFAULT '',
		default_model TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`,
}, down: []string{
	`DROP TABLE IF EXISTS chat_user_setting`,
	`ALTER TABLE chat_conversation DROP COLUMN reasoning_effort`,
	`ALTER TABLE chat_conversation DROP COLUMN instructions_enc`,
	`ALTER TABLE chat_conversation DROP COLUMN temporary`,
	`ALTER TABLE chat_conversation DROP COLUMN pinned`,
}}

// ChatUserSetting is a user's own chat preferences.
type ChatUserSetting struct {
	UserID          string
	InstructionsEnc string
	DefaultModel    string
	// The person's own model for each Janus-run function ("" = automatic).
	ImageModel string
	VideoModel string
	MusicModel string
	// ToolsOff lists the Chat tools (ChatTools) the person turned off for
	// every chat (the chat tray's switches). Memory is not listed here:
	// its switch is memory_off (ChatMemoryOff).
	ToolsOff []string
	// ReasoningEffort is the thinking effort sent with every chat
	// (ChatReasoningEfforts; "" = the model's default).
	ReasoningEffort string
	// ProviderSearchOff: the person's chats use Janus's web search, not the
	// one the model's provider runs.
	ProviderSearchOff bool
	// VoiceModel and VoiceName are who the person talks to in a voice call
	// ("" = the organization's default).
	VoiceModel string
	VoiceName  string
	// VoicePause is how long they may pause in a call before they get an
	// answer (ChatVoicePauses).
	VoicePause string
	// MemoryOff is the person's memory switch (read only here; set with
	// SetChatMemoryOff).
	MemoryOff bool
	UpdatedAt time.Time
}

// chatUserPrefsMigration moves the chat tray's lasting switches from each
// conversation to the person (owner ruling: a setting made in one chat
// applies to every chat, new and existing). The per-conversation columns
// stay in chat_conversation, unread, so a rollback loses nothing.
var chatUserPrefsMigration = migration{name: "0108_chat_user_prefs", stmt: []string{
	`ALTER TABLE chat_user_setting ADD COLUMN tools_off TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE chat_user_setting ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE chat_user_setting DROP COLUMN reasoning_effort`,
	`ALTER TABLE chat_user_setting DROP COLUMN tools_off`,
}}

// chatProviderSearchMigration adds the person's switch for the web search a
// model's provider runs (on unless turned off).
var chatProviderSearchMigration = migration{name: "0130_chat_provider_search", stmt: []string{
	`ALTER TABLE chat_user_setting ADD COLUMN provider_search_off INTEGER NOT NULL DEFAULT 0`,
}, down: []string{
	`ALTER TABLE chat_user_setting DROP COLUMN provider_search_off`,
}}

// chatModelDefaultsMigration adds the person's own image / video / music
// model (the chat tray's "Models" section; "" = automatic).
var chatModelDefaultsMigration = migration{name: "0066_chat_user_models", stmt: []string{
	`ALTER TABLE chat_user_setting ADD COLUMN image_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE chat_user_setting ADD COLUMN video_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE chat_user_setting ADD COLUMN music_model TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE chat_user_setting DROP COLUMN music_model`,
	`ALTER TABLE chat_user_setting DROP COLUMN video_model`,
	`ALTER TABLE chat_user_setting DROP COLUMN image_model`,
}}

// ChatUserSettings returns the user's chat preferences (zero value when
// never saved).
func (s *Store) ChatUserSettings(ctx context.Context, userID string) (*ChatUserSetting, error) {
	st := &ChatUserSetting{UserID: userID}
	var updated, toolsOff string
	var memoryOff, providerSearchOff int
	st.ToolsOff = []string{}
	err := s.queryRow(ctx, `SELECT instructions_enc, default_model, image_model, video_model, music_model, tools_off, reasoning_effort,
		provider_search_off, voice_model, voice_name, voice_pause, memory_off, updated_at FROM chat_user_setting WHERE user_id = ?`, userID).
		Scan(&st.InstructionsEnc, &st.DefaultModel, &st.ImageModel, &st.VideoModel, &st.MusicModel, &toolsOff, &st.ReasoningEffort, &providerSearchOff,
			&st.VoiceModel, &st.VoiceName, &st.VoicePause, &memoryOff, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.ToolsOff = splitToolList(toolsOff)
	st.MemoryOff, st.ProviderSearchOff = memoryOff != 0, providerSearchOff != 0
	st.UpdatedAt = ParseTime(updated)
	return st, nil
}

// SaveChatUserSettings upserts the user's chat preferences.
func (s *Store) SaveChatUserSettings(ctx context.Context, st *ChatUserSetting) error {
	st.UpdatedAt = nowUTC()
	// Memory has its own column (memory_off), never a tools_off entry.
	off := slices.DeleteFunc(CleanChatTools(st.ToolsOff), func(id string) bool { return id == ChatToolMemory })
	return s.exec(ctx, `INSERT INTO chat_user_setting (user_id, instructions_enc, default_model, image_model, video_model, music_model,
		tools_off, reasoning_effort, provider_search_off, voice_model, voice_name, voice_pause, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (user_id) DO UPDATE SET instructions_enc = excluded.instructions_enc,
		default_model = excluded.default_model, image_model = excluded.image_model, video_model = excluded.video_model,
		music_model = excluded.music_model, tools_off = excluded.tools_off, reasoning_effort = excluded.reasoning_effort,
		provider_search_off = excluded.provider_search_off,
		voice_model = excluded.voice_model, voice_name = excluded.voice_name, voice_pause = excluded.voice_pause,
		updated_at = excluded.updated_at`,
		st.UserID, st.InstructionsEnc, st.DefaultModel, st.ImageModel, st.VideoModel, st.MusicModel,
		strings.Join(off, ","), st.ReasoningEffort, boolInt(st.ProviderSearchOff), st.VoiceModel, st.VoiceName, st.VoicePause, FormatTime(st.UpdatedAt))
}

// StaleTemporaryChats lists temporary conversations idle since before
// `before`, and those their owner deleted (whenever that was), for the
// reaper to purge (with their files).
func (s *Store) StaleTemporaryChats(ctx context.Context, before time.Time, limit int) ([]*ChatConversation, error) {
	rows, err := s.query(ctx, `SELECT `+chatConversationColumns+` FROM chat_conversation
		WHERE temporary = 1 AND (deleted_at <> '' OR updated_at < ?) ORDER BY updated_at LIMIT ?`, FormatTime(before), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*ChatConversation
	for rows.Next() {
		c, err := scanChatConversation(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PurgeChatConversation removes a conversation and everything in it for
// good (temporary chats; the normal delete is a soft delete). Files must be
// removed from storage by the caller first.
func (s *Store) PurgeChatConversation(ctx context.Context, userID, id string) error {
	return s.InTx(ctx, func(tx *sql.Tx) error {
		ts := &Store{db: s.db, tx: tx, dialect: s.dialect, log: s.log}
		for _, q := range []string{
			`DELETE FROM chat_search_term WHERE conversation_id = ? AND user_id = ?`,
			// (A file storage still holds is no longer listed under the
			// conversation: see DetachChatAttachments.)
			`DELETE FROM chat_attachment WHERE conversation_id = ? AND user_id = ?`,
			`DELETE FROM chat_run WHERE conversation_id = ? AND user_id = ?`,
			`DELETE FROM chat_share WHERE conversation_id = ? AND user_id = ?`,
		} {
			if err := ts.exec(ctx, q, id, userID); err != nil {
				return err
			}
		}
		if err := ts.exec(ctx, `DELETE FROM chat_message WHERE conversation_id IN
			(SELECT id FROM chat_conversation WHERE id = ? AND user_id = ?)`, id, userID); err != nil {
			return err
		}
		return ts.exec(ctx, `DELETE FROM chat_conversation WHERE id = ? AND user_id = ?`, id, userID)
	})
}

// ChatRequestNote is what the request log says about one chat reply
// beyond tokens and cost: how it was routed and what the Security Gateway
// did. Shown on the message; the request log stays the source of truth.
type ChatRequestNote struct {
	RequestedModel      string
	ServedModel         string
	RouteReason         string
	FallbackReason      string
	PoolReason          string
	ReasoningAdjustment string
	SecgwAction         string
	SecgwViolations     int
}

// ChatRequestNotes returns notes for the given chat request ids (internal
// classifier sub-calls excluded), keyed by request id.
func (s *Store) ChatRequestNotes(ctx context.Context, requestIDs []string) (map[string]ChatRequestNote, error) {
	out := map[string]ChatRequestNote{}
	ids := make([]string, 0, len(requestIDs))
	for _, id := range requestIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	for start := 0; start < len(ids); start += 200 {
		batch := ids[start:min(start+200, len(ids))]
		rows, err := s.query(ctx, `SELECT request_id, requested_model_name, model_name, route_reason, fallback_reason, pool_reason,
			reasoning_adjustment, secgw_action, secgw_violations FROM usage_event
			WHERE request_id IN (`+placeholders(len(batch))+`) AND `+chatOwnUsageClause, toArgs(batch)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var n ChatRequestNote
			if err := rows.Scan(&id, &n.RequestedModel, &n.ServedModel, &n.RouteReason, &n.FallbackReason, &n.PoolReason,
				&n.ReasoningAdjustment, &n.SecgwAction, &n.SecgwViolations); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[id] = n
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
