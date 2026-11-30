package reportdelivery

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/reporting"
	"github.com/torvanis/janus/internal/store"
)

// A delivery whose recipient or access cannot be read because the database
// is unreachable (a PostgreSQL switchover) must be retried later. Before,
// the unreadable recipient became "account no longer active" (a permanent
// failure) and the unreadable access check sent the recipient a "you no
// longer have access" notice: false, permanent answers to a blip.
func TestDeliveryRetriesWhileTheDatabaseIsUnreachable(t *testing.T) {
	ctx := context.Background()
	s, err := store.OpenMigratedSQLite(ctx, filepath.Join(t.TempDir(), "j.db"))
	if err != nil {
		t.Fatal(err)
	}
	owner, _, err := s.UpsertUserFromIdentity(ctx, "owner", "owner@example.com", "Olivia Owner", false, false)
	if err != nil {
		t.Fatal(err)
	}
	d := reporting.GetCatalog().Templates[0]
	d.Name = "Weekly spend"
	run := &store.ReportRun{ID: "run-1", OwnerUserID: owner.ID, Status: "complete", Definition: d,
		Result: &reporting.Result{Version: 1, Definition: d}, ExpiresAt: time.Now().Add(time.Hour)}

	// Healthy database: the owner is covered, with no error.
	if ok, err := s.ReportScopeCheck(ctx, owner.ID, run); err != nil || !ok {
		t.Fatalf("healthy scope check = %v, %v; want true, nil", ok, err)
	}
	if ok, err := s.ReportScopeCheck(ctx, "no-such-user", run); err != nil || ok {
		t.Fatalf("unknown user scope check = %v, %v; want false, nil", ok, err)
	}

	// The database goes away.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ReportScopeCheck(ctx, owner.ID, run); err == nil || !store.IsUnavailableError(err) || ok {
		t.Fatalf("unreachable scope check = %v, %v; want false + unavailable error", ok, err)
	}

	sent := 0
	sender := &Sender{Store: s,
		SMTP: func() alerting.SMTPConfig {
			return alerting.SMTPConfig{Host: "smtp.example.invalid", From: "janus@example.com"}
		},
		SendMail: func(alerting.SMTPConfig, []string, []byte) error { sent++; return nil },
	}
	cases := map[string]func() Result{
		"in_app": func() Result {
			return sender.deliverInApp(ctx, &store.ReportDeliveryRow{Channel: store.ReportChannelInApp, RecipientID: owner.ID}, run)
		},
		"email": func() Result {
			return sender.deliverEmail(ctx, &store.ReportDeliveryRow{Channel: store.ReportChannelEmail, RecipientID: owner.ID}, run)
		},
	}
	for name, deliver := range cases {
		res := deliver()
		if res.Err == nil || !res.Retry {
			t.Fatalf("%s: result %+v; want a retryable error", name, res)
		}
		if !strings.Contains(res.Err.Error(), "temporarily unreachable") {
			t.Fatalf("%s: error %q does not say the database was unreachable", name, res.Err)
		}
		if res.Status == store.ReportDeliveryNoAccess {
			t.Fatalf("%s: recorded no_access during an outage", name)
		}
	}
	if sent != 0 {
		t.Fatalf("sent %d messages (a no-access notice) during an outage", sent)
	}
}
