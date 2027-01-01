package httpapi

import (
	"context"
	"errors"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Calling again after the connection was lost. A
// chat has one call at a time, and a line that died without a word is only
// noticed by an unanswered ping. So the ticket for a new call knocks at the
// old one, through the database, because another replica may have it. The
// replica that has it looks: a page sends about 25 pieces of sound a second,
// also when muted, and its browser answers a ping, also while a phone call has
// the microphone. When neither comes and the same sign-in session knocks, the
// old call is over. A call that is alive, or another session's, stays. A
// replica that does not answer at all, and has stopped writing to the call,
// is dead, and the call is recorded as every lost call is (voice_admin.go).

// callAgain reports whether a chat is free for a new call, after ending a call
// of the same sign-in session that has lost its browser.
func (s *Server) callAgain(ctx context.Context, conversationID, userID, sessionID string) (bool, error) {
	old, err := s.Store.ChatVoiceCall(ctx, conversationID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	timing := s.voiceTiming()
	if err := s.Store.KnockVoiceCall(ctx, old.ID, userID, sessionID, time.Now().Add(2*timing.lost)); err != nil {
		return false, err
	}
	defer func() {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := s.Store.AnswerVoiceKnock(bg, old.ID); err != nil {
			s.Logger.WarnContext(ctx, "voice: remove a knock", "error", err.Error())
		}
	}()
	look := time.NewTicker(timing.knock / 4)
	defer look.Stop()
	for since := time.Now(); ; {
		// The knock first: a call that ends leaves it.
		knock, err := s.Store.VoiceCallKnock(ctx, old.ID)
		if err != nil {
			return false, err
		}
		now, err := s.Store.ChatVoiceCall(ctx, conversationID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return true, nil
		case err != nil:
			return false, err
		case now.ID != old.ID, knock == "":
			return false, nil
		case time.Since(since) >= timing.lost:
			// Nobody answered. A replica that is alive writes to its calls
			// more often than that. One that is still connecting has not
			// begun to (no snapshot), and gives up by itself.
			if now.Snapshot == "" || !now.SeenAt.Equal(old.SeenAt) {
				return false, nil
			}
			if err := s.recoverVoiceSession(ctx, now); err != nil {
				return false, err
			}
			_, err := s.Store.ChatVoiceCall(ctx, conversationID)
			if errors.Is(err, store.ErrNotFound) {
				return true, nil
			}
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-look.C:
		}
	}
}

// heard notes a sign of life of the browser.
func (v *chatVoice) heard() { v.heardAt.Store(int64(time.Since(v.c.started))) }

// answerKnocks looks after the call when its person wants to call again.
func (v *chatVoice) answerKnocks(ctx context.Context) {
	c := v.c
	v.heard()
	look := time.NewTicker(c.timing.knock)
	defer look.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-look.C:
		}
		who, err := v.s.Store.VoiceCallKnock(ctx, c.session.ID)
		if err != nil || who == "" {
			continue // the next look finds it
		}
		if who == SessionFrom(c.r.Context()).ID && v.lineIsDead(ctx) {
			v.s.Logger.InfoContext(ctx, "voice: the person calls again; the call that lost its connection is ended", "request_id", c.event.RequestID)
			c.end(voiceEnd{reason: voiceCallerDropped})
			c.outbox.Cut()
			return
		}
		if err := v.s.Store.AnswerVoiceKnock(ctx, c.session.ID); err != nil {
			v.s.Logger.WarnContext(ctx, "voice: answer a knock", "error", err.Error(), "request_id", c.event.RequestID)
		}
	}
}

// lineIsDead reports that nothing has come from the browser for a while, and
// that it does not answer now either.
func (v *chatVoice) lineIsDead(ctx context.Context) bool {
	c := v.c
	asked := time.Since(c.started)
	wait, cancel := context.WithTimeout(ctx, c.timing.silent)
	defer cancel()
	answered := make(chan struct{})
	c.spawn(ctx, "knock", func() {
		if c.client.Ping(wait) == nil {
			close(answered)
		}
	})
	look := time.NewTicker(c.timing.knock / 4)
	defer look.Stop()
	for {
		select {
		case <-c.done:
			return false // it is over anyway
		case <-answered:
			return false
		case <-look.C:
		}
		now, last := time.Since(c.started), time.Duration(v.heardAt.Load())
		switch {
		case last > asked+c.timing.knock/2: // not only what was still on its way
			return false
		case v.hearing.Load(): // Janus is what is slow
			return false
		case now-last >= c.timing.silent && now-asked >= c.timing.silent/2:
			return true
		}
	}
}
