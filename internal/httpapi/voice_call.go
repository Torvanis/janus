package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// Why a call ended (the request log's close reason and the metric's label).
const (
	voiceCompleted       = "completed"        // the caller ended the session, or hung up
	voiceCallerDropped   = "caller_dropped"   // the caller's connection was lost
	voiceProviderClosed  = "provider_closed"  // the provider ended the session
	voiceProviderLimit   = "provider_limit"   // the provider's longest session was reached
	voiceProviderLost    = "provider_lost"    // the provider's connection was lost
	voiceMaxLength       = "max_length"       // the administrator's longest call
	voiceIdle            = "idle"             // nobody spoke
	voiceQuota           = "quota_exceeded"   //
	voiceTokenRevoked    = "token_revoked"    // or expired, or deleted
	voiceUserDisabled    = "user_disabled"    //
	voiceAccessRemoved   = "access_removed"   // the grant or the team membership is gone
	voiceModelOff        = "model_disabled"   // the model or its upstream was turned off
	voiceRuleBlocked     = "rule_blocked"     // a blocking rule matches now
	voiceSecurityBlocked = "security_blocked" // a check matched, or could not run
	voicePolicyChanged   = "policy_changed"   // a policy that refuses voice applies now
	voiceUnverified      = "unverified"       // the database could not confirm the caller for too long
	voiceShutdown        = "shutdown"         // this replica is stopping
	voiceInternal        = "internal_error"   // a fault in Janus
	voiceUnsaid          = "not_said"         // a sample whose sentence did not come
	voiceReplicaLost     = "replica_lost"     // another replica recorded a call whose replica vanished
	voiceRefused         = "refused"          // it never began
)

// voiceUnverifiedGrace is how long a call goes on while the database cannot
// confirm that the caller may still have it.
const voiceUnverifiedGrace = time.Minute

// voiceEnd is how a call ends. err is nil when nobody has to be told.
type voiceEnd struct {
	reason string
	err    *APIError
	code   websocket.StatusCode
}

// voiceCall is one call: a caller's WebSocket, a provider's, and everything
// decided about them.
type voiceCall struct {
	s       *Server
	r       *http.Request
	codec   voice.Codec
	event   *store.UsageEvent
	started time.Time
	timing  voiceTiming

	// The caller. presented is the token as sent, kept only in memory so
	// that a revocation is noticed during the call.
	who       atomic.Pointer[voicePrincipal]
	presented string

	// billRuns says who pays for the call's classifier runs, those that are
	// waiting for it included (classifier_cost.go).
	billRuns func()

	modelName string
	accessID  string
	resolved  store.ResolvedModel
	model     *store.Model
	route     *poolRoute
	// personal is set for a call on the person's own plan. It has no
	// upstream, no price and nothing to fall back on.
	personal *personalRoute

	client   *websocket.Conn
	provider voice.Link
	// opening is the checked first event of a protocol whose first event
	// names the model.
	opening []byte
	// chat is set for a call in Janus Chat: the client is a browser that
	// speaks Janus's own small protocol (chat_voice_call.go).
	chat *chatVoice
	// pipe is set for a voice made of steps, which has no provider's session
	// (chat_voice_pipe.go).
	pipe *chatPipe
	// sample is set when the voice only says one sentence for a person who
	// is choosing one (voice_sample.go). There is no client then.
	sample *voiceSample
	// confirm asks again who is calling, for calls a browser opened. Calls
	// of a program are held against their token.
	confirm func(context.Context) (*voicePrincipal, error)
	// adminTry is set when an administrator tries a voice out in the
	// console. Like the console's other tests that needs no grant.
	adminTry bool
	// providerKey is only kept to make sure no event quotes it.
	providerKey string
	outbox      *voice.Outbox
	guard       voiceGuard
	meter       voiceMeter
	session     *store.VoiceSession

	// reading is held while a provider event is taken in, so its usage is
	// counted before anyone sees that it was the last one.
	reading      sync.Mutex
	endOnce      sync.Once
	why          voiceEnd
	done         chan struct{} // closed by end
	providerGone chan struct{} // closed when the provider's side is over

	bytesIn, bytesOut atomic.Int64
	active            atomic.Int64 // when the conversation last showed a sign of life, as time since started
	expiresAt         atomic.Int64
	closing           atomic.Bool // the caller asked to end the session
	lastWords         atomic.Pointer[[]byte]
	unverified        time.Time
	weighed           int // usage reports at the last look at the quotas
	weighedAt         time.Time
	swept             bool // another replica took this one for dead and recorded the call
}

// spawn runs one of the call's goroutines. The HTTP server only recovers from
// a panic on the request's own goroutine: without this, one event that trips
// a bug would take down every call and request on the replica.
func (c *voiceCall) spawn(ctx context.Context, what string, f func()) {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				c.s.Logger.ErrorContext(ctx, "voice: call goroutine panicked", "in", what, "panic", fmt.Sprintf("%T", p), "stack", string(debug.Stack()), "request_id", c.event.RequestID)
				c.end(voiceEnd{reason: voiceInternal, err: ErrInternal(), code: websocket.StatusInternalError})
			}
		}()
		f()
	}()
}

// end ends the call. The first reason wins. What is told to the caller goes
// out at once and speech still queued is dropped; the provider's final usage
// is collected afterwards.
func (c *voiceCall) end(why voiceEnd) {
	c.endOnce.Do(func() {
		c.why = why
		if why.err != nil {
			c.outbox.Cut(c.lastEvents(why.err, why.reason)...)
		} else {
			c.outbox.Close()
		}
		close(c.done)
	})
}

func (c *voiceCall) ended() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// run relays the call until it ends and records it.
func (c *voiceCall) run(ctx context.Context) {
	s := c.s
	s.Metrics.VoiceCallsActive.Inc()
	defer s.Metrics.VoiceCallsActive.Dec()
	c.touch()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c.save(ctx)
	if c.pipe != nil {
		c.spawn(ctx, "steps", func() {
			defer close(c.providerGone)
			c.pipe.run(ctx)
		})
	} else {
		c.spawn(ctx, "provider", func() { c.readProvider(ctx) })
	}
	delivered := make(chan struct{})
	c.spawn(ctx, "delivery", func() {
		defer close(delivered)
		c.writeClient(ctx)
	})
	if c.client != nil {
		c.spawn(ctx, "caller", func() { c.readClient(ctx) })
	}
	judged := c.guard.start(ctx, c)
	if c.chat != nil {
		c.spawn(ctx, "chat", func() { c.chat.worker(ctx) })
		c.spawn(ctx, "knocks", func() { c.chat.answerKnocks(ctx) })
	}

	c.watch(ctx)
	c.finishProvider(ctx)
	c.hangUp(ctx, delivered)
	c.guard.finish(judged)
	c.record(ctx)
}

// watch holds a running call against everything that can end it.
func (c *voiceCall) watch(ctx context.Context) {
	check, save := time.NewTicker(c.timing.check), time.NewTicker(c.timing.save)
	quiet, ping := time.NewTicker(c.timing.quiet/2), time.NewTicker(c.timing.ping)
	defer check.Stop()
	defer save.Stop()
	defer quiet.Stop()
	defer ping.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-quiet.C:
			// While the reader is at work nothing has gone quiet.
			if c.reading.TryLock() {
				open, v := c.guard.pause(c.timing.quiet)
				c.reading.Unlock()
				c.settle(open, v)
			}
			if c.codec.Unheard() > c.timing.unheard {
				c.unread(ctx, "an utterance got no transcript in time")
			}
		case <-ping.C:
			if c.client != nil {
				c.spawn(ctx, "ping", func() { c.pingClient(ctx) })
			}
		case <-save.C:
			if c.save(ctx); c.swept {
				// The row is written; a call that went on would be free.
				c.end(voiceEnd{reason: voiceReplicaLost, code: websocket.StatusTryAgainLater,
					err: newError(http.StatusServiceUnavailable, CodeUpstreamInterrupted, "server_error", "The gateway lost track of this call. Start a new one.")})
			}
		case <-check.C:
			step, cancel := context.WithTimeout(ctx, 5*time.Second)
			if why, over := c.recheck(step); over {
				c.end(why)
			}
			cancel()
		}
	}
}

// touch notes a sign of conversation on the monotonic clock: a step of the
// wall clock is not silence.
func (c *voiceCall) touch() { c.active.Store(int64(time.Since(c.started))) }

// pingClient notices a caller whose connection died without a word.
func (c *voiceCall) pingClient(ctx context.Context) {
	wait, cancel := context.WithTimeout(ctx, c.timing.ping)
	defer cancel()
	if err := c.client.Ping(wait); err != nil && !c.ended() {
		c.end(voiceEnd{reason: voiceCallerDropped})
	}
}

// --- caller to provider --------------------------------------------------------

func (c *voiceCall) readClient(ctx context.Context) {
	for {
		kind, raw, err := c.client.Read(ctx)
		if err != nil {
			reason := voiceCallerDropped
			switch websocket.CloseStatus(err) {
			case websocket.StatusNormalClosure, websocket.StatusGoingAway, websocket.StatusNoStatusRcvd:
				reason = voiceCompleted
			}
			c.end(voiceEnd{reason: reason})
			c.outbox.Cut() // nobody is left to hear it
			return
		}
		if c.chat != nil {
			c.bytesIn.Add(int64(len(raw)))
			c.chat.fromBrowser(ctx, kind, raw)
			continue
		}
		if c.ended() {
			continue // only waiting for the close
		}
		c.bytesIn.Add(int64(len(raw)))
		if kind != websocket.MessageText {
			c.answer(ctx, ErrInvalidRequest("Events are JSON text messages. Send audio base64-encoded inside its event."), "")
			continue
		}
		c.fromClient(ctx, raw)
	}
}

func (c *voiceCall) fromClient(ctx context.Context, raw []byte) {
	ev, err := voice.Decode(raw)
	if err != nil {
		c.answer(ctx, ErrInvalidRequest("The event is not a JSON object."), "")
		return
	}
	out, apiErr := c.checkClient(ctx, ev)
	if apiErr != nil {
		if apiErr.Code == CodeSecurityBlocked {
			reason := voiceSecurityBlocked
			if n := c.guard.tellGuardian(); n != nil && n.action == store.SecgwActionSupported {
				reason = voiceSupported
			}
			c.end(voiceEnd{reason: reason, err: apiErr, code: websocket.StatusPolicyViolation})
			return
		}
		c.s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
		c.answer(ctx, apiErr, voice.Str(ev, "event_id"))
		return
	}
	if out.Activity {
		c.touch()
	}
	if out.Ends {
		c.closing.Store(true)
	}
	if out.Interrupts {
		c.outbox.DropSpeech()
	}
	c.pass(ctx, out)
}

// pass sends the provider a client event that was checked and counts what it
// adds to the bill.
func (c *voiceCall) pass(ctx context.Context, out voice.ClientEvent) {
	c.toProvider(ctx, out.Forward)
	for _, u := range out.Usage {
		c.meter.add(ctx, c, u)
	}
}

// checkClient holds one client event against the call's rules and, when it
// carries text, against the Security Gateway.
func (c *voiceCall) checkClient(ctx context.Context, ev map[string]any) (voice.ClientEvent, *APIError) {
	// The codec is locked while it asks about a backend model: a stuck
	// database must not keep the call from ending.
	look, cancel := context.WithTimeout(ctx, c.timing.write)
	defer cancel()
	rules := c.rules(look)
	out, ref := c.codec.Client(ev, rules)
	if ref != nil {
		code, status := CodeVoiceEvent, http.StatusForbidden
		if ref.NotGranted {
			code = CodeModelNotGranted
		}
		return out, newError(status, code, "invalid_request_error", ref.Message).WithParam(ref.Param)
	}
	if out.Audio {
		return out, nil
	}
	who := c.who.Load()
	ownerType, ownerID := objectOwner(who.user, who.service)
	if apiErr := c.s.checkReferences(look, ownerType, ownerID, out.Forward); apiErr != nil {
		return out, apiErr
	}
	theirs := voice.WithoutRules(out.Forward, rules.Instructions)
	if c.sample != nil {
		return out, nil // Janus's own words, all of them
	}
	if c.chat != nil {
		// Janus's own events: the chat's messages and the chat model's
		// answers, which were judged when they were written.
		if v := c.guard.fromChat(ctx, voice.WithoutRules(theirs, c.chat.role)); v != nil {
			return out, voiceSecurityError(v)
		}
		c.guard.childKnows(out.Messages)
		return out, nil
	}
	if v := c.guard.written(ctx, theirs); v != nil {
		return out, voiceSecurityError(v)
	}
	if v := c.guard.childWrites(ctx, c, out.Messages); v != nil {
		if v.child == secgw.FamilyWithhold {
			// The app's text gives schoolwork away: it is not passed on.
			return out, newError(http.StatusForbidden, CodeVoiceEvent, "invalid_request_error", familyWithheldNote)
		}
		return out, voiceSecurityError(v)
	}
	return out, nil
}

// answer tells the caller about one event; the call goes on.
func (c *voiceCall) answer(ctx context.Context, apiErr *APIError, clientEventID string) {
	c.outbox.Push(ctx, voice.Event{Raw: c.errorEvent(apiErr, clientEventID, "")})
}

func (c *voiceCall) toProvider(ctx context.Context, raw []byte) {
	wait, cancel := context.WithTimeout(ctx, c.timing.write)
	defer cancel()
	// A failed write shows up as a failed read, which ends the call.
	_ = c.provider.Write(wait, websocket.MessageText, raw)
}

// --- provider to caller --------------------------------------------------------

func (c *voiceCall) readProvider(ctx context.Context) {
	defer close(c.providerGone)
	for {
		_, raw, err := c.provider.Read(ctx)
		if err != nil {
			c.meter.stop()
			if !c.ended() { // what is still held back goes out
				open, v := c.guard.pause(0)
				c.settle(open, v)
			}
			c.end(c.providerEnd(err))
			return
		}
		c.fromProvider(ctx, raw)
	}
}

// providerEnd says what the end of the provider's connection means.
func (c *voiceCall) providerEnd(err error) voiceEnd {
	status := websocket.CloseStatus(err)
	expired := c.expiresAt.Load()
	switch {
	case c.closing.Load() && c.codec.Finished():
		return voiceEnd{reason: voiceCompleted, code: websocket.StatusNormalClosure}
	case expired > 0 && time.Now().Unix() >= expired-1:
		return voiceEnd{reason: voiceProviderLimit, code: websocket.StatusNormalClosure}
	case status == websocket.StatusNormalClosure, status == websocket.StatusGoingAway, c.meter.closed():
		return voiceEnd{reason: voiceProviderClosed, code: websocket.StatusNormalClosure}
	}
	c.s.Metrics.UpstreamErrors.WithLabelValues(c.model.UpstreamName, "stream_interrupted").Inc()
	return voiceEnd{reason: voiceProviderLost, code: websocket.StatusInternalError,
		err: newError(http.StatusBadGateway, CodeUpstreamInterrupted, "server_error", "The connection to the voice provider was lost. Start a new call.")}
}

func (c *voiceCall) fromProvider(ctx context.Context, raw []byte) {
	c.reading.Lock()
	defer c.reading.Unlock()
	ev := c.codec.Server(raw)
	if ev.Started {
		c.meter.running()
	}
	if ev.ExpiresAt > 0 {
		c.expiresAt.Store(ev.ExpiresAt)
	}
	for _, u := range ev.Usage {
		c.meter.add(ctx, c, u)
	}
	if ev.Activity {
		c.touch()
	}
	if c.ended() {
		if ev.Type == "session.closed" {
			c.lastWords.Store(&ev.Raw)
		}
		if c.guard.covers() != nil {
			// Nobody hears it any more, but a child's last words count.
			_, _ = c.guard.heard(&ev)
		}
		return
	}
	if ev.Unchecked != "" && c.unread(ctx, ev.Unchecked) {
		return
	}
	open, v := c.guard.heard(&ev)
	if c.settle(open, v); v != nil {
		return
	}
	if ev.Interrupts {
		c.outbox.DropSpeech()
	}
	if ev.Raw != nil {
		ev.Raw = withoutSecrets(ev.Raw, c.providerKey)
	}
	if c.chat != nil {
		c.chat.event(ctx, ev)
		return
	}
	if c.sample != nil {
		c.sample.event(ctx, ev)
		return
	}
	c.outbox.Push(ctx, ev)
}

// unread ends the call when something the caller said could not be read and a
// check that blocks had to read it.
func (c *voiceCall) unread(ctx context.Context, why string) bool {
	_, eff := c.guard.inUse()
	if eff == nil {
		return false
	}
	if c.guard.covers() != nil {
		c.s.Logger.WarnContext(ctx, "voice: a child's speech could not be checked", "why", why, "request_id", c.event.RequestID)
		c.block(&voiceVerdict{child: secgw.FamilyBlock, failed: true})
		return true
	}
	if _, blocking := eff.ReadsCaller(); !blocking {
		return false
	}
	c.s.Logger.WarnContext(ctx, "voice: speech could not be checked", "why", why, "request_id", c.event.RequestID)
	c.block(&voiceVerdict{failed: true})
	return true
}

func (c *voiceCall) block(v *voiceVerdict) {
	reason := voiceSecurityBlocked
	if v.child == secgw.FamilySupport {
		reason = voiceSupported
	}
	c.end(voiceEnd{reason: reason, err: voiceSecurityError(v), code: websocket.StatusPolicyViolation})
	if c.why.err == nil {
		c.outbox.Cut() // it ended by itself meanwhile: nothing more goes out
	}
}

// settle acts on what reading some text came to.
func (c *voiceCall) settle(open []*voice.Gate, v *voiceVerdict) {
	if v != nil {
		c.block(v)
		return
	}
	c.outbox.Open(open...)
}

// withoutSecrets removes a provider client secret, should an event ever carry
// one: it would let the caller reach the provider without Janus. An error that
// quotes Janus's own key loses it.
func withoutSecrets(raw []byte, key string) []byte {
	if key != "" && bytes.Contains(raw, []byte(key)) {
		raw = bytes.ReplaceAll(raw, []byte(key), []byte("[removed]"))
	}
	if !bytes.Contains(raw, []byte(`"client_secret"`)) {
		return raw
	}
	ev, err := voice.Decode(raw)
	if err != nil {
		return nil
	}
	dropSecrets(ev)
	return voice.Encode(ev)
}

func dropSecrets(v any) {
	switch x := v.(type) {
	case map[string]any:
		delete(x, "client_secret")
		for _, e := range x {
			dropSecrets(e)
		}
	case []any:
		for _, e := range x {
			dropSecrets(e)
		}
	}
}

// writeClient delivers events until the outbox is closed and empty.
func (c *voiceCall) writeClient(ctx context.Context) {
	for {
		raw, ok := c.outbox.Next(ctx)
		if !ok || c.client == nil {
			return
		}
		if !c.deliver(ctx, raw) {
			return
		}
	}
}

func (c *voiceCall) deliver(ctx context.Context, raw []byte) bool {
	wait, cancel := context.WithTimeout(ctx, c.timing.write)
	defer cancel()
	kind := websocket.MessageText
	if c.chat != nil {
		kind = c.chat.frame(raw)
	}
	if err := c.client.Write(wait, kind, raw); err != nil {
		c.end(voiceEnd{reason: voiceCallerDropped})
		return false
	}
	c.bytesOut.Add(int64(len(raw)))
	return true
}

// --- during the call -------------------------------------------------------------

// quotaEvery is how many checks pass between looks at the quotas while the
// provider reports nothing new. Rolling and team quotas are summed from the
// request log each time, which is too dear to repeat every two seconds for
// every call; ten seconds of speech cost next to nothing.
const quotaEvery = 5

// recheck asks again everything that let the call begin, against the
// database: what another replica changed counts here too.
func (c *voiceCall) recheck(ctx context.Context) (voiceEnd, bool) {
	policy := func(reason string, err *APIError) (voiceEnd, bool) {
		return voiceEnd{reason: reason, err: err, code: websocket.StatusPolicyViolation}, true
	}
	setting := c.s.voiceSetting(ctx)
	if longest := time.Duration(setting.MaxMinutes) * c.timing.minute; time.Since(c.started) >= longest {
		return policy(voiceMaxLength, newError(http.StatusForbidden, CodeVoiceLimit, "permission_error",
			"This call reached the longest length your administrator allows ("+plural(int64(setting.MaxMinutes), "minute", "minutes")+")."))
	}
	if silent := time.Since(c.started) - time.Duration(c.active.Load()); silent >= time.Duration(setting.IdleMinutes)*c.timing.minute {
		return policy(voiceIdle, newError(http.StatusForbidden, CodeVoiceLimit, "permission_error",
			"This call was ended because nobody spoke for "+plural(int64(setting.IdleMinutes), "minute", "minutes")+"."))
	}
	reason, apiErr := c.stillAllowed(ctx)
	reports := c.meter.seen()
	weigh := reports != c.weighed || time.Since(c.weighedAt) >= quotaEvery*c.timing.check
	if apiErr == nil {
		reason, apiErr = c.backendStillAllowed(ctx, weigh)
	}
	if apiErr == nil && weigh {
		if apiErr = c.withinQuota(ctx); apiErr != nil {
			reason = voiceQuota
		} else {
			c.weighed, c.weighedAt = reports, time.Now()
		}
	}
	if apiErr == nil {
		c.unverified = time.Time{}
		return voiceEnd{}, false
	}
	if apiErr.Status() >= http.StatusInternalServerError {
		// Nothing says the caller lost access; the database cannot say.
		if c.unverified.IsZero() {
			c.unverified = time.Now()
			c.s.Logger.WarnContext(ctx, "voice: caller could not be confirmed; the call continues for now", "error", apiErr.Message, "request_id", c.event.RequestID)
		}
		if time.Since(c.unverified) < voiceUnverifiedGrace {
			return voiceEnd{}, false
		}
		reason = voiceUnverified
	}
	return policy(reason, apiErr)
}

// stillAllowed is the caller's right to the call: token, person, team, rules,
// model, grant and policies.
func (c *voiceCall) stillAllowed(ctx context.Context) (string, *APIError) {
	confirmed, err := c.confirmToken(ctx)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			apiErr = ErrInternal()
		}
		switch {
		case apiErr.Code == CodeUserDisabled:
			return voiceUserDisabled, apiErr
		case apiErr.Status() == http.StatusForbidden && c.confirm != nil:
			return voiceAccessRemoved, apiErr
		}
		return voiceTokenRevoked, apiErr
	}
	who, apiErr := c.readPrincipal(ctx, *confirmed)
	if apiErr != nil {
		return voiceAccessRemoved, apiErr
	}
	c.who.Store(who)
	if apiErr := c.blockedByRule(ctx, false); apiErr != nil {
		return voiceRuleBlocked, apiErr
	}
	if c.personal != nil {
		if apiErr := c.planStillServes(ctx, who); apiErr != nil {
			return voiceAccessRemoved, apiErr
		}
	} else {
		if reason, apiErr := c.modelStillServes(ctx); apiErr != nil {
			return reason, apiErr
		}
		granted, err := c.s.cachedGrantedIDs(ctx, who.grants())
		if err != nil {
			return voiceAccessRemoved, c.s.lookupError(ctx, "model grants", err)
		}
		if !c.mayUse(granted) {
			return voiceAccessRemoved, ErrModelNotGranted(c.modelName)
		}
	}
	if apiErr := c.policies(ctx); apiErr != nil {
		return voicePolicyChanged, apiErr
	}
	if update := c.codec.Update(c.rules(ctx)); update != nil {
		c.toProvider(ctx, update)
	}
	return "", nil
}

// backendStillAllowed asks the same about the text model the session delegates
// to: the provider calls it without asking Janus.
func (c *voiceCall) backendStillAllowed(ctx context.Context, weigh bool) (string, *APIError) {
	name := c.meter.delegate()
	if name == "" {
		return "", nil
	}
	_, _, reason, apiErr := c.findBackend(ctx, name, weigh)
	return reason, apiErr
}

// confirmToken looks the caller's token up again.
func (c *voiceCall) confirmToken(ctx context.Context) (*voicePrincipal, error) {
	if c.confirm != nil {
		return c.confirm(ctx)
	}
	if c.who.Load().service != nil {
		svc, err := c.s.resolveServiceToken(ctx, c.presented)
		return &voicePrincipal{service: svc}, err
	}
	token, user, err := c.s.resolveToken(ctx, c.presented)
	return &voicePrincipal{user: user, token: token}, err
}

func (c *voiceCall) modelStillServes(ctx context.Context) (string, *APIError) {
	off := func() (string, *APIError) {
		return voiceModelOff, newError(http.StatusForbidden, CodeModelNotGranted, "permission_error",
			"The model "+c.modelName+" was turned off during this call.")
	}
	if c.pipe != nil {
		for _, name := range []string{c.pipe.steps.Listen, c.pipe.steps.Speak} {
			if _, err := c.s.cachedResolveModel(ctx, name); errors.Is(err, store.ErrNotFound) {
				return voiceModelOff, newError(http.StatusForbidden, CodeModelNotGranted, "permission_error", "The model "+name+" was turned off during this call.")
			} else if err != nil {
				return voiceUnverified, c.s.lookupError(ctx, "model", err)
			}
		}
		return "", nil
	}
	m, err := c.s.cachedModelByID(ctx, c.model.ID)
	switch {
	case errors.Is(err, store.ErrNotFound), err == nil && m.Status != store.ModelEnabled:
		return off()
	case err != nil:
		return voiceUnverified, c.s.lookupError(ctx, "model", err)
	}
	up, err := c.s.cachedUpstreamByID(ctx, c.model.UpstreamID)
	switch {
	case errors.Is(err, store.ErrNotFound), err == nil && !up.Enabled:
		return off()
	case err != nil:
		return voiceUnverified, c.s.lookupError(ctx, "upstream", err)
	}
	if c.event.ManagedModelID != "" {
		resolved, err := c.s.cachedResolveModel(ctx, c.modelName)
		if errors.Is(err, store.ErrNotFound) || (err == nil && (resolved.Managed == nil || resolved.Managed.ID != c.event.ManagedModelID)) {
			return off()
		}
	}
	return "", nil
}

// withinQuota holds the call's usage so far, and that of the calls running
// beside it, against the quotas they count toward.
func (c *voiceCall) withinQuota(ctx context.Context) *APIError {
	others, err := cachedRead(&c.s.configCache, "voice_running", func() ([]*store.VoiceSession, error) {
		return c.s.Store.RunningVoiceSessions(ctx)
	})
	if err != nil {
		return c.s.lookupError(ctx, "voice sessions", err)
	}
	decision, err := c.quotaWith(ctx, others)
	if err == nil && !decision.Allowed && len(others) > 0 {
		// The list is a few seconds old. A call on it that ended since is in
		// the quota's own count too: ask again before ending this one.
		if others, err = c.s.Store.RunningVoiceSessions(ctx); err != nil {
			return c.s.lookupError(ctx, "voice sessions", err)
		}
		decision, err = c.quotaWith(ctx, others)
	}
	if err != nil {
		return c.s.lookupError(ctx, "quota", err)
	}
	if decision.Allowed {
		return nil
	}
	c.event.QuotaViolated = true
	b := decision.Breached
	c.s.Metrics.QuotaBreaches.WithLabelValues(b.Quota.Metric, b.Quota.SubjectType).Inc()
	return ErrQuotaExceeded(quotaBreachMessage("Your", b)).WithReset(b.ResetAt)
}

// quotaWith weighs this call and the others against the quotas.
func (c *voiceCall) quotaWith(ctx context.Context, others []*store.VoiceSession) (quota.Decision, error) {
	own := c.meter.delta(ctx, c)
	return c.s.Quota.CheckRunning(ctx, c.who.Load().quota, c.model.ID, func(q *store.Quota) quota.Delta {
		d := own
		for _, o := range others {
			if (c.session == nil || o.ID != c.session.ID) && countsToward(o, q) {
				d.TokensIn += o.TokensIn
				d.TokensOut += o.TokensOut
				d.CostNano += o.CostNano
			}
		}
		return d
	}, c.event.ManagedModelID)
}

// countsToward reports whether a running call's usage will count toward a
// quota once it is recorded.
func countsToward(v *store.VoiceSession, q *store.Quota) bool {
	if q.ModelID != "" && q.ModelID != v.ModelID && q.ModelID != v.ManagedModelID {
		return false
	}
	switch q.SubjectType {
	case "team":
		for _, id := range strings.Split(v.TeamID, ",") {
			if id == q.SubjectID {
				return true
			}
		}
		return false
	case "service_token":
		return v.ServiceTokenID == q.SubjectID
	case "user":
		return v.UserID == q.SubjectID
	}
	return false
}

// save writes the call's usage so far, so losing this replica loses seconds
// of it, not the call.
func (c *voiceCall) save(ctx context.Context) {
	if c.session == nil {
		return
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c.meter.snapshot(ctx, c)
	open, err := c.s.Store.SaveVoiceSession(wait, c.session)
	switch {
	case err != nil:
		c.s.Logger.WarnContext(ctx, "voice: save usage so far", "error", err.Error(), "request_id", c.event.RequestID)
		return
	case !open:
		c.swept = true
		return
	}
	// What the checks found is written while the call runs: an hour is a long
	// time to keep it from the administrator, or to lose it with a replica.
	if found := c.guard.unrecorded(); len(found) > 0 {
		_, eff := c.guard.inUse()
		c.s.recordSecgwViolations(wait, c.event, policyOf(eff), found)
	}
}

func policyOf(eff *secgw.Effective) *store.SecgwPolicy {
	if eff == nil {
		return nil
	}
	return eff.Policy
}

// onlyTheRest turns the event of a call that another replica already recorded
// into one for what the call used after that, under an id of its own. It
// reports false when nothing is left to record.
func (c *voiceCall) onlyTheRest(ctx context.Context, e *store.UsageEvent) bool {
	var done *store.UsageEvent
	for wait := 0; ; wait++ {
		var err error
		if done, err = c.s.Store.UsageEventByID(ctx, e.ID); err == nil {
			break
		}
		if wait == 20 {
			// Claimed and never written. The id is the same, so if the
			// other replica writes it after all there is still one row.
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.TokensIn, e.TokensOut, e.TokensCached = max(0, e.TokensIn-done.TokensIn), max(0, e.TokensOut-done.TokensOut), max(0, e.TokensCached-done.TokensCached)
	e.CostNano, e.BilledQuantity = max(0, e.CostNano-done.CostNano), max(0, e.BilledQuantity-done.BilledQuantity)
	if d := e.BillingDetail; d != nil && d.Voice != nil && done.BillingDetail != nil && done.BillingDetail.Voice != nil {
		d.Voice.BilledSeconds = max(0, d.Voice.BilledSeconds-done.BillingDetail.Voice.BilledSeconds)
		d.Tokens, d.Requests, d.RequestCostNano, d.RequestLine = nil, 0, 0, "" // the lines are the whole call's
	}
	e.ID, e.RequestID = store.NewID(), e.RequestID+"-rest"
	return e.TokensIn+e.TokensOut+e.CostNano > 0 || e.BilledQuantity > 0
}

// --- the end of the call -----------------------------------------------------------

// finishProvider ends the provider's session the way it wants to be ended, so
// that it reports its final usage. A bare close would lose it.
func (c *voiceCall) finishProvider(ctx context.Context) {
	if c.pipe != nil {
		c.makeRoom(ctx)
		select {
		case <-c.providerGone:
		case <-time.After(c.timing.finish):
		}
		return
	}
	defer func() { _ = c.provider.CloseNow() }()
	select {
	case <-c.providerGone:
		c.makeRoom(ctx)
		return
	default:
	}
	if last := c.codec.Finish(); last != nil {
		c.toProvider(ctx, last)
	}
	deadline := time.NewTimer(c.timing.finish)
	defer deadline.Stop()
	c.makeRoom(ctx)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !c.settled() {
		select {
		case <-c.providerGone:
			return
		case <-deadline.C:
			c.s.Logger.WarnContext(ctx, "voice: the provider reported no final usage in time", "request_id", c.event.RequestID)
			c.meter.stop()
			return
		case <-poll.C:
		}
	}
	c.meter.stop()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = c.provider.Close(websocket.StatusNormalClosure, "")
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
	}
}

// makeRoom lets the caller begin another call, on any replica, while this one
// is still being closed and recorded.
func (c *voiceCall) makeRoom(ctx context.Context) {
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := c.s.Store.CloseVoiceSession(wait, c.session); err != nil {
		c.s.Logger.WarnContext(ctx, "voice: note that a call is over", "error", err.Error(), "request_id", c.event.RequestID)
	}
}

// settled reports whether the provider's final usage is in and counted.
func (c *voiceCall) settled() bool {
	c.reading.Lock()
	defer c.reading.Unlock()
	return c.codec.Finished()
}

// voiceDrain bounds how long queued speech may still play when the provider
// ended the session by itself.
const voiceDrain = 30 * time.Second

// hangUp delivers what the caller still has to get and closes its connection.
func (c *voiceCall) hangUp(ctx context.Context, delivered <-chan struct{}) {
	if c.client == nil {
		return
	}
	limit := voiceDrain
	if c.why.err != nil || c.why.reason == voiceCallerDropped {
		limit = 2 * time.Second
	}
	select {
	case <-delivered:
	case <-time.After(limit):
		c.outbox.Cut()
	}
	if c.chat != nil {
		c.chat.finish(ctx)
		last := c.chat.farewell(ctx)
		c.lastWords.Store(&last)
	}
	if raw := c.lastWords.Load(); raw != nil && c.why.reason != voiceCallerDropped {
		wait, cancel := context.WithTimeout(ctx, time.Second)
		_ = c.client.Write(wait, websocket.MessageText, *raw)
		cancel()
	}
	code, text := c.why.code, c.why.reason
	if code == 0 {
		code = websocket.StatusNormalClosure
	}
	if c.why.err != nil {
		text = c.why.err.Code
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = c.client.Close(code, text)
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
	}
	_ = c.client.CloseNow()
}

// record writes the call's one row in the request log.
func (c *voiceCall) record(ctx context.Context) {
	s := c.s
	c.leavePool()
	e := c.event
	c.meter.fill(ctx, c, e)
	e.FinishReason = c.why.reason
	if c.client == nil && c.sample == nil {
		// The caller left before its side of the call opened.
		e.HTTPStatus, e.ErrorCode = StatusClientClosedRequest, CodeRequestStopped
	}
	if c.why.err != nil && c.why.reason != voiceSupported {
		e.ErrorCode = c.why.err.Code
		if c.why.reason != voiceProviderLost && c.why.reason != voiceShutdown && c.why.reason != voiceUnsaid {
			s.Metrics.PolicyRejections.WithLabelValues(c.why.err.Code).Inc()
		}
	}
	s.Metrics.VoiceCallsEnded.WithLabelValues(c.why.reason).Inc()
	c.guard.stamp(e, c.why.reason == voiceSecurityBlocked || c.why.reason == voiceSupported)
	c.guard.covered(e)
	_, eff := c.guard.inUse()
	c.session.CloseReason = c.why.reason
	c.meter.snapshot(ctx, c)
	// The final figures first: if this replica dies before the event is
	// written, another one writes it from them.
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	open, err := s.Store.SaveVoiceSession(wait, c.session)
	if err != nil {
		s.Logger.WarnContext(ctx, "voice: save final usage", "error", err.Error(), "request_id", e.RequestID)
	}
	cancel()
	violations, session := c.guard.unrecorded(), c.session.ID
	found := *e // the findings belong to the call's first row, whoever wrote it
	if err == nil && !open && !c.onlyTheRest(ctx, e) {
		s.recordSecgwViolations(context.WithoutCancel(ctx), &found, policyOf(eff), violations)
		if n := c.notice(); n != nil && s.Alerts != nil {
			s.notifyFamily(context.WithoutCancel(ctx), n)
		}
		return
	}
	e.AfterInsert = func(bg context.Context) {
		s.recordSecgwViolations(bg, &found, policyOf(eff), violations)
		if err := s.Store.EndVoiceSession(bg, session, e.ID); err != nil {
			s.Logger.WarnContext(bg, "voice: close session record", "error", err.Error(), "request_id", e.RequestID)
		}
	}
	s.attachFamilyNotice(e, c.notice())
	s.recordEvent(ctx, e, c.who.Load().quota, c.model, nil)
	s.observeProxyMetrics(e, c.model.UpstreamName, time.Time{})
}
