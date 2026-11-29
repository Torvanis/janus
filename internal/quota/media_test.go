package quota

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// mediaStore is a SQLite store, or the PostgreSQL database named by
// JANUS_TEST_QUOTA_POSTGRES (the row locks and SQL differ there).
func mediaStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("JANUS_TEST_QUOTA_POSTGRES")
	if dsn == "" {
		return newEngineStore(t)
	}
	s, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mediaUser(t *testing.T, s *store.Store, name string) *store.User {
	t.Helper()
	name += "-" + store.NewID()[:8] // unique on a shared database
	u, _, err := s.UpsertUserFromIdentity(context.Background(), name, name+"@example.com", name, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mediaQuota(t *testing.T, s *store.Store, subjectType, subjectID, metric string, limit int64) *store.Quota {
	t.Helper()
	q := &store.Quota{SubjectType: subjectType, SubjectID: subjectID, Metric: metric, Window: store.WindowDaily, Limit: limit, BreachBehavior: store.BreachLetFinish}
	if err := s.CreateQuota(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	return q
}

// Media quotas count what usage events say was made, per kind and measure.
func TestMediaMetricsSumTheirKindOnly(t *testing.T) {
	s := mediaStore(t)
	ctx := context.Background()
	u := mediaUser(t, s, "sum")
	now := time.Now().UTC()
	for _, e := range []*store.UsageEvent{
		{UserID: u.ID, ModelID: "img", MediaKind: store.MediaKindImage, MediaCount: 3, CostNano: 30, CreatedAt: now},
		{UserID: u.ID, ModelID: "vid", MediaKind: store.MediaKindVideo, MediaCount: 1, MediaSeconds: 8.4, CostNano: 800, CreatedAt: now},
		{UserID: u.ID, ModelID: "vid", MediaKind: store.MediaKindVideo, MediaCount: 0, CostNano: 0, CreatedAt: now}, // a job start
		{UserID: u.ID, ModelID: "tts", MediaKind: store.MediaKindSound, MediaCount: 1, MediaSeconds: 12, CostNano: 5, CreatedAt: now},
		{UserID: u.ID, ModelID: "stt", MediaKind: store.MediaKindTranscription, MediaCount: 1, MediaSeconds: 90, CostNano: 7, CreatedAt: now},
		{UserID: u.ID, ModelID: "chat", TokensIn: 100, CostNano: 1000, CreatedAt: now},
	} {
		if err := s.InsertUsageEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	e := NewEngine(s)
	want := map[string]int64{
		store.MetricImageCount: 3, store.MetricImageCostUSD: 30,
		store.MetricVideoCount: 1, store.MetricVideoMinutes: 8, store.MetricVideoCostUSD: 800,
		store.MetricSoundCount: 1, store.MetricSoundMinutes: 12, store.MetricSoundCostUSD: 5,
		store.MetricTranscriptionMinutes: 90, store.MetricTranscriptionCostUSD: 7,
		store.MetricCostUSD: 1842,
	}
	for metric, v := range want {
		q := mediaQuota(t, s, "user", u.ID, metric, 1_000_000)
		st, err := e.StatusFor(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if st.Current != v {
			t.Errorf("%s = %d, want %d", metric, st.Current, v)
		}
	}
}

// A media request reserves what it plans to make; one that would pass the
// limit is refused up front, and released holds give the room back. Text
// requests never see media quotas.
func TestMediaReserveRefusesOverLimitAndReleases(t *testing.T) {
	s := mediaStore(t)
	ctx := context.Background()
	u := mediaUser(t, s, "reserve")
	q := mediaQuota(t, s, "user", u.ID, store.MetricImageCount, 4)
	if err := s.InsertUsageEvent(ctx, &store.UsageEvent{UserID: u.ID, MediaKind: store.MediaKindImage, MediaCount: 2}); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(s)
	sub := UserSubject(u.ID, nil)
	d, err := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindImage, Count: 2}, "a", time.Minute)
	if err != nil || !d.Allowed {
		t.Fatalf("2 recorded + 2 asked of 4: %+v %v", d, err)
	}
	d, err = e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindImage, Count: 1}, "b", time.Minute)
	if err != nil || d.Allowed || d.Breached.Quota.ID != q.ID || d.Breached.Current != 4 || d.Asked != 1 {
		t.Fatalf("over the limit with a hold in flight: %+v %v", d, err)
	}
	// Another kind is not limited by an image quota.
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindVideo, Count: 1, Seconds: 8}, "v", time.Minute); !d.Allowed {
		t.Fatal("a video was limited by an image quota")
	}
	// Text requests pass even with the image quota full.
	if d, err := e.Check(ctx, sub, ""); err != nil || !d.Allowed {
		t.Fatalf("a chat request was refused by a media quota: %+v %v", d, err)
	}
	if err := e.Release(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindImage, Count: 2}, "c", time.Minute); !d.Allowed {
		t.Fatal("a released hold did not give its room back")
	}
	// A request for more than the whole limit never fits.
	_ = e.Release(ctx, "c")
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindImage, Count: 5}, "d", time.Minute); d.Allowed {
		t.Fatal("5 images fit a limit of 4")
	}
	// Expired holds count for nothing.
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindImage, Count: 2}, "e", -time.Second); !d.Allowed {
		t.Fatal("reserve with an expired hold")
	}
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindImage, Count: 2}, "f", time.Minute); !d.Allowed {
		t.Fatal("an expired hold still counted")
	}
}

// Spend and time quotas: a planned cost or length that would pass the limit
// is refused, and a spend that cannot be priced up front (0) passes until
// the quota is used up — a $0 model simply never fills a spend quota.
func TestMediaReserveTimeAndSpend(t *testing.T) {
	s := mediaStore(t)
	ctx := context.Background()
	u := mediaUser(t, s, "time")
	mediaQuota(t, s, "user", u.ID, store.MetricVideoMinutes, 60) // one minute, in seconds
	mediaQuota(t, s, "user", u.ID, store.MetricVideoCostUSD, 1000)
	e := NewEngine(s)
	sub := UserSubject(u.ID, nil)
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindVideo, Count: 1, Seconds: 50}, "a", time.Minute); !d.Allowed {
		t.Fatal("50 s of 60")
	}
	d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindVideo, Count: 1, Seconds: 20}, "b", time.Minute)
	if d.Allowed || d.Breached.Quota.Metric != store.MetricVideoMinutes || d.Asked != 20 {
		t.Fatalf("70 s of 60 = %+v", d)
	}
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindVideo, Count: 1, Seconds: 5, CostNano: 2000}, "c", time.Minute); d.Allowed || d.Breached.Quota.Metric != store.MetricVideoCostUSD {
		t.Fatalf("spend over the limit = %+v", d)
	}
	if d, _ := e.Reserve(ctx, sub, "", Media{Kind: store.MediaKindVideo, Count: 1, Seconds: 5}, "d", time.Minute); !d.Allowed {
		t.Fatal("an unpriced plan was refused by an unused spend quota")
	}
}

// No double spend: many requests racing for the last units of a quota get
// exactly the units there are.
func TestMediaReserveConcurrentNoDoubleSpend(t *testing.T) {
	s := mediaStore(t)
	ctx := context.Background()
	u := mediaUser(t, s, "race")
	mediaQuota(t, s, "user", u.ID, store.MetricVideoCount, 5)
	engines := []*Engine{NewEngine(s), NewEngine(s), NewEngine(s)} // replicas
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			d, err := engines[i%3].Reserve(ctx, UserSubject(u.ID, nil), "", Media{Kind: store.MediaKindVideo, Count: 1}, store.NewID(), time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			if d.Allowed {
				ok.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 5 {
		t.Fatalf("%d of 24 racing requests got a video, want exactly 5", ok.Load())
	}
}

// Team media quotas count what the team's members made.
func TestMediaReserveTeamQuota(t *testing.T) {
	s := mediaStore(t)
	ctx := context.Background()
	u := mediaUser(t, s, "teamer")
	team, err := s.CreateTeam(ctx, "Studio "+u.ID, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	mediaQuota(t, s, "team", team.ID, store.MetricSoundCount, 2)
	if err := s.InsertUsageEvent(ctx, &store.UsageEvent{UserID: u.ID, TeamIDs: team.ID, MediaKind: store.MediaKindSound, MediaCount: 2}); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(s)
	d, _ := e.Reserve(ctx, UserSubject(u.ID, []string{team.ID}), "", Media{Kind: store.MediaKindSound, Count: 1, Seconds: 5}, "t", time.Minute)
	if d.Allowed || d.Breached.Quota.SubjectType != "team" || d.Asked != 0 && d.Breached.Current != 2 {
		t.Fatalf("team sound quota used up = %+v", d)
	}
}
