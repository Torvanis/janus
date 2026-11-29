package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// groupSubscriptionToolsMigration adds a group's rule for AI tools signed
// in with a vendor subscription (Claude Code, Codex, Gemini CLI…) that
// reach a decrypted AI host through the inspecting proxy. "allow" relays
// them under the usual policy checks; "block" refuses every request of a
// member before it reaches the vendor. Any one blocking group blocks the
// person; Child Safety blocks them whatever their groups say.
var groupSubscriptionToolsMigration = migration{name: "0089_group_subscription_tools", stmt: []string{
	`ALTER TABLE user_group ADD COLUMN subscription_tools TEXT NOT NULL DEFAULT 'allow'`,
}, down: []string{
	`ALTER TABLE user_group DROP COLUMN subscription_tools`,
}}

// Group.SubscriptionTools values.
const (
	SubscriptionToolsAllow = "allow"
	SubscriptionToolsBlock = "block"
)

// SetGroupSubscriptionTools sets a group's subscription-tools rule. It
// applies to identity-provider groups too: the rule is Janus policy, not
// membership.
func (s *Store) SetGroupSubscriptionTools(ctx context.Context, groupID, value string) error {
	if value != SubscriptionToolsAllow && value != SubscriptionToolsBlock {
		return &ValidationError{Field: "subscription_tools", Message: `Choose "allow" or "block"`}
	}
	var id string
	err := s.queryRow(ctx, `SELECT id FROM user_group WHERE id = ?`, groupID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load group: %w", err)
	}
	return s.exec(ctx, `UPDATE user_group SET subscription_tools = ? WHERE id = ?`, value, groupID)
}

// SubscriptionToolsBlockedFor reports whether any group the user belongs
// to blocks subscription AI tools.
func (s *Store) SubscriptionToolsBlockedFor(ctx context.Context, userID string) (bool, error) {
	if userID == "" {
		return false, nil
	}
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM group_member m
		JOIN user_group g ON g.id = m.group_id
		WHERE m.user_id = ? AND g.subscription_tools = ?`, userID, SubscriptionToolsBlock).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("subscription tools rule of the caller's groups: %w", err)
	}
	return n > 0, nil
}
