package discovery_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/alerting"
	"github.com/torvanis/janus/internal/discovery"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/telemetry"
)

// Janus is restarted during an outage, the upstream recovers, and a second
// outage starts within 24 hours: it must be announced.
func TestOutageAfterARestartDuringTheLastOneIsAnnounced(t *testing.T) {
	for _, restart := range []bool{false, true} {
		h := newHarness(t)
		ctx := context.Background()
		admin, _, err := h.store.UpsertUserFromIdentity(ctx, "admin-sub", "admin@example.com", "Admin", true, false)
		if err != nil {
			t.Fatal(err)
		}
		up := h.createUpstream(t, "u")
		h.provider.set(http.StatusInternalServerError)
		for i := 0; i < 3; i++ {
			h.svc.RunFor(ctx, up)
		}
		svc := h.svc
		if restart {
			l := slog.New(slog.NewTextHandler(io.Discard, nil))
			m := telemetry.New("test", "test")
			svc = discovery.New(h.store, h.cipher, h.server.Client(), m, alerting.New(h.store, alerting.SMTPConfig{}, h.server.Client(), m, l), l, time.Hour)
		}
		h.provider.set(http.StatusOK, "gpt-a")
		svc.RunFor(ctx, up)
		h.provider.set(http.StatusInternalServerError)
		for i := 0; i < 3; i++ {
			svc.RunFor(ctx, up)
		}
		notes, _, err := h.store.ListNotifications(ctx, admin.ID, false, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, x := range notes {
			if strings.Contains(x.Title, "unreachable") {
				n++
			}
		}
		t.Logf("restart during the first outage: %v, alerts for two outages: %d", restart, n)
		if !restart && n != 2 {
			t.Fatal("control failed")
		}
		if restart && n != 2 {
			t.Fatalf("the second outage was not announced (alerts = %d)", n)
		}
	}
}

// An upstream that stays down is announced again once the 24-hour claim on the
// first alert has run out, and once only.
func TestLongOutageIsAnnouncedAgain(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin, _, err := h.store.UpsertUserFromIdentity(ctx, "admin-sub", "admin@example.com", "Admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	up := h.createUpstream(t, "u")
	h.provider.set(http.StatusInternalServerError)
	for i := 0; i < 3; i++ {
		h.svc.RunFor(ctx, up)
	}
	// 24 hours later the claim has run out.
	if ok, err := h.store.ReleaseAlert(ctx, "upstream_down:"+up.ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for i := 0; i < 5; i++ {
		h.svc.RunFor(ctx, up)
	}
	notes, _, err := h.store.ListNotifications(ctx, admin.ID, false, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, x := range notes {
		if strings.Contains(x.Title, "unreachable") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("alerts = %d, want 2", n)
	}
}

type noRoute struct{ open bool }

func (n *noRoute) RoundTrip(r *http.Request) (*http.Response, error) {
	if n.open {
		return http.DefaultTransport.RoundTrip(r)
	}
	return nil, errors.New("connect: no route to host")
}

// replicas is one upstream checked by a replica that is well and one whose way
// to the provider can be cut.
func replicas(t *testing.T) (h *harness, way *noRoute, up *store.Upstream, restart func() *discovery.Service, alerts func() (everyone, one int)) {
	t.Helper()
	h = newHarness(t)
	ctx := t.Context()
	admin, _, err := h.store.UpsertUserFromIdentity(ctx, "admin-sub", "admin@example.com", "Admin", true, false)
	if err != nil {
		t.Fatal(err)
	}
	h.provider.set(http.StatusOK, "gpt-a")
	way = &noRoute{open: true}
	restart = func() *discovery.Service {
		l := slog.New(slog.NewTextHandler(io.Discard, nil))
		m := telemetry.New("test", "test")
		return discovery.New(h.store, h.cipher, &http.Client{Transport: way}, m, alerting.New(h.store, alerting.SMTPConfig{}, h.server.Client(), m, l), l, time.Hour)
	}
	return h, way, h.createUpstream(t, "u"), restart, func() (everyone, one int) {
		t.Helper()
		notes, _, err := h.store.ListNotifications(ctx, admin.ID, false, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range notes {
			switch {
			case strings.HasSuffix(x.Title, "is unreachable from one Janus replica"):
				one++
			case strings.HasSuffix(x.Title, "is unreachable"):
				everyone++
			}
		}
		return everyone, one
	}
}

// One replica loses its way to a provider (node network, DNS, an egress rule)
// while another one still reaches it: administrators are told, once per
// outage, and Chat keeps offering the models.
func TestUpstreamOneReplicaCannotReachIsAnnouncedOnce(t *testing.T) {
	h, way, up, restart, alerts := replicas(t)
	ctx := t.Context()
	cut := restart()
	round := func(n int) {
		t.Helper()
		for range n {
			if res := cut.RunFor(ctx, up); (res.Error == "") != way.open {
				t.Fatalf("the replica's way is open: %v, its check: %q", way.open, res.Error)
			}
			if res := h.svc.RunFor(ctx, up); res.Error != "" {
				t.Fatal(res.Error)
			}
		}
	}
	want := func(when string, one int) {
		t.Helper()
		if everyone, got := alerts(); everyone != 0 || got != one {
			t.Fatalf("%s: %d alerts for everyone and %d for one replica, want 0 and %d", when, everyone, got, one)
		}
	}
	round(1)
	way.open = false
	round(2)
	want("two failures", 0)
	round(1)
	want("three failures", 1)
	if n, err := h.store.FailedChecks(ctx, store.UpstreamCheck(up.ID)); err != nil || n >= store.NotRespondingAfter {
		t.Fatalf("Chat hides the models a healthy replica serves: %d, %v", n, err)
	}
	round(6)
	want("nine failures", 1)
	cut = restart()
	round(5)
	want("restarted, still cut off", 1)
	way.open = true
	round(1)
	way.open = false
	round(5)
	want("a second outage", 2)
}

// An outage for everyone is one alert, also when a replica was cut off before
// and when the replicas come back one after the other.
func TestOutageForEveryoneIsAnnouncedOnce(t *testing.T) {
	h, way, up, restart, alerts := replicas(t)
	ctx := t.Context()
	cut := restart()
	both := func(n int) {
		for range n {
			cut.RunFor(ctx, up)
			h.svc.RunFor(ctx, up)
		}
	}
	want := func(when string, everyone, one int) {
		t.Helper()
		if e, o := alerts(); e != everyone || o != one {
			t.Fatalf("%s: %d alerts for everyone and %d for one replica, want %d and %d", when, e, o, everyone, one)
		}
	}
	both(1)
	h.provider.set(http.StatusInternalServerError)
	both(6)
	want("down for everyone", 1, 0)
	h.provider.set(http.StatusOK, "gpt-a")
	way.open = false
	both(1) // the other replica is one check behind
	way.open = true
	both(1)
	want("back", 1, 0)

	way.open = false
	both(3)
	want("one cut off", 1, 1)
	h.provider.set(http.StatusInternalServerError)
	both(4)
	want("then down for everyone", 2, 1)
	h.provider.set(http.StatusOK, "gpt-a")
	way.open = true
	both(1)
	way.open = false
	both(3)
	want("cut off again after all was well", 2, 2)
}

// Editing the upstream starts the shared count over. That is no sign that
// another replica reaches it.
func TestEditingAnUpstreamDuringAnOutageIsNotACutOffReplica(t *testing.T) {
	h, _, up, _, alerts := replicas(t)
	ctx := t.Context()
	h.svc.RunFor(ctx, up)
	h.provider.set(http.StatusInternalServerError)
	h.svc.RunFor(ctx, up)
	h.svc.RunFor(ctx, up)
	if _, err := h.store.ClearFailedChecks(ctx, store.UpstreamCheck(up.ID)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.svc.RunFor(ctx, up)
	}
	if everyone, one := alerts(); everyone != 1 || one != 0 {
		t.Fatalf("%d alerts for everyone and %d for one replica, want 1 and 0", everyone, one)
	}
}

// An administrator presses Check now several times while the upstream is down
// for everyone. The replica that answers sees failures the other one counted
// already. That is no sign that the other one reaches the upstream.
func TestCheckingAgainDuringAnOutageIsNotACutOffReplica(t *testing.T) {
	h, _, up, restart, alerts := replicas(t)
	ctx := t.Context()
	other := restart()
	h.svc.RunFor(ctx, up)
	other.RunFor(ctx, up)
	h.provider.set(http.StatusInternalServerError)
	other.RunFor(ctx, up)
	for range 5 {
		h.svc.RunFor(ctx, up)
	}
	if everyone, one := alerts(); everyone != 0 || one != 0 {
		t.Fatalf("%d alerts for everyone and %d for one replica after one failed check, want none", everyone, one)
	}
	for range 2 {
		other.RunFor(ctx, up)
	}
	if everyone, one := alerts(); everyone != 1 || one != 0 {
		t.Fatalf("%d alerts for everyone and %d for one replica, want 1 and 0", everyone, one)
	}
}
