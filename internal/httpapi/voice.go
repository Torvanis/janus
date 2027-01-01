package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/authz"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// Real-time voice (GET /v1/realtime and GET /v1/live/sessions, as WebSockets).
//
// Audio is fully proxied: the caller talks to Janus, Janus talks to the
// provider, and no provider credential or client secret reaches the caller.
// This file admits a call, with the same rules as any other /v1 request; the
// call itself is in voice_call.go, its usage in voice_meter.go and its
// checks in voice_guard.go.

// voiceTiming are the relay's intervals. Tests shorten them.
type voiceTiming struct {
	// firstEvent is how long a GPT-Live client may take to send
	// session.start.
	firstEvent time.Duration
	// dial bounds connecting to the provider, open everything between a
	// GPT-Live client's session.start and its call.
	dial, open time.Duration
	// check is how often a running call is held against tokens, grants,
	// quotas, limits and policies, and save how often its usage is written.
	check, save time.Duration
	// write is how long one event may take to be sent, either way.
	write time.Duration
	// finish is how long the provider gets to report final usage.
	finish time.Duration
	// ping is how often the caller's connection is probed.
	ping time.Duration
	// lead is how far ahead of playback speech is delivered.
	lead time.Duration
	// quiet is the pause after which an unfinished sentence is checked.
	quiet time.Duration
	// unheard is how long an utterance may go without a transcript while a
	// policy that blocks reads what is said.
	unheard time.Duration
	// minute is the unit of the administrator's limits.
	minute time.Duration
	// sample is the longest a voice sample may take, to connect and again
	// to speak, and room how long one waits for the one before it to end.
	sample, room time.Duration
	// knock is how often a call in Chat looks whether its person wants to
	// call again, silent how long its browser may then send nothing before
	// it counts as gone, and lost how long the replica that has the call
	// gets to answer: longer than silent, and than save (chat_voice_again.go).
	knock, silent, lost time.Duration
}

var defaultVoiceTiming = voiceTiming{firstEvent: 15 * time.Second, dial: 15 * time.Second, open: time.Minute, check: 2 * time.Second, save: 5 * time.Second, write: 10 * time.Second,
	finish: 5 * time.Second, ping: 20 * time.Second, lead: time.Second, quiet: 700 * time.Millisecond, unheard: 30 * time.Second, minute: time.Minute, sample: 10 * time.Second, room: 2 * time.Second, knock: 500 * time.Millisecond, silent: 3 * time.Second, lost: 7 * time.Second}

// maxVoiceClosing is how many calls of one caller may be over but not closed
// yet, so that nobody fills the replica by calling and hanging up.
const maxVoiceClosing = 8

// voiceRuntime are this replica's calls.
type voiceRuntime struct {
	mu       sync.Mutex
	calls    map[*voiceCall]bool
	draining bool
	running  sync.WaitGroup
	timing   *voiceTiming
	// lost remembers calls of other replicas that looked abandoned, by id
	// and the time last seen (voice_recover.go).
	lost map[string]time.Time
	// formats remembers which sound format a speech model takes, by name
	// (chat_voice_speak.go).
	formats sync.Map
	// usual remembers the first voice of a speech model, by name
	// (spokenVoice).
	usual    sync.Map
	patience *pipePatience
	lines    keptLines // chat_voice_wait.go
}

func (s *Server) voiceTiming() voiceTiming {
	if s.voice.timing != nil {
		return *s.voice.timing
	}
	return defaultVoiceTiming
}

// add takes one of the replica's slots. The limit per caller counts here too,
// from the moment the connection is made: the shared count (StartVoiceSession)
// begins only once a GPT-Live client has named its model, and until then one
// person could hold every slot with connections that say nothing. A call that
// is over is not among them, though it keeps its slot until it is recorded:
// the provider can take seconds to close it.
func (v *voiceRuntime) add(c *voiceCall, limits store.VoiceSetting) *APIError {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.draining {
		return errVoiceShutdown()
	}
	mine, closing := 0, 0
	for other := range v.calls {
		switch {
		case other.event.UserID != c.event.UserID || other.event.ServiceTokenID != c.event.ServiceTokenID:
		case other.ended():
			closing++
		default:
			mine++
		}
	}
	if mine >= limits.PerCaller {
		return errVoicePerCaller(limits.PerCaller)
	}
	if closing >= maxVoiceClosing {
		return newError(http.StatusTooManyRequests, CodeVoiceLimit, "rate_limit_error",
			"Your last voice calls are still being closed. Try again in a moment.")
	}
	if len(v.calls) >= limits.PerReplica {
		return newError(http.StatusTooManyRequests, CodeVoiceLimit, "rate_limit_error",
			"This gateway is carrying as many voice calls as it is set to. Try again in a moment.")
	}
	if v.calls == nil {
		v.calls = map[*voiceCall]bool{}
	}
	v.calls[c] = true
	v.running.Add(1)
	return nil
}

func (v *voiceRuntime) remove(c *voiceCall) {
	c.billRuns()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.calls[c] {
		delete(v.calls, c)
		v.running.Done()
	}
}

func errVoicePerCaller(limit int) *APIError {
	return newError(http.StatusTooManyRequests, CodeVoiceLimit, "rate_limit_error",
		fmt.Sprintf("You already have %s in progress, the most your administrator allows at once. End one and try again.", plural(int64(limit), "voice call", "voice calls")))
}

// errChatHasCall refuses a second call in a chat: the two would not hear of
// each other.
func errChatHasCall() *APIError {
	return newError(http.StatusConflict, CodeVoiceLimit, "invalid_request_error",
		"A voice call is already open in this chat, in another window or on another device. End that call first, or start a new chat.")
}

func errVoiceShutdown() *APIError {
	return newError(http.StatusServiceUnavailable, CodeServerError, "server_error",
		"This Janus replica is shutting down. Connect again to continue on another one.")
}

// EndVoiceCalls ends this replica's voice calls because it is shutting down,
// refuses new ones, and waits until their usage is queued or ctx ends.
// http.Server.Shutdown does not know about them: a WebSocket is a hijacked
// connection.
func (s *Server) EndVoiceCalls(ctx context.Context) {
	s.voice.mu.Lock()
	s.voice.draining = true
	calls := make([]*voiceCall, 0, len(s.voice.calls))
	for c := range s.voice.calls {
		calls = append(calls, c)
	}
	s.voice.mu.Unlock()
	if len(calls) > 0 && s.Logger != nil {
		s.Logger.InfoContext(ctx, "shutting down: ending voice calls", "calls", len(calls))
	}
	for _, c := range calls {
		c.end(voiceEnd{reason: voiceShutdown, err: errVoiceShutdown(), code: websocket.StatusGoingAway})
	}
	done := make(chan struct{})
	go func() {
		s.voice.running.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// voiceSetting is the limits in force. Without a readable setting the
// defaults apply.
func (s *Server) voiceSetting(ctx context.Context) store.VoiceSetting {
	v, err := cachedRead(&s.configCache, "voice_setting", func() (store.VoiceSetting, error) {
		v, _, err := s.Store.VoiceSetting(ctx)
		return v, err
	})
	if err != nil {
		s.Logger.WarnContext(ctx, "voice settings unavailable; using the defaults", "error", err.Error())
		return store.DefaultVoiceSetting()
	}
	return v
}

func headerHas(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// handleVoice serves one provider protocol's WebSocket endpoint.
func (s *Server) handleVoice(protocol voice.Protocol) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		user, token, svc := UserFrom(r.Context()), TokenFrom(r.Context()), ServiceTokenFrom(r.Context())
		// Only a token the client itself put in a header opens a call. A
		// browser sends its session cookie on WebSockets that any website
		// opens, and CORS does not apply to them, so a cookie never does.
		if svc == nil && (user == nil || token == nil) {
			s.rejectProxy(w, r, ErrTokenInvalid("Provide your Janus API token as `Authorization: Bearer <token>`. A browser session cannot open a voice call."), nil, started)
			return
		}
		c := s.newVoiceCall(r, s.voiceProtocol(r, protocol), started)
		r = c.r // with the bill for the call's classifier runs
		if !headerHas(r.Header, "Connection", "upgrade") || !headerHas(r.Header, "Upgrade", "websocket") {
			w.Header().Set("Upgrade", "websocket")
			s.rejectProxyEvent(w, r, newError(http.StatusUpgradeRequired, CodeInvalidRequest, "invalid_request_error",
				"Voice calls use a WebSocket: connect to this address with a WebSocket client."), c.event, started)
			return
		}
		if apiErr := voiceQuery(r); apiErr != nil {
			s.rejectProxyEvent(w, r, apiErr, c.event, started)
			return
		}
		if apiErr := s.voice.add(c, s.voiceSetting(r.Context())); apiErr != nil {
			s.rejectProxyEvent(w, r, apiErr, c.event, started)
			return
		}
		defer s.voice.remove(c)
		if c.codec.ModelInFirstEvent() {
			c.serveAcceptFirst(w, r)
		} else {
			c.serveDialFirst(w, r)
		}
	}
}

// voiceQuery refuses the variants of the endpoint that attach to a session
// Janus did not open.
func voiceQuery(r *http.Request) *APIError {
	q := r.URL.Query()
	switch {
	case q.Has("call_id"):
		return ErrInvalidRequest("Joining a call by call_id is not available through this gateway: WebRTC and SIP calls do not pass through it.").WithParam("call_id")
	case q.Has("conversation_id"):
		return ErrInvalidRequest("Resuming an earlier call is not available through this gateway: calls are never recorded.").WithParam("conversation_id")
	case q.Has("intent"):
		return ErrInvalidRequest("Transcription sessions are not available through this gateway. Use /v1/audio/transcriptions, or a voice model.").WithParam("intent")
	}
	return nil
}

// voiceProtocol is the protocol spoken on an endpoint that several providers'
// models share, from the model the URL names. It decides nothing else: whether
// the caller may use the model is asked in admit.
func (s *Server) voiceProtocol(r *http.Request, endpoint voice.Protocol) voice.Protocol {
	name := strings.TrimSpace(r.URL.Query().Get("model"))
	if name == "" {
		return endpoint
	}
	shares := func(native string) (voice.Protocol, bool) {
		p, ok := voice.ForModel(native)
		return p, ok && voicePath(p) == voicePath(endpoint)
	}
	if _, native, ok := subscription.ParseModel(name); ok {
		if p, ok := shares(native); ok {
			return p
		}
		return endpoint
	}
	resolved, err := s.cachedResolveModel(r.Context(), name)
	if err != nil {
		return endpoint
	}
	if isPool(resolved) {
		// A pool's members have to speak one protocol: the first one's.
		for _, m := range resolved.Managed.Pool.Members {
			if p, ok := shares(m.ModelName); ok {
				return p
			}
		}
	}
	if resolved.Model != nil {
		if p, ok := shares(resolved.Model.Name); ok {
			return p
		}
	}
	return endpoint
}

// voicePath is where a protocol's models are called.
func voicePath(p voice.Protocol) string {
	return strings.SplitN(voice.New(p).Path(""), "?", 2)[0]
}

func (s *Server) newVoiceCall(r *http.Request, protocol voice.Protocol, started time.Time) *voiceCall {
	event := &store.UsageEvent{
		EndpointPath: truncate(r.URL.Path, 512), HTTPMethod: r.Method, Modality: usage.ModalityForPath(r.URL.Path), Streaming: true,
		UserAgent: truncate(r.Header.Get("User-Agent"), 1024), ClientIP: ClientIP(r, s.Config.TrustedProxies),
		Referer: truncate(r.Header.Get("Referer"), 512), ClientApp: truncate(clientAppName(r), 120), RequestID: RequestIDFrom(r.Context()),
	}
	stampReportingAdmission(event, r, s.Config.LocalOnly)
	if s.trustsForwardedFor(r) {
		event.XForwardedFor = truncate(r.Header.Get("X-Forwarded-For"), 512)
	}
	presented, _ := bearerCredential(r)
	c := &voiceCall{s: s, r: r, codec: voice.New(protocol), event: event, started: started, timing: s.voiceTiming(),
		presented: presented,
		done:      make(chan struct{}), providerGone: make(chan struct{})}
	c.r, c.billRuns = s.openRunBill(r, event)
	c.outbox = voice.NewOutbox(c.timing.lead)
	who := &voicePrincipal{user: UserFrom(r.Context()), token: TokenFrom(r.Context()), service: ServiceTokenFrom(r.Context())}
	c.who.Store(who)
	if who.service != nil {
		event.ServiceTokenID = who.service.ID
	} else {
		event.UserID, event.TokenID, event.TeamIDs = who.user.ID, who.token.ID, who.token.TeamID
	}
	return c
}

// serveDialFirst is for protocols that name the model in the URL: everything
// that can refuse the call does so with an HTTP status, before the WebSocket
// opens.
func (c *voiceCall) serveDialFirst(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := strings.TrimSpace(r.URL.Query().Get("model"))
	apiErr := c.admit(ctx, name)
	if apiErr == nil {
		apiErr = c.connect(ctx)
	}
	if apiErr != nil {
		c.leavePool()
		c.end(voiceEnd{reason: voiceRefused, err: apiErr})
		c.s.rejectProxyEvent(w, r, apiErr, c.event, c.started)
		return
	}
	client, err := voice.Accept(w, r)
	if err != nil {
		// The caller went away, or did not speak WebSocket after all.
		c.s.Logger.InfoContext(ctx, "voice: client handshake failed", "error", err.Error(), "request_id", c.event.RequestID)
		c.end(voiceEnd{reason: voiceCallerDropped})
	}
	c.client = client
	c.run(context.WithoutCancel(ctx))
}

// serveAcceptFirst is for protocols whose first event names the model: the
// WebSocket opens, and a refusal is an error event followed by a close.
func (c *voiceCall) serveAcceptFirst(w http.ResponseWriter, r *http.Request) {
	client, err := voice.Accept(w, r)
	if err != nil {
		c.s.Logger.InfoContext(r.Context(), "voice: client handshake failed", "error", err.Error(), "request_id", c.event.RequestID)
		return
	}
	c.client = client
	ctx := context.WithoutCancel(r.Context())
	first, apiErr := c.firstEvent(ctx)
	// Nobody notices here when the caller leaves, so what a stuck database
	// or provider may take is bounded.
	opening, cancel := context.WithTimeout(ctx, c.timing.open)
	defer cancel()
	if apiErr == nil {
		name := voice.Str(voice.Obj(first, "session"), "model")
		c.matchProtocol(name)
		apiErr = c.admit(opening, name)
	}
	if apiErr == nil {
		// The session's settings are checked before anything is spent.
		apiErr = c.openWith(opening, first)
	}
	if apiErr != nil {
		c.refuse(ctx, apiErr)
		return
	}
	c.run(ctx)
}

// firstEvent waits for session.start.
func (c *voiceCall) firstEvent(ctx context.Context) (map[string]any, *APIError) {
	wait, cancel := context.WithTimeout(ctx, c.timing.firstEvent)
	defer cancel()
	kind, raw, err := c.client.Read(wait)
	if err != nil {
		return nil, ErrInvalidRequest("The connection sent no session.start.")
	}
	ev, derr := voice.Decode(raw)
	if kind != websocket.MessageText || derr != nil || voice.Str(ev, "type") != "session.start" {
		return nil, ErrInvalidRequest("The first event must be session.start, with the model in session.model.").WithParam("type")
	}
	return ev, nil
}

// openWith checks the first event against the call's rules, connects to the
// provider and passes the event on.
func (c *voiceCall) openWith(ctx context.Context, first map[string]any) *APIError {
	out, apiErr := c.checkClient(ctx, first)
	if apiErr != nil {
		return apiErr
	}
	c.opening = out.Forward
	if apiErr := c.connect(ctx); apiErr != nil {
		return apiErr
	}
	c.pass(ctx, out)
	return nil
}

// refuse answers a call that never began: an error event, then a close. The
// caller may try again as soon as it has read the first.
func (c *voiceCall) refuse(ctx context.Context, apiErr *APIError) {
	c.leavePool()
	c.end(voiceEnd{reason: voiceRefused, err: apiErr})
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	last := c.lastEvents(apiErr, voiceRefused)
	_ = c.client.Write(wait, websocket.MessageText, last[len(last)-1])
	_ = c.client.Close(websocket.StatusPolicyViolation, apiErr.Code)
	c.event.HTTPStatus, c.event.ErrorCode = apiErr.Status(), apiErr.Code
	c.event.LatencyMs = int(time.Since(c.started).Milliseconds())
	c.event.AccountingMode = usage.AccountingNone
	c.event.Refused = true // like any refused request, it uses up no request quota
	c.s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
	c.s.Metrics.ObserveGateway("/v1/*", c.event.Modality, "", c.event.HTTPMethod, apiErr.Status(), time.Since(c.started))
	c.guard.stamp(c.event, apiErr.Code == CodeSecurityBlocked)
	if _, eff := c.guard.inUse(); eff != nil {
		c.s.attachSecgwViolations(c.event, eff.Policy, c.guard.found())
	}
	c.s.attachFamilyNotice(c.event, c.guard.tellGuardian())
	c.s.writeUsage(ctx, c.event, "write rejected voice call", c.event.RunAfterInsert)
}

// admit decides whether the caller may have this call: the same questions, in
// the same order, as any other /v1 request (handleProxy).
func (c *voiceCall) admit(ctx context.Context, name string) *APIError {
	s := c.s
	c.modelName = name
	c.event.ModelName, c.event.RequestedModelName = truncate(name, 256), truncate(name, 256)
	who, apiErr := c.readPrincipal(ctx, *c.who.Load())
	if apiErr != nil {
		return apiErr
	}
	c.who.Store(who)
	c.event.TeamIDs, c.event.GroupIDs = who.teamIDs, who.groupIDs
	if apiErr := c.blockedByRule(ctx, true); apiErr != nil {
		return apiErr
	}
	if refused, resetAt := s.rateLimitExceeded(ctx, c.event.UserID+c.event.ServiceTokenID, c.r.URL.Path); refused {
		return ErrRateLimited("You have exceeded the request rate configured for this endpoint. Wait for the limit to refill and retry.").WithReset(resetAt)
	}
	if name == "" {
		return ErrInvalidRequest("Name the voice model to call.").WithParam("model")
	}
	if subscription.IsPersonalModel(name) {
		if apiErr := c.resolvePlan(ctx); apiErr != nil {
			return apiErr
		}
	} else if apiErr := c.resolve(ctx); apiErr != nil {
		return apiErr
	}
	if apiErr := c.policies(ctx); apiErr != nil {
		return apiErr
	}
	return c.withinQuota(ctx)
}

// voicePrincipal is who is calling, as last confirmed. It is replaced as a
// whole while the call runs.
type voicePrincipal struct {
	user     *store.User
	token    *store.Token
	service  *store.ServiceToken
	groupIDs []string
	teamIDs  string
	quota    quota.Subject
}

func (p *voicePrincipal) grants() store.GrantSubject {
	if p.service != nil {
		return store.GrantSubject{ServiceTokenID: p.service.ID}
	}
	return store.GrantSubject{UserID: p.user.ID, GroupIDs: p.groupIDs, TeamID: p.teamIDs}
}

// readPrincipal completes who with the caller's groups and teams.
func (c *voiceCall) readPrincipal(ctx context.Context, who voicePrincipal) (*voicePrincipal, *APIError) {
	if who.service != nil {
		who.quota = quota.ServiceTokenSubject(who.service.ID)
		return &who, nil
	}
	ctx = context.WithValue(context.WithValue(ctx, ctxUser, who.user), ctxToken, who.token)
	groups, teams, err := c.s.principalContext(ctx, who.user)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return nil, apiErr
		}
		return nil, ErrInternal()
	}
	who.groupIDs, who.teamIDs = append([]string{}, groups...), strings.Join(teams, ",")
	who.quota = quota.UserSubject(who.user.ID, teams)
	return &who, nil
}

// blockedByRule holds the call against the administrator's blocking rules.
func (c *voiceCall) blockedByRule(ctx context.Context, record bool) *APIError {
	rules, err := c.s.cachedBlockingRules(ctx)
	if err != nil {
		return c.s.lookupError(ctx, "blocking rules", err)
	}
	prefix := ""
	if who := c.who.Load(); who.service != nil {
		prefix = who.service.Prefix
	} else {
		prefix = who.token.Prefix
	}
	rule, clause := authz.Match(rules, authz.SignalsFromRequest(c.r, c.event.ClientIP, c.s.trustedForwardedFor(c.r), prefix, c.modelName))
	if rule == nil {
		return nil
	}
	c.event.BlockingRuleID = rule.ID
	if record {
		if err := c.s.Store.RecordRuleHit(ctx, rule.ID); err != nil {
			c.s.Logger.WarnContext(ctx, "record rule hit", "error", err.Error())
		}
	}
	reason := rule.Reason
	if reason == "" {
		reason = "Matched policy rule " + rule.Name + " (" + clause + ")."
	}
	return ErrEndpointBlocked().WithReason(reason)
}

// resolve finds the model that serves and checks the caller's access to it.
func (c *voiceCall) resolve(ctx context.Context) *APIError {
	s, name := c.s, c.modelName
	resolved, err := s.cachedResolveModel(ctx, name)
	switch {
	case errors.Is(err, store.ErrManagedModelFallbackExhausted), errors.Is(err, store.ErrManagedModelBroken):
		reason := "its underlying model is unavailable"
		if resolved.Managed != nil && resolved.Managed.BrokenReason != "" {
			reason = resolved.Managed.BrokenReason
		}
		return ErrManagedModelUnavailable(name, reason)
	case errors.Is(err, store.ErrNotFound):
		return ErrModelNotGranted(name)
	case err != nil:
		return s.lookupError(ctx, "model", err)
	}
	granted, err := s.cachedGrantedIDs(ctx, c.who.Load().grants())
	if err != nil {
		return s.lookupError(ctx, "model grants", err)
	}
	if c.pipe != nil {
		// The administrator put the voice together for everyone who may
		// use Chat; its requests choose the model of a pool themselves.
		c.accessID = resolved.Model.ID
		if m := resolved.Managed; m != nil {
			c.accessID, c.event.ManagedModelID, c.event.RequestedModelName = m.ID, m.ID, m.Name
		}
		c.resolved = resolved
		c.serve(ctx, resolved.Model)
		return nil
	}
	if !resolved.ViaManagedModel() {
		resolved.Model = chooseGrantedCandidate(resolved.Model, resolved.Alternatives, granted)
		c.accessID = resolved.Model.ID
	} else {
		c.accessID = resolved.Managed.ID
	}
	// Whether the caller may use the name comes before anything about what
	// is behind it.
	if !c.mayUse(granted) {
		return ErrModelNotGranted(name)
	}
	if m := resolved.Managed; m != nil {
		c.event.ManagedModelID, c.event.RequestedModelName = m.ID, m.Name
		if m.Kind == store.ManagedKindRouter {
			return ErrInvalidRequest(name + " is an auto-routing model, which reads text to choose a model. Name a voice model.").WithParam("model")
		}
	}
	if apiErr := c.pickMember(ctx, &resolved); apiErr != nil {
		return apiErr
	}
	c.resolved = resolved
	c.serve(ctx, resolved.Model)
	return nil
}

func (c *voiceCall) mayUse(granted map[string]string) bool {
	_, ok := granted[c.accessID]
	who := c.who.Load()
	return ok || c.pipe != nil || (c.adminTry && who.user != nil && who.user.IsAdmin())
}

// pickMember chooses the model behind a pool or alias and makes sure it
// speaks this endpoint's protocol.
func (c *voiceCall) pickMember(ctx context.Context, resolved *store.ResolvedModel) *APIError {
	s, name := c.s, c.modelName
	if isPool(*resolved) {
		route := s.choosePoolMember(ctx, c.r, nil, c.event, resolved.Managed)
		if route != nil {
			var kept []*store.Model
			for _, m := range route.order {
				if c.speaks(m) == nil {
					kept = append(kept, m)
				}
			}
			route.order = kept
			route = route.claim()
		}
		switch {
		case route != nil:
			c.route, resolved.Model = route, route.current()
		case resolved.Fallback != nil:
			*resolved = resolved.WithFallback(store.FallbackTriggerPoolExhausted)
		default:
			return ErrManagedModelUnavailable(name, "no voice model in its pool is in service")
		}
	} else {
		*resolved = s.applyManagedFallback(ctx, *resolved)
	}
	if resolved.FellBack {
		c.event.FallbackReason = resolved.FallbackReason
	}
	if resolved.Model.ClassifierRole != "" {
		return errClassifierServes(name)
	}
	return c.speaks(resolved.Model)
}

// speaks says why a model cannot be called here, or nil.
func (c *voiceCall) speaks(m *store.Model) *APIError {
	protocol, _ := voice.ForModel(m.Name)
	if !relayable(m) && (c.personal == nil || protocol != voice.ChatGPTLive) {
		return ErrInvalidRequest(c.modelName + " is not a voice model this gateway can relay. OpenAI's gpt-live and gpt-realtime and xAI's grok-voice models are.").WithParam("model")
	}
	if protocol != c.codec.Protocol() {
		if voicePath(protocol) == voicePath(c.codec.Protocol()) {
			return ErrInvalidRequest(c.modelName + " leads to voice models of different providers, whose calls differ. Name one of them.").WithParam("model")
		}
		return ErrInvalidRequest(c.modelName + " is called at " + voicePath(protocol) + ", not here.").WithParam("model")
	}
	return nil
}

// relayable reports whether a catalog model can be called on a voice endpoint.
func relayable(m *store.Model) bool {
	p, ok := voice.ForModel(m.Name)
	return ok && p != voice.ChatGPTLive && m.AdapterType == "openai_compatible"
}

// serve makes m the model that answers and is billed.
func (c *voiceCall) serve(ctx context.Context, m *store.Model) {
	c.model = m
	c.resolved.Model = m
	c.s.stampServedModel(ctx, c.event, m)
	if v := c.session; v != nil { // a pool's next member took over
		v.ModelID, v.ModelName, v.UpstreamID = m.ID, m.PublicName(), m.UpstreamID
	}
}

// policies loads the Security Gateway checks and refuses a call they cannot
// be kept on.
func (c *voiceCall) policies(ctx context.Context) *APIError {
	eng, err := c.s.secgwEngine(ctx)
	if err != nil {
		c.s.Logger.ErrorContext(ctx, "secgw: engine unavailable, failing closed", "error", err.Error(), "request_id", c.event.RequestID)
		return ErrSecurityBlocked("", true)
	}
	if apiErr := c.childPolicy(eng); apiErr != nil {
		c.event.SecgwAction = store.SecgwActionBlocked
		return apiErr
	}
	eff := eng.Resolve(secgwSubject(c.event, c.who.Load().groupIDs, c.resolved))
	// Of a voice made of steps nothing is heard before it was checked.
	if reason := eng.VoiceRefusal(eff); reason != "" && c.pipe == nil {
		c.event.SecgwAction = store.SecgwActionBlocked
		apiErr := ErrSecurityBlocked("", false).WithReason(reason)
		apiErr.Message = reason + " Contact a Janus administrator if you need voice."
		if other := c.checkedVoice(ctx, eng); other != "" {
			apiErr.Message = reason + " The voice \"" + other + "\" is allowed, because everything is checked before it is spoken: choose it in your Chat settings, under Voice."
		}
		return apiErr
	}
	c.guard.use(eng, eff)
	return nil
}

// connect records the call and opens the provider's side of it.
func (c *voiceCall) connect(ctx context.Context) *APIError {
	s := c.s
	setting := s.voiceSetting(ctx)
	host, _ := os.Hostname()
	c.event.ID = store.NewID()
	c.event.VoiceCallID = c.event.ID
	c.session = &store.VoiceSession{RequestID: c.event.RequestID, UsageEventID: c.event.ID, UserID: c.event.UserID, ServiceTokenID: c.event.ServiceTokenID,
		ConversationID: c.conversationID(), TokenID: c.event.TokenID, TeamID: c.event.TeamIDs, ModelID: c.model.ID, ModelName: c.model.PublicName(), ManagedModelID: c.event.ManagedModelID,
		UpstreamID: c.model.UpstreamID, Protocol: string(c.codec.Protocol()), Replica: host}
	apiErr := c.waitForRoom(ctx, func() *APIError {
		admitted, err := s.Store.StartVoiceSession(ctx, c.session, setting.PerCaller)
		if errors.Is(err, store.ErrChatHasCall) {
			return errChatHasCall()
		}
		if err != nil {
			return s.lookupError(ctx, "voice session", err)
		}
		if !admitted {
			return errVoicePerCaller(setting.PerCaller)
		}
		return nil
	})
	if apiErr != nil {
		c.session = nil
		return apiErr
	}
	if c.pipe == nil {
		apiErr = c.dial(ctx)
	}
	if apiErr != nil {
		c.leavePool()
		if err := s.Store.DropVoiceSession(context.WithoutCancel(ctx), c.session.ID); err != nil {
			s.Logger.WarnContext(ctx, "remove voice session", "error", err.Error())
		}
		c.session = nil
		return apiErr
	}
	c.billRuns() // the model is known; a call can go on for hours
	c.meter.begin(c)
	if opening := c.codec.Update(c.rules(ctx)); opening != nil {
		c.toProvider(ctx, opening)
	}
	s.Metrics.VoiceCallsStarted.WithLabelValues(c.model.PublicName()).Inc()
	return nil
}

// dial connects to the provider, trying a pool's next member when one cannot
// take the call.
func (c *voiceCall) dial(ctx context.Context) *APIError {
	s := c.s
	if c.personal != nil {
		return c.dialPlan(ctx)
	}
	for {
		up, err := s.cachedUpstreamByID(ctx, c.model.UpstreamID)
		if err != nil {
			return s.upstreamLookupError(ctx, c.model.UpstreamName, err)
		}
		if !up.Enabled {
			return ErrUpstreamDisabled(c.modelName, c.model.UpstreamName)
		}
		key, err := s.Cipher.Decrypt(up.EncryptedKey())
		if err != nil {
			s.Logger.ErrorContext(ctx, "decrypt upstream credential", "upstream", up.Name, "error", err.Error())
			return ErrUpstreamUnavailable(up.Name)
		}
		header := http.Header{"User-Agent": {"janus-gateway"}}
		if key != "" {
			header.Set("Authorization", "Bearer "+key)
		}
		if id := c.r.Header.Get("OpenAI-Safety-Identifier"); id != "" {
			header.Set("OpenAI-Safety-Identifier", truncate(id, 256))
		}
		if c.route != nil {
			c.route.begin()
		}
		wait, cancel := context.WithTimeout(ctx, c.timing.dial)
		conn, resp, err := voice.Dial(wait, s.ownUpstreamClient(ctx, up.ID, up.BaseURL), adapter.JoinURL(up.BaseURL, c.codec.Path(c.model.Name)), header)
		cancel()
		if err == nil {
			c.provider, c.providerKey = conn, key
			if c.route != nil {
				s.poolSuccess(ctx, c.route)
				c.event.PoolReason, c.event.PoolAttempts = c.route.reason, c.route.attempts()
			}
			return nil
		}
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		// The provider's own words stay in the log: they can quote the key.
		s.Logger.WarnContext(ctx, "voice: provider connection failed", "upstream", up.Name, "status", status, "request_id", c.event.RequestID)
		if !clientGone(ctx, err) {
			s.Metrics.UpstreamErrors.WithLabelValues(up.Name, voiceDialError(status)).Inc()
			if c.nextMember(ctx, status) {
				continue
			}
		}
		return errVoiceDial(up.Name, status)
	}
}

func voiceDialError(status int) string {
	if status == 0 {
		return "unreachable"
	}
	return fmt.Sprint(status)
}

func errVoiceDial(upstream string, status int) *APIError {
	switch {
	case status == http.StatusTooManyRequests:
		return newError(http.StatusTooManyRequests, CodeUpstreamLimit, "rate_limit_error",
			"The upstream provider "+upstream+" is limiting requests right now. Try again shortly.")
	case status != 0 && status < http.StatusInternalServerError:
		return ErrUpstreamUnavailable(upstream).WithReason(fmt.Sprintf("The provider refused the voice connection (HTTP %d). An administrator can check that the upstream's key may use this model.", status))
	}
	return ErrUpstreamUnavailable(upstream)
}

// leavePool gives back what the call holds on a pool's member: its place, and
// the one trial a recovering member allows. Every way out goes through it.
func (c *voiceCall) leavePool() {
	if c.route != nil {
		c.route.end()
	}
}

// nextMember moves a pool call to its next member after a failed connection.
func (c *voiceCall) nextMember(ctx context.Context, status int) bool {
	if c.route == nil || (status != 0 && !retryableUpstreamStatus(status)) {
		return false
	}
	if status == 0 || memberFaultStatus(status) {
		c.s.poolFailure(ctx, c.route, "voice connection failed")
	}
	if !c.route.advanceTo(func(m *store.Model) bool { return c.mayMoveTo(ctx, m) }) {
		return false
	}
	c.serve(ctx, c.s.poolRetry(ctx, c.route, c.event))
	return true
}

// mayMoveTo reports whether every answer given for the call so far also holds
// for another member.
func (c *voiceCall) mayMoveTo(ctx context.Context, m *store.Model) bool {
	eng, eff := c.guard.inUse()
	next := c.resolved
	next.Model = m
	if familyModelBlocked(eng, c.event.UserID, m.ID, m.PublicName(), m.Name) {
		return false
	}
	if c.speaks(m) != nil || m.ClassifierRole != "" || effectiveDiffers(eff, eng.Resolve(secgwSubject(c.event, c.who.Load().groupIDs, next))) {
		return false
	}
	d, err := c.s.Quota.Check(ctx, c.who.Load().quota, m.ID, c.event.ManagedModelID)
	return err == nil && d.Allowed
}

// rules are what the caller's events are held against right now.
func (c *voiceCall) rules(ctx context.Context) voice.Rules {
	setting := c.s.voiceSetting(ctx)
	r := voice.Rules{Names: []string{c.modelName, c.model.PublicName()}, Native: c.model.Name, WebSearch: setting.WebSearch, MCP: setting.MCP,
		Backend: func(name string) (string, *voice.Refusal) { return c.backend(ctx, name) }}
	_, eff := c.guard.inUse()
	if reads, _ := eff.ReadsCaller(); reads {
		r.Transcription = voiceTranscriber
	}
	if rules := c.guard.instructions(); rules != "" {
		r.Transcription, r.Instructions = voiceTranscriber, rules
		// What a tool at the provider finds goes to the model unjudged.
		r.WebSearch, r.MCP = false, false
	}
	return r
}

// voiceTranscriber writes down what the caller says when a check has to read
// it and the caller did not ask for a transcript.
const voiceTranscriber = "gpt-transcribe"

// backend resolves the text model a GPT-Live session asks to delegate to.
func (c *voiceCall) backend(ctx context.Context, name string) (string, *voice.Refusal) {
	m, managed, _, apiErr := c.findBackend(ctx, name, true)
	if apiErr != nil {
		return "", &voice.Refusal{NotGranted: apiErr.Code == CodeModelNotGranted, Message: apiErr.Message}
	}
	c.meter.backend(name, m, managed)
	return m.Name, nil
}

// findBackend is the catalog model behind a backend's name. It must be a
// model of the same provider account that the caller is granted, under the
// same checks as the call and within its own quotas. reason is why a running
// call that delegates to it has to end; weigh asks the quotas too.
func (c *voiceCall) findBackend(ctx context.Context, name string, weigh bool) (m *store.Model, managed, reason string, _ *APIError) {
	no := func(reason, message string) (*store.Model, string, string, *APIError) {
		return nil, "", reason, newError(http.StatusForbidden, CodeVoiceEvent, "invalid_request_error", message)
	}
	if name == "" || subscription.IsPersonalModel(name) {
		return nil, "", voiceAccessRemoved, ErrModelNotGranted(name)
	}
	resolved, err := c.s.cachedResolveModel(ctx, name)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrManagedModelFallbackExhausted), errors.Is(err, store.ErrManagedModelBroken):
		return nil, "", voiceModelOff, ErrModelNotGranted(name)
	case err != nil:
		return nil, "", voiceUnverified, c.s.lookupError(ctx, "model", err)
	}
	granted, err := c.s.cachedGrantedIDs(ctx, c.who.Load().grants())
	if err != nil {
		return nil, "", voiceUnverified, c.s.lookupError(ctx, "model grants", err)
	}
	if m := resolved.Managed; m != nil {
		if _, ok := granted[m.ID]; !ok {
			return nil, "", voiceAccessRemoved, ErrModelNotGranted(name)
		}
		if m.Kind == store.ManagedKindRouter || isPool(resolved) {
			return no(voiceModelOff, name+" can lead to several models, and the provider needs one. Name a single model.")
		}
	}
	for _, m := range append([]*store.Model{resolved.Model}, resolved.Alternatives...) {
		if m == nil || m.UpstreamID != c.model.UpstreamID || m.ClassifierRole != "" {
			continue
		}
		if _, ok := granted[m.ID]; !ok && resolved.Managed == nil {
			continue
		}
		eng, eff := c.guard.inUse()
		if familyModelBlocked(eng, c.event.UserID, name, m.ID, m.PublicName(), m.Name, managedID(resolved)) {
			return no(voicePolicyChanged, familyModelNotice)
		}
		next := store.ResolvedModel{Model: m, Managed: resolved.Managed}
		if effectiveDiffers(eff, eng.Resolve(secgwSubject(c.event, c.who.Load().groupIDs, next))) {
			return no(voicePolicyChanged, name+" has different security checks than this call's model, so the call cannot delegate to it.")
		}
		if !weigh {
			return m, managedID(resolved), "", nil
		}
		d, err := c.s.Quota.Check(ctx, c.who.Load().quota, m.ID, managedID(resolved))
		if err != nil {
			return nil, "", voiceUnverified, c.s.lookupError(ctx, "quota", err)
		}
		if !d.Allowed {
			return nil, "", voiceQuota, ErrQuotaExceeded("Your quota for " + name + " is used up.").WithReset(d.Breached.ResetAt)
		}
		return m, managedID(resolved), "", nil
	}
	if resolved.Model != nil && resolved.Model.UpstreamID != c.model.UpstreamID {
		if _, ok := granted[resolved.Model.ID]; ok {
			return no(voiceModelOff, name+" belongs to another provider account. A call can only delegate to models of the account it runs on.")
		}
	}
	return nil, "", voiceAccessRemoved, ErrModelNotGranted(name)
}

func managedID(r store.ResolvedModel) string {
	if r.Managed == nil {
		return ""
	}
	return r.Managed.ID
}

// errorEvent is an error in the provider's own event shape, with what Janus
// adds: whether the call is over, and that buffered speech is to be dropped.
func (c *voiceCall) errorEvent(apiErr *APIError, clientEventID, ended string) []byte {
	body := *apiErr
	body.RequestID = c.event.RequestID
	raw, _ := json.Marshal(&body)
	detail := map[string]any{}
	_ = json.Unmarshal(raw, &detail)
	if clientEventID != "" {
		// The Realtime API calls it event_id, the Live API client_event_id.
		detail["event_id"], detail["client_event_id"] = clientEventID, clientEventID
	}
	ev := map[string]any{"type": "error", "event_id": "janus_" + store.NewID(), "error": detail}
	if ended != "" {
		ev["janus"] = map[string]any{"call_ended": ended != voiceWithheld, "reason": ended, "discard_audio": true}
	}
	return voice.Encode(ev)
}

// lastEvents tell the client why the call is over.
func (c *voiceCall) lastEvents(apiErr *APIError, reason string) [][]byte {
	if c.chat != nil {
		return [][]byte{c.chat.ending(apiErr, reason)}
	}
	return append(c.codec.Discard(), c.errorEvent(apiErr, "", reason))
}

// childVoiceRefused reports whether Child Safety keeps voice from a person.
// It is the one place that decides it, for the relay and for Chat.
func childVoiceRefused(eng *secgw.Engine, userID string) bool {
	p := eng.FamilyProfile(userID)
	return eng.FamilyCovers(userID) && (p == nil || !p.Media.Voice)
}

// voiceSecurityError is how a check ends a call.
func voiceSecurityError(v *voiceVerdict) *APIError {
	if v.child != "" {
		return childError(v)
	}
	apiErr := ErrSecurityBlocked(v.kind, v.failed)
	if v.failed {
		return apiErr
	}
	apiErr.Message = "This call was ended by your organization's security policy. Contact a Janus administrator if you believe this is a mistake."
	return apiErr
}
