package store

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/capability"
)

// On SQLite, and on PostgreSQL when JANUS_ROLLUP_TEST_DATABASE_URL is set.
func TestVoiceSessionLifeCycle(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			// Eight calls begun at the same moment, two allowed; several
			// rounds, because a race does not show every time.
			var user *User
			var ids []string
			for range 12 {
				var err error
				if user, _, err = s.UpsertUserFromIdentity(ctx, "voice-"+NewID(), NewID()+"@example.com", "Voice", false, false); err != nil {
					t.Fatal(err)
				}
				var wg sync.WaitGroup
				var mu sync.Mutex
				ids = nil
				begin := make(chan struct{})
				for range 8 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-begin
						v := &VoiceSession{UserID: user.ID, RequestID: "r", UsageEventID: NewID(), Replica: "a"}
						ok, err := s.StartVoiceSession(ctx, v, 2)
						if err != nil {
							t.Error(err)
						}
						if ok {
							mu.Lock()
							ids = append(ids, v.ID)
							mu.Unlock()
						}
					}()
				}
				close(begin)
				wg.Wait()
				if len(ids) != 2 {
					t.Fatalf("%d calls admitted, want 2", len(ids))
				}
			}
			mine := func(list []*VoiceSession, err error) (out []*VoiceSession) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range list {
					if v.UserID == user.ID {
						out = append(out, v)
					}
				}
				return out
			}
			v := mine(s.RunningVoiceSessions(ctx))[0]
			v.TokensOut, v.CostNano, v.BilledMs, v.Snapshot = 5, 6, 7, "{}"
			if open, err := s.SaveVoiceSession(ctx, v); err != nil || !open {
				t.Fatal(open, err)
			}
			got := mine(s.RunningVoiceSessions(ctx))
			if len(got) != 2 || got[0].TokensOut+got[1].TokensOut != 5 || got[0].BilledMs+got[1].BilledMs != 7 {
				t.Fatalf("running: %+v", got)
			}
			// It does not end before its usage event exists.
			if err := s.EndVoiceSession(ctx, v.ID, v.UsageEventID); err != nil {
				t.Fatal(err)
			}
			if n := len(mine(s.RunningVoiceSessions(ctx))); n != 2 {
				t.Fatalf("%d running; ended without a usage event", n)
			}
			if err := s.InsertUsageEvent(ctx, &UsageEvent{ID: v.UsageEventID, UserID: user.ID, Modality: "realtime", HTTPStatus: 101}); err != nil {
				t.Fatal(err)
			}
			if err := s.EndVoiceSession(ctx, v.ID, v.UsageEventID); err != nil {
				t.Fatal(err)
			}
			if n := len(mine(s.RunningVoiceSessions(ctx))); n != 1 {
				t.Fatalf("%d running after one ended", n)
			}
			// A replica that went silent frees the slot and leaves the record.
			other := ids[0]
			if other == v.ID {
				other = ids[1]
			}
			if err := s.exec(ctx, `UPDATE voice_session SET seen_at = ? WHERE id = ?`, FormatTime(nowUTC().Add(-time.Minute)), other); err != nil {
				t.Fatal(err)
			}
			if lost := mine(s.LostVoiceSessions(ctx)); len(lost) != 1 || lost[0].ID != other {
				t.Fatalf("lost: %+v", lost)
			}
			if ok, err := s.StartVoiceSession(ctx, &VoiceSession{UserID: user.ID}, 1); err != nil || !ok {
				t.Fatalf("a lost call still counts: %v %v", ok, err)
			}
			if err := s.exec(ctx, `UPDATE voice_session SET ended_at = ? WHERE id = ?`, FormatTime(nowUTC().Add(-VoiceSessionKeep-time.Hour)), v.ID); err != nil {
				t.Fatal(err)
			}
			if n, err := s.PruneVoiceSessions(ctx); err != nil || n != 1 {
				t.Fatalf("pruned %d, %v", n, err)
			}
			p := &SecgwPolicy{Name: "p" + NewID(), Enabled: true, RefuseVoice: true, Checks: []SecgwCheck{{Kind: SecgwCheckSecrets, Enabled: true, Mode: SecgwModeObserve, Direction: SecgwDirectionBoth}}}
			if err := s.CreateSecgwPolicy(ctx, p); err != nil {
				t.Fatal(err)
			}
			if got, err := s.SecgwPolicyByID(ctx, p.ID); err != nil || !got.RefuseVoice {
				t.Fatalf("refuse_voice was not kept: %+v %v", got, err)
			}
		})
	}
}

// The name says "voice"; an administrator who said otherwise is believed.
func TestDiscoveryKeepsTheAdministratorsWordOnVoiceModels(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	up, err := s.CreateUpstream(ctx, "up", "openai_compatible", "http://example.invalid", "", "")
	if err != nil {
		t.Fatal(err)
	}
	find := func() *Model {
		t.Helper()
		m, err := s.ModelByUpstreamAndName(ctx, up.ID, "gpt-live-notes")
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	discover := func() {
		t.Helper()
		if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "gpt-live-notes", adapter.GuessModalities("gpt-live-notes")); err != nil {
			t.Fatal(err)
		}
	}
	discover()
	if m := find(); len(m.Modalities) != 1 || m.Modalities[0] != adapter.ModalityRealtime {
		t.Fatalf("modalities %v", m.Modalities)
	}
	var state capability.State
	if err := json.Unmarshal([]byte(`{"admin":{"`+adapter.CapOutText+`":{"value":true},"`+adapter.CapOutAudio+`":{"value":false}}}`), &state); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(state)
	if err := s.exec(ctx, `UPDATE model SET capabilities_json = ? WHERE id = ?`, string(raw), find().ID); err != nil {
		t.Fatal(err)
	}
	discover()
	if m := find(); len(m.Modalities) != 1 || m.Modalities[0] != adapter.ModalityChat {
		t.Fatalf("the administrator's setting was overridden: %v", m.Modalities)
	}
}

// Several replicas see the same silent call: one of them gets its record, the
// replica that carried it can no longer write to it, and a call that showed
// life after it was read is left alone.
func TestClaimVoiceSession(t *testing.T) {
	ctx := context.Background()
	for name, s := range reportEquivalenceStores(t) {
		t.Run(name, func(t *testing.T) {
			v := &VoiceSession{ServiceTokenID: "svc-" + NewID(), UsageEventID: NewID(), Replica: "a", ModelID: "first", UpstreamID: "up-1"}
			if ok, err := s.StartVoiceSession(ctx, v, 2); err != nil || !ok {
				t.Fatal(ok, err)
			}
			read := func() *VoiceSession {
				t.Helper()
				list, err := s.voiceSessions(ctx, `id = ?`, v.ID)
				if err != nil || len(list) != 1 {
					t.Fatal(list, err)
				}
				return list[0]
			}
			seen := read()
			time.Sleep(2 * time.Millisecond)
			v.ModelID, v.ModelName, v.UpstreamID, v.TokensOut = "second", "Second", "up-2", 9
			if open, err := s.SaveVoiceSession(ctx, v); err != nil || !open {
				t.Fatal(open, err)
			}
			if got := read(); got.ModelID != "second" || got.ModelName != "Second" || got.UpstreamID != "up-2" {
				t.Errorf("the model that took over was not saved: %+v", got)
			}
			if ok, err := s.ClaimVoiceSession(ctx, seen, "b"); err != nil || ok {
				t.Fatalf("a call that is alive was taken: %v %v", ok, err)
			}
			seen = read()
			var wg sync.WaitGroup
			var won atomic.Int32
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ok, err := s.ClaimVoiceSession(ctx, seen, "b")
					if err != nil {
						t.Error(err)
					}
					if ok {
						won.Add(1)
					}
				}()
			}
			wg.Wait()
			if won.Load() != 1 {
				t.Errorf("%d replicas took it", won.Load())
			}
			v.TokensOut = 10
			if open, err := s.SaveVoiceSession(ctx, v); err != nil || open {
				t.Errorf("the first replica still writes to it: %v %v", open, err)
			}
			if got := read(); got.TokensOut != 9 {
				t.Errorf("tokens %d", got.TokensOut)
			}
			// Over for the caller, not yet in the log: not running, not gone.
			w := &VoiceSession{ServiceTokenID: v.ServiceTokenID, UsageEventID: NewID(), Replica: "a"}
			if ok, err := s.StartVoiceSession(ctx, w, 9); err != nil || !ok {
				t.Fatal(ok, err)
			}
			listed := func() bool {
				t.Helper()
				running, err := s.RunningVoiceSessions(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return slices.ContainsFunc(running, func(r *VoiceSession) bool { return r.ID == w.ID })
			}
			// While the provider closes it, its usage counts, but it takes
			// no room.
			if err := s.CloseVoiceSession(ctx, w); err != nil {
				t.Fatal(err)
			}
			if !listed() {
				t.Error("the usage of a call that is being closed is not counted")
			}
			if ok, err := s.StartVoiceSession(ctx, &VoiceSession{ServiceTokenID: v.ServiceTokenID, Replica: "a"}, 2); err != nil || !ok {
				t.Errorf("a call that is being closed takes room: %v %v", ok, err)
			}
			w.CloseReason = "completed"
			if _, err := s.SaveVoiceSession(ctx, w); err != nil {
				t.Fatal(err)
			}
			if err := s.CloseVoiceSession(ctx, w); err != nil {
				t.Fatal(err)
			}
			if listed() {
				t.Error("a finished call counts as running")
			}
		})
	}
}
