package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A page's burst of calls writes the session row at most once per half
// minute, reads the user once, and an active session still never times out.
func TestSessionUseIsWrittenSparingly(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u, _, err := db.UpsertUserFromIdentity(ctx, "sub", "p@example.com", "P", false, false)
	if err != nil {
		t.Fatal(err)
	}
	s := NewDBSessionStore(db, 24*time.Hour, 10*time.Minute)
	s.Policy = nil
	now := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sess, err := s.Create(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	get := func() (statements int64) {
		t.Helper()
		return db.CountStatements(func() {
			got, err := s.Get(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.User == nil || got.User.ID != u.ID {
				t.Fatalf("session user %+v", got.User)
			}
		})
	}
	written := func() time.Time {
		ws, err := db.WebSessionByID(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ws.LastSeenAt
	}
	start := now
	now = start.Add(20 * time.Second)
	if n := get(); n != 2 || !written().Equal(start) {
		t.Errorf("a call within the half minute: %d statements, last use written %v", n, written())
	}
	now = start.Add(31 * time.Second)
	if n := get(); n != 3 || !written().Equal(now) {
		t.Errorf("a call after it: %d statements, last use written %v", n, written())
	}
	for range 60 { // an hour of use, a call a minute
		now = now.Add(time.Minute)
		get()
	}
	now = now.Add(10*time.Minute + time.Second)
	if _, err := s.Get(ctx, sess.ID); !errors.Is(err, ErrNoSession) {
		t.Errorf("idle session: %v", err)
	}
}
