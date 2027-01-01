package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice/chatgpt"
)

// --- calls whose replica was lost ------------------------------------------------

// voiceRecoverEvery is how often a replica looks for abandoned calls.
const voiceRecoverEvery = 15 * time.Second

// StartVoiceRecovery records calls whose replica died: their session records
// hold the usage up to a few seconds before. It also removes old records.
func (s *Server) StartVoiceRecovery(ctx context.Context) {
	go func() {
		tick := time.NewTicker(voiceRecoverEvery)
		defer tick.Stop()
		for n := 1; ; n++ {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			s.RecoverVoiceSessions(ctx)
			if n%240 == 0 {
				if _, err := s.Store.PruneVoiceSessions(ctx); err != nil {
					s.Logger.WarnContext(ctx, "prune voice sessions", "error", err.Error())
				}
			}
		}
	}()
}

// RecoverVoiceSessions writes the usage events of abandoned calls. A call
// counts as abandoned when it looked so twice in a row without a sign of life
// in between: right after a database outage every running call looks
// abandoned once.
func (s *Server) RecoverVoiceSessions(ctx context.Context) {
	lost, err := s.Store.LostVoiceSessions(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "look for abandoned voice calls", "error", err.Error())
		return
	}
	s.voice.mu.Lock()
	before := s.voice.lost
	s.voice.lost = make(map[string]time.Time, len(lost))
	for _, v := range lost {
		s.voice.lost[v.ID] = v.SeenAt
	}
	s.voice.mu.Unlock()
	for _, v := range lost {
		if seen, ok := before[v.ID]; ok && seen.Equal(v.SeenAt) {
			if err := s.recoverVoiceSession(ctx, v); err != nil {
				s.Logger.WarnContext(ctx, "record abandoned voice call", "error", err.Error(), "request_id", v.RequestID)
			}
		}
	}
}

func (s *Server) recoverVoiceSession(ctx context.Context, v *store.VoiceSession) error {
	host, _ := os.Hostname()
	if mine, err := s.Store.ClaimVoiceSession(ctx, v, host); err != nil || !mine {
		return err // it came back, or another replica has it
	}
	var snap voiceSnapshot
	if v.Snapshot == "" {
		// Lost before the first save: the provider was not even connected.
		return s.Store.DropVoiceSession(ctx, v.ID)
	}
	if err := json.Unmarshal([]byte(v.Snapshot), &snap); err != nil || snap.Event == nil {
		return fmt.Errorf("read session record: %w", err)
	}
	e := snap.Event
	e.GroupIDs = snap.GroupIDs
	// Dated like every call, by its end: the last sign of life.
	e.CreatedAt = v.SeenAt
	if v.CloseReason == "" || v.CloseReason == store.VoiceClosing {
		e.FinishReason, e.ErrorCode = voiceReplicaLost, CodeUpstreamInterrupted
	} else {
		e.FinishReason = v.CloseReason
	}
	subject := quota.ServiceTokenSubject(e.ServiceTokenID)
	if e.ServiceTokenID == "" {
		subject = quota.UserSubject(e.UserID, splitIDs(e.TeamIDs))
	}
	used := quota.Delta{TokensIn: e.TokensIn, TokensOut: e.TokensOut, CostNano: e.CostNano, Requests: 1}
	if e.ChatSubcall {
		used.Requests = 0
	}
	// The counters of the period the call was in, with the event (recordEvent).
	ledger, err := s.Quota.LedgerAdds(ctx, subject, e.ModelID, used, e.CreatedAt, e.ManagedModelID, e.ServedManagedModelID)
	if err != nil {
		s.Logger.WarnContext(ctx, "read quota rules for a usage event", "error", err.Error(), "request_id", e.RequestID)
	}
	e.Ledger = ledger
	// A replica that died doing this may have written it already.
	inserted, err := s.Store.InsertLateUsageEvent(ctx, e)
	if !inserted {
		s.Quota.ForgetCounters() // LedgerAdds counted a call that is not new
	}
	if err != nil {
		return fmt.Errorf("insert usage event: %w", err)
	}
	if inserted {
		if err := s.Quota.Recorded(ctx, subject, e.ModelID, used, e.Ledger, e.ManagedModelID, e.ServedManagedModelID); err != nil {
			s.Logger.ErrorContext(ctx, "record quota consumption", "error", err.Error(), "request_id", e.RequestID)
		}
		s.Metrics.VoiceCallsEnded.WithLabelValues(voiceReplicaLost).Inc()
		s.Logger.InfoContext(ctx, "recorded a voice call whose replica was lost", "request_id", e.RequestID, "replica", v.Replica, "last_seen", v.SeenAt)
	}
	return s.Store.EndVoiceSession(ctx, v.ID, e.ID)
}

func splitIDs(csv string) []string {
	if csv == "" {
		return nil
	}
	return strings.Split(csv, ",")
}

// --- settings ----------------------------------------------------------------------

type adminVoiceDocument struct {
	Setting store.VoiceSetting `json:"setting"`
	// Defaults are the values with nothing saved, for the form's reset.
	Defaults  store.VoiceSetting `json:"defaults"`
	UpdatedAt *time.Time         `json:"updated_at,omitempty"`
	// Running is how many calls all replicas carry right now, and Models
	// how many voice models are turned on (0: voice is off).
	Running int `json:"running"`
	Models  int `json:"models"`
	// ChatGPTPlan reports whether this build can make calls on ChatGPT
	// plans at all.
	ChatGPTPlan bool `json:"chatgpt_plan_supported"`
}

func (s *Server) mountVoiceAdminRoutes(r chi.Router) {
	r.Get("/admin/voice", s.handleGetAdminVoice)
	r.Put("/admin/voice", s.handlePutAdminVoice)
}

func (s *Server) handleGetAdminVoice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	setting, updated, err := s.Store.VoiceSetting(ctx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	running, err := s.Store.RunningVoiceSessions(ctx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	models, err := s.Store.ListModels(ctx, store.ModelFilter{Status: store.ModelEnabled})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	doc := adminVoiceDocument{Setting: setting, Defaults: store.DefaultVoiceSetting(), Running: len(running),
		ChatGPTPlan: chatgpt.Supported && !s.Config.Offline}
	for _, m := range models {
		if relayable(m) {
			doc.Models++
		}
	}
	if !updated.IsZero() {
		doc.UpdatedAt = &updated
	}
	WriteJSON(w, http.StatusOK, doc)
}

func (s *Server) handlePutAdminVoice(w http.ResponseWriter, r *http.Request) {
	before, _, err := s.Store.VoiceSetting(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	body := before // a field left out keeps its value
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.ChatGPTPlan && !before.ChatGPTPlan && (!chatgpt.Supported || s.Config.Offline) {
		WriteError(w, r, ErrInvalidRequest("Voice calls on ChatGPT plans are not available on this installation: not in the FIPS edition, and not offline.").WithParam("chatgpt_plan"))
		return
	}
	if err := s.Store.PutVoiceSetting(r.Context(), body); err != nil {
		var invalid *store.ValidationError
		if errors.As(err, &invalid) {
			WriteError(w, r, ErrInvalidRequest(invalid.Message+".").WithParam(invalid.Field))
			return
		}
		WriteError(w, r, err)
		return
	}
	s.configCache.entries.Delete("voice_setting")
	s.audit(r, "voice.configure", "system_setting", store.SettingVoice, before, body)
	s.handleGetAdminVoice(w, r)
}
