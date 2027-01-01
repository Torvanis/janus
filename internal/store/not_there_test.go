package store

import (
	"errors"
	"testing"
)

// Changing something that is not there says so. On SQLite, and on PostgreSQL
// when JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestChangingWhatIsNotThereIsNotFound(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		if err := s.ResolveDocsFeedback(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
			t.Errorf("resolve unknown feedback: %v", err)
		}
		if err := s.DisableTOTP(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
			t.Errorf("remove the second factor of nobody: %v", err)
		}
		if g, err := s.GrantByID(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
			t.Errorf("unknown grant: %+v, %v", g, err)
		}
		u, err := s.CreateLocalUser(ctx, "totp-"+NewID()+"@example.com", "T", "a-long-password-1", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.DisableTOTP(ctx, u.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("remove a second factor that is not set up: %v", err)
		}
		if err := s.exec(ctx, `UPDATE local_credential SET totp_secret_enc = 'x' WHERE user_id = ?`, u.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.DisableTOTP(ctx, u.ID); err != nil {
			t.Errorf("remove a second factor: %v", err)
		}
	})
}
