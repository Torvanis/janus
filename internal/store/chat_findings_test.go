package store

import (
	"context"
	"testing"
)

// A clean reply is not a finding, also when part of it could not be read (a
// picture): Chat still names the conversation. Runs on SQLite, and on
// Postgres with JANUS_ROLLUP_TEST_DATABASE_URL.
func TestPartlyCheckedReplyIsNotASecurityFinding(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	u, _, err := s.UpsertUserFromIdentity(ctx, "sub-findings", "findings@example.com", "Findings", true, false)
	if err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]bool{"": false, SecgwActionChecked: false, SecgwActionPartlyChecked: false, SecgwActionObserved: true, SecgwActionStreamCut: true} {
		c := &ChatConversation{UserID: u.ID, ModelName: "m", Title: "t"}
		if err := s.CreateChatConversation(ctx, c); err != nil {
			t.Fatal(err)
		}
		m := &ChatMessage{ConversationID: c.ID, Role: ChatRoleAssistant, Status: ChatStatusComplete}
		if err := s.InsertChatMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertUsageEvent(ctx, &UsageEvent{UserID: u.ID, ModelName: "m", ChatMessageID: m.ID, SecgwAction: action}); err != nil {
			t.Fatal(err)
		}
		if got, err := s.ChatHadSecurityFindings(ctx, c.ID); err != nil || got != want {
			t.Errorf("%q: finding %v, want %v (%v)", action, got, want, err)
		}
	}
}
