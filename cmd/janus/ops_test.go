package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/config"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

// The health probe reads JANUS_TLS_SELF_SIGNED the way the server does.
func TestHealthProbeReadsTheSelfSignedSwitchLikeTheServer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	t.Setenv("JANUS_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	for _, v := range []string{"true", "1", "yes", "on"} {
		t.Setenv("JANUS_LISTEN_ADDR", strings.TrimPrefix(srv.URL, "https://"))
		t.Setenv("JANUS_TLS_SELF_SIGNED", v)
		c, err := config.Load()
		if err != nil || !c.TLSSelfSigned {
			t.Fatalf("server side %q: %v", v, err)
		}
		err = healthProbe()
		t.Logf("JANUS_TLS_SELF_SIGNED=%s: server serves TLS, probe error: %v", v, err)
		if v == "true" && err != nil {
			t.Fatal("control failed")
		}
		if err != nil {
			t.Errorf("the liveness probe fails on a healthy server with %q", v)
		}
	}
}

// Alerts state quota figures in the unit people set them in; the webhook keeps
// the raw figures and names their unit.
func TestQuotaAlertUnits(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMigratedSQLite(ctx, filepath.Join(t.TempDir(), "j.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	u, _, err := db.UpsertUserFromIdentity(ctx, "s", "a@example.com", "A", false, false)
	if err != nil {
		t.Fatal(err)
	}
	payloads := make(chan map[string]any, 10)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var p struct {
			Data map[string]any `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		payloads <- p.Data
	}))
	defer hook.Close()
	if err := db.CreateAlertRule(ctx, &store.AlertRule{Trigger: "all", Severity: "info", Channels: []string{"webhook"}, WebhookURL: hook.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	d := alerting.New(db, alerting.SMTPConfig{}, nil, telemetry.New("t", "t"), slog.Default())
	for _, c := range []struct {
		metric         string
		current, limit int64
		want, unit     string
	}{
		{store.MetricCostUSD, 40_000_000_000, 50_000_000_000, "Used $40.00 of $50.00 (spend, ", "nano_usd"},
		{store.MetricVideoMinutes, 270, 300, "Used 4.5 of 5 (video minutes, ", "seconds"},
		{store.MetricRequests, 800, 1000, "Used 800 of 1000 (requests, ", "count"},
	} {
		quotaNotifier(d)(ctx, quota.ThresholdEvent{Quota: &store.Quota{ID: "q", SubjectType: "user", SubjectID: u.ID, Metric: c.metric, Window: store.WindowDaily},
			Threshold: 80, Current: c.current, Limit: c.limit, ResetAt: time.Now()})
		d.Drain(ctx)
		ns, _, err := db.ListNotifications(ctx, u.ID, false, 50)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(ns, func(n *store.Notification) bool { return strings.HasPrefix(n.Body, c.want) }) {
			t.Errorf("%s: no alert starts with %q (newest: %q)", c.metric, c.want, ns[0].Body)
		}
		got := <-payloads
		if got["unit"] != c.unit || got["current"] != float64(c.current) || got["limit"] != float64(c.limit) {
			t.Errorf("%s: webhook data %v, want the raw figures in %s", c.metric, got, c.unit)
		}
	}
}
