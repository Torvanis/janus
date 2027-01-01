package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A caller that hangs up during a read must not harm anybody else on SQLite,
// where every caller shares one connection. Driver 1.34.1 left the canceled
// statement open; SQLite then kept answering "interrupted (9)" to every later
// statement until the process was restarted.
func TestSQLiteHangUpsDoNotDisturbOtherCallers(t *testing.T) {
	ctx := context.Background()
	for _, dsn := range []string{"sqlite://" + filepath.Join(t.TempDir(), "j.db"), ":memory:"} {
		s, err := Open(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		for i := 0; i < 200; i++ {
			if err := s.AppendAudit(ctx, &AuditEntry{Action: "x", NewValue: strings.Repeat("v", 500)}); err != nil {
				t.Fatal(err)
			}
		}
		const hangUps = 600
		stopped := 0
		for i := 0; i < hangUps; i++ {
			c, cancel := context.WithCancel(ctx)
			timer := time.AfterFunc(time.Duration(i%40)*25*time.Microsecond, cancel)
			if _, _, err := s.ListAudit(c, AuditFilter{Limit: 100}); err != nil {
				stopped++
			}
			if err := s.InsertUsageEvent(ctx, &UsageEvent{ModelName: "m", HTTPStatus: 200}); err != nil {
				t.Fatalf("%s: a usage row was refused after %d hang-ups of another caller: %v", dsn, i+1, err)
			}
			timer.Stop()
			cancel()
		}
		if stopped == 0 {
			t.Fatalf("%s: no read was interrupted, so this run proves nothing", dsn)
		}
		var rows, fk, busy int
		if err := s.queryRow(ctx, `SELECT COUNT(*) FROM usage_event`).Scan(&rows); err != nil || rows != hangUps {
			t.Fatalf("%s: usage rows = %d, %v; want %d", dsn, rows, err, hangUps)
		}
		// The driver replaces an interrupted connection; the new one needs
		// the same settings.
		if err := s.queryRow(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
			t.Errorf("%s: foreign_keys = %d, %v; want 1", dsn, fk, err)
		}
		if err := s.queryRow(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil || busy != 5000 {
			t.Errorf("%s: busy_timeout = %d, %v; want 5000", dsn, busy, err)
		}
	}
}
