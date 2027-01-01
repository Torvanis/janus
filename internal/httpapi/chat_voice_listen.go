package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/authz"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// Names of a call's own requests in the request log.
const (
	voiceListenClientApp = "janus-chat-voice-listen"
	voiceSpeakClientApp  = "janus-chat-voice-speak"
)

const (
	// listenSlow is how long a speech-to-text model may take for a clip, and
	// dictateSlow how long one that listens live may take to finish once the
	// person has stopped.
	listenSlow  = 30 * time.Second
	dictateSlow = 10 * time.Second
)

// --- a request of the call ----------------------------------------------------------

// stepAnswer is the answer to one in-process request, read while it comes.
type stepAnswer struct {
	header http.Header
	body   *io.PipeReader
}

func (a *stepAnswer) Close() { _ = a.body.CloseWithError(io.ErrClosedPipe) }

// stepWriter is the http.ResponseWriter the gateway answers into.
type stepWriter struct {
	header http.Header
	status int
	sent   http.Header // as of the status
	out    *io.PipeWriter
	begun  chan struct{}
	once   sync.Once
}

func (w *stepWriter) Header() http.Header { return w.header }
func (w *stepWriter) Flush()              {}
func (w *stepWriter) WriteHeader(status int) {
	w.once.Do(func() {
		w.status, w.sent = status, w.header.Clone()
		close(w.begun)
	})
}

func (w *stepWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.out.Write(b)
}

// errStepCut is how an answer ends that broke off: without it, half a sentence
// would pass for a whole one.
var errStepCut = errors.New("the model's answer broke off")

func (w *stepWriter) cut() { _ = w.out.CloseWithError(errStepCut) }

// request sends one request of the call through the gateway, as the person's
// own. An answer that is an error comes back as one.
func (p *chatPipe) request(ctx context.Context, model, path, contentType string, payload []byte, app string) (*stepAnswer, *APIError) {
	who := p.c.who.Load()
	ctx = withChatOrigin(ctx, p.origin)
	in, out := io.Pipe()
	w := &stepWriter{header: http.Header{}, out: out, begun: make(chan struct{})}
	ctx = context.WithValue(ctx, ctxVoiceStep, &voiceStep{model: model, callID: p.c.event.ID, granted: p.granted, cut: w.cut})
	req, err := chatProxyCall(ctx, who.user, who.token, store.NewID(), http.MethodPost, path, payload,
		map[string]string{"Content-Type": contentType, "X-Janus-Agent": app})
	if err != nil {
		return nil, ErrInternal()
	}
	p.busy.Add(1)
	p.c.spawn(ctx, "gateway request", func() {
		defer p.busy.Add(-1)
		defer func() {
			w.WriteHeader(http.StatusBadGateway) // had it said nothing
			_ = out.Close()
		}()
		p.s.handleProxy(w, req)
		if usd, err := strconv.ParseFloat(w.header.Get("X-Janus-Cost-USD"), 64); err == nil {
			p.cost.Add(usage.NanoFromUSD(usd))
		}
	})
	select {
	case <-w.begun:
	case <-ctx.Done():
		_ = in.CloseWithError(ctx.Err())
		return nil, ErrRequestStopped()
	}
	answer := &stepAnswer{header: w.sent, body: in}
	if w.status < 300 {
		return answer, nil
	}
	defer answer.Close()
	raw, _ := io.ReadAll(io.LimitReader(in, 64<<10))
	return nil, stepError(w.status, raw)
}

// stepError is what the gateway answered instead: its own errors have a
// message for people. What a provider says stays in the request log.
func stepError(status int, raw []byte) *APIError {
	var body struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	code, _ := body.Error.Code.(string)
	if strings.Contains(code, ".") && body.Error.Message != "" { // Janus's own
		return newError(status, code, "invalid_request_error", body.Error.Message)
	}
	return newError(status, CodeUpstreamDown, "server_error", fmt.Sprintf("The model answered with an error (HTTP %d).", status))
}

// --- clips --------------------------------------------------------------------------

// transcribe has a clip written down.
func (p *chatPipe) transcribe(ctx context.Context, t *pipeTurn, part *pipePart) {
	pcm := part.pcm
	p.busy.Add(1)
	p.c.spawn(ctx, "transcription", func() {
		defer p.busy.Add(-1)
		text, err := p.transcribeClip(ctx, pcm)
		p.post(func() {
			if err != nil {
				part.fail(err)
			} else {
				part.finish(text)
			}
			p.written(ctx, t)
		})
	})
}

func (p *chatPipe) transcribeClip(ctx context.Context, pcm []byte) (text string, apiErr *APIError) {
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	_ = mw.WriteField("model", p.steps.Listen)
	_ = mw.WriteField("response_format", "json")
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="speech.wav"`)
	h.Set("Content-Type", "audio/wav")
	fw, _ := mw.CreatePart(h)
	_, _ = fw.Write(voice.WAV(pcm))
	_ = mw.Close()
	for try := 0; ; try++ {
		if text, apiErr = p.transcribeOnce(ctx, mw.FormDataContentType(), form.Bytes()); apiErr == nil || try > 0 || ctx.Err() != nil || apiErr.Status() < 500 || apiErr.Status() == http.StatusGatewayTimeout {
			return text, apiErr
		}
	}
}

func (p *chatPipe) transcribeOnce(ctx context.Context, contentType string, payload []byte) (string, *APIError) {
	wait, cancel := context.WithTimeout(ctx, p.slow.listen)
	defer cancel()
	late := newError(http.StatusGatewayTimeout, CodeUpstreamDown, "server_error", "The speech-to-text model took too long.")
	answer, apiErr := p.request(wait, p.steps.Listen, "/v1/audio/transcriptions", contentType, payload, voiceListenClientApp)
	if apiErr != nil {
		if wait.Err() != nil {
			apiErr = late
		}
		return "", apiErr
	}
	defer answer.Close()
	raw, err := io.ReadAll(io.LimitReader(answer.body, 4<<20))
	if err != nil {
		return "", late
	}
	var body struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Text == nil {
		return "", newError(http.StatusBadGateway, CodeUpstreamDown, "server_error", "The speech-to-text model sent an answer Janus cannot read.")
	}
	return *body.Text, nil
}

// --- live ----------------------------------------------------------------------------

// listensLive reports whether the speech-to-text model gets speech while it is
// said.
func (p *chatPipe) listensLive() bool {
	if p.noLive.Load() || p.steps.Live == store.ChatVoiceLiveOff {
		return false
	}
	resolved, err := p.s.cachedResolveModel(p.v.page.Context(), p.steps.Listen)
	if err != nil || resolved.Model == nil || !plainSpeech(resolved.Model.AdapterType) {
		return false // the provider's translation is for clips
	}
	up, err := p.s.cachedUpstreamByID(p.v.page.Context(), resolved.Model.UpstreamID)
	if err != nil {
		return false
	}
	_, live := voice.DictationFor(up.BaseURL, resolved.Model.Name)
	return live || p.steps.Live == store.ChatVoiceLiveOn
}

// dictate has a stretch of speech written down while it is said. Whatever goes
// wrong with that, the sound is still there: it is then sent as a clip.
func (p *chatPipe) dictate(ctx context.Context, t *pipeTurn, part *pipePart) {
	feed := part.feed
	p.busy.Add(1)
	p.c.spawn(ctx, "dictation", func() {
		defer p.busy.Add(-1)
		err := p.dictateLive(ctx, feed, func(got voice.Dictated, over bool) {
			p.post(func() {
				if part.done {
					return
				}
				part.text, part.settled = strings.TrimSpace(got.Text), got.Settled && part.rests
				part.behind = part.behind || part.settled && t.voiced >= pipeMeant && !hasWords(part.text)
				if over {
					part.finish(got.Text)
				}
				p.written(ctx, t)
			})
		})
		if err == nil || ctx.Err() != nil {
			return
		}
		var refused *voice.DictationRefused
		var apiErr *APIError
		switch {
		case errors.As(err, &refused), errors.Is(err, errDictationLate):
			p.noLive.Store(true) // clips for the rest of the call
		case errors.As(err, &apiErr):
			p.post(func() { part.fail(apiErr) }) // a clip would be refused as well
			return
		}
		p.s.Logger.WarnContext(ctx, "voice: live transcription failed; sending the clip instead", "model", p.steps.Listen, "error", err.Error(), "request_id", p.c.event.RequestID)
		p.post(func() { part.lost = true })
		for range feed { //nolint:revive // wait until the person has stopped
		}
		p.post(func() { p.transcribe(ctx, t, part) })
	})
}

// errDictationLate is a model that took the speech and did not finish writing.
var errDictationLate = errors.New("the final text did not come in time")

// dictateLive runs one socket. It is one request of the person, admitted,
// metered and recorded like the clip it replaces.
func (p *chatPipe) dictateLive(ctx context.Context, feed <-chan []byte, tell func(got voice.Dictated, over bool)) error {
	started := time.Now()
	e := p.dictationEvent()
	model, up, rates, apiErr := p.admitDictation(ctx, e)
	if apiErr != nil {
		e.HTTPStatus, e.ErrorCode, e.AccountingMode = apiErr.Status(), apiErr.Code, usage.AccountingNone
		p.s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
		p.s.releaseMediaHold(ctx, e)
		p.s.writeUsage(ctx, e, "write refused voice request", nil)
		return apiErr
	}
	e.HTTPStatus = http.StatusSwitchingProtocols
	last, sent, err := p.runDictation(ctx, model, up, feed, tell, e, started)
	seconds := sent.Seconds()
	if last.Seconds > 0 {
		seconds = last.Seconds
	}
	// The connection is open while the person talks, which is no answer time:
	// like the length of a call it stays out of the latency figures.
	e.LatencyMs = 0
	switch {
	case ctx.Err() != nil && !last.Done:
		e.FinishReason = "interrupted"
	case err != nil:
		e.ErrorCode = CodeUpstreamInterrupted
	default:
		e.FinishReason = "stop"
	}
	var refused *voice.DictationRefused
	if errors.As(err, &refused) {
		e.HTTPStatus, e.ErrorCode, e.AccountingMode = refused.Status, CodeUpstreamDown, usage.AccountingNone
	} else if err != nil && seconds == 0 {
		e.HTTPStatus, e.ErrorCode, e.AccountingMode = http.StatusBadGateway, CodeUpstreamDown, usage.AccountingNone
	} else if seconds > 0 {
		e.MediaKind, e.MediaCount, e.MediaSeconds = store.MediaKindTranscription, 1, seconds
		e.Measured = &usage.UnitUse{Base: usage.LineAudioMinute, Quantity: seconds / 60, Source: usage.MeasureRequest}
		p.s.applyUsage(e, adapter.Usage{TokensIn: last.TokensIn, TokensOut: last.TokensOut, Reported: last.TokensIn+last.TokensOut > 0}, rates, 0)
	} else {
		e.AccountingMode = usage.AccountingNone
	}
	p.cost.Add(e.CostNano)
	p.s.recordEvent(ctx, e, p.c.who.Load().quota, model, nil)
	p.s.observeProxyMetrics(e, up.Name, time.Time{}) // as long as the person spoke
	return err
}

func (p *chatPipe) runDictation(ctx context.Context, model *store.Model, up *store.Upstream, feed <-chan []byte, tell func(voice.Dictated, bool), e *store.UsageEvent, started time.Time) (last voice.Dictated, sent time.Duration, _ error) {
	key, err := p.s.Cipher.Decrypt(up.EncryptedKey())
	if err != nil {
		return last, 0, ErrUpstreamUnavailable(up.Name)
	}
	header := http.Header{"User-Agent": {"janus-gateway"}}
	if key != "" {
		header.Set("Authorization", "Bearer "+key)
	}
	kind, _ := voice.DictationFor(up.BaseURL, model.Name)
	got := make(chan voice.Dictated, 64)
	open, cancel := context.WithTimeout(ctx, p.c.timing.dial)
	defer cancel()
	d, err := voice.Dictate(open, kind, p.s.ownUpstreamClient(ctx, up.ID, up.BaseURL), func(path string) string { return adapter.JoinURL(up.BaseURL, path) }, header, model.Name, func(x voice.Dictated) {
		select {
		case got <- x:
		case <-ctx.Done():
		}
	})
	if err != nil {
		if ctx.Err() == nil {
			p.s.Metrics.UpstreamErrors.WithLabelValues(up.Name, "unreachable").Inc()
		}
		return last, 0, err
	}
	defer d.Close()
	defer func() { sent = d.Sent() }()
	var late <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return last, 0, ctx.Err()
		case <-late:
			return last, 0, errDictationLate
		case pcm, ok := <-feed:
			switch {
			case ok && pcm == nil:
				err = d.Flush()
			case ok:
				err = d.Hear(pcm)
			default:
				feed, late = nil, time.After(p.slow.dictate)
				err = d.Finish()
			}
			if err != nil {
				return last, 0, err
			}
		case last = <-got:
			if e.TTFBMs == 0 {
				e.TTFBMs = int(time.Since(started).Milliseconds())
			}
			if last.Err != nil {
				return last, 0, last.Err
			}
			tell(last, last.Done && feed == nil)
			if last.Done {
				if feed != nil {
					return last, 0, errors.New("the model stopped listening before the person stopped talking")
				}
				return last, 0, nil
			}
		}
	}
}

func (p *chatPipe) dictationEvent() *store.UsageEvent {
	src := p.c.event
	return &store.UsageEvent{ID: store.NewID(), UserID: src.UserID, TokenID: src.TokenID, TeamIDs: src.TeamIDs, GroupIDs: src.GroupIDs, Project: src.Project, CostCenter: src.CostCenter,
		EndpointPath: "/v1/realtime", HTTPMethod: http.MethodGet, Modality: adapter.ModalitySTT, Streaming: true, UserAgent: src.UserAgent, ClientIP: src.ClientIP,
		XForwardedFor: src.XForwardedFor, Referer: src.Referer, ClientApp: voiceListenClientApp, ModelName: truncate(p.steps.Listen, 256), RequestedModelName: truncate(p.steps.Listen, 256),
		RequestID: store.NewID(), ChatSubcall: true, VoiceCallID: src.ID, CostStatus: src.CostStatus}
}

// admitDictation asks what the gateway asks of any request, in the same order.
// Its text is judged where it becomes a question.
func (p *chatPipe) admitDictation(ctx context.Context, e *store.UsageEvent) (*store.Model, *store.Upstream, usage.Rates, *APIError) {
	s, who, name := p.s, p.c.who.Load(), p.steps.Listen
	var none usage.Rates
	rules, err := s.cachedBlockingRules(ctx)
	if err != nil {
		return nil, nil, none, s.lookupError(ctx, "blocking rules", err)
	}
	if rule, _ := authz.Match(rules, authz.SignalsFromRequest(p.c.r, e.ClientIP, s.trustedForwardedFor(p.c.r), who.token.Prefix, name)); rule != nil {
		e.BlockingRuleID = rule.ID
		return nil, nil, none, ErrEndpointBlocked().WithReason(rule.Reason)
	}
	resolved, err := s.cachedResolveModel(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, none, newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error", "The speech-to-text model is turned off.")
		}
		return nil, nil, none, s.lookupError(ctx, "model", err)
	}
	resolved = s.applyManagedFallback(ctx, resolved)
	model := resolved.Model
	var also []string
	if m := resolved.Managed; m != nil {
		e.ManagedModelID = m.ID
		also = []string{m.ID}
	}
	s.stampServedModel(ctx, e, model)
	eng, _ := p.c.guard.inUse()
	if familyModelBlocked(eng, e.UserID, model.ID, model.PublicName(), model.Name, name) {
		return nil, nil, none, errFamily(familyModelNotice)
	}
	up, err := s.cachedUpstreamByID(ctx, model.UpstreamID)
	if err != nil {
		return nil, nil, none, s.upstreamLookupError(ctx, model.UpstreamName, err)
	}
	if !up.Enabled {
		return nil, nil, none, ErrUpstreamDisabled(name, model.UpstreamName)
	}
	decision, err := s.Quota.CheckIgnoring(ctx, who.quota, model.ID, store.MetricRequests, also...)
	if err != nil {
		return nil, nil, none, s.lookupError(ctx, "quota", err)
	}
	if !decision.Allowed {
		e.QuotaViolated = true
		return nil, nil, none, ErrQuotaExceeded(quotaBreachMessage("Your", decision.Breached)).WithReset(decision.Breached.ResetAt)
	}
	rates := s.modelRates(ctx, model)
	stampReportingCost(e, rates, s.cachedRateCard(ctx, model.ID).OK, s.Config.LocalOnly)
	perRequest, _, _ := rates.RequestPrice(1, nil)
	if apiErr := s.reserveMedia(ctx, who.quota, model.ID, also, quota.Media{Kind: store.MediaKindTranscription, Count: 1, Seconds: dictationPlanSeconds, CostNano: perRequest}, e); apiErr != nil {
		return nil, nil, none, apiErr
	}
	return model, up, rates, nil
}

// dictationPlanSeconds is what a stretch of speech is taken for in the quotas
// until its length is known.
const dictationPlanSeconds = 15
