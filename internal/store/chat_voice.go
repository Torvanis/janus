package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// chatVoiceMigration adds what voice calls in Janus Chat need: the tickets
// that open a call, the mark on messages that were spoken, and each person's
// own voice. Additive.
var chatVoiceMigration = migration{name: "0110_chat_voice", stmt: []string{
	`CREATE TABLE IF NOT EXISTS chat_voice_ticket (
		id_hash TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		session_id TEXT NOT NULL,
		payload TEXT NOT NULL,
		expires_at TEXT NOT NULL
	)`,
	`ALTER TABLE chat_message ADD COLUMN spoken_enc TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE chat_user_setting ADD COLUMN voice_model TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE chat_user_setting ADD COLUMN voice_name TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE chat_user_setting DROP COLUMN voice_name`,
	`ALTER TABLE chat_user_setting DROP COLUMN voice_model`,
	`ALTER TABLE chat_message DROP COLUMN spoken_enc`,
	`DROP TABLE IF EXISTS chat_voice_ticket`,
}}

// ChatVoiceTicket opens one voice call, once, for the session that asked for
// it. The ticket itself is only known to the browser; its hash is stored.
type ChatVoiceTicket struct {
	IDHash    string
	UserID    string
	SessionID string
	// Payload is what the call is about (JSON).
	Payload   string
	ExpiresAt time.Time
}

// PutChatVoiceTicket stores a ticket and forgets the expired ones.
func (s *Store) PutChatVoiceTicket(ctx context.Context, t *ChatVoiceTicket) error {
	if err := s.exec(ctx, `DELETE FROM chat_voice_ticket WHERE expires_at <= ?`, FormatTime(nowUTC())); err != nil {
		return err
	}
	return s.exec(ctx, `INSERT INTO chat_voice_ticket (id_hash, user_id, session_id, payload, expires_at) VALUES (?,?,?,?,?)`,
		t.IDHash, t.UserID, t.SessionID, t.Payload, FormatTime(t.ExpiresAt))
}

// UseChatVoiceTicket takes a ticket: its payload the first time, ErrNotFound
// when it was used, has expired or belongs to someone else. On two replicas
// at once only one gets it, because only one DELETE finds the row.
func (s *Store) UseChatVoiceTicket(ctx context.Context, idHash, userID, sessionID string) (string, error) {
	const mine = ` FROM chat_voice_ticket WHERE id_hash = ? AND user_id = ? AND session_id = ? AND expires_at > ?`
	now := FormatTime(nowUTC())
	payload := ""
	switch err := s.queryRow(ctx, `SELECT payload`+mine, idHash, userID, sessionID, now).Scan(&payload); {
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrNotFound
	case err != nil:
		return "", fmt.Errorf("read voice ticket: %w", err)
	}
	n, err := s.execCount(ctx, `DELETE`+mine, idHash, userID, sessionID, now)
	if err != nil {
		return "", fmt.Errorf("use voice ticket: %w", err)
	}
	if n == 0 {
		return "", ErrNotFound
	}
	return payload, nil
}

// ChatVoiceCall is the call that runs in a chat, on any replica; ErrNotFound
// when there is none (ChatHasVoiceCall).
func (s *Store) ChatVoiceCall(ctx context.Context, conversationID string) (*VoiceSession, error) {
	calls, err := s.voiceSessions(ctx, `conversation_id = ? AND ended_at = '' AND close_reason = '' AND seen_at > ?`,
		conversationID, FormatTime(nowUTC().Add(-VoiceSessionStaleAfter)))
	if err != nil {
		return nil, err
	}
	if len(calls) == 0 {
		return nil, ErrNotFound
	}
	return calls[0], nil
}

// A knock asks the replica that has a call whether its browser is still there,
// because the same person wants to call again. It is kept with the tickets,
// whose expired rows are removed; no ticket's hash looks like this.
const voiceKnock = "knock:"

// KnockVoiceCall leaves a knock, unless there is one already.
func (s *Store) KnockVoiceCall(ctx context.Context, callID, userID, sessionID string, until time.Time) error {
	return s.exec(ctx, `INSERT INTO chat_voice_ticket (id_hash, user_id, session_id, payload, expires_at) VALUES (?,?,?,'',?)
		ON CONFLICT (id_hash) DO UPDATE SET session_id = excluded.session_id, expires_at = excluded.expires_at
		WHERE chat_voice_ticket.expires_at <= ?`,
		voiceKnock+callID, userID, sessionID, FormatTime(until), FormatTime(nowUTC()))
}

// VoiceCallKnock is the sign-in session that knocks at a call, "" for none.
func (s *Store) VoiceCallKnock(ctx context.Context, callID string) (sessionID string, err error) {
	err = s.queryRow(ctx, `SELECT session_id FROM chat_voice_ticket WHERE id_hash = ? AND expires_at > ?`, voiceKnock+callID, FormatTime(nowUTC())).Scan(&sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read voice knock: %w", err)
	}
	return sessionID, nil
}

// AnswerVoiceKnock removes a knock: the call goes on, or nobody waits any more.
func (s *Store) AnswerVoiceKnock(ctx context.Context, callID string) error {
	return s.exec(ctx, `DELETE FROM chat_voice_ticket WHERE id_hash = ?`, voiceKnock+callID)
}

// SetChatMessageSpoken records what was heard of a spoken message. It is
// written apart from the rest of the message, which a running reply rewrites
// at the same time.
func (s *Store) SetChatMessageSpoken(ctx context.Context, messageID, spokenEnc string) error {
	return s.exec(ctx, `UPDATE chat_message SET spoken_enc = ? WHERE id = ?`, spokenEnc, messageID)
}

// SetChatLeaf moves a conversation to a new last message. Nothing else of it
// is written: the person may be changing it in another window during the call.
func (s *Store) SetChatLeaf(ctx context.Context, userID, id, leafID string) error {
	n, err := s.execCount(ctx, `UPDATE chat_conversation SET current_leaf_id = ?, updated_at = ?
		WHERE id = ? AND user_id = ? AND deleted_at = ''`, leafID, FormatTime(nowUTC()), id, userID)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// A call and the person's keyboard can add to one chat at the same moment, on
// two replicas. What follows changes a chat's thread under a lock on its row,
// so that everything said and typed stays in one thread.

// chatNode is a message as part of the thread.
type chatNode struct{ parent, role string }

// lockChat locks a conversation and returns its last message and its thread.
func (s *Store) lockChat(ctx context.Context, userID, id string) (leaf string, tree map[string]chatNode, err error) {
	n, err := s.execCount(ctx, `UPDATE chat_conversation SET id = id WHERE id = ? AND user_id = ? AND deleted_at = ''`, id, userID)
	switch {
	case err != nil:
		return "", nil, fmt.Errorf("lock chat: %w", err)
	case n == 0:
		return "", nil, ErrNotFound
	}
	if err := s.queryRow(ctx, `SELECT current_leaf_id FROM chat_conversation WHERE id = ?`, id).Scan(&leaf); err != nil {
		return "", nil, fmt.Errorf("read the chat's last message: %w", err)
	}
	rows, err := s.query(ctx, `SELECT id, parent_id, role FROM chat_message WHERE conversation_id = ?`, id)
	if err != nil {
		return "", nil, fmt.Errorf("read the chat's thread: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tree = map[string]chatNode{}
	for rows.Next() {
		var m string
		var node chatNode
		if err := rows.Scan(&m, &node.parent, &node.role); err != nil {
			return "", nil, fmt.Errorf("read the chat's thread: %w", err)
		}
		tree[m] = node
	}
	return leaf, tree, rows.Err()
}

// after is the message that follows from on the way to leaf, "" when leaf is
// from itself or on another branch.
func after(tree map[string]chatNode, from, leaf string) string {
	for n := 0; leaf != "" && leaf != from && n <= len(tree); n++ {
		node, ok := tree[leaf]
		if !ok {
			return ""
		}
		if node.parent == from {
			return leaf
		}
		leaf = node.parent
	}
	return ""
}

func (s *Store) moveChatMessage(ctx context.Context, id, parent string) error {
	return s.exec(ctx, `UPDATE chat_message SET parent_id = ? WHERE id = ?`, parent, id)
}

// AddChatTurn adds a message behind last, the sender's last message in the
// chat, or behind what was added to that since. m.ParentID says where it went.
func (s *Store) AddChatTurn(ctx context.Context, userID, last string, m *ChatMessage) error {
	return s.writeTx(ctx, func(tx *Store) error {
		leaf, tree, err := tx.lockChat(ctx, userID, m.ConversationID)
		if err != nil {
			return err
		}
		if m.ParentID = last; after(tree, last, leaf) != "" {
			m.ParentID = leaf
		}
		if err := tx.InsertChatMessage(ctx, m); err != nil {
			return err
		}
		return tx.SetChatLeaf(ctx, userID, m.ConversationID, m.ID)
	})
}

// PlaceChatAnswer puts an answer into the thread right behind its question.
// What was typed after the question meanwhile comes behind the answer. It
// returns the chat's last message.
func (s *Store) PlaceChatAnswer(ctx context.Context, userID, conversationID, question, answer string) (string, error) {
	last := answer
	err := s.writeTx(ctx, func(tx *Store) error {
		last = answer
		leaf, tree, err := tx.lockChat(ctx, userID, conversationID)
		if err != nil {
			return err
		}
		if next := after(tree, question, leaf); next != "" && next != answer && tree[next].role == ChatRoleUser {
			last = leaf
			if err := tx.moveChatMessage(ctx, next, answer); err != nil {
				return err
			}
		}
		return tx.SetChatLeaf(ctx, userID, conversationID, last)
	})
	return last, err
}

// UpdateChatAfterTyping is UpdateChatAfterSend for a message that was typed at
// the end of the chat, behind last. What was said in a voice call meanwhile
// stays before it. It returns the message that typed comes after.
func (s *Store) UpdateChatAfterTyping(ctx context.Context, c *ChatConversation, last, typed string) (string, error) {
	parent := last
	err := s.writeTx(ctx, func(tx *Store) error {
		parent = last
		leaf, tree, err := tx.lockChat(ctx, c.UserID, c.ID)
		if err != nil {
			return err
		}
		if next := after(tree, last, leaf); next != "" && next != typed {
			parent = leaf
			if err := tx.moveChatMessage(ctx, typed, parent); err != nil {
				return err
			}
		}
		return tx.UpdateChatAfterSend(ctx, c)
	})
	return parent, err
}

// DeleteChatReply removes one reply of a conversation; what came after it now
// comes after its question. Its requests stay in the request log.
func (s *Store) DeleteChatReply(ctx context.Context, conversationID, messageID string) error {
	return s.writeTx(ctx, func(tx *Store) error {
		if err := tx.exec(ctx, `UPDATE chat_conversation SET id = id WHERE id = ?`, conversationID); err != nil {
			return err
		}
		question := ""
		switch err := tx.queryRow(ctx, `SELECT parent_id FROM chat_message WHERE id = ? AND conversation_id = ? AND role = ?`,
			messageID, conversationID, ChatRoleAssistant).Scan(&question); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("read chat reply: %w", err)
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`UPDATE chat_message SET parent_id = ? WHERE parent_id = ? AND conversation_id = ?`, []any{question, messageID, conversationID}},
			{`UPDATE chat_conversation SET current_leaf_id = ? WHERE current_leaf_id = ? AND id = ?`, []any{question, messageID, conversationID}},
			{`DELETE FROM chat_message WHERE id = ?`, []any{messageID}},
			{`DELETE FROM chat_search_term WHERE message_id = ?`, []any{messageID}},
		} {
			if err := tx.exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// ChatUnused reports whether a chat has no message and no voice call other
// than except.
func (s *Store) ChatUnused(ctx context.Context, conversationID, except string) (bool, error) {
	busy, err := s.ChatHasVoiceCall(ctx, conversationID, except)
	if err != nil || busy {
		return false, err
	}
	n := 0
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_message WHERE conversation_id = ?`, conversationID).Scan(&n); err != nil {
		return false, fmt.Errorf("count chat messages: %w", err)
	}
	return n == 0, nil
}

// DeleteUnusedChat removes a chat that was only made for the call except, and
// leaves one alone in which something was typed or another call runs.
func (s *Store) DeleteUnusedChat(ctx context.Context, userID, id, except string) error {
	return s.writeTx(ctx, func(tx *Store) error {
		// The order of StartVoiceSession: the person, then the chat.
		if err := tx.exec(ctx, `UPDATE app_user SET id = id WHERE id = ?`, userID); err != nil {
			return err
		}
		if _, _, err := tx.lockChat(ctx, userID, id); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if unused, err := tx.ChatUnused(ctx, id, except); err != nil || !unused {
			return err
		}
		return tx.DeleteChatConversation(ctx, userID, id)
	})
}
