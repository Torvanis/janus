package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/alerting"
	dec "github.com/torvanis/janus/internal/classify"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/secgw/classify"
	"github.com/torvanis/janus/internal/secgw/stream"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Security Gateway wiring for the proxy path. The engine is built from a
// policy snapshot and cached on the same cadence as every other hot-path
// configuration read; the common case (no bindings at all) is a single
// cached read that returns an empty engine and costs nothing further.

const (
	// CodeSecurityBlocked marks a request or response refused by a Security
	// Gateway policy. The offending check kind rides in error.param; the
	// rule id and matched span never reach the caller.
	CodeSecurityBlocked = "policy.security_blocked"
	// headerRedactions tells the caller how many spans the gateway
	// rewrote in their request before the upstream saw it. A rewritten
	// prompt produces an answer to different text than the user sent; that
	// must never be silent.
	headerRedactions = "X-Janus-Redactions"
	// headerSecgwAction summarizes the outcome (observed / redacted) on
	// responses that were allowed through.
	headerSecgwAction = "X-Janus-Security-Action"
)

// ErrSecurityBlocked reports a Security Gateway refusal.
func ErrSecurityBlocked(kind store.SecgwCheckKind, classifierFailed bool) *APIError {
	msg := "This request was declined by your organization's security policy. Contact a Janus administrator if you believe this is a mistake."
	if classifierFailed {
		msg = "This request could not be evaluated by the security classifier and the policy is configured to fail closed. Retry shortly, or contact a Janus administrator."
	}
	return newError(http.StatusForbidden, CodeSecurityBlocked, "permission_error", msg).WithParam(string(kind))
}

// secgwState is the cached engine plus the snapshot it was built from.
type secgwState struct {
	engine *secgw.Engine
	err    error
}

// secgwEngine returns the engine for the current policy snapshot.
func (s *Server) secgwEngine(ctx context.Context) (*secgw.Engine, error) {
	st, err := cachedRead(&s.configCache, "secgw_engine", func() (*secgwState, error) {
		snap, err := s.Store.LoadSecgwSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		if !snap.Empty() {
			lists, err := s.Store.LoadSecgwTermLists(ctx, s.Cipher)
			if err != nil {
				return nil, err
			}
			snap.TermLists = lists
		}
		eng, err := secgw.NewEngine(snap, s.secgwClassifiers(), s.Logger)
		// A snapshot that fails to compile (bad admin regex) is cached as
		// an error state so the proxy fails closed loudly rather than
		// re-compiling on every request.
		return &secgwState{engine: eng, err: err}, nil
	})
	if err != nil {
		return nil, err
	}
	return st.engine, st.err
}

// secgwClassifiers builds the resolver lazily; it holds breakers per model.
func (s *Server) secgwClassifiers() classify.Resolver {
	s.secgwOnce.Do(func() {
		s.secgwResolver = &classifierResolver{s: s, breakers: map[string]*classify.Breaker{}, roles: map[string]string{}}
	})
	return s.secgwResolver
}

// classifierResolver turns a model id into a breaker-wrapped classifier. It
// refuses models without a classifier role: a servable model must never be
// used as a judge, and a judge must never be servable.
type classifierResolver struct {
	s        *Server
	mu       sync.Mutex
	breakers map[string]*classify.Breaker
	// roles records the classifier_role each cached breaker was built for.
	// An admin can change a model's role (Prompt Guard -> Llama Guard) while
	// the process lives; the cached client speaks the OLD protocol and its
	// failure is confusing ("not a conversation guard" / 404 on /classify),
	// so a role change must rebuild rather than reuse. Keyed separately from
	// breakers so the breaker's open/closed state is dropped with it.
	roles map[string]string
	// bench marks a resolver private to a classifier benchmark: its
	// breakers never alert, and forceStyle (when set) overrides every
	// decision classifier's call style so styles can be compared.
	bench      bool
	forceStyle string
}

// classifierLookup is what the resolver reads from the database for one
// classifier model. It is cached against the model revision (bumped by
// role and profile writes, and by every catalog change) and the config
// cache TTL, so a request with several model-backed checks and a live
// router no longer costs two queries per check before it is forwarded.
type classifierLookup struct {
	model    *store.Model
	upstream *store.Upstream
	prof     store.ClassifierProfile
	sig      string
}

// errClassifierUnavailable marks a classifier whose catalog model an
// administrator disabled or that discovery marked stale: it is not called,
// and the check's fail mode (open or closed) decides what happens.
var errClassifierUnavailable = errors.New("classifier model is not available")

func (r *classifierResolver) lookup(ctx context.Context, modelID string) (classifierLookup, error) {
	return cachedModelRead(&r.s.configCache, r.s.Store.ModelRevision(), "classifier_lookup|"+modelID, func() (classifierLookup, error) {
		model, err := r.s.Store.ModelByID(ctx, modelID)
		if err != nil {
			return classifierLookup{}, fmt.Errorf("classifier model %s: %w", modelID, err)
		}
		if model.ClassifierRole == "" {
			return classifierLookup{}, fmt.Errorf("model %s has no classifier role", model.PublicName())
		}
		upstream, err := r.s.Store.UpstreamByID(ctx, model.UpstreamID)
		if err != nil {
			return classifierLookup{}, fmt.Errorf("classifier upstream: %w", err)
		}
		// The signature covers what the classifier is built from, so a role
		// or profile change rebuilds it (and drops its breaker state). The
		// upstream's base URL and key ciphertext are part of it: rotating the
		// key or moving the upstream reaches every replica within the config
		// cache TTL instead of only after a restart.
		keyHash := sha256.Sum256([]byte(upstream.EncryptedKey()))
		out := classifierLookup{model: model, upstream: upstream,
			sig: model.ClassifierRole + "|" + upstream.BaseURL + "|" + hex.EncodeToString(keyHash[:8])}
		if model.ClassifierRole == store.ClassifierRoleDecision {
			if out.prof, err = r.s.Store.ClassifierProfileFor(ctx, model.UpstreamID, model.Name); err != nil {
				return classifierLookup{}, err
			}
			out.sig += "|" + out.prof.CallStyle + "|" + strconv.Itoa(out.prof.MaxOptions) + "|" + out.prof.WireModel + "|" + out.prof.Dialect
		}
		return out, nil
	})
}

func (r *classifierResolver) For(ctx context.Context, modelID string) (classify.Classifier, error) {
	lk, err := r.lookup(ctx, modelID)
	if err != nil {
		return nil, err
	}
	model, prof, sig := lk.model, lk.prof, lk.sig
	if !r.bench && (model.Status == store.ModelDisabled || model.Status == store.ModelStale) {
		// A disabled or stale catalog model stops receiving prompts; an
		// administrator's benchmark may still exercise it.
		return nil, fmt.Errorf("%w: %s is %s in the model catalog", errClassifierUnavailable, model.PublicName(), model.Status)
	}
	r.mu.Lock()
	if b, ok := r.breakers[modelID]; ok && r.roles[modelID] == sig {
		r.mu.Unlock()
		return b, nil
	}
	r.mu.Unlock()

	upstream := lk.upstream
	apiKey := ""
	if upstream.HasAPIKey {
		if apiKey, err = r.s.Cipher.Decrypt(upstream.EncryptedKey()); err != nil {
			return nil, fmt.Errorf("decrypt classifier credential: %w", err)
		}
	}
	inner, err := classify.New(model.ClassifierRole, classify.Upstream{
		ModelID: model.ID, ModelName: model.Name, BaseURL: upstream.BaseURL, APIKey: apiKey,
		Client:     r.s.ownUpstreamClient(ctx, upstream.ID, upstream.BaseURL),
		Meter:      r.s.meterClassifierCall(model, upstream),
		UpstreamID: upstream.ID, AdapterType: upstream.AdapterType,
		WireModel: prof.WireModel, Style: prof.CallStyle, MaxOptions: prof.MaxOptions,
		Dialect:       prof.Dialect,
		DecisionMeter: r.s.meterDecisionCall(model, upstream),
	})
	if r.forceStyle != "" {
		if d, ok := inner.(*classify.DecisionClassifier); ok {
			d.Backend.Style = r.forceStyle
		}
	}
	if err != nil {
		return nil, err
	}
	b := &classify.Breaker{Inner: inner, ModelID: model.ID, Threshold: 3, Cooldown: 30 * time.Second,
		OnOpen: func(id string, cause error) {
			if r.bench {
				return
			}
			r.s.Logger.Error("secgw: classifier circuit breaker opened", "model", model.PublicName(), "error", cause.Error())
			// One alert per outage across every replica: the breaker
			// reopens every cooldown while the classifier stays down, on
			// each replica, and only the first claim is announced.
			if r.s.Alerts == nil || !r.s.claimAlert(context.Background(), breakerAlertKey(id), breakerAlertWindow) {
				return
			}
			r.s.Alerts.Dispatch(context.Background(), alerting.Event{
				Trigger: alerting.TriggerSystem, Severity: "critical", NotifyAdmins: true,
				Title: "Security classifier unavailable: " + model.PublicName(),
				Body: "The classifier backing prompt-injection checks failed repeatedly (" + cause.Error() +
					"). Policies with fail=closed are refusing requests until it recovers.",
				Data: map[string]any{"model_id": model.ID, "reason": "secgw_classifier_breaker_open"},
			})
		},
		OnClose: func(id string) {
			if r.bench || r.s.Alerts == nil {
				return
			}
			released, err := r.s.Store.ReleaseAlert(context.Background(), breakerAlertKey(id))
			if err != nil {
				r.s.Logger.Warn("secgw: release classifier alert", "error", err.Error())
				return
			}
			if !released {
				return // the outage was never announced, or another replica sent the recovery
			}
			r.s.Logger.Info("secgw: classifier recovered", "model", model.PublicName())
			r.s.Alerts.Dispatch(context.Background(), alerting.Event{
				Trigger: alerting.TriggerSystem, Severity: "info", NotifyAdmins: true, Recovery: true,
				Title: "Security classifier recovered: " + model.PublicName(),
				Body:  "The classifier answers again. Policies with fail=closed accept requests again.",
				Data:  map[string]any{"model_id": model.ID, "reason": "secgw_classifier_breaker_closed"},
			})
		}}
	r.mu.Lock()
	r.breakers[modelID] = b
	r.roles[modelID] = sig
	r.mu.Unlock()
	return b, nil
}

// breakerAlertWindow bounds one "classifier unavailable" claim: an outage
// still running after it is announced again (once, cluster-wide).
const breakerAlertWindow = 6 * time.Hour

func breakerAlertKey(modelID string) string { return "secgw_breaker:" + modelID }

// claimAlert claims a cluster-wide alert key; true means this replica sends
// it. A database error fails open (send) so an outage is never silent.
func (s *Server) claimAlert(ctx context.Context, key string, window time.Duration) bool {
	ok, err := s.Store.ClaimAlert(ctx, key, window)
	if err != nil {
		s.Logger.Warn("alert dedup claim failed; sending anyway", "key", key, "error", err.Error())
		return true
	}
	return ok
}

// meterClassifierCall writes a usage event for every classifier call on the
// platform-overhead subject: no user, no service token. Finance sees what
// the security feature costs; the caller's quota does not move, unless the
// administrator put the cost of runs on the request (writeRun). A call that
// reported token usage (a generative guard on a chat API) is priced like a
// decision-classifier call, from the model's rate card or the provider's
// reported cost; an encoder (TEI /predict) reports none and stays free of
// charge unless the model has a price or fee per request.
func (s *Server) meterClassifierCall(model *store.Model, upstream *store.Upstream) func(context.Context, time.Duration, int, dec.Usage, error) {
	return func(ctx context.Context, elapsed time.Duration, inputChars int, u dec.Usage, callErr error) {
		event := &store.UsageEvent{
			ModelID: model.ID, ModelName: model.PublicName(), UpstreamID: upstream.ID,
			HTTPMethod: http.MethodPost, Modality: "classification",
			RequestBytes: int64(inputChars), LatencyMs: int(elapsed.Milliseconds()), UpstreamMs: int(elapsed.Milliseconds()),
			RequestID: RequestIDFrom(ctx), HTTPStatus: http.StatusOK,
			AccountingMode: usage.AccountingNone,
		}
		event.ClientApp, event.EndpointPath = classifierCallOwner(ctx)
		if callErr != nil {
			event.HTTPStatus = http.StatusBadGateway
			event.ErrorCode = CodeUpstreamDown
		} else if s.classifierCallPriced(ctx, model, u) {
			event.TokensIn, event.TokensOut, event.TokensCached = u.TokensIn, u.TokensOut, u.TokensCached
			call := decisionCallFromUsage(u, 1)
			event.CostNano, event.AccountingMode = s.decisionCost(ctx, model, call)
			event.EstimatedCostNano = s.decisionEstimate(ctx, model, call, event.AccountingMode)
			event.CostStatus = s.decisionCostStatus(ctx, model, call, event.CostNano)
		}
		s.writeRun(ctx, event, "secgw: write classifier usage event")
	}
}

// classifierCallPriced reports whether a guard call has anything to price:
// reported token usage or cost, or a price or fee per request on the model. A call
// with none (an encoder on TEI) stays an unbilled observability row.
func (s *Server) classifierCallPriced(ctx context.Context, model *store.Model, u dec.Usage) bool {
	if u.TokensIn > 0 || u.TokensOut > 0 || u.CostReported {
		return true
	}
	set, _ := s.cachedDecisionSetting(ctx, model.ID)
	return set.RequestFeeNano > 0 || s.decisionCardRequests(ctx, model, set, decisionCall{}) > 0
}

// secgwSubject builds the resolver subject from the already-resolved
// principal and model. No new lookups.
func secgwSubject(event *store.UsageEvent, groupIDs []string, resolved store.ResolvedModel) secgw.Subject {
	sub := secgw.Subject{UserID: event.UserID, ServiceTokenID: event.ServiceTokenID, GroupIDs: groupIDs}
	if resolved.Model != nil {
		sub.ModelID = resolved.Model.ID
		sub.UpstreamID = resolved.Model.UpstreamID
	}
	if resolved.Managed != nil {
		sub.ManagedModelID = resolved.Managed.ID
	}
	if event.SubscriptionID != "" {
		// Personal traffic: the synthetic model/upstream ids match no
		// catalog binding; the personal_subscription scope covers it.
		sub.PersonalProvider = event.ModelProvider
	}
	return sub
}

// secgwCapture returns what may be kept of a violation: what the policy that
// found it says, not the most specific policy on the request (policy, whose
// settings are at hand). A policy that is gone keeps nothing.
func (s *Server) secgwCapture(ctx context.Context, policy *store.SecgwPolicy) func(secgw.Violation) store.SecgwCaptureConfig {
	return func(v secgw.Violation) store.SecgwCaptureConfig {
		if policy != nil && policy.ID == v.PolicyID {
			return policy.Capture
		}
		if eng, err := s.secgwEngine(ctx); err == nil && eng.Snapshot() != nil {
			if p := eng.Snapshot().Policies[v.PolicyID]; p != nil {
				return p.Capture
			}
		}
		nothing := false
		return store.SecgwCaptureConfig{PromptInjectionBodies: &nothing}
	}
}

// recordSecgwViolations persists violation rows after the usage event has
// been written (so usage_event_id is known). Failures are logged and never
// affect the traffic they describe.
func (s *Server) recordSecgwViolations(ctx context.Context, event *store.UsageEvent, policy *store.SecgwPolicy, vs []secgw.Violation) {
	if len(vs) == 0 {
		return
	}
	captureOf := s.secgwCapture(ctx, policy)
	encrypt := func(text string) (string, error) { return s.Cipher.Encrypt(text) }
	rows := make([]*store.SecgwViolation, 0, len(vs))
	for _, v := range vs {
		// Replayed history is enforced but not re-recorded (see
		// Violation.Record); the metrics below count enforcement, so they
		// still see every hit.
		if !v.Record {
			continue
		}
		row := v.ToStore(captureOf(v), encrypt, s.matchHashKey())
		row.RequestID, row.UsageEventID = event.RequestID, event.ID
		row.UserID, row.ServiceTokenID, row.ModelName = event.UserID, event.ServiceTokenID, event.ModelName
		rows = append(rows, row)
	}
	if len(rows) > 0 {
		if err := s.Store.InsertSecgwViolations(ctx, rows); err != nil {
			s.Logger.ErrorContext(ctx, "secgw: persist violations", "error", err.Error(), "request_id", event.RequestID)
		}
	}
	if s.Metrics != nil {
		for _, v := range vs {
			s.Metrics.SecgwViolations.WithLabelValues(string(v.Kind), v.Action, v.Direction).Inc()
		}
	}
}

// errTokenNumbers refuses text sent as token numbers where a rule has to read
// it. The caller can fix it, so it is a 400.
func errTokenNumbers(rule string) *APIError {
	return ErrInvalidRequest("This request sends its text as token numbers, which " + rule + " cannot check. " +
		"Send the text itself. In LangChain's OpenAIEmbeddings, set check_embedding_ctx_length=False.")
}

// writeSecgwBlock answers a blocked request in one of exactly two shapes:
// a 403 with an OpenAI error object (default), or — when the policy asks
// for it — a 200 with a well-formed completion whose finish_reason is
// content_filter, for clients that render errors badly. Streaming callers
// on the synthetic path get the same as one chunk + [DONE]. It is a chat
// completion, so every other endpoint gets the 403: its clients could not
// read it, and would take the 200 for an answer.
func (s *Server) writeSecgwBlock(w http.ResponseWriter, r *http.Request, event *store.UsageEvent, policy *store.SecgwPolicy, dec secgw.Decision, started time.Time) {
	apiErr := ErrSecurityBlocked(dec.BlockKind, dec.ClassifierFailed)
	if dec.RepeatedKey != "" {
		apiErr.Message = "This request was declined by your organization's security policy: one of its objects has the key \"" + truncate(dec.RepeatedKey, 64) +
			"\" twice, so it is not clear which one the model would read. Send each key once."
	}
	if dec.Tokens {
		s.rejectProxyEvent(w, r, errTokenNumbers("your organization's security policy"), event, started)
		return
	}
	if policy == nil || !policy.SyntheticRefusal || r.URL.Path != "/v1/chat/completions" {
		s.rejectProxyEvent(w, r, apiErr, event, started)
		return
	}
	event.HTTPStatus = http.StatusOK
	event.Refused = true // not sent on, whatever the status says
	event.ErrorCode = CodeSecurityBlocked
	event.LatencyMs = int(time.Since(started).Milliseconds())
	event.AccountingMode = usage.AccountingNone
	event.FinishReason = "content_filter"
	s.Metrics.PolicyRejections.WithLabelValues(CodeSecurityBlocked).Inc()
	id := "chatcmpl-" + event.RequestID
	created := time.Now().Unix()
	if event.Streaming {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		chunk := map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": event.ModelName,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": policy.RefusalText}, "finish_reason": "content_filter"}}}
		payload, _ := json.Marshal(chunk)
		_, _ = w.Write(append(append([]byte("data: "), payload...), '\n', '\n'))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	} else {
		body := map[string]any{"id": id, "object": "chat.completion", "created": created, "model": event.ModelName,
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": policy.RefusalText}, "finish_reason": "content_filter"}},
			"usage":   map[string]any{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}}
		WriteJSON(w, http.StatusOK, body)
	}
	s.Metrics.ObserveGateway("/v1/*", event.Modality, "", r.Method, http.StatusOK, time.Since(started))
	s.writeUsage(r.Context(), event, "write blocked usage event", func(bg context.Context) {
		event.RunAfterInsert(bg)
		s.finishCapture(bg, event)
	})
}

// writeStreamSecurityError emits the in-band SSE error frame when egress
// filtering cuts a live stream — the fourth call site of the pattern the
// hard-kill, cap and translate paths already use. The pending hold-back
// queue has been dropped by the caller; nothing held is ever written.
func (s *Server) writeStreamSecurityError(w http.ResponseWriter, flusher http.Flusher, kind store.SecgwCheckKind, requestID string) {
	apiErr := ErrSecurityBlocked(kind, false)
	apiErr.Message = "This stream was stopped: the response matched your organization's security policy."
	apiErr.RequestID = requestID
	payload, err := json.Marshal(map[string]any{"error": apiErr})
	if err != nil {
		return
	}
	if err := writeStreamError(w, payload); err != nil {
		return
	}
	writeStreamDone(w)
	if flusher != nil {
		flusher.Flush()
	}
}

// newSecgwHold is the hold-back buffer for a streamed reply under these
// checks. The engine looks back as far as each check needs.
func newSecgwHold(eng *secgw.Engine, eff *secgw.Effective) *stream.Holdback {
	hold := stream.New(secgwHoldBytes(eff), eng.MaxSpan(), secgwStreamScanner(eng, eff))
	hold.LooksBack = true
	hold.ScanValue = func(value, before, after string) []stream.Match {
		return secgwStreamMatches(eng.ScanEgressValue(eff, value, before, after))
	}
	return hold
}

// secgwStreamScanner adapts the engine's deterministic egress scan to the
// hold-back buffer's Scanner contract.
func secgwStreamScanner(eng *secgw.Engine, eff *secgw.Effective) stream.Scanner {
	return func(channel string, full string, from int) []stream.Match {
		return secgwStreamMatches(eng.ScanEgressText(eff, full, from))
	}
}

// secgwStreamMatches applies to each finding the mode of the policy it
// belongs to.
func secgwStreamMatches(vs []secgw.Violation) []stream.Match {
	if len(vs) == 0 {
		return nil
	}
	out := make([]stream.Match, 0, len(vs))
	for _, v := range vs {
		m := stream.Match{Offset: v.Offset, Length: v.Length, Until: v.Until, Replacement: v.Replacement}
		switch v.Mode {
		case store.SecgwModeBlock:
			m.Block = true
			v.Action = store.SecgwActionStreamCut
		case store.SecgwModeRedact:
			v.Action = store.SecgwActionRedacted
		default:
			// Observe: report but neither cut nor rewrite. It still goes
			// through the Holdback so overlap-window duplicates are
			// dropped there like every other match.
			m.Observe = true
			v.Action = store.SecgwActionObserved
		}
		m.Tag = v
		out = append(out, m)
	}
	return out
}

// secgwCollectStreamViolations pulls the violations the Holdback accepted
// (deduplicated, in order) out of a feed result.
func secgwCollectStreamViolations(res stream.Result, sink *[]secgw.Violation) {
	for _, m := range res.Matches {
		if v, ok := m.Tag.(secgw.Violation); ok {
			v.Offset, v.Length = m.Offset, m.Length // in the text as it was sent
			*sink = append(*sink, v)
		}
	}
}

// secgwHoldBytes picks the effective hold window: the largest explicit
// HoldBytes any egress check asks for, else the default. An explicit
// value below the default is honored — the resolver's mandatory floor
// already prevents a more specific binding from lowering an org value.
func secgwHoldBytes(eff *secgw.Effective) int {
	hold := 0
	for _, c := range eff.Checks {
		if c.HoldBytes > hold {
			hold = c.HoldBytes
		}
	}
	if hold == 0 {
		return store.SecgwDefaultHoldBytes
	}
	return hold
}

// hasEgressChecks reports whether any deterministic egress check applies.
func hasEgressChecks(eff *secgw.Effective) bool {
	for _, k := range []store.SecgwCheckKind{store.SecgwCheckSecrets, store.SecgwCheckPII, store.SecgwCheckTerms, store.SecgwCheckContentSafety} {
		if _, ok := eff.Has(k, store.SecgwDirectionEgress); ok {
			return true
		}
	}
	return false
}

// secgwEgress carries what relayBuffered needs to scan a response.
type secgwEgress struct {
	eng  *secgw.Engine
	eff  *secgw.Effective
	sink *[]secgw.Violation
	// reqBody is the ingress request (post-redaction) so a content guard
	// can judge the response in the context of the prompt it answers.
	reqBody []byte
	// unread is set when part of the reply was not text the checks can read.
	unread *bool
}

// streamCutKind reports the kind of the first stream_cut violation in the
// sink, for the in-band error frame's param.
func streamCutKind(vs []secgw.Violation) store.SecgwCheckKind {
	for _, v := range vs {
		if v.Action == store.SecgwActionStreamCut {
			return v.Kind
		}
	}
	return ""
}

// attachSecgwViolations registers a hook that runs on the same goroutine that inserted the usage
// event, after the insert, so violation rows can carry usage_event_id
// without any cross-goroutine read of the event. Registered on the event
// before recordEvent / rejectProxyEvent / writeSecgwBlock hand it off.
func (s *Server) attachSecgwViolations(event *store.UsageEvent, policy *store.SecgwPolicy, vs []secgw.Violation) {
	if len(vs) == 0 {
		return
	}
	event.AfterInsert = func(ctx context.Context) { s.recordSecgwViolations(ctx, event, policy, vs) }
}

func secgwActionHeader(w http.ResponseWriter, action string, redactions int) {
	if action != "" {
		w.Header().Set(headerSecgwAction, action)
	}
	if redactions > 0 {
		w.Header().Set(headerRedactions, strconv.Itoa(redactions))
	}
}

// handleRequestSecurity serves GET /api/v1/admin/requests/{id}/security:
// what the security gateway did on one request. {id} is a usage event ID;
// the runs are looked up by that event's request_id, so a chat request
// reports the classifier calls the gateway made while inspecting it.
//
// This exists because classifier calls are usage events of their own (to
// keep their cost attributable) and would otherwise read as separate
// requests in the log. Here they read as what they are: checks that ran on
// a request, with their verdicts.
func (s *Server) handleRequestSecurity(w http.ResponseWriter, r *http.Request) {
	event, err := s.Store.UsageEventByID(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That request"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	runs, err := s.Store.SecgwClassifierRunsForRequest(r.Context(), event.RequestID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	cost, err := s.Store.ClassifierCostOfRequest(r.Context(), event.RequestID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// Non-model findings are a bounded metadata preview of the newest request
	// violations, not a complete inventory. Probe one extra row before filtering
	// out classifier findings so the completeness flag describes that exact scope.
	const violationLimit = 200
	all := []*store.SecgwViolation{}
	if event.RequestID != "" {
		all, err = s.Store.ListSecgwViolations(r.Context(), store.SecgwViolationFilter{RequestID: event.RequestID, Limit: violationLimit + 1})
		if err != nil {
			WriteError(w, r, err)
			return
		}
	}
	hasMore := len(all) > violationLimit
	if hasMore {
		all = all[:violationLimit]
	}
	other := []*store.SecgwViolation{}
	for _, v := range all {
		if v.ClassifierModel == "" {
			other = append(other, v)
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"request_id":                 event.RequestID,
		"classifier_runs":            runs,
		"classifier_cost":            cost,
		"other_violations":           other,
		"violations_has_more":        hasMore,
		"violations_limit":           violationLimit,
		"violations_scanned":         len(all),
		"violations_scope_available": event.RequestID != "",
		"action":                     event.SecgwAction,
	})
}

// matchHashKey is the key match hashes are made with (see
// secgw.Violation.KeyedHash): derived from the gateway's encryption key, so
// it is the same on every replica and across restarts.
func (s *Server) matchHashKey() []byte {
	if s.Cipher == nil {
		return nil
	}
	return s.Cipher.DeriveKey("secgw-match-hash")
}
