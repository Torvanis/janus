package store

import (
	"context"
	"time"
)

// RecentChatConversations lists userID's live, non-temporary conversations
// last updated in [since, until) (a zero bound is open), most recent first,
// leaving out exclude (the conversation asking). It backs the chat_history
// tool's "what did we talk about last week" listing: titles and dates only.
func (s *Store) RecentChatConversations(ctx context.Context, userID string, since, until time.Time, exclude string, limit int) ([]*ChatConversation, error) {
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	q := `SELECT ` + chatConversationColumns + ` FROM chat_conversation
		WHERE user_id = ? AND deleted_at = '' AND temporary = 0 AND id <> ?`
	args := []any{userID, exclude}
	if !since.IsZero() {
		q += ` AND updated_at >= ?`
		args = append(args, FormatTime(since))
	}
	if !until.IsZero() {
		q += ` AND updated_at < ?`
		args = append(args, FormatTime(until))
	}
	q += ` ORDER BY updated_at DESC, id LIMIT ?`
	args = append(args, limit)
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*ChatConversation{}
	for rows.Next() {
		c, err := scanChatConversation(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
