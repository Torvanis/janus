package store

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Failed checks in a row are one count for all replicas: a blip that every
// replica sees at the same moment is one failure, later ones add up whichever
// replica sees them, and one success ends it. On SQLite, and on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestFailedChecksAreCountedTogether(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			check := UpstreamCheck(NewID())
			start := time.Now().UTC()
			for _, c := range []struct {
				by   string
				at   time.Duration
				want int
			}{
				{"a", 0, 1}, {"b", 10 * time.Second, 1}, {"c", 50 * time.Second, 1}, // one moment, three replicas
				{"b", 5 * time.Minute, 2}, {"a", 5*time.Minute + time.Second, 2},
				{"a", 10 * time.Minute, 3},
				{"a", 10*time.Minute + time.Second, 4}, // one replica never checks twice at once
			} {
				got, err := s.countFailedCheckAt(ctx, check, c.by, "down", sameCheckWithin, start.Add(c.at))
				if err != nil || got != c.want {
					t.Fatalf("%s after %s: %d, %v, want %d", c.by, c.at, got, err, c.want)
				}
			}
			if n, err := s.FailedChecks(ctx, check); n != 4 || err != nil {
				t.Fatalf("read %d, %v", n, err)
			}
			if failed, err := s.ClearFailedChecks(ctx, check); !failed || err != nil {
				t.Fatalf("one success: %v, %v", failed, err)
			}
			if n, _ := s.FailedChecks(ctx, check); n != 0 {
				t.Fatalf("%d after a success", n)
			}
			if failed, _ := s.ClearFailedChecks(ctx, check); failed {
				t.Fatal("a second success reports a recovery")
			}
			// Many at the same time: none is lost.
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := s.CountFailedCheck(ctx, check, "a", "down"); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if n, _ := s.FailedChecks(ctx, check); n != 8 {
				t.Fatalf("%d of 8 counted", n)
			}
		})
	}
}

func TestModelsByResponse(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			model := func() (*Upstream, string) {
				t.Helper()
				up, err := s.CreateUpstream(ctx, "u-"+NewID(), "openai_compatible", "http://x.invalid", "", "")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "m-"+up.ID, []string{"chat"}); err != nil {
					t.Fatal(err)
				}
				m, err := s.ModelByUpstreamAndName(ctx, up.ID, "m-"+up.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.SetModelStatus(ctx, m.ID, ModelEnabled); err != nil {
					t.Fatal(err)
				}
				return up, m.ID
			}
			up, down := model()
			_, fine := model()
			off, disabled := model()
			if err := s.UpdateUpstream(ctx, off.ID, "http://x.invalid", false, "", ""); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= NotRespondingAfter; i++ {
				if _, err := s.CountFailedCheck(ctx, UpstreamCheck(up.ID), "a", "down"); err != nil {
					t.Fatal(err)
				}
				r, d, err := s.ModelsByResponse(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if last := i == NotRespondingAfter; d[down] != last || r[down] == last || !r[fine] || d[fine] || r[disabled] || d[disabled] {
					t.Fatalf("after %d failures: down %v, responding %v, the other one %v, on a disabled upstream %v", i, d[down], r[down], r[fine], r[disabled])
				}
			}
		})
	}
}

// An alias with a fallback for an unreachable upstream still responds.
func TestManagedModelServesResponding(t *testing.T) {
	up := func(id string) bool { return id == "fb" }
	for trigger, want := range map[string]bool{FallbackTriggerUpstreamUnreachable: true, FallbackTriggerTargetUnavailable: false} {
		m := &ManagedModel{TargetModelID: "a", FallbackModelID: "fb", FallbackTriggers: []string{trigger}}
		if got := m.ServesResponding(up); got != want {
			t.Errorf("fallback on %s: %v", trigger, got)
		}
	}
}

// Failures counted for another address, for another key or before the upstream
// was turned off do not count for it any more; saving it unchanged keeps them.
func TestFailedChecksStartOverWithTheUpstream(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			up, err := s.CreateUpstream(ctx, "u-"+NewID(), "openai_compatible", "http://a.invalid", "", "")
			if err != nil {
				t.Fatal(err)
			}
			after := func(what string, want int, change func() error) {
				t.Helper()
				if _, err := s.ClearFailedChecks(ctx, UpstreamCheck(up.ID)); err != nil {
					t.Fatal(err)
				}
				if _, err := s.CountFailedCheck(ctx, UpstreamCheck(up.ID), "a", "down"); err != nil {
					t.Fatal(err)
				}
				if err := change(); err != nil {
					t.Fatal(err)
				}
				if n, err := s.FailedChecks(ctx, UpstreamCheck(up.ID)); n != want || err != nil {
					t.Errorf("%s: %d failed checks, %v, want %d", what, n, err, want)
				}
			}
			after("saved unchanged", 1, func() error { return s.UpdateUpstream(ctx, up.ID, "http://a.invalid/", true, "", "") })
			after("another address", 0, func() error { return s.UpdateUpstream(ctx, up.ID, "http://b.invalid", true, "", "") })
			after("another key", 0, func() error { return s.UpdateUpstream(ctx, up.ID, "http://b.invalid", true, "key", "k") })
			after("turned off", 0, func() error { return s.UpdateUpstream(ctx, up.ID, "http://b.invalid", false, "", "") })
			after("turned on", 0, func() error { return s.UpdateUpstream(ctx, up.ID, "http://b.invalid", true, "", "") })
			after("deleted", 0, func() error { return s.SoftDeleteUpstream(ctx, up.ID) })
		})
	}
}

// Two replicas check an upstream every two minutes, and nothing keeps their
// clocks together. "Three checks in a row" must take about as long as with one
// replica, whatever the time between them.
func TestAnOutageDoesNotCountFasterWithMoreReplicas(t *testing.T) {
	const every = 2 * time.Minute
	eachStore(t, func(t *testing.T, s *Store) {
		start := time.Now().UTC()
		for apart := time.Duration(0); apart < every; apart += 10 * time.Second {
			check, down := UpstreamCheck(NewID()), time.Duration(0)
			for at := time.Duration(0); down == 0; at += every {
				for i, by := range []string{"a", "b"} {
					seen := at + time.Duration(i)*apart
					n, err := s.countFailedCheckAt(context.Background(), check, by, "down", every*3/4, start.Add(seen))
					if err != nil {
						t.Fatal(err)
					}
					if n >= NotRespondingAfter && down == 0 {
						down = seen
					}
				}
			}
			if down < 2*every-every/4 || down > 2*every {
				t.Errorf("replicas %s apart: not responding after %s, with one replica after %s", apart, down, 2*every)
			}
		}
	})
}
