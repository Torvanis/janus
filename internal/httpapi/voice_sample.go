package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// Voice samples: a person choosing a voice hears it say one sentence.
//
// A sample is a relay call like any other (voice.go), opened by the browser as
// a call in Chat is (chat_voice.go), with the same limits, checks, quotas,
// metering and record. Only nobody talks to it: the voice says Janus's
// sentence, and the call ends. The speech goes to the page as it is made and
// is kept nowhere.

const (
	voiceSampleText = "Hi there, this is how I sound when we talk."
	// voiceSampleClientApp names samples in the request log.
	voiceSampleClientApp = "janus-chat-voice-sample"
	// voiceSamplesPerMinute is per person, on all replicas together.
	voiceSamplesPerMinute = 10
)

type voiceSample struct {
	c     *voiceCall
	talk  voice.Dialogue
	voice string
	// said is only used by the provider's reader.
	said *voice.Recital

	mu   sync.Mutex
	pcm  []byte        // not yet sent to the page
	more chan struct{} // there is some
}

// handleChatVoiceSample answers with one JSON object a line: speech as it
// comes ({"pcm": base64}, 24 kHz mono 16-bit), then {"done": true} or
// {"error": {...}}. What goes wrong before the first sound is a normal error.
func (s *Server) handleChatVoiceSample(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VoiceModel string `json:"voice_model"`
		Voice      string `json:"voice"`
		// Speak is a text-to-speech model an administrator is putting a
		// voice together with; voice_model is empty then.
		Speak string `json:"speak"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if ref, speak := strings.TrimSpace(body.VoiceModel), strings.TrimSpace(body.Speak); speak != "" || store.IsChatVoiceSteps(ref) {
		s.sayStepsSample(w, r, ref, speak, strings.TrimSpace(body.Voice))
		return
	}
	p, err := s.newVoiceSample(r, strings.TrimSpace(body.VoiceModel), strings.TrimSpace(body.Voice))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	c := p.c
	if ok, resetAt := s.RateLimits.Allow("voice_sample|"+c.event.UserID, voiceSamplesPerMinute, time.Now()); !ok {
		s.rejectProxyEvent(w, r, ErrRateLimited("That is a lot of voice samples in a short time. Wait a moment and try again.").WithReset(resetAt), c.event, c.started)
		return
	}
	if apiErr := c.waitForRoom(r.Context(), func() *APIError { return s.voice.add(c, s.voiceSetting(r.Context())) }); apiErr != nil {
		s.rejectProxyEvent(w, r, apiErr, c.event, c.started)
		return
	}
	// Whatever the page does, the provider's session is closed properly.
	ctx := context.WithoutCancel(c.r.Context())
	if apiErr := p.open(ctx); apiErr != nil {
		c.leavePool()
		s.voice.remove(c)
		s.rejectProxyEvent(w, r, apiErr, c.event, c.started)
		return
	}
	left := context.AfterFunc(r.Context(), func() { c.end(voiceEnd{reason: voiceCallerDropped}) })
	c.spawn(ctx, "sample", func() {
		defer s.voice.remove(c)
		defer left()
		p.run(ctx)
	})
	p.deliver(w, r)
}

// newVoiceSample is a sample of a voice the person may use.
func (s *Server) newVoiceSample(r *http.Request, model, name string) (*voiceSample, error) {
	ctx := r.Context()
	user := UserFrom(ctx)
	view := s.chatVoiceFor(ctx, user, nil)
	if view.Reason == "off" || view.Reason == "child" {
		return nil, errChatVoice(view.Reason)
	}
	chosen, adminTry := view.has(model), false
	if chosen == nil && user.IsAdmin() {
		// Choosing the default for everyone, perhaps before it is saved.
		all := s.chatVoiceChoices(ctx).Models
		if i := slices.IndexFunc(all, func(m chatVoiceModel) bool { return m.Name == model }); i >= 0 {
			chosen, adminTry = &all[i], true
		}
	}
	if chosen == nil {
		if model == "" {
			return nil, ErrInvalidRequest("Name the voice model to hear.").WithParam("voice_model")
		}
		if view.Reason == chatNotResponding {
			return nil, errChatVoice(view.Reason)
		}
		return nil, ErrModelNotGranted(model)
	}
	if !voice.KnownVoice(chosen.Kind, name) {
		return nil, ErrInvalidRequest("This model has no voice by that name. Pick one from the list.").WithParam("voice")
	}
	team, err := s.chatBillingTeam(ctx, user)
	if err != nil {
		return nil, err
	}
	token, err := s.Store.ChatToken(ctx, user.ID, team)
	if err != nil {
		return nil, teamContextError(err)
	}
	c := s.voiceCallFromPage(r, chosen.Kind, "", token, voiceSampleClientApp)
	c.adminTry = adminTry
	c.modelName = chosen.Name
	c.event.ModelName, c.event.RequestedModelName = truncate(chosen.Name, 256), truncate(chosen.Name, 256)
	offered := chosen.Name
	if adminTry {
		offered = ""
	}
	c.confirm = func(ctx context.Context) (*voicePrincipal, error) { return c.confirmPage(ctx, offered) }
	c.sample = &voiceSample{c: c, talk: c.codec.(voice.Dialogue), voice: name, said: voice.NewRecital(voiceSampleText), more: make(chan struct{}, 1)}
	return c.sample, nil
}

// waitForRoom lets a sample wait a moment when there are as many calls as
// allowed: one of them can be the sample before it, whose page has just let go
// of it.
func (c *voiceCall) waitForRoom(ctx context.Context, try func() *APIError) *APIError {
	for since := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		apiErr := try()
		if apiErr == nil || apiErr.Code != CodeVoiceLimit || c.sample == nil || time.Since(since) > c.timing.room || ctx.Err() != nil {
			return apiErr
		}
	}
}

func (p *voiceSample) open(ctx context.Context) *APIError {
	ctx, cancel := context.WithTimeout(ctx, p.c.timing.sample)
	defer cancel()
	if apiErr := p.c.admit(ctx, p.c.modelName); apiErr != nil {
		return apiErr
	}
	return p.c.openAs(ctx, p.talk.Recite(voice.Setup{Model: p.c.modelName, Voice: p.voice}, voiceSampleText))
}

func (p *voiceSample) run(ctx context.Context) {
	c := p.c
	limit := time.AfterFunc(c.timing.sample, func() {
		c.end(voiceEnd{reason: voiceUnsaid, err: newError(http.StatusGatewayTimeout, CodeUpstreamDown, "server_error", "The voice did not answer in time. Try again in a moment.")})
	})
	defer limit.Stop()
	if c.codec.Protocol().Delegates() {
		// Its clock runs on what it hears.
		c.spawn(ctx, "silence", func() { p.silence(ctx) })
	}
	c.run(ctx)
}

// silence is a caller who says nothing.
func (p *voiceSample) silence(ctx context.Context) {
	const step = 40 * time.Millisecond
	nothing := p.talk.Hear(make([]byte, 48*step.Milliseconds()))
	tick := time.NewTicker(step)
	defer tick.Stop()
	for {
		p.c.toProvider(ctx, nothing)
		select {
		case <-p.c.done:
			return
		case <-tick.C:
		}
	}
}

// event takes one provider event.
func (p *voiceSample) event(ctx context.Context, ev voice.Event) {
	c := p.c
	pcm, over := p.said.Add(ev)
	if len(pcm) > 0 {
		p.mu.Lock()
		p.pcm = append(p.pcm, pcm...)
		p.mu.Unlock()
		select {
		case p.more <- struct{}{}:
		default:
		}
	}
	switch refused := ev.Type == "error" && !p.said.Heard(); {
	case refused:
		c.s.Logger.WarnContext(ctx, "voice: the provider refused a sample", "code", providerErrorCode(ev.Raw), "request_id", c.event.RequestID)
		fallthrough
	case over && !p.said.Heard():
		c.end(voiceEnd{reason: voiceUnsaid, err: newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
			"The voice provider could not make this sample. Try again, or pick another voice.")})
	case over:
		c.end(voiceEnd{reason: voiceCompleted})
	}
}

// deliver passes the speech on until the sentence, or the call, is over. The
// record is written behind it.
func (p *voiceSample) deliver(w http.ResponseWriter, r *http.Request) {
	flush, lines := http.NewResponseController(w), json.NewEncoder(w)
	begun := false
	send := func() {
		p.mu.Lock()
		pcm := p.pcm
		p.pcm = nil
		p.mu.Unlock()
		if len(pcm) == 0 {
			return
		}
		if !begun {
			begun = true
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		}
		_ = lines.Encode(map[string]any{"pcm": pcm})
		_ = flush.Flush()
	}
	for over := false; !over; {
		select {
		case <-p.more:
		case <-p.c.done:
			over = true
		}
		send()
	}
	apiErr := p.c.why.err
	if apiErr == nil && p.c.why.reason != voiceCompleted {
		apiErr = ErrUpstreamUnavailable(p.c.model.UpstreamName)
	}
	switch {
	case apiErr == nil:
		_ = lines.Encode(map[string]any{"done": true})
	case !begun:
		WriteError(w, r, apiErr)
	default:
		apiErr.RequestID = p.c.event.RequestID
		_ = lines.Encode(map[string]any{"error": apiErr})
	}
}
