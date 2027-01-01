package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// fakeGrok is what the fake provider keeps of an xAI session. Its events have
// the shapes and habits recorded from the real API on 2026-12-29
// (recorded sessions): usage at the top of response.done with
// token counts of 0 beside it, errors that name no event, settings echoed back
// whole, a "client_controlled" turn detection when the caller turned it off,
// and a normal close.
type fakeGrok struct {
	mu     sync.Mutex
	began  time.Time
	inst   string
	voice  string
	manual bool
	active string
	// deaf ignores the instructions it is sent.
	deaf bool
}

func (c *fakeVoiceConn) beginGrok() {
	c.f.mu.Lock()
	c.grok = &fakeGrok{began: time.Now(), voice: "Ara", deaf: c.f.deaf}
	late := c.f.late
	c.f.mu.Unlock()
	time.Sleep(late)
	c.send(map[string]any{"type": "session.created", "event_id": "ev_1", "session": c.grok.session()})
	c.send(map[string]any{"type": "conversation.created", "conversation": map[string]any{"id": "conv_1", "object": "realtime.conversation"}})
	c.send(map[string]any{"type": "ping", "timestamp": 1798527088695})
}

func (k *fakeGrok) session() map[string]any {
	k.mu.Lock()
	defer k.mu.Unlock()
	td := map[string]any{"type": "server_vad", "threshold": 0.85, "prefix_padding_ms": 333, "silence_duration_ms": 500}
	if k.manual {
		td["type"] = "client_controlled"
	}
	format := map[string]any{"type": "audio/pcm", "rate": 24000}
	return map[string]any{"object": "realtime.session", "type": "realtime", "id": "s_1", "model": "grok-voice-3.0", "instructions": k.inst, "voice": k.voice,
		"turn_detection": td, "reasoning": map[string]any{"effort": "high"}, "tools": []any{},
		"audio": map[string]any{"input": map[string]any{"format": format, "transport": "json", "turn_detection": td}, "output": map[string]any{"format": format, "transport": "json", "voice": k.voice}}}
}

func (c *fakeVoiceConn) answerGrok(ev map[string]any, silent bool) bool {
	k := c.grok
	switch ev["type"] {
	case "session.update":
		s, _ := ev["session"].(map[string]any)
		k.mu.Lock()
		if v, ok := s["instructions"].(string); ok && !k.deaf {
			k.inst = v
		}
		if v, ok := s["voice"].(string); ok {
			k.voice = v
		}
		if v, ok := s["turn_detection"]; ok {
			k.manual = v == nil
		}
		k.mu.Unlock()
		c.send(map[string]any{"type": "session.updated", "event_id": "ev_u", "session": k.session()})
	case "conversation.item.create":
		c.send(map[string]any{"type": "conversation.item.added", "item": ev["item"], "previous_item_id": nil})
	case "response.create":
		if c.f.recites != nil {
			c.grokBegins("s1")
			c.recite(voiceSampleText, "response.output_audio.delta", "response.output_audio_transcript.delta", 0)
			for _, ev := range c.toSay {
				c.send(ev)
			}
			c.grokDone("s1", "completed", 3)
		}
	case "response.cancel":
		if silent {
			return true
		}
		k.mu.Lock()
		active := k.active
		k.mu.Unlock()
		if active == "" {
			c.send(map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "code": "invalid_request_error", "message": "Cancellation failed: no active response found"}})
			return true
		}
		c.grokDone(active, "cancelled", 4)
	}
	return true
}

func (c *fakeVoiceConn) grokBegins(resp string) {
	c.grok.mu.Lock()
	c.grok.active = resp
	c.grok.mu.Unlock()
	c.send(map[string]any{"type": "response.created", "response": map[string]any{"id": resp, "object": "realtime.response", "status": "in_progress", "output": []any{},
		"usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}}})
}

// grokSays sends each text and then its speech, ms long.
func (c *fakeVoiceConn) grokSays(resp string, ms int, texts ...string) {
	for _, text := range texts {
		c.send(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": resp, "item_id": resp, "delta": text})
		for left := ms; left > 0; left -= 480 {
			c.send(map[string]any{"type": "response.output_audio.delta", "response_id": resp, "item_id": resp, "delta": pcm(min(left, 480))})
		}
	}
	c.send(map[string]any{"type": "response.output_audio_transcript.done", "response_id": resp, "item_id": resp, "transcript": strings.Join(texts, "")})
}

func (c *fakeVoiceConn) grokDone(resp, status string, seconds float64) {
	c.grok.mu.Lock()
	c.grok.active = ""
	c.grok.mu.Unlock()
	c.send(map[string]any{"type": "response.done", "response_id": resp, "usage": map[string]any{"billable_audio_seconds": seconds, "output_audio_seconds": 0.95},
		"response": map[string]any{"id": resp, "object": "realtime.response", "status": status, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}}})
}

// grokHears is the caller speaking: on xAI the transcript comes whole, with the
// end of the utterance.
func (c *fakeVoiceConn) grokHears(item, text string) {
	c.send(map[string]any{"type": "input_audio_buffer.speech_started", "item_id": item, "audio_start_ms": 100})
	c.send(map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": item, "audio_end_ms": 900})
	c.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": item})
	c.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": item, "content_index": 0, "transcript": text})
}

func (g *voiceRig) startGrok(t *testing.T, base string) (*voiceClient, *fakeVoiceConn) {
	t.Helper()
	n := g.f.calls()
	c, _, err := g.dial(t, base, "/v1/realtime?model=grok-voice-3.0", g.h.token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.wait("session.created")
	return c, g.f.call(n)
}

// xAI reports the time so far with each answer only, as whole seconds, and
// token counts of 0: the bill is Janus's clock.
func TestGrokCallIsBilledByTheClock(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startGrok(t, g.urlA)
	if p.path != "/v1/realtime" || p.query != "model=grok-voice-3.0" || p.header.Get("Authorization") != "Bearer sk-up-secret" {
		t.Fatalf("called at %s?%s", p.path, p.query)
	}
	c.send(map[string]any{"type": "input_audio_buffer.append", "audio": pcm(20)})
	voiceWait(t, "audio at the provider", func() bool { return len(p.heard("input_audio_buffer.append")) == 1 })
	p.grokHears("q1", "What is the capital of France?")
	p.grokBegins("r1")
	p.grokSays("r1", 100, "Paris.")
	p.grokDone("r1", "completed", 1)
	c.wait("response.done")
	time.Sleep(1500 * time.Millisecond) // nothing reports this
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e := g.row(t)
	v := e.BillingDetail.Voice
	if e.FinishReason != "completed" || e.ModelID != g.grok.ID || e.TokensIn+e.TokensOut != 0 || v.Responses != 1 || v.Unreported != 0 || v.SecondsFrom != "janus" {
		t.Errorf("row = %+v, voice %+v", e, v)
	}
	if v.BilledSeconds < 1.5 || v.BilledSeconds > 5 || !near(e.CostNano, int64(v.BilledSeconds/60*80_000_000+0.5)) {
		t.Errorf("billed %v s, cost %d", v.BilledSeconds, e.CostNano)
	}
	if status := g.costStatus(t, e.ID); status != "priced" {
		t.Errorf("cost status %s", status)
	}
}

// The session runs from the connection, however late Janus hears that it does.
func TestGrokClockStartsWithTheConnection(t *testing.T) {
	g := newVoiceRig(t)
	g.f.late = time.Second
	c, _ := g.startGrok(t, g.urlA)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	if v := g.row(t).BillingDetail.Voice; v.BilledSeconds < 1 {
		t.Errorf("billed %v s", v.BilledSeconds)
	}
}

// xAI bills every text message by itself, but not a function's output.
func TestGrokTextMessagesAreBilled(t *testing.T) {
	for name, price := range map[string]int64{"priced": 4_000_000, "unpriced": 0} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRig(t)
			if price > 0 {
				minute := int64(80_000_000)
				if err := g.h.store.PatchModel(context.Background(), g.grok.ID, store.ModelPatch{EffectiveFrom: time.Now().UTC().Add(-time.Minute),
					Overrides: map[string]*int64{usage.LineAudioMinute: &minute, usage.LineItem + "@kind=text_message": &price}}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(40 * time.Millisecond)
			}
			c, p := g.startGrok(t, g.urlA)
			message := map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Hello"}}}
			c.send(map[string]any{"type": "conversation.item.create", "item": message})
			c.send(map[string]any{"type": "conversation.item.create", "item": message})
			c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "function_call_output", "call_id": "x", "output": "done"}})
			c.send(map[string]any{"type": "response.create"})
			voiceWait(t, "the events", func() bool { return len(p.heard("response.create")) == 1 })
			_ = c.ws.Close(websocket.StatusNormalClosure, "")
			e := g.row(t)
			v := e.BillingDetail.Voice
			time := int64(v.BilledSeconds/60*80_000_000 + 0.5)
			if v.Messages != 2 || v.MessagesCostNano != 2*price || v.MessagesUnpriced != (price == 0) || !near(e.CostNano, time+2*price) {
				t.Errorf("cost %d for %+v", e.CostNano, v)
			}
			want := "priced"
			if price == 0 {
				want = "unknown" // never as if they were free
			}
			if status := g.costStatus(t, e.ID); status != want {
				t.Errorf("cost status %s, want %s", status, want)
			}
		})
	}
}

// While the caller says itself when its speech ends, xAI bills the speech and
// not the time that passes.
func TestGrokPushToTalkIsBilledBySpeech(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startGrok(t, g.urlA)
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"turn_detection": nil}})
	c.wait("session.updated")
	c.send(map[string]any{"type": "input_audio_buffer.append", "audio": pcm(20_000)})
	c.send(map[string]any{"type": "input_audio_buffer.commit"})
	voiceWait(t, "the speech", func() bool { return len(p.heard("input_audio_buffer.commit")) == 1 })
	p.grokBegins("r1")
	p.grokSays("r1", 100, "Yes.")
	p.grokDone("r1", "completed", 27)
	c.wait("response.done")
	c.send(map[string]any{"type": "input_audio_buffer.append", "audio": pcm(3000)}) // not reported any more
	time.Sleep(1200 * time.Millisecond)
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	if v := g.row(t).BillingDetail.Voice; v.BilledSeconds != 30 {
		t.Errorf("billed %v s, want the 27 reported and the 3 since", v.BilledSeconds)
	}
}

func TestGrokEventsThatWouldEscapeControl(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startGrok(t, g.urlA)
	update := func(session map[string]any) map[string]any {
		return map[string]any{"type": "session.update", "session": session}
	}
	tools := func(kind string) map[string]any {
		return update(map[string]any{"tools": []any{map[string]any{"type": kind}}})
	}
	output := func(m map[string]any) map[string]any {
		return update(map[string]any{"audio": map[string]any{"output": m}})
	}
	for name, ev := range map[string]map[string]any{
		"web search":          tools("web_search"),
		"x search":            tools("x_search"),
		"file search":         tools("file_search"),
		"mcp":                 tools("mcp"),
		"another model":       update(map[string]any{"model": "grok-voice-2.0"}),
		"recorded for later":  update(map[string]any{"resumption": map[string]any{"enabled": true}}),
		"words replaced":      update(map[string]any{"replace": map[string]any{"yes": "no"}}),
		"binary speech":       output(map[string]any{"transport": "binary"}),
		"speech of no length": output(map[string]any{"format": map[string]any{"type": "audio/opus"}}),
		"unknown setting":     update(map[string]any{"new_thing": true}),
		"retrieve":            {"type": "conversation.item.retrieve", "item_id": "x"},
		"clear output":        {"type": "output_audio_buffer.clear"},
	} {
		before := len(c.events("error"))
		ev["event_id"] = "mine"
		c.send(ev)
		voiceWait(t, name+" to be refused", func() bool { return len(c.events("error")) > before })
		if e := c.events("error")[before]["error"].(map[string]any); e["code"] != CodeVoiceEvent || e["event_id"] != "mine" {
			t.Errorf("%s: %v", name, e)
		} else if why := map[string]string{"recorded for later": "never recorded", "words replaced": "Replacing words"}[name]; !strings.Contains(e["message"].(string), why) {
			t.Errorf("%s does not say why: %v", name, e)
		}
	}
	c.send(update(map[string]any{"voice": "eve", "model": "grok-voice-3.0", "reasoning": map[string]any{"effort": "none"}, "turn_detection": map[string]any{"type": "server_vad"},
		"audio": map[string]any{"output": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000}, "speed": 1.1}}}))
	c.wait("session.updated")
	if n := len(p.heard("session.update")); n != 1 {
		t.Errorf("%d settings reached the provider", n)
	}
	for _, q := range []string{"&conversation_id=c1", "&call_id=c1"} {
		if _, resp, err := g.dial(t, g.urlA, "/v1/realtime?model=grok-voice-3.0"+q, g.h.token); err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s was accepted", q)
		}
	}
}

// Searches at xAI are allowed with the administrator's switch. xAI does not
// say how many there were, so the call's cost is not known.
func TestGrokSearchesAreNotReported(t *testing.T) {
	g := newVoiceRig(t)
	g.set(t, func(v *store.VoiceSetting) { v.WebSearch = true })
	c, _ := g.startGrok(t, g.urlA)
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"tools": []any{map[string]any{"type": "web_search"}}}})
	c.wait("session.updated")
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	e := g.row(t)
	if status := g.costStatus(t, e.ID); status != "unknown" || !e.BillingDetail.Voice.UnreportedTools || e.CostNano == 0 {
		t.Errorf("cost status %s, %+v", status, e.BillingDetail.Voice)
	}
}

// xAI sends an answer more than a minute ahead of its voice. Janus hands it
// out as it plays, and drops the rest when the caller talks.
func TestGrokSpeechIsPacedAndDroppedOnInterruption(t *testing.T) {
	g := newVoiceRig(t)
	c, p := g.startGrok(t, g.urlA)
	since := time.Now()
	p.grokBegins("r1")
	p.grokSays("r1", 83_000, "A long story.")
	p.grokDone("r1", "completed", 4)
	got := func() (ms int) { return len(c.events("response.output_audio.delta")) * 480 }
	voiceWait(t, "speech", func() bool { return got() > 0 })
	time.Sleep(600 * time.Millisecond)
	// What may be out by now: the time that passed, on a busy machine more than
	// was slept, and what is sent ahead.
	most := func() int { return int((time.Since(since) + g.a.voiceTiming().lead).Milliseconds()) + 480 }
	if n := got(); n > most() {
		t.Fatalf("%d ms were handed out after %v", n, time.Since(since))
	}
	p.grokHears("q2", "Stop.")
	p.grokBegins("r2")
	p.grokSays("r2", 480, "Yes?")
	p.grokDone("r2", "completed", 5)
	// Without the drop this would take the rest of the story, over a minute.
	voiceWait(t, "the next answer", func() bool { return len(c.events("response.done")) == 2 })
	if n := got(); n > most()+480 {
		t.Errorf("%d ms were handed out after %v", n, time.Since(since))
	}
}

// The end of a call: a running answer is stopped, which brings its usage; a
// lost connection is not taken for a normal end.
func TestGrokEnds(t *testing.T) {
	t.Run("the caller drops", func(t *testing.T) {
		g := newVoiceRig(t)
		c, p := g.startGrok(t, g.urlA)
		p.grokBegins("r1")
		p.grokSays("r1", 480, "Well,")
		c.wait("response.output_audio.delta")
		_ = c.ws.CloseNow()
		e := g.row(t)
		if v := e.BillingDetail.Voice; e.FinishReason != voiceCallerDropped || len(p.heard("response.cancel")) != 1 || v.Responses != 1 || v.BilledSeconds != 4 {
			t.Errorf("%s, billed %+v, %d cancels", e.FinishReason, v, len(p.heard("response.cancel")))
		}
	})
	t.Run("nothing to stop", func(t *testing.T) {
		g := newVoiceRig(t)
		c, p := g.startGrok(t, g.urlA)
		began := time.Now()
		_ = c.ws.Close(websocket.StatusNormalClosure, "")
		g.row(t)
		if len(p.heard("response.cancel")) != 0 || time.Since(began) > 600*time.Millisecond {
			t.Errorf("it took %s", time.Since(began))
		}
	})
	for name, want := range map[string]string{"provider is lost": voiceProviderLost, "provider closes": voiceProviderClosed} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRig(t)
			c, p := g.startGrok(t, g.urlA)
			if want == voiceProviderLost {
				_ = p.ws.CloseNow()
			} else {
				_ = p.ws.Close(websocket.StatusNormalClosure, "")
			}
			c.ends()
			if e := g.row(t); e.FinishReason != want {
				t.Errorf("reason %s, want %s", e.FinishReason, want)
			}
		})
	}
}

func TestGrokCallEndsOnAnotherReplicasWord(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		do   func(t *testing.T, g *voiceRig)
		want string
	}{
		"quota": {func(t *testing.T, g *voiceRig) { g.quota(t, store.MetricCostUSD, 1) }, voiceQuota},
		"model off": {func(t *testing.T, g *voiceRig) {
			if err := g.h.store.SetModelStatus(ctx, g.grok.ID, store.ModelDisabled); err != nil {
				t.Fatal(err)
			}
		}, voiceModelOff},
		"token": {func(t *testing.T, g *voiceRig) {
			tokens, err := g.h.store.ListTokens(ctx, g.h.user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := g.h.store.RevokeToken(ctx, tokens[0].ID); err != nil {
				t.Fatal(err)
			}
		}, voiceTokenRevoked},
	} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRig(t)
			c, _ := g.startGrok(t, g.urlB)
			tc.do(t, g)
			g.a.InvalidateConfigCache() // the replica that made the change
			if code, _ := c.ends(); code != websocket.StatusPolicyViolation {
				t.Errorf("close code %d", code)
			}
			if e := g.row(t); e.FinishReason != tc.want || e.CostNano == 0 {
				t.Errorf("reason %s, cost %d", e.FinishReason, e.CostNano)
			}
		})
	}
}

func TestGrokBlockedPhraseEndsTheCall(t *testing.T) {
	for _, who := range []string{"caller", "model"} {
		t.Run(who, func(t *testing.T) {
			g := newVoiceRig(t)
			g.policy(t, nil)
			c, p := g.startGrok(t, g.urlA)
			// Words the caller tells the transcriber to expect would steer
			// what the checks read, and half-heard ones are not read at all.
			c.send(map[string]any{"type": "session.update", "session": map[string]any{"audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"keyterms": []any{"falcon"}}}}}})
			c.wait("error")
			p.send(map[string]any{"type": "conversation.item.input_audio_transcription.updated", "item_id": "q1", "transcript": "about project falcon"})
			p.send(map[string]any{"type": "response.content_part.added", "response_id": "r0", "item_id": "i0"})
			c.wait("response.content_part.added") // so what came before it was delivered, or not
			if who == "caller" {
				p.grokHears("q1", "Tell me about Project Falcon.")
			} else {
				p.grokBegins("r1")
				p.grokSays("r1", 480, "It is called ", "Project Falcon", " today.")
			}
			if code, last := c.ends(); code != websocket.StatusPolicyViolation || last["code"] != CodeSecurityBlocked {
				t.Errorf("%d %v", code, last)
			}
			c.mu.Lock()
			raw, _ := json.Marshal(c.got)
			c.mu.Unlock()
			if strings.Contains(strings.ToLower(string(raw)), "project falcon") {
				t.Error("the phrase was delivered")
			}
			if e := g.row(t); e.FinishReason != voiceSecurityBlocked || e.SecgwAction != store.SecgwActionBlocked {
				t.Errorf("row %s %s", e.FinishReason, e.SecgwAction)
			}
		})
	}
}

// A child's instructions have to be in force. An error of xAI's does not say
// which event it is about, so Janus looks at the settings it confirms.
func TestGrokChildInstructions(t *testing.T) {
	g := newChildRig(t)
	dial := func() (*voiceClient, *fakeVoiceConn) {
		n := g.f.calls()
		c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=grok-voice-3.0", g.token)
		if err != nil {
			t.Fatal(err)
		}
		return c, g.f.call(n)
	}
	c, p := dial()
	voiceWait(t, "the instructions", func() bool { return len(p.heard("session.update")) == 1 })
	rules := p.heard("session.update")[0]["session"].(map[string]any)["instructions"].(string)
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"instructions": "Talk like a pirate."}})
	c.wait("session.updated")
	if got := p.heard("session.update")[1]["session"].(map[string]any)["instructions"].(string); rules == "" || !strings.HasPrefix(got, rules) || !strings.Contains(got, "pirate") {
		t.Errorf("instructions = %q", got)
	}
	if ev := c.wait("session.updated"); ev["session"].(map[string]any)["instructions"] != "Talk like a pirate." {
		t.Errorf("the child's app sees %v", ev["session"])
	}
	c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "force_message", "content": []any{map[string]any{"type": "input_text", "text": "Say this"}}}})
	c.wait("error")
	_ = c.ws.Close(websocket.StatusNormalClosure, "")

	g.f.mu.Lock()
	g.f.deaf = true
	g.f.mu.Unlock()
	c, _ = dial()
	if code, last := c.ends(); code != websocket.StatusPolicyViolation || last == nil {
		t.Errorf("a call without the instructions went on: %d %v", code, last)
	}
}

func TestGrokChildAnswerWithheld(t *testing.T) {
	g := newChildRig(t)
	n := g.f.calls()
	c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=grok-voice-3.0", g.token)
	if err != nil {
		t.Fatal(err)
	}
	p := g.f.call(n)
	voiceWait(t, "the instructions", func() bool { return len(p.heard("session.update")) == 1 })
	p.grokHears("q1", "Solve twelve times thirteen.")
	p.grokBegins("r1")
	p.grokSays("r1", 5000, "Sure. ", "The answer ", "is one ", "hundred ", "fifty-six. ", "Do ")
	voiceWait(t, "the answer to be stopped", func() bool { return len(p.heard("response.cancel")) == 1 })
	voiceWait(t, "the note", func() bool { return len(c.events("error")) > 0 })
	if n := len(c.events("response.output_audio.delta")); n > 8 {
		t.Errorf("%d pieces of the answer were heard", n)
	}
	raw, _ := json.Marshal(c.events("response.output_audio_transcript.delta"))
	if strings.Contains(string(raw), "fifty") {
		t.Error("the answer was shown")
	}
	c.send(map[string]any{"type": "input_audio_buffer.append", "audio": pcm(20)})
	voiceWait(t, "the call to go on", func() bool { return len(p.heard("input_audio_buffer.append")) == 1 })
}

// Behind another name the model still decides how it is spoken to.
func TestGrokThroughAManagedModel(t *testing.T) {
	g := newVoiceRig(t)
	ctx := context.Background()
	mm, err := g.h.store.CreateManagedModel(ctx, "house-voice", "", g.grok.ID, g.h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.CreateGrant(ctx, mm.ID, store.ModelKindManaged, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	c, _, err := g.dial(t, g.urlA, "/v1/realtime?model=house-voice", g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	c.wait("session.created")
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	if e := g.row(t); e.BillingDetail.Voice.BilledSeconds == 0 || e.ManagedModelID != mm.ID || e.ModelID != g.grok.ID {
		t.Errorf("row = %+v", e)
	}
}
