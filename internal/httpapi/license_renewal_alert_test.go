package httpapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/license"
)

type syncTransport func(*http.Request) (*http.Response, error)

func (f syncTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A monthly license is always within 30 days of its end. While it renews by
// itself the app hides that notice, and administrators get no alert either; as
// soon as the renewal is not certain they do.
func TestLicenseExpiryAlertFollowsTheRenewal(t *testing.T) {
	const expires, grace, expired = "Janus license expires on", "(grace period)", "Janus license has expired"
	for _, c := range []struct {
		name   string
		cancel bool          // the subscription ends with the paid period
		exp    time.Duration // end of the installed license, from now
		stale  bool          // the last sync is too old to rely on
		noSync bool
		want   string
	}{
		{name: "renews by itself", exp: 30*24*time.Hour - time.Minute},
		{name: "canceled", cancel: true, exp: 30*24*time.Hour - time.Minute, want: expires},
		{name: "stale sync", stale: true, exp: 30*24*time.Hour - time.Minute, want: expires},
		{name: "no sync", noSync: true, exp: 30*24*time.Hour - time.Minute, want: expires},
		{name: "grace", exp: -24 * time.Hour, want: grace},
		{name: "expired", exp: -20 * 24 * time.Hour, want: expired},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			promote(t, h)
			ctx := context.Background()
			pub, priv, _ := ed25519.GenerateKey(rand.Reader)
			now := time.Now().UTC().Truncate(time.Second)
			end := now.Add(c.exp)
			sign := func(issued time.Time) string {
				raw, err := license.Sign(priv, license.Claims{KeyID: "test", LicenseID: "JNS-BUS-MONTH", Org: "T", IssuedTo: "t@t",
					Edition: license.EditionBusiness, Features: license.BusinessFeatures, Exp: &end, GraceDays: 7,
					Term: license.TermSubscription, Issued: issued})
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			mgr := license.NewManager("", h.store, map[string]ed25519.PublicKey{"test": pub}, nil)
			h.server.License = mgr
			if _, err := mgr.Install(ctx, sign(now.Add(-40*24*time.Hour))); err != nil {
				t.Fatal(err)
			}
			clock := now
			renewed := sign(now.Add(-time.Minute))
			h.server.LicenseSync = license.NewSync(mgr, h.store, h.server.Cipher, license.SyncOptions{
				Now: func() time.Time { return clock },
				Transport: syncTransport(func(*http.Request) (*http.Response, error) {
					b, _ := json.Marshal(map[string]any{"license": renewed, "status": "active", "license_id": "JNS-BUS-MONTH",
						"subscription": license.Subscription{SchemaVersion: 1, LicenseID: "JNS-BUS-MONTH", BillingMode: "live", Status: "active",
							AutoRenew: !c.cancel, CancelAtPeriodEnd: c.cancel, PaidThrough: &end, VerifiedAt: now, FreshUntil: now.Add(6 * time.Hour), Revision: 1}})
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(b)), Header: http.Header{}}, nil
				}),
			})
			if !c.noSync {
				if err := h.server.LicenseSync.Configure(ctx, true, "secret", false); err != nil {
					t.Fatal(err)
				}
			}
			if !c.stale {
				// As in main: the state is reported during the sync itself too.
				mgr.OnRefresh(h.server.OnLicenseState)
			}
			if !c.noSync {
				if err := h.server.LicenseSync.Sync(ctx, true); err != nil && c.exp > 0 {
					t.Fatal(err)
				}
			}
			if c.stale {
				clock = now.Add(7 * time.Hour)
				mgr.OnRefresh(h.server.OnLicenseState)
			}
			for range 2 { // the hourly re-check
				if err := mgr.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
			}
			all := countTitles(t, h, h.user.ID, "Janus license")
			if c.want == "" && all != 0 {
				t.Fatalf("%d license alerts for a license that renews itself and synced a moment ago", all)
			}
			if c.want != "" && (all != 1 || countTitles(t, h, h.user.ID, c.want) != 1) {
				t.Fatalf("license alerts = %d, want one %q", all, c.want)
			}
			if c.want == "" {
				// The renewal breaks later: the alert was not used up.
				clock = now.Add(48 * time.Hour)
				if err := mgr.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
				if n := countTitles(t, h, h.user.ID, expires); n != 1 {
					t.Fatalf("alerts after the sync went stale = %d, want 1", n)
				}
			}
		})
	}
}
