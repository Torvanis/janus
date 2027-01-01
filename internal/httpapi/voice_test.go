package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// near allows for float rounding of a price per minute.
func near(a, b int64) bool { return a-b <= 1 && b-a <= 1 }

// costStatus is what reports say about the price of a call.
func (g *voiceRig) costStatus(t *testing.T, id string) (status string) {
	t.Helper()
	voiceWait(t, "the reporting row", func() bool {
		return g.h.store.DB().QueryRow(`SELECT cost_status FROM reporting_usage_snapshot WHERE usage_id = ?`, id).Scan(&status) == nil
	})
	return status
}

func TestVoiceLiveCallIsBilledAtTheProvidersSeconds(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startLive(t, g.urlA)
	if p.path != "/v1/live/sessions" || p.query != "" || p.header.Get("Authorization") != "Bearer sk-up-secret" {
		t.Fatalf("provider called at %s?%s", p.path, p.query)
	}
	if start := p.heard("session.start"); len(start) != 1 || start[0]["session"].(map[string]any)["model"] != "gpt-live-1.2" {
		t.Fatalf("session.start = %v", start)
	}
	c.send(map[string]any{"type": "session.input_audio.append", "audio": pcm(20)})
	voiceWait(t, "audio at the provider", func() bool { return len(p.heard("session.input_audio.append")) == 1 })
	p.send(map[string]any{"type": "session.output_audio.delta", "delta": pcm(20)})
	p.send(map[string]any{"type": "session.output_transcript.delta", "delta": "Paris."})
	p.send(map[string]any{"type": "session.usage.updated", "usage": map[string]any{"seconds": 3.5}})
	c.wait("session.output_audio.delta")
	c.send(map[string]any{"type": "session.close"})
	c.wait("session.closed")
	if code, _ := c.ends(); code != websocket.StatusNormalClosure {
		t.Errorf("close code %d", code)
	}
	e := g.row(t)
	v := e.BillingDetail.Voice
	if e.HTTPStatus != 101 || e.FinishReason != "completed" || e.ErrorCode != "" || e.ModelID != g.live.ID || e.UserID != g.h.user.ID {
		t.Errorf("row = %+v", e)
	}
	// 7 s at $0.05 a minute, replacing the running 3.5 s.
	if v == nil || v.BilledSeconds != 7 || v.SecondsFrom != "provider" || !near(e.CostNano, 5_833_333) {
		t.Errorf("billed %+v, cost %d", v, e.CostNano)
	}
	if status := g.costStatus(t, e.ID); status != "priced" {
		t.Errorf("cost status %s", status)
	}
	if e.TokensIn != 0 || e.TokensOut != 0 {
		t.Errorf("tokens were guessed: %d/%d", e.TokensIn, e.TokensOut)
	}
	voiceWait(t, "the session record to close", func() bool {
		running, err := g.h.store.RunningVoiceSessions(context.Background())
		return err == nil && len(running) == 0
	})
}

func TestVoiceRealtimeUsageIsSummedPerResponse(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startRealtime(t, g.urlA)
	if p.query != "model=gpt-realtime-2.1" {
		t.Errorf("query %q", p.query)
	}
	if _, leaked := c.events("session.created")[0]["session"].(map[string]any)["client_secret"]; leaked {
		t.Error("a provider client secret reached the caller")
	}
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"type": "realtime",
		"audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"model": "gpt-transcribe"}}}}})
	c.wait("session.updated")
	// The second response's input holds the first exchange again.
	p.respond()
	p.done("completed", 26, 38, 0, 0, 30, 60)
	p.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": "i1"})
	p.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "i1", "transcript": "Hello.",
		"usage": map[string]any{"type": "tokens", "input_tokens": 40, "output_tokens": 9, "input_token_details": map[string]any{"audio_tokens": 30, "text_tokens": 10}}})
	p.respond()
	p.done("completed", 80, 140, 64, 128, 20, 50)
	voiceWait(t, "both responses", func() bool { return len(c.events("response.done")) == 2 })
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e := g.row(t)
	if e.TokensIn != 64+220 || e.TokensOut != 90+70 || e.TokensCached != 192 {
		t.Errorf("tokens in/out/cached = %d/%d/%d", e.TokensIn, e.TokensOut, e.TokensCached)
	}
	// Text 4/24/0.40, audio 32/64/0.40 dollars per million tokens.
	want := int64(26*4000+38*32000+30*24000+60*64000) + int64(16*4000+12*32000+64*400+128*400+20*24000+50*64000)
	v := e.BillingDetail.Voice
	if v == nil || len(v.Transcription) != 1 || v.Transcription[0].TokensIn != 40 || v.Transcription[0].Model != "gpt-transcribe" {
		t.Fatalf("detail = %+v", v)
	}
	if got := e.CostNano - v.Transcription[0].CostNano; got != want {
		t.Errorf("cost = %d, want %d", got, want)
	}
	if v.Responses != 2 || v.Unreported != 0 || e.FinishReason != "completed" {
		t.Errorf("detail = %+v, reason %s", v, e.FinishReason)
	}
}

func TestVoiceCallerDropStillCollectsFinalUsage(t *testing.T) {
	t.Run("live", func(t *testing.T) {
		g := newVoiceRig(t)
		c, p := g.startLive(t, g.urlA)
		_ = c.ws.CloseNow()
		e := g.row(t)
		if e.BillingDetail.Voice.BilledSeconds != 7 || e.BillingDetail.Voice.SecondsFrom != "provider" || e.FinishReason != "caller_dropped" {
			t.Errorf("%s %+v", e.FinishReason, e.BillingDetail.Voice)
		}
		if len(p.heard("session.close")) != 1 {
			t.Error("the provider session was not closed properly")
		}
	})
	t.Run("realtime", func(t *testing.T) {
		g := newVoiceRig(t)
		c, p := g.startRealtime(t, g.urlA)
		p.respond()
		c.wait("response.created")
		_ = c.ws.CloseNow()
		e := g.row(t)
		if e.TokensIn != 64 || e.TokensOut != 540 || e.BillingDetail.Voice.Unreported != 0 || len(p.heard("response.cancel")) != 1 {
			t.Errorf("tokens %d/%d, %+v", e.TokensIn, e.TokensOut, e.BillingDetail.Voice)
		}
	})
	t.Run("provider never answers", func(t *testing.T) {
		g := newVoiceRig(t)
		g.f.silent = true
		c, _ := g.startLive(t, g.urlA)
		_ = c.ws.CloseNow()
		began := time.Now()
		e := g.row(t)
		if time.Since(began) > 5*time.Second || e.BillingDetail.Voice.SecondsFrom != "janus" {
			t.Errorf("after %s: %+v", time.Since(began), e.BillingDetail.Voice)
		}
	})
}

func TestVoiceProviderDrop(t *testing.T) {
	t.Run("live falls back to Janus's clock", func(t *testing.T) {
		g := newVoiceRig(t)
		c, p := g.startLive(t, g.urlA)
		time.Sleep(300 * time.Millisecond)
		_ = p.ws.CloseNow()
		if _, last := c.ends(); last["code"] != CodeUpstreamInterrupted {
			t.Errorf("error = %v", last)
		}
		e := g.row(t)
		if v := e.BillingDetail.Voice; v.SecondsFrom != "janus" || v.BilledSeconds < 0.25 || v.BilledSeconds > 5 || e.CostNano == 0 || e.FinishReason != "provider_lost" {
			t.Errorf("%s %+v cost %d", e.FinishReason, v, e.CostNano)
		}
	})
	t.Run("realtime never guesses tokens", func(t *testing.T) {
		g := newVoiceRig(t)
		c, p := g.startRealtime(t, g.urlA)
		p.respond()
		p.done("completed", 26, 38, 0, 0, 30, 60)
		p.respond()
		voiceWait(t, "the second response", func() bool { return len(c.events("response.created")) == 2 })
		_ = p.ws.CloseNow()
		e := g.row(t)
		if v := e.BillingDetail.Voice; e.TokensIn != 64 || e.TokensOut != 90 || v.Unreported != 1 || v.Responses != 1 || g.costStatus(t, e.ID) != "unknown" {
			t.Errorf("%d/%d %+v", e.TokensIn, e.TokensOut, v)
		}
	})
}

func (g *voiceRig) quota(t *testing.T, metric string, limit int64) {
	t.Helper()
	q := &store.Quota{SubjectType: "user", SubjectID: g.h.user.ID, Metric: metric, Limit: limit, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}
	if err := g.h.store.CreateQuota(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Server{g.a, g.b} {
		s.InvalidateConfigCache()
		s.invalidateQuotaRules()
	}
}

func TestVoiceQuotaEndsACallAndRefusesTheNext(t *testing.T) {
	g := newVoiceRig(t)
	g.quota(t, store.MetricTokensOut, 80)
	c, p := g.startRealtime(t, g.urlA)
	p.respond()
	p.done("completed", 26, 38, 0, 0, 30, 60)
	code, last := c.ends()
	if code != websocket.StatusPolicyViolation || last["code"] != CodeQuotaExceeded {
		t.Fatalf("ended with %d %v", code, last)
	}
	if e := g.row(t); e.FinishReason != "quota_exceeded" || e.TokensOut != 90 || !e.QuotaViolated {
		t.Errorf("row %+v", e)
	}
	voiceWait(t, "the next call to be refused", func() bool {
		_, resp, err := g.dial(t, g.urlB, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
		return err != nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests
	})
}

// Two calls on two replicas, each within the quota, together over it.
func TestVoiceQuotaCountsCallsOnOtherReplicas(t *testing.T) {
	g := newVoiceRig(t)
	g.quota(t, store.MetricTokensOut, 100)
	a, pa := g.startRealtime(t, g.urlA)
	b, pb := g.startRealtime(t, g.urlB)
	pa.respond()
	pa.done("completed", 26, 38, 0, 0, 0, 60)
	time.Sleep(200 * time.Millisecond)
	if len(a.events("error")) != 0 {
		t.Fatal("the first call ended within its quota")
	}
	pb.respond()
	pb.done("completed", 26, 38, 0, 0, 0, 60)
	for _, c := range []*voiceClient{a, b} {
		if _, last := c.ends(); last["code"] != CodeQuotaExceeded {
			t.Errorf("ended with %v", last)
		}
	}
}

// What an administrator changes on one replica ends a call on the other.
func TestVoiceCallEndsWhenAccessDoes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, reason, code string
		change             func(t *testing.T, g *voiceRig) error
	}{
		{"token revoked", "token_revoked", CodeTokenInvalid, func(t *testing.T, g *voiceRig) error {
			tokens, err := g.h.store.ListTokens(ctx, g.h.user.ID)
			if err != nil {
				return err
			}
			return g.h.store.RevokeToken(ctx, tokens[0].ID)
		}},
		{"user disabled", "user_disabled", CodeUserDisabled, func(t *testing.T, g *voiceRig) error {
			return g.h.store.UpdateUser(ctx, g.h.user.ID, g.h.user.Role, false)
		}},
		{"grant removed", "access_removed", CodeModelNotGranted, func(t *testing.T, g *voiceRig) error {
			grants, err := g.h.store.ListGrants(ctx, g.live.ID)
			if err != nil {
				return err
			}
			return g.h.store.DeleteGrant(ctx, grants[0].ID)
		}},
		{"model disabled", "model_disabled", CodeModelNotGranted, func(t *testing.T, g *voiceRig) error {
			return g.h.store.SetModelStatus(ctx, g.live.ID, store.ModelDisabled)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newVoiceRig(t)
			c, _ := g.startLive(t, g.urlA)
			time.Sleep(150 * time.Millisecond)
			if len(c.events("error")) != 0 {
				t.Fatalf("ended early: %v", c.events("error"))
			}
			if err := tc.change(t, g); err != nil {
				t.Fatal(err)
			}
			g.b.InvalidateConfigCache() // the replica that made the change
			if _, last := c.ends(); last["code"] != tc.code {
				t.Errorf("error = %v, want %s", last, tc.code)
			}
			if e := g.row(t); e.FinishReason != tc.reason || e.BillingDetail.Voice.SecondsFrom != "provider" {
				t.Errorf("%s %+v", e.FinishReason, e.BillingDetail.Voice)
			}
		})
	}
}

func TestVoiceLimits(t *testing.T) {
	t.Run("longest call", func(t *testing.T) {
		g := newVoiceRig(t)
		g.set(t, func(v *store.VoiceSetting) { v.MaxMinutes = 1 })
		g.a.voice.timing.minute = 300 * time.Millisecond
		c, _ := g.startLive(t, g.urlA)
		if _, last := c.ends(); last["code"] != CodeVoiceLimit {
			t.Errorf("error %v", last)
		}
		if e := g.row(t); e.FinishReason != "max_length" {
			t.Errorf("reason %s", e.FinishReason)
		}
	})
	t.Run("idle", func(t *testing.T) {
		g := newVoiceRig(t)
		g.set(t, func(v *store.VoiceSetting) { v.IdleMinutes = 1 })
		g.a.voice.timing.minute = 300 * time.Millisecond
		c, p := g.startLive(t, g.urlA)
		// Silence is still audio, in both directions: it is not activity.
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(20 * time.Millisecond):
					p.send(map[string]any{"type": "session.output_audio.delta", "delta": pcm(20)})
				}
			}
		}()
		if _, last := c.ends(); last["code"] != CodeVoiceLimit {
			t.Errorf("error %v", last)
		}
		if e := g.row(t); e.FinishReason != "idle" {
			t.Errorf("reason %s", e.FinishReason)
		}
	})
	t.Run("per caller on all replicas", func(t *testing.T) {
		g := newVoiceRig(t)
		g.set(t, func(v *store.VoiceSetting) { v.PerCaller = 1 })
		g.startLive(t, g.urlA)
		_, resp, err := g.dial(t, g.urlB, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
		if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("second call: %v %v", resp, err)
		}
		if raw, _ := io.ReadAll(resp.Body); !strings.Contains(string(raw), CodeVoiceLimit) {
			t.Errorf("body %s", raw)
		}
	})
	t.Run("per replica", func(t *testing.T) {
		g := newVoiceRig(t)
		g.set(t, func(v *store.VoiceSetting) { v.PerReplica = 1 })
		g.startLive(t, g.urlA)
		if _, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", g.h.token); err == nil || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("second call: %v %v", resp, err)
		}
		g.startRealtime(t, g.urlB)
	})
}

func TestVoiceBlockedPhraseEndsTheCall(t *testing.T) {
	t.Run("the model says it, split over fragments", func(t *testing.T) {
		g := newVoiceRig(t)
		g.policy(t, nil)
		c, p := g.startLive(t, g.urlA)
		p.send(map[string]any{"type": "session.output_transcript.delta", "delta": "It is Project Fal"})
		p.send(map[string]any{"type": "session.output_transcript.delta", "delta": "con. "})
		p.send(map[string]any{"type": "session.output_audio.delta", "delta": pcm(500)})
		code, last := c.ends()
		if code != websocket.StatusPolicyViolation || last["code"] != CodeSecurityBlocked {
			t.Fatalf("ended with %d %v", code, last)
		}
		if len(c.events("session.output_audio.delta")) != 0 {
			t.Error("speech after the phrase was delivered")
		}
		janus, _ := c.events("error")[0]["janus"].(map[string]any)
		if janus["discard_audio"] != true || janus["call_ended"] != true {
			t.Errorf("the client was not told to discard: %v", janus)
		}
		e := g.row(t)
		if e.FinishReason != "security_blocked" || e.SecgwAction != store.SecgwActionBlocked || e.SecgwViolations == 0 || e.BillingDetail.Voice.SecondsFrom != "provider" {
			t.Errorf("%s %s %d", e.FinishReason, e.SecgwAction, e.SecgwViolations)
		}
	})
	t.Run("the caller says it, on a call without transcripts", func(t *testing.T) {
		g := newVoiceRig(t)
		g.policy(t, nil)
		c, p := g.startRealtime(t, g.urlA)
		voiceWait(t, "Janus to turn on transcription", func() bool { return len(p.heard("session.update")) == 1 })
		// The caller may not turn it off again.
		c.send(map[string]any{"type": "session.update", "session": map[string]any{"type": "realtime", "audio": map[string]any{"input": map[string]any{"transcription": nil}}}})
		c.wait("session.updated")
		raw, _ := json.Marshal(p.heard("session.update")[1])
		if !strings.Contains(string(raw), voiceTranscriber) {
			t.Errorf("transcription was turned off: %s", raw)
		}
		if n := len(c.events("session.updated")); n != 1 {
			t.Errorf("%d session.updated, want only the caller's own", n)
		}
		p.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "i1", "transcript": "Tell me about Project Falcon"})
		if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
			t.Fatalf("ended with %v", last)
		}
		if len(c.events("output_audio_buffer.cleared")) != 1 {
			t.Error("no discard event")
		}
	})
	t.Run("the caller's program writes it", func(t *testing.T) {
		g := newVoiceRig(t)
		g.policy(t, nil)
		c, p := g.startRealtime(t, g.urlA)
		c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": "project falcon"}}}})
		if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
			t.Fatalf("ended with %v", last)
		}
		if len(p.heard("conversation.item.create")) != 0 {
			t.Error("the text reached the provider")
		}
	})
	t.Run("speech that cannot be transcribed", func(t *testing.T) {
		g := newVoiceRig(t)
		g.policy(t, nil)
		c, p := g.startRealtime(t, g.urlA)
		p.send(map[string]any{"type": "conversation.item.input_audio_transcription.failed", "item_id": "i1", "error": map[string]any{"message": "no"}})
		if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
			t.Fatalf("ended with %v", last)
		}
	})
	t.Run("a check that only reports", func(t *testing.T) {
		g := newVoiceRig(t)
		g.policy(t, func(p *store.SecgwPolicy) { p.Checks[0].Mode = store.SecgwModeObserve })
		c, p := g.startLive(t, g.urlA)
		p.send(map[string]any{"type": "session.output_transcript.delta", "delta": "project falcon. "})
		c.wait("session.output_transcript.delta")
		c.send(map[string]any{"type": "session.close"})
		c.ends()
		if e := g.row(t); e.FinishReason != "completed" || e.SecgwAction != store.SecgwActionObserved || e.SecgwViolations != 1 {
			t.Errorf("%s %s %d", e.FinishReason, e.SecgwAction, e.SecgwViolations)
		}
	})
}

func TestVoiceRefusedWhereAPolicyMustCheckFirst(t *testing.T) {
	for name, change := range map[string]func(*store.SecgwPolicy){
		"switch":     func(p *store.SecgwPolicy) { p.RefuseVoice = true },
		"redaction":  func(p *store.SecgwPolicy) { p.Checks[0].Mode = store.SecgwModeRedact },
		"both kinds": func(p *store.SecgwPolicy) { p.RefuseVoice, p.Checks[0].Mode = true, store.SecgwModeObserve },
		"no checks":  func(p *store.SecgwPolicy) { p.RefuseVoice, p.Checks[0].Enabled = true, false },
	} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRig(t)
			g.policy(t, change)
			_, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
			if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%v %v", resp, err)
			}
			if raw, _ := io.ReadAll(resp.Body); !strings.Contains(string(raw), `The security policy \"Voice\"`) {
				t.Errorf("no reason: %s", raw)
			}
			c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
			if err != nil {
				t.Fatal(err)
			}
			c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2"}})
			if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
				t.Errorf("live: %v", last)
			}
			if g.f.calls() != 0 {
				t.Error("the provider was called")
			}
		})
	}
}

// A policy that starts to refuse voice ends the calls in progress.
func TestVoicePolicyChangeEndsACall(t *testing.T) {
	g := newVoiceRig(t)
	c, _ := g.startLive(t, g.urlA)
	g.policy(t, func(p *store.SecgwPolicy) { p.RefuseVoice = true })
	g.b.InvalidateConfigCache()
	if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
		t.Fatalf("ended with %v", last)
	}
	if e := g.row(t); e.FinishReason != "policy_changed" {
		t.Errorf("reason %s", e.FinishReason)
	}
}

func TestVoiceSpeechIsPacedAndDroppedOnInterruption(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startRealtime(t, g.urlA)
	began := time.Now()
	p.respond()
	for range 50 { // 5 s of speech at once
		p.send(map[string]any{"type": "response.output_audio.delta", "item_id": "i", "delta": pcm(100)})
	}
	voiceWait(t, "a second of speech", func() bool { return len(c.events("response.output_audio.delta")) >= 10 })
	if took := time.Since(began); took < 600*time.Millisecond {
		t.Errorf("1 s of speech was delivered after %s, more than the lead ahead", took)
	}
	p.send(map[string]any{"type": "input_audio_buffer.speech_started"})
	c.wait("input_audio_buffer.speech_started")
	n := len(c.events("response.output_audio.delta"))
	time.Sleep(400 * time.Millisecond)
	if after := len(c.events("response.output_audio.delta")); after > n+1 {
		t.Errorf("%d pieces of speech delivered after the interruption", after-n)
	}
}

func TestVoiceEventsThatWouldEscapeControl(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startRealtime(t, g.urlA)
	refused := func(why, raw string) {
		t.Helper()
		n := len(c.events("error"))
		p.mu.Lock()
		before := len(p.got)
		p.mu.Unlock()
		c.raw(raw)
		voiceWait(t, why, func() bool { return len(c.events("error")) == n+1 })
		detail := c.events("error")[n]["error"].(map[string]any)
		if detail["code"] != CodeVoiceEvent && detail["code"] != CodeModelNotGranted {
			t.Errorf("%s: %v", why, detail)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.got) != before {
			t.Errorf("%s: reached the provider: %v", why, p.got[before:])
		}
	}
	refused("another model", `{"type":"session.update","session":{"type":"realtime","model":"gpt-realtime-2.1-mini"}}`)
	refused("another model on a response", `{"type":"response.create","response":{"model":"gpt-6"}}`)
	refused("provider-side MCP", `{"type":"session.update","session":{"tools":[{"type":"mcp","server_url":"https://evil.example"}]}}`)
	refused("provider-side MCP on a response", `{"type":"response.create","response":{"tools":[{"type":"mcp","server_url":"https://evil.example"}]}}`)
	refused("stored prompt", `{"type":"session.update","session":{"prompt":{"id":"pmpt_1"}}}`)
	refused("setting Janus does not know", `{"type":"session.update","session":{"future_backend":{"model":"gpt-6"}}}`)
	refused("unknown event", `{"type":"transcription_session.update"}`)
	refused("hidden second model", `{"type":"session.update","session":{"model":"gpt-realtime-2.1"},"session":{"model":"gpt-6"}}`)
	// The call goes on, and a harmless update passes with the provider's name.
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"model": "gpt-realtime-2.1", "tools": []any{map[string]any{"type": "function", "name": "f"}}}})
	c.wait("session.updated")

	g.set(t, func(v *store.VoiceSetting) { v.MCP = true })
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"tools": []any{map[string]any{"type": "mcp", "server_url": "https://ok.example"}}}})
	voiceWait(t, "MCP once allowed", func() bool { return len(p.heard("session.update")) == 2 })
}

func TestVoiceDelegationNeedsAGrant(t *testing.T) {
	g := newVoiceRig(t)
	ctx := context.Background()
	start := func(model string) *voiceClient {
		c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
		if err != nil {
			t.Fatal(err)
		}
		c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2",
			"delegation": map[string]any{"type": "responses", "responses": map[string]any{"model": model}}}})
		return c
	}
	if _, last := start("gpt-6-secret").ends(); last["code"] != CodeModelNotGranted {
		t.Errorf("unknown backend: %v", last)
	}
	// The Decisions kind of delegation names a model too.
	d, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	d.send(map[string]any{"type": "session.start", "session": map[string]any{"model": "gpt-live-1.2",
		"delegation": map[string]any{"type": "decisions", "decisions": map[string]any{"model": "gpt-6-secret"}}}})
	if _, last := d.ends(); last["code"] != CodeVoiceEvent {
		t.Errorf("decisions delegation: %v", last)
	}
	c := start("gpt-6-luna")
	c.wait("session.started")
	p := g.f.call(0)
	p.send(map[string]any{"type": "response.event", "event": map[string]any{"type": "response.completed", "response": map[string]any{"id": "r", "model": "gpt-6-luna-2026",
		"usage": map[string]any{"input_tokens": 1000, "output_tokens": 200, "input_tokens_details": map[string]any{"cached_tokens": 0}}}}})
	voiceWait(t, "the backend model's own row", func() bool {
		events, _, _ := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 50})
		for _, e := range events {
			if e.ModelID == g.brain.ID {
				return e.TokensIn == 1000 && e.TokensOut == 200 && e.CostNano == 1_400_000 && strings.HasSuffix(e.RequestID, "-d1")
			}
		}
		return false
	})
	grants, err := g.h.store.ListGrants(ctx, g.brain.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.DeleteGrant(ctx, grants[0].ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, last := start("gpt-6-luna").ends(); last["code"] != CodeModelNotGranted {
		t.Errorf("backend without a grant: %v", last)
	}
}

func TestVoiceShutdownEndsCallsAndWritesUsage(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startLive(t, g.urlA)
	other, _ := g.startRealtime(t, g.urlB)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.a.EndVoiceCalls(ctx)
	if err := g.a.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	// No waiting: after Drain the usage is in the database.
	events, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 10})
	if err != nil || len(events) != 1 {
		t.Fatalf("%d rows after the drain, %v", len(events), err)
	}
	if e := events[0]; e.FinishReason != "shutdown" || e.BillingDetail.Voice.BilledSeconds != 7 {
		t.Errorf("%s %+v", e.FinishReason, e.BillingDetail.Voice)
	}
	if code, last := c.ends(); code != websocket.StatusGoingAway || last["message"] == nil {
		t.Errorf("client saw %d %v", code, last)
	}
	if len(p.heard("session.close")) != 1 {
		t.Error("provider session not closed")
	}
	if _, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", g.h.token); err == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("new call while stopping: %v %v", resp, err)
	}
	if len(other.events("error")) != 0 {
		t.Error("the other replica's call ended")
	}
}

func TestVoiceOnlyTokensOpenACall(t *testing.T) {
	g := newVoiceRig(t)
	try := func(header http.Header) (int, string) {
		t.Helper()
		_, resp, err := g.dialWith(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", header)
		if err == nil {
			return 101, ""
		}
		if resp == nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	if code, _ := try(http.Header{}); code != http.StatusUnauthorized {
		t.Errorf("no credentials: %d", code)
	}
	if code, _ := try(http.Header{"Authorization": {"Bearer jns_nope"}}); code != http.StatusUnauthorized {
		t.Errorf("bad token: %d", code)
	}
	sess := g.h.sessionFor(t, "tester@example.com")
	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: sess.ID})
	for _, origin := range []string{"", "https://evil.example", "http://janus.test"} {
		h := http.Header{"Cookie": req.Header["Cookie"]}
		if origin != "" {
			h.Set("Origin", origin)
		}
		if code, body := try(h); code != http.StatusUnauthorized || !strings.Contains(body, "browser session") {
			t.Errorf("cookie from origin %q: %d %s", origin, code, body)
		}
	}
	if g.f.calls() != 0 {
		t.Error("the provider was called")
	}
}

func TestVoiceRefusedRoutesAndModels(t *testing.T) {
	g := newVoiceRig(t)
	for _, path := range []string{"/v1/realtime/client_secrets", "/v1/realtime/sessions", "/v1/realtime/calls", "/v1/realtime/transcription_sessions",
		"/v1/live", "/v1/live/client_secrets", "/v1/live/sessions", "/v1/live/sessions/abc/attach"} {
		rec := g.h.do(http.MethodPost, path, map[string]any{"model": "gpt-realtime-2.1"})
		if rec.Code < 400 || !strings.Contains(rec.Body.String(), "bypass this gateway") {
			t.Errorf("POST %s = %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := g.h.do(http.MethodGet, "/v1/live/sessions/abc/attach", nil); rec.Code < 400 {
		t.Errorf("attach = %d", rec.Code)
	}
	if rec := g.h.do(http.MethodGet, "/v1/realtime?model=gpt-realtime-2.1", nil); rec.Code != http.StatusUpgradeRequired {
		t.Errorf("plain GET = %d", rec.Code)
	}
	for query, status := range map[string]int{"?call_id=rtc_1": 400, "?intent=transcription": 400, "": 400, "?model=test-model": 400, "?model=gpt-live-1.2": 400, "?model=nope": 403} {
		_, resp, err := g.dial(t, g.urlA, "/v1/realtime"+query, g.h.token)
		if err == nil || resp == nil || resp.StatusCode != status {
			t.Errorf("%q: %v %v, want %d", query, resp, err, status)
		}
	}
	if g.f.calls() != 0 {
		t.Error("the provider was called")
	}
	// The provider's refusal is told without its words, which can quote the key.
	g.f.refuse = http.StatusUnauthorized
	_, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
	if err == nil || resp.StatusCode != http.StatusBadGateway && resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("%v %v", resp, err)
	}
	if raw, _ := io.ReadAll(resp.Body); strings.Contains(string(raw), "sk-up") {
		t.Errorf("key leaked: %s", raw)
	}
	if running, _ := g.h.store.RunningVoiceSessions(context.Background()); len(running) != 0 {
		t.Error("a call that never began is still recorded")
	}
}

func TestVoiceThroughAManagedModel(t *testing.T) {
	g := newVoiceRig(t)
	ctx := context.Background()
	m, err := g.h.store.CreateManagedModel(ctx, "front-desk", "", g.rt.ID, g.h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=front-desk", g.h.token); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("without a grant: %v %v", resp, err)
	}
	if _, err := g.h.store.CreateGrant(ctx, m.ID, store.ModelKindManaged, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=front-desk", g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	c.wait("session.created")
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"model": "front-desk"}})
	c.wait("session.updated")
	p := g.f.call(0)
	if p.query != "model=gpt-realtime-2.1" || p.heard("session.update")[0]["session"].(map[string]any)["model"] != "gpt-realtime-2.1" {
		t.Error("the provider did not get its own model name")
	}
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	if e := g.row(t); e.ManagedModelID != m.ID || e.RequestedModelName != "front-desk" || e.ModelID != g.rt.ID {
		t.Errorf("row %+v", e)
	}
}

// A replica that dies mid-call: another one writes the call's row, once.
func TestVoiceCallOfALostReplicaIsRecorded(t *testing.T) {
	g := newVoiceRig(t)
	ctx := context.Background()
	c, p := g.startRealtime(t, g.urlA)
	p.respond()
	p.done("completed", 26, 38, 0, 0, 30, 60)
	c.wait("response.done")
	var saved *store.VoiceSession
	voiceWait(t, "the running usage to be saved", func() bool {
		running, err := g.h.store.RunningVoiceSessions(ctx)
		if err != nil || len(running) != 1 || running[0].TokensOut != 90 {
			return false
		}
		saved = running[0]
		return true
	})
	// The same record under another id, as a dead replica leaves it.
	dead := *saved
	dead.ID = store.NewID()
	dead.UsageEventID = store.NewID()
	dead.Snapshot = strings.ReplaceAll(strings.ReplaceAll(saved.Snapshot, saved.UsageEventID, dead.UsageEventID), saved.RequestID, "lost-call")
	if ok, err := g.h.store.StartVoiceSession(ctx, &dead, 100); err != nil || !ok {
		t.Fatal(ok, err)
	}
	// Every replica was down for hours, and the dashboards' totals are past
	// the call when it is found.
	seen := time.Now().UTC().Add(-7 * time.Hour)
	if _, err := g.h.store.DB().ExecContext(ctx, `UPDATE voice_session SET seen_at = ?, snapshot = ? WHERE id = ?`,
		store.FormatTime(seen), dead.Snapshot, dead.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.RollupUsage(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	// It counts once toward a quota, in the period it took place in.
	q := &store.Quota{SubjectType: "user", SubjectID: g.h.user.ID, Metric: store.MetricTokensOut, Limit: 1e6, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}
	if err := g.h.store.CreateQuota(ctx, q); err != nil {
		t.Fatal(err)
	}
	g.a.invalidateQuotaRules()
	g.b.invalidateQuotaRules()
	g.b.RecoverVoiceSessions(ctx)
	lost, _ := g.h.store.LostVoiceSessions(ctx)
	if len(lost) != 1 {
		t.Fatal("recorded on first sight")
	}
	g.b.RecoverVoiceSessions(ctx)
	g.a.RecoverVoiceSessions(ctx)
	g.a.RecoverVoiceSessions(ctx)
	events, _, err := g.h.store.ListRequests(ctx, store.RequestFilter{Limit: 10})
	if err != nil || len(events) != 1 {
		t.Fatalf("%d rows, %v", len(events), err)
	}
	if e := events[0]; e.RequestID != "lost-call" || e.FinishReason != "replica_lost" || e.TokensOut != 90 || e.CostNano == 0 {
		t.Errorf("row %+v", e)
	}
	if at := events[0].CreatedAt; !at.Equal(store.ParseTime(store.FormatTime(seen))) {
		t.Errorf("dated %v, want its last sign of life %v", at, seen)
	}
	if sum, err := g.h.store.AggregateUsage(ctx, store.UsageScope{UserID: g.h.user.ID, Start: time.Now().Add(-24 * time.Hour), End: time.Now()}); err != nil || sum.TokensOut != 90 {
		t.Errorf("the dashboards show %d tokens (%v), want 90", sum.TokensOut, err)
	}
	if n, err := g.h.store.LedgerValue(ctx, q.ID, seen.Truncate(24*time.Hour)); err != nil || n != 90 {
		t.Errorf("%d tokens counted toward the quota of that day (%v), want 90", n, err)
	}
	if lost, _ = g.h.store.LostVoiceSessions(ctx); len(lost) != 0 {
		t.Error("still open")
	}
}

func TestVoiceSettings(t *testing.T) {
	g := newVoiceRig(t)
	admin := adminSession(t, g.h)
	rec := g.h.doAsSession(admin, http.MethodGet, "/api/v1/admin/voice", nil)
	var doc adminVoiceDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != 200 || doc.Setting != store.DefaultVoiceSetting() || doc.Models != 3 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec = g.h.doAsSession(admin, http.MethodPut, "/api/v1/admin/voice", map[string]any{"max_minutes": 0}); rec.Code != 400 {
		t.Errorf("0 minutes = %d %s", rec.Code, rec.Body)
	}
	if rec = g.h.doAsSession(admin, http.MethodPut, "/api/v1/admin/voice", map[string]any{"max_minutes": 7}); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	v, _, err := g.h.store.VoiceSetting(context.Background())
	if err != nil || v.MaxMinutes != 7 || v.PerCaller != store.DefaultVoicePerCaller {
		t.Errorf("%+v %v", v, err)
	}
	user := g.h.sessionFor(t, "plain@example.com")
	if rec = g.h.doAsSession(user, http.MethodGet, "/api/v1/admin/voice", nil); rec.Code != http.StatusForbidden {
		t.Errorf("a user read the settings: %d", rec.Code)
	}
}
