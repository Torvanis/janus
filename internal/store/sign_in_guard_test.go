package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// signInStore is a migrated SQLite store, or a schema of its own on the
// PostgreSQL server named by JANUS_ROLLUP_TEST_DATABASE_URL.
func signInStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("JANUS_ROLLUP_TEST_DATABASE_URL")
	if dsn == "" {
		s, err := OpenMigratedSQLite(ctx, filepath.Join(t.TempDir(), "j.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	admin, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "signin_" + strings.ReplaceAll(NewID(), "-", "")[:16]
	if err := admin.exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.exec(ctx, `DROP SCHEMA `+schema+` CASCADE`); _ = admin.Close() })
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	s, err := Open(ctx, dsn+sep+"search_path="+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func atOnce(n int, fn func(i int)) {
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; fn(i) }()
	}
	close(start)
	wg.Wait()
}

func TestWrongPasswordsSentTogetherAreAllCounted(t *testing.T) {
	s := signInStore(t)
	ctx := context.Background()
	pol := LockoutPolicy{MaxFailures: 10, WindowMinutes: 15, LockMinutes: 15}
	failed := func(login string) (n int) {
		if err := s.queryRow(ctx, `SELECT failed FROM sign_in_lockout WHERE login = ?`, login).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	atOnce(9, func(int) { _, _ = s.RecordSignInFailure(ctx, "nine@example.com", pol) })
	if n := failed("nine@example.com"); n != 9 {
		t.Fatalf("9 failures at once counted as %d", n)
	}
	var mu sync.Mutex
	announced := 0
	atOnce(40, func(int) {
		locked, err := s.RecordSignInFailure(ctx, "Forty@example.com", pol)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			t.Error(err)
		}
		if locked {
			announced++
		}
	})
	if locked, until := s.SignInLocked(ctx, "forty@example.com"); !locked || until.IsZero() || failed("forty@example.com") != 10 || announced != 1 {
		t.Fatalf("40 at once: locked %v until %v, counted %d, reported as the lock %d times", locked, until, failed("forty@example.com"), announced)
	}
	// One failure is enough when the policy says so.
	if locked, err := s.RecordSignInFailure(ctx, "one@example.com", LockoutPolicy{MaxFailures: 1, WindowMinutes: 15}); err != nil || !locked {
		t.Fatalf("limit 1: %v %v", locked, err)
	}
}

func TestFirstRunSetupCreatesOneAdministrator(t *testing.T) {
	s := signInStore(t)
	ctx := context.Background()
	var mu sync.Mutex
	created, refused := 0, 0
	atOnce(6, func(i int) {
		_, err := s.CreateFirstAdmin(ctx, NewID()+"@example.com", "", "first-admin-password")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			created++
		case errors.Is(err, ErrSetupComplete):
			refused++
		default:
			t.Error(err)
		}
	})
	admins, err := s.AdminUserIDs(ctx)
	if err != nil || created != 1 || refused != 5 || len(admins) != 1 {
		t.Fatalf("created %d, refused %d, administrators %d (%v)", created, refused, len(admins), err)
	}
}

func TestTwoFactorStepIsUsedOnce(t *testing.T) {
	s := signInStore(t)
	ctx := context.Background()
	u, err := s.CreateLocalUser(ctx, "ada@example.com", "Ada", "right-password-1", false)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	used := 0
	atOnce(8, func(int) {
		ok, err := s.UseTOTPStep(ctx, u.ID, 100)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			t.Error(err)
		}
		if ok {
			used++
		}
	})
	earlier, _ := s.UseTOTPStep(ctx, u.ID, 99)
	later, _ := s.UseTOTPStep(ctx, u.ID, 101)
	if used != 1 || earlier || !later {
		t.Fatalf("step 100 used %d times, 99 after it %v, 101 after it %v", used, earlier, later)
	}
}

// The oldest account with an email can be a disabled one, or have no password.
func TestPasswordSignInFindsTheActiveAccountWithAPassword(t *testing.T) {
	s := signInStore(t)
	ctx := context.Background()
	old, err := s.CreateLocalUser(ctx, "ada@example.com", "Old", "old-password-123", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(ctx, old.ID, RoleUser, false); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"sso-without-password", "sso-with-password"} {
		if _, _, err := s.UpsertUserFromIdentity(ctx, sub, "ada@example.com", sub, false, false); err != nil {
			t.Fatal(err)
		}
	}
	want, err := s.UserByAuthID(ctx, "sso-with-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPassword(ctx, want.ID, "break-glass-pass-1", false); err != nil {
		t.Fatal(err)
	}
	if u, _, err := s.CheckPassword(ctx, "Ada@example.com", "break-glass-pass-1"); err != nil || u.ID != want.ID {
		t.Fatalf("sign-in: %+v %v", u, err)
	}
	if _, _, err := s.CheckPassword(ctx, "ada@example.com", "old-password-123"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("the disabled account's password: %v", err)
	}
	if u, err := s.UserByEmail(ctx, "ada@example.com"); err != nil || !u.IsActive {
		t.Fatalf("by email: %+v %v", u, err)
	}
	if err := s.CheckOwnPassword(ctx, want.ID, "break-glass-pass-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckOwnPassword(ctx, want.ID, "old-password-123"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("another account's password: %v", err)
	}
}

func TestPurgeSignInFailuresAndSessionTeams(t *testing.T) {
	s := signInStore(t)
	ctx := context.Background()
	now := time.Now()
	old, recent := FormatTime(now.Add(-time.Hour)), FormatTime(now)
	for _, r := range [][]any{
		{"typo-old", old, "", ""}, {"typo-recent", recent, "", ""},
		{"lock-over", old, FormatTime(now.Add(-time.Minute)), old}, {"lock-running", old, FormatTime(now.Add(time.Minute)), old},
		{"lock-until-unlocked", old, "", old},
	} {
		if err := s.exec(ctx, `INSERT INTO sign_in_lockout (login, failed, first_failed_at, locked_until, locked_at) VALUES (?, 1, ?, ?, ?)`, r...); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.PurgeSignInFailures(ctx, now.Add(-15*time.Minute)); err != nil || n != 2 {
		t.Fatalf("removed %d (%v), want typo-old and lock-over", n, err)
	}
	for _, login := range []string{"typo-recent", "lock-running", "lock-until-unlocked"} {
		var n int
		if err := s.queryRow(ctx, `SELECT COUNT(*) FROM sign_in_lockout WHERE login = ?`, login).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s was removed (%v)", login, err)
		}
	}
	if err := s.InsertWebSession(ctx, &WebSession{ID: "live", UserID: "u", CSRFToken: "c", CreatedAt: now, LastSeenAt: now, AbsoluteEnds: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"live", "ended"} {
		if err := s.SetSessionTeam(ctx, id, "u", ""); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.PurgeSessionTeams(ctx); err != nil || n != 1 {
		t.Fatalf("removed %d team choices (%v), want the ended session's", n, err)
	}
}
