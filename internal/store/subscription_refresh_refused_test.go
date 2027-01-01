package store

import (
	"context"
	"testing"
	"time"
)

// A refused refresh token disconnects a plan only while it is still the
// stored one; tokens another replica stored since stay in use. Runs on
// PostgreSQL too, with JANUS_TEST_METADATA_POSTGRES.
func TestRefusedRefreshTokenDisconnectsOnlyItsOwnSignIn(t *testing.T) {
	s := newMetadataTestStore(t)
	ctx := context.Background()
	u, err := s.CreateLocalUser(ctx, "refresh@example.test", "Alice", "correct horse battery staple 9", false)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.UpsertSubscription(ctx, SubscriptionUpsert{UserID: u.ID, Provider: "xai", AccountSubject: "x", EncryptedAccess: "a1", EncryptedRefresh: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.RotateSubscriptionTokens(ctx, c.ID, "r1", "a2", "r2", time.Now().Add(time.Hour)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for _, step := range []struct {
		refused string
		changed bool
		status  string
	}{
		{"r1", false, SubscriptionActive},
		{"r2", true, SubscriptionReauthRequired},
		{"r2", false, SubscriptionReauthRequired},
	} {
		changed, err := s.MarkSubscriptionRefreshRefused(ctx, c.ID, step.refused, "revoked")
		if err != nil || changed != step.changed {
			t.Fatalf("%s refused: changed %t, %v", step.refused, changed, err)
		}
		got, err := s.SubscriptionByID(ctx, c.ID)
		if err != nil || got.Status != step.status {
			t.Fatalf("%s refused: status %q, %v", step.refused, got.Status, err)
		}
	}
}
