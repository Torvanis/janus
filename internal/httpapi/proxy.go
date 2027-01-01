package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/torvanis/janus/internal/safehttp"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/authz"
	"github.com/torvanis/janus/internal/clientid"
	"github.com/torvanis/janus/internal/config"
	"github.com/torvanis/janus/internal/endpoints"
	"github.com/torvanis/janus/internal/mediajob"
	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/secgw/stream"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/telemetry"
	"github.com/torvanis/janus/internal/truststore"
	"github.com/torvanis/janus/internal/usage"
)

// maxInMemoryBody bounds how much of a request body the gateway will hold to
// extract the model name. Larger bodies are forwarded unbuffered: the buffered
// prefix is replayed and the remainder streams straight from the client. It is
// a variable only so tests can exercise the overflow path cheaply.
var maxInMemoryBody int64 = 32 << 20

// handleProxy is the OpenAI-compatible surface. It authenticates, applies
// policy, checks quotas, forwards the request untouched, and meters the result.
//
// Request and response bodies are held only as long as forwarding requires and
// are never written to disk, the database, or the logs.
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	s.Metrics.ConcurrentRequests.Inc()
	defer s.Metrics.ConcurrentRequests.Dec()
	rrt := s.routingRT()
	rrt.proxyInFlight.Add(1)
	defer rrt.proxyInFlight.Add(-1)

	// /v1/models is a gateway-owned listing, not a passthrough: it must reflect
	// this caller's grants rather than the union of every upstream.
	if r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || r.URL.Path == "/v1/models/") {
		s.handleProxyModels(w, r)
		return
	}

	user := UserFrom(r.Context())
	token := TokenFrom(r.Context())
	serviceToken := ServiceTokenFrom(r.Context())
	// Exactly one principal kind must be present. A service token carries no
	// user; a user carries no service token.
	if serviceToken == nil && (user == nil || token == nil) {
		s.rejectProxy(w, r, ErrTokenInvalid("Provide your Janus API token as `Authorization: Bearer <token>`."), nil, started)
		return
	}

	// Buffer at most maxInMemoryBody+1 bytes: the extra byte tells us whether
	// the body overflows the buffer without consuming the remainder, which is
	// forwarded unbuffered further down.
	bodyRemainder := &countingReader{r: r.Body}
	body, err := io.ReadAll(io.LimitReader(bodyRemainder, maxInMemoryBody+1))
	if err != nil {
		event := &store.UsageEvent{EndpointPath: r.URL.Path, HTTPMethod: r.Method, Modality: usage.ModalityForPath(r.URL.Path), RequestID: RequestIDFrom(r.Context()), RequestBytes: bodyRemainder.total}
		if serviceToken != nil {
			event.ServiceTokenID = serviceToken.ID
		} else {
			event.UserID = user.ID
			event.TokenID = token.ID
			event.TeamIDs = token.TeamID
		}
		s.rejectProxyEvent(w, r, ErrInvalidRequest("The request body could not be read."), event, started)
		return
	}
	bodyOverflows := int64(len(body)) > maxInMemoryBody
	// The model is read from where the provider will read it, and a body two
	// parsers could read differently is refused (see model_source.go).
	reqModel, modelErr := resolveRequestModel(body, bodyOverflows, r)
	// A native Gemini call names its model in the path, never the body.
	gemini := geminiCallFrom(r.Context())
	if gemini != nil && modelErr == nil {
		reqModel = requestModel{Name: gemini.model}
	}
	modelName := reqModel.Name

	event := &store.UsageEvent{
		ModelName: truncate(modelName, 256),
		// The name exactly as the caller sent it. ModelName is overwritten
		// below with the model that actually serves (an alias's target, a
		// fallback); this keeps what the client asked for.
		RequestedModelName: truncate(modelName, 256),
		EndpointPath:       truncate(r.URL.Path, 512), HTTPMethod: r.Method,
		Modality:     usage.ModalityForPath(r.URL.Path),
		RequestBytes: int64(len(body)),
		UserAgent:    truncate(r.Header.Get("User-Agent"), 1024),
		ClientIP:     ClientIP(r, s.Config.TrustedProxies),
		Referer:      truncate(r.Header.Get("Referer"), 512),
		ClientApp:    truncate(clientAppName(r), 120),
		RequestID:    RequestIDFrom(r.Context()),
		Streaming:    isStreamingRequest(body),
	}
	event.PromptBytes = promptTextBytes(event, body)
	if gemini != nil {
		event.Streaming = gemini.method == adapter.GeminiStreamGenerate
	}
	stampReportingAdmission(event, r, s.Config.LocalOnly)
	// Principal attribution. Service-token events deliberately leave user_id
	// empty: that emptiness is what keeps this traffic out of every
	// people-oriented report while leaving it fully counted org-wide.
	if serviceToken != nil {
		event.ServiceTokenID = serviceToken.ID
	} else {
		event.UserID = user.ID
		event.TokenID = token.ID
		event.TeamIDs = token.TeamID // retain the attempted context even when membership was revoked
	}
	if s.trustsForwardedFor(r) {
		event.XForwardedFor = truncate(r.Header.Get("X-Forwarded-For"), 512)
	}
	if modelErr != nil {
		s.rejectProxyEvent(w, r, modelErr, event, started)
		return
	}
	// A Janus Chat call: the browser's user agent and referer, the reply it
	// belongs to, and whether it is a sub-call of that reply.
	chatCall := chatCallFrom(r.Context())
	if chatCall != nil {
		event.ChatMessageID, event.ChatSubcall = chatCall.origin.messageID, chatCall.subcall
		if chatCall.origin.userAgent != "" {
			event.UserAgent = truncate(chatCall.origin.userAgent, 1024)
		}
		event.Referer = truncate(chatCall.origin.referer, 512)
	}
	if ct := r.Header.Get("Content-Type"); strings.HasPrefix(ct, "multipart/") {
		event.AttachmentCount = countMultipartSections(body)
	} else if strings.Contains(strings.ToLower(ct), "json") && !bodyOverflows {
		// Vision requests arrive as JSON content parts on the chat endpoint;
		// count image parts so multimodal traffic is visible in usage data.
		// The body is already in memory here — no extra buffering — and only
		// the count is retained, never the image bytes.
		event.AttachmentCount = countJSONImageParts(body)
	}

	step := voiceStepFrom(r.Context())
	if step != nil {
		event.VoiceCallID, event.SpokenPart = step.callID, true
	} else if chatCall != nil {
		event.VoiceCallID = chatCall.origin.voiceCallID
	}

	// one root span per proxied request. StartTrace returns nil when
	// no OTLP endpoint is configured, and every call on a nil trace context is
	// a no-op, so the hot path pays nothing while export is off. Recording is
	// buffered and never blocks. Attributes follow the trace taxonomy: request
	// metadata only, never bodies or credentials.
	trace := s.Trace.StartTrace()
	defer func() {
		trace.End(r.Method+" "+event.EndpointPath, started, event.HTTPStatus,
			telemetry.String("request_id", event.RequestID),
			telemetry.String("user_id", event.UserID),
			telemetry.String("model", event.ModelName),
			telemetry.String("upstream_id", event.UpstreamID),
			telemetry.String("modality", event.Modality),
			telemetry.String("http.status_code", strconv.Itoa(event.HTTPStatus)),
			telemetry.String("error_code", event.ErrorCode),
		)
	}()
	// The classifier runs of this request are settled once it is over.
	r, closeRuns := s.openRunBill(r, event)
	defer closeRuns()
	// A crash further down still leaves its row in the request log, under the
	// request ID the client is given. The panic goes on to the Recoverer.
	defer func() {
		if p := recover(); p != nil {
			s.recordCrashedRequest(r, event, started)
			panic(p)
		}
	}()

	ctx := r.Context()
	// Principal context. A service token belongs to no user, so it has no
	// groups and no teams: its access comes solely from its own grants, and
	// team-inherited quotas cannot apply to it.
	var groupIDs, teamIDs []string
	if serviceToken == nil {
		groupIDs, teamIDs, err = s.principalContext(ctx, user)
		if err != nil {
			apiErr := ErrInternal()
			var supplied *APIError
			if errors.As(err, &supplied) {
				apiErr = supplied
			}
			s.rejectProxyEvent(w, r, apiErr, event, started)
			return
		}
		event.TeamIDs = strings.Join(teamIDs, ",")
		event.GroupIDs = append([]string{}, groupIDs...)
	}

	// Troubleshooting mode: while an admin has an active session whose
	// up-front criteria this request could satisfy, the response writer is
	// wrapped so a bounded copy of what the client receives is available
	// after the fact, and the request material rides on the context. With
	// no session (the default) this is a single cached read and returns w
	// and r untouched. Bodies are only ever persisted by finishCapture,
	// after the usage event is written and the full filter has matched.
	// Decided once the principal is fully known, so a group criterion can
	// take part in the up-front check; nothing above writes to w. The
	// request is replaced, so ctx is re-read: the pending capture rides on
	// the new request's context and finishCapture must find it there.
	w, r = s.beginCapture(w, r, event, body, bodyOverflows)
	ctx = r.Context()

	// quotaSubjectID is the identity quota rules are evaluated against. For a
	// service token it is the token id (paired with the service_token subject
	// type in the store), so an unattended integration can be bounded exactly
	// like a person.
	quotaSubjectID := ""
	if serviceToken != nil {
		quotaSubjectID = serviceToken.ID
	} else {
		quotaSubjectID = user.ID
	}

	// 0. Only classified paths are forwarded, and a stored provider object is
	//    reachable only by the caller that created it (proxy_objects.go).
	//    Personal plans use the caller's own provider credential, so the
	//    path rules apply to them and the ownership rules do not.
	if !endpoints.CleanPath(r.URL) {
		s.rejectProxyEvent(w, r, ErrInvalidRequest("The request path is not valid."), event, started)
		return
	}
	ep := endpoints.Classify(r.Method, r.URL.Path)
	if ep.Class == endpoints.Refused {
		s.rejectProxyEvent(w, r, errEndpointNotOffered(r.Method, r.URL.Path, ep.Why), event, started)
		return
	}
	ownerType, ownerID := objectOwner(user, serviceToken)
	// Video jobs Janus runs itself are answered from its own record, after
	// the policy rules and rate limits below (media_jobs.go).
	mediaJobAnswer, jobModel := s.mediaJobCall(ctx, ep, ownerType, ownerID, modelName)
	if mediaJobAnswer != nil {
		modelName = jobModel
		event.ModelName, event.RequestedModelName = truncate(modelName, 256), truncate(modelName, 256)
	}
	var track *objectTrack
	if mediaJobAnswer == nil && (ep.Class == endpoints.Tracked || ep.Creates != "") && !subscription.IsPersonalModel(modelName) {
		track = &objectTrack{ep: ep, ownerType: ownerType, ownerID: ownerID}
		switch {
		case ep.NeedsOwnedObject():
			record, rerr := s.Store.OwnedUpstreamObject(ctx, ownerType, ownerID, ep.ObjectID)
			if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
				s.rejectProxyEvent(w, r, s.lookupError(ctx, "stored object", rerr), event, started)
				return
			}
			if rerr != nil || record.Kind != ep.Family {
				s.rejectProxyEvent(w, r, errObjectNotFound(ep.Family), event, started)
				return
			}
			track.record = record
		case ep.Family == endpoints.FamilyBatch && ep.Op == endpoints.OpCreate && !reqModel.FromBody:
			// A batch names no model of its own; it runs where its input
			// file is, which must be the caller's.
			var named struct {
				InputFileID string `json:"input_file_id"`
			}
			_ = json.Unmarshal(body, &named)
			file, ferr := s.Store.OwnedUpstreamObject(ctx, ownerType, ownerID, named.InputFileID)
			if ferr != nil && !errors.Is(ferr, store.ErrNotFound) {
				s.rejectProxyEvent(w, r, s.lookupError(ctx, "batch input file", ferr), event, started)
				return
			}
			if ferr != nil || file.Kind != endpoints.FamilyFile {
				s.rejectProxyEvent(w, r, errObjectNotFound(endpoints.FamilyFile), event, started)
				return
			}
			track.home = file
		case ep.Op == endpoints.OpList && modelName == "":
			// No model named: the list is the caller's own objects, which
			// live wherever the caller created them.
			homes, herr := s.Store.ObjectHomes(ctx, ownerType, ownerID, ep.Family)
			if herr != nil {
				s.rejectProxyEvent(w, r, s.lookupError(ctx, "stored object homes", herr), event, started)
				return
			}
			switch len(homes) {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(emptyList))
				return
			case 1:
				track.home = homes[0]
			default:
				s.rejectProxyEvent(w, r, ErrInvalidRequest("Your "+familyLabel(ep.Family)+"s were created with more than one provider. Name a model with the X-Janus-Model header to choose which provider to list.").WithParam("model"), event, started)
				return
			}
		}
		if pin := track.pinned(); pin != nil && !reqModel.FromBody {
			// The object decides which model serves; no model need be named.
			modelName = pin.RequestedModel
			event.ModelName = truncate(modelName, 256)
			event.RequestedModelName = event.ModelName
		}
	}

	// 1. Policy blocking rules run first: they are the cheapest check and are
	//    evaluated before any grant or quota work.
	rules, err := s.cachedBlockingRules(ctx)
	if err != nil {
		s.rejectProxyEvent(w, r, s.lookupError(ctx, "blocking rules", err), event, started)
		return
	}
	tokenPrefix := ""
	if serviceToken != nil {
		tokenPrefix = serviceToken.Prefix
	} else {
		tokenPrefix = token.Prefix
	}
	signals := authz.SignalsFromRequest(r, event.ClientIP, s.trustedForwardedFor(r), tokenPrefix, modelName)
	if chatCall != nil {
		// Header rules see the browser's headers, as for its API traffic.
		signals.Header, signals.UserAgent = chatCallHeaders(chatCall, r.Header), event.UserAgent
	}
	if rule, clause := authz.Match(rules, signals); rule != nil {
		event.BlockingRuleID = rule.ID
		if err := s.Store.RecordRuleHit(ctx, rule.ID); err != nil {
			s.Logger.WarnContext(ctx, "record rule hit", "error", err.Error())
		}
		reason := rule.Reason
		if reason == "" {
			reason = "Matched policy rule " + rule.Name + " (" + clause + ")."
		}
		s.rejectProxyEvent(w, r, ErrEndpointBlocked().WithReason(reason), event, started)
		return
	}

	// 2. Requests-per-minute rate limits, enforced only while the
	//    per_user_rate_limits_enabled feature flag is on (flags are read via
	//    the config cache; see store.DefaultFeatureFlags for the full set).
	//    Buckets live in this process; each replica enforces the configured
	//    rate independently. Service tokens are bucketed under their own id,
	//    so a rule targeting a service token throttles that integration only.
	//    A Chat sub-call (a later round or tool call of one reply) is not
	//    a request of its own: the user's message was counted once.
	if !event.ChatSubcall {
		if refused, resetAt := s.rateLimitExceeded(ctx, quotaSubjectID, r.URL.Path); refused {
			s.rejectProxyEvent(w, r, ErrRateLimited(
				"You have exceeded the request rate configured for this endpoint. Wait for the limit to refill and retry.").WithReset(resetAt), event, started)
			return
		}
	}
	if mediaJobAnswer != nil {
		// Answered from Janus's own record: no usage row is written, so a
		// Chat reply's footer must not wait for one.
		chatCallFrom(ctx).uncount()
		mediaJobAnswer(w, r)
		return
	}

	// 3. Model resolution and grant check.
	if modelName == "" {
		s.rejectProxyEvent(w, r, ErrInvalidRequest("Specify a model in the request body, for example {\"model\": \"gpt-4o-mini\"}.").WithParam("model"), event, started)
		return
	}
	// Personal subscriptions (my/<provider>/<model>) take a separate branch
	// of resolution: the caller's own connected plan, no grants, no catalog
	// lookup, never another user's connection. Everything after resolution
	// (Security Gateway, quotas, relay, metering) is shared.
	var personal *personalRoute
	var resolved store.ResolvedModel
	pin := track.pinned()
	if reqModel.FromBody {
		pin = nil // the body named a model: resolved as usual, checked against the object below
	}
	if pin != nil {
		// A call on a stored object is served by the model that created it:
		// the object exists only at that model's upstream. Aliases, pools
		// and fallbacks are not re-evaluated; the grant is, below.
		pinnedModel, perr := s.Store.ModelByID(ctx, pin.ModelID)
		if perr != nil || pinnedModel.Status != store.ModelEnabled {
			s.rejectProxyEvent(w, r, ErrModelNotGranted(modelName), event, started)
			return
		}
		resolved.Model = pinnedModel
		err = nil
	} else if subscription.IsPersonalModel(modelName) {
		route, apiErr := s.resolvePersonalRoute(ctx, user, serviceToken, modelName)
		if apiErr != nil {
			s.rejectProxyEvent(w, r, apiErr, event, started)
			return
		}
		personal = route
		resolved.Model = route.model
		event.SubscriptionID = route.conn.ID
		// Personal traffic is fully classified for reports without an
		// admin step: the provider is known and it is externally hosted.
		// Family is the native model name, the same granularity an admin
		// would pick for a catalog model.
		event.ModelProvider = route.provider.ID()
		event.ModelHosting = "external"
		event.ModelFamily = route.model.Name
		err = nil
	} else {
		// Resolution covers both real models and managed-model aliases. When an
		// alias is used, `resolved.Model` is the underlying model that will serve
		// and be billed; `resolved.Managed` describes the indirection.
		resolved, err = s.cachedResolveModel(ctx, modelName)
		if base, ok := strings.CutSuffix(modelName, geminiCustomToolsSuffix); ok && base != "" && errors.Is(err, store.ErrNotFound) {
			// Gemini CLI addresses its main model as <model>-customtools
			// (Google's variant tuned for client-side tools). When the
			// catalog has no such entry, serve <model> itself; the grant
			// check below applies to that model as usual.
			resolved, err = s.cachedResolveModel(ctx, base)
		}
	}
	if errors.Is(err, store.ErrManagedModelFallbackExhausted) {
		// The alias's target is unavailable AND the fallback the admin
		// configured for exactly this case cannot take over. Name both
		// faults so the admin knows there are two things to fix.
		primary, fallback := "its underlying model is unavailable", "the fallback model is unavailable"
		if resolved.Managed != nil {
			if resolved.Managed.BrokenReason != "" {
				primary = resolved.Managed.BrokenReason
			}
			if resolved.Managed.FallbackBrokenReason != "" {
				fallback = resolved.Managed.FallbackBrokenReason
			}
			event.RequestedModelName = resolved.Managed.Name
		}
		s.rejectProxyEvent(w, r, ErrManagedModelFallbackExhausted(modelName, primary, fallback), event, started)
		return
	}
	if errors.Is(err, store.ErrManagedModelBroken) {
		// The alias exists and the caller addressed it correctly — the
		// gateway's own configuration is at fault, so say so plainly rather
		// than implying the caller mistyped a model name.
		reason := "its underlying model is unavailable"
		if resolved.Managed != nil && resolved.Managed.BrokenReason != "" {
			reason = resolved.Managed.BrokenReason
		}
		if resolved.Managed != nil {
			event.RequestedModelName = resolved.Managed.Name
		}
		s.rejectProxyEvent(w, r, ErrManagedModelUnavailable(modelName, reason), event, started)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		if _, derr := s.Store.DecisionModelsByName(ctx, modelName); derr == nil {
			// A decision model answers typed questions, never chat: say
			// where to send it rather than "not granted".
			s.rejectProxyEvent(w, r, ErrInvalidRequest(modelName+" is a decision model. Send decision requests to /v1/decisions (OpenAI format) or /v1/systemone (System One format).").WithParam("model"), event, started)
			return
		}
		s.rejectProxyEvent(w, r, ErrModelNotGranted(modelName), event, started)
		return
	}
	if err != nil {
		s.rejectProxyEvent(w, r, s.lookupError(ctx, "model", err), event, started)
		return
	}
	// Runtime failure modes (unreachable upstream, model down/degraded on
	// recent traffic) are evaluated on every request, outside the resolution
	// cache, so an alias switches to its fallback as soon as the signal
	// appears and back as soon as it clears.
	var route *poolRoute
	switch {
	case personal != nil:
		// Personal subscriptions are never pools and have no fallback.
	case isPool(resolved):
		// A pool picks its member per request. The per-target runtime
		// fallback rules don't apply: members are health-checked directly
		// and the fallback serves only when every member is out.
		route = chatPoolMembers(s.choosePoolMember(ctx, r, body, event, resolved.Managed)).claim()
		switch {
		case route != nil:
			defer route.end()
			resolved.Model = route.current()
		case resolved.Fallback != nil:
			resolved = resolved.WithFallback(store.FallbackTriggerPoolExhausted)
		default:
			event.RequestedModelName = resolved.Managed.Name
			s.rejectProxyEvent(w, r, ErrManagedModelUnavailable(modelName, "every model in its pool is out of service"), event, started)
			return
		}
	default:
		resolved = s.applyManagedFallback(ctx, resolved)
	}
	model := resolved.Model
	if model != nil && model.ClassifierRole == store.ClassifierRoleDecision {
		s.rejectProxyEvent(w, r, ErrInvalidRequest(modelName+" resolves to a decision model. Send decision requests to /v1/decisions (OpenAI format) or /v1/systemone (System One format).").WithParam("model"), event, started)
		return
	}
	if model != nil && model.ClassifierRole != "" {
		// A guard classifier only judges traffic; an alias, fallback or
		// pool must never let it answer (saving one is refused too).
		s.rejectProxyEvent(w, r, errClassifierServes(modelName), event, started)
		return
	}

	// Grants are resolved against whichever principal kind is calling. A
	// managed alias is granted in its own right: holding a grant on the
	// underlying model does NOT imply access to an alias pointing at it, and
	// vice versa, so an admin's alias grants are an independent control.
	granted := map[string]string{model.ID: "personal_subscription"}
	if personal == nil {
		granted, err = s.cachedGrantedIDs(ctx, store.GrantSubject{
			UserID: event.UserID, GroupIDs: groupIDs, ServiceTokenID: event.ServiceTokenID, TeamID: event.TeamIDs,
		})
		if err != nil {
			s.rejectProxyEvent(w, r, s.lookupError(ctx, "model grants", err), event, started)
			return
		}
	}
	if personal == nil && !resolved.ViaManagedModel() {
		// The same name may be served by several upstreams, each its own
		// catalog entry with its own grants and rate card. Route to the copy
		// this caller is granted rather than refusing because an ungranted
		// copy happened to sort first.
		model = chooseGrantedCandidate(model, resolved.Alternatives, granted)
		resolved.Model = model
	}
	accessID := model.ID
	if resolved.ViaManagedModel() {
		accessID = resolved.Managed.ID
	}
	if pin != nil {
		// What the caller was granted when the object was created: the
		// model itself, or the managed model that led to it.
		accessID = pin.AccessID
		if accessID != model.ID {
			event.ManagedModelID, event.RequestedModelName = accessID, pin.RequestedModel
		}
	}
	if _, ok := granted[accessID]; !ok && (personal != nil || (!chatNamingGrantFree(r, modelName) && !step.grantFree(r, modelName))) {
		// Chat naming with the administrator's naming model is a system
		// task: only that request, for exactly that model, skips the grant.
		// So do the models of a voice the administrator put together.
		s.rejectProxyEvent(w, r, ErrModelNotGranted(modelName), event, started)
		return
	}
	if track != nil && track.record != nil && model.UpstreamID != track.record.UpstreamID {
		// The body named a model at another provider than the object's.
		s.rejectProxyEvent(w, r, errObjectNotFound(ep.Family), event, started)
		return
	}
	// references keeps watching the part of a large body that is forwarded
	// without buffering.
	var references *referenceScan
	if personal == nil && strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") {
		// A request may refer to stored objects (a file to read, a stored
		// response to continue): only the caller's own.
		references = &referenceScan{}
		references.feed(body)
		if apiErr := s.checkObjectIDs(ctx, ownerType, ownerID, references.ids); apiErr != nil {
			s.rejectProxyEvent(w, r, apiErr, event, started)
			return
		}
	}
	if resolved.FellBack {
		// The caller can see the substitution; the request log records the
		// model that actually served, exactly as for any alias. Set only
		// once the caller is authorized, so a rejection reveals nothing
		// about the alias's configuration.
		w.Header().Set(headerFallbackReason, resolved.FallbackReason)
		event.FallbackReason = resolved.FallbackReason
	}
	if personal != nil {
		// No catalog row, so no admin classification: the provider is
		// known from the connection and that is all reporting records.
		event.ModelID, event.UpstreamID, event.ModelName = model.ID, model.UpstreamID, model.PublicName()
	} else {
		s.stampServedModel(ctx, event, model)
	}
	if resolved.ViaManagedModel() {
		event.RequestedModelName = resolved.Managed.Name
		event.ManagedModelID = resolved.Managed.ID
	}
	// Auto-routing: a router resolved like an alias of its default, and the
	// caller holds a grant on the router. Which route serves is decided
	// below, around the Security Gateway's ingress call.
	quotaSubject := quota.UserSubject(event.UserID, teamIDs)
	if serviceToken != nil {
		quotaSubject = quota.ServiceTokenSubject(serviceToken.ID)
	}
	var router *store.ManagedModel
	var pendRoute *pendingRoute
	if personal == nil && resolved.Managed != nil && resolved.Managed.Kind == store.ManagedKindRouter {
		router = resolved.Managed
		if !bodyOverflows {
			pendRoute = s.prepareRoute(ctx, r, body, event, router, granted, quotaSubject)
		}
	}

	// The upstream only understands the native model name. When the caller
	// addressed a renamed model by its display name, the buffered JSON body's
	// model field is rewritten to the native name before the adapter sees it.
	// Requests already carrying the native name skip this branch entirely and
	// are forwarded byte-for-byte, exactly as before renames existed.
	// A bodyless request (a video job's status check or download: GET
	// /v1/videos/{id}) names its model in X-Janus-Model or ?model= for
	// routing only; there is nothing to rewrite and nothing to refuse.
	// A body that names no model (the model came from a header, or from the
	// stored object the path names) has nothing to rewrite either.
	if reqModel.FromBody && modelName != model.Name && len(body) > 0 {
		if bodyOverflows {
			s.rejectProxyEvent(w, r, errAliasRewriteImpossible(modelName, model.Name,
				"the request body is too large for the gateway to buffer and rewrite"), event, started)
			return
		}
		rewritten, ok := rewriteBodyModelField(body, r.Header.Get("Content-Type"), model.Name)
		if !ok {
			s.rejectProxyEvent(w, r, errAliasRewriteImpossible(modelName, model.Name,
				"the request body is not a JSON object with a \"model\" field the gateway can rewrite"), event, started)
			return
		}
		body = rewritten
	}

	// 3b. Security Gateway, ingress. Runs on the OpenAI-shaped body before
	//     the adapter translates it, so one implementation covers every
	//     provider. The common case (no bindings) is one cached read that
	//     returns an empty effective set. A policy that failed to compile
	//     fails closed: the admin's intent was to filter, and silently
	//     forwarding unfiltered traffic would be the worst outcome.
	secgwEng, err := s.secgwEngine(ctx)
	if err != nil {
		s.Logger.ErrorContext(ctx, "secgw: engine unavailable, failing closed", "error", err.Error(), "request_id", event.RequestID)
		s.rejectProxyEvent(w, r, ErrSecurityBlocked("", true), event, started)
		return
	}
	secgwSub := secgwSubject(event, groupIDs, resolved)
	switch {
	case pendRoute != nil:
		// The route is not known yet: the caller and the router only.
		// Bindings on the served model and its upstream are added once
		// the route is chosen.
		secgwSub = routerSubject(event, groupIDs, router)
	case router != nil:
		// No route will be chosen (the router's configuration could not
		// be read, or the body is too large to classify): the default
		// serves, so its model and upstream bindings apply now. Resolving
		// the router alone would silently drop them.
		secgwSub = secgwSubjectFor(event, groupIDs, router, resolved)
	}
	secgwEff := step.checks(secgwEng.Resolve(secgwSub))
	var secgwViolations []secgw.Violation
	// A live router's classifier call starts now, in parallel with the
	// guards, unless it can ride on a guard call to the same classifier, a
	// policy may block or redact (the classifier must then read only text
	// that is actually forwarded, so it is asked after the guards), or
	// Child Safety covers the caller (it may stop the message too).
	var routeExtras []*secgw.Extra
	if pendRoute != nil && !pendRoute.decided && pendRoute.extra != nil {
		rides := s.guardWillCall(ctx, secgwEff, pendRoute)
		if pendRoute.mode == store.RouterModeLive && !rides && !policyMayStop(secgwEff) && !secgwEng.FamilyCovers(event.UserID) {
			s.startOwnCall(ctx, pendRoute)
		}
		if rides {
			routeExtras = append(routeExtras, pendRoute.extra)
		}
	}
	// Usage insights is prepared first so its question can share a guard
	// call to the same classifier (no extra round trip). It is recorded
	// only for requests that are admitted.
	pendingClass := s.prepareClassification(ctx, event, body, bodyOverflows)
	var classExtra *secgw.Extra
	if pendingClass != nil {
		classExtra = pendingClass.extra
	}
	var guardStats secgw.ModelStats
	// unredacted is the body before a redaction, nil without one.
	var unredacted []byte
	redactions := 0
	if !secgwEff.Empty() {
		if bodyOverflows {
			// The body cannot be inspected in full; a policy applies, so
			// refuse rather than forward what was not scanned.
			s.rejectProxyEvent(w, r, ErrPayloadTooLarge(maxInMemoryBody), event, started)
			return
		}
		secgwStart := time.Now()
		dec, derr := secgwEng.Ingress(ctx, secgwEff, secgw.Request{Body: body, ContentType: r.Header.Get("Content-Type"), IsServiceToken: serviceToken != nil, Extra: classExtra, Extras: routeExtras})
		trace.Child("secgw.ingress", telemetry.SpanKindInternal, secgwStart, time.Now())
		guardStats = dec.Model
		event.ClassifierMs, event.ClassifierCalls = int(dec.Model.Elapsed.Milliseconds()), dec.Model.Calls
		if derr != nil {
			s.Logger.ErrorContext(ctx, "secgw: ingress", "error", derr.Error(), "request_id", event.RequestID)
			s.rejectProxyEvent(w, r, ErrInternal(), event, started)
			return
		}
		secgwViolations = dec.Violations
		event.SecgwAction = dec.Action
		event.SecgwViolations = secgw.Recorded(dec.Violations)
		if dec.Action == store.SecgwActionBlocked {
			s.attachSecgwViolations(event, secgwEff.Policy, secgwViolations)
			s.writeSecgwBlock(w, r, event, secgwEff.Policy, dec, started)
			return
		}
		if dec.Action == store.SecgwActionRedacted {
			body, unredacted, redactions = dec.Body, body, dec.Redactions
		}
		secgwActionHeader(w, dec.Action, dec.Redactions)
		// Registered now, so what the checks found is recorded even when
		// the request then fails (the provider is down, a quota refuses
		// it). The hook is replaced with the full list, including what the
		// reply adds, when the request completes.
		s.attachSecgwViolations(event, secgwEff.Policy, secgwViolations)
	}
	// 3b'. Family safety: the built-in Community policy, for covered users
	//      only, independent of (and after) every Business policy, so it
	//      judges the text the upstream will actually see.
	familyOn := secgwEng.FamilyCovers(event.UserID) && step == nil
	if track != nil && ep.Op == endpoints.OpCreate && endpoints.IsJob(ep.Family) {
		// A job runs on after this call and is metered when it ends.
		detail := jobDetailFor(event)
		if ep.Family == endpoints.FamilyBatch {
			// The models a batch uses are named inside its input file,
			// where no grant check has looked yet.
			var apiErr *APIError
			var inLines []secgw.Violation
			detail, apiErr = s.batchPreflight(ctx, body, model, granted, secgwEng, event, groupIDs, ownerType, ownerID, &inLines)
			if len(inLines) > 0 {
				secgwViolations = append(secgwViolations, inLines...)
				event.SecgwViolations = secgw.Recorded(secgwViolations)
				if event.SecgwAction == "" {
					event.SecgwAction = store.SecgwActionObserved
				}
			}
			if apiErr != nil {
				if apiErr.Code == CodeSecurityBlocked {
					event.SecgwAction = store.SecgwActionBlocked
				}
				s.attachSecgwViolations(event, secgwEff.Policy, secgwViolations)
				s.rejectProxyEvent(w, r, apiErr, event, started)
				return
			}
		}
		track.detail = &detail
	}
	// childInstr is what Child Safety adds to this request's prompt (the
	// age range's base text, the tutor rule, matched categories); it goes
	// on the final body after every guard and routing pass has read the
	// caller's own text.
	childInstr := ""
	if familyOn {
		if bodyOverflows {
			s.rejectProxyEvent(w, r, ErrPayloadTooLarge(maxInMemoryBody), event, started)
			return
		}
		// The name called and the alias or router it names; the model it
		// resolves to only when no router is addressed (a router's
		// default may not serve: routing picks a model the child may use).
		names := []string{modelName}
		if resolved.Managed != nil {
			names = append(names, resolved.Managed.ID, resolved.Managed.Name)
		}
		if resolved.Model != nil && router == nil {
			names = append(names, resolved.Model.ID, resolved.Model.PublicName())
		}
		if familyModelBlocked(secgwEng, event.UserID, names...) {
			event.SecgwAction = store.SecgwActionBlocked
			s.rejectProxyEvent(w, r, errFamily(familyModelNotice), event, started)
			return
		}
		familyStart := time.Now()
		answered := s.familyIngress(w, r, secgwEng, event, body, secgwViolations, secgwEff.Policy, started, &childInstr)
		trace.Child("secgw.family_ingress", telemetry.SpanKindInternal, familyStart, time.Now())
		if answered {
			return
		}
		// The family call ran after the guards: the request waited for both.
		guardStats.Elapsed = time.Duration(event.ClassifierMs) * time.Millisecond
		guardStats.Calls = event.ClassifierCalls
	}

	// quotaAlso lists the managed models the request answers to (the
	// router or alias the caller addressed, and an alias a route serves
	// through), so quota rules scoped to them apply too.
	quotaAlso := []string{event.ManagedModelID}
	// poolBase is the resolution a pool route serves through, so a retry
	// onto another member resolves that member's Security Gateway subject.
	poolBase := resolved

	// 3c. Auto-routing: settle the decision (waiting at most the router's
	// budget), then serve from the chosen route.
	var evalCap *evalCapture
	// servedManaged is the alias or pool a route served through (Child
	// Safety checks it as well as the model).
	var servedManaged *store.ManagedModel
	// insightsBody is the caller's text as forwarded (after every ingress
	// pass), before Janus adds router or Child Safety instructions: Usage
	// insights classifies what the caller asked, not the admin's text.
	var insightsBody []byte
	if pendRoute != nil {
		if !pendRoute.decided && pendRoute.extra != nil && !pendRoute.extra.Ran && (pendRoute.mode != store.RouterModeLive || pendRoute.own == nil) {
			// Not answered on a guard call and not started yet (a policy
			// may have redacted): ask about the forwarded text. A shadow
			// router decides in the background, from the same text.
			if t := routeTextFrom(body, pendRoute.st.settings.MaxChars); strings.TrimSpace(t) != "" {
				pendRoute.extra.Text = t
			}
			s.startOwnCall(ctx, pendRoute)
		}
		s.finishRoute(ctx, pendRoute, s.routingContext(ctx, body, granted, quotaSubject, router.ID))
		preRoute := body
		served, routedBody := s.applyRoute(ctx, w, pendRoute, event, body, resolved)
		body = routedBody
		route = nil
	servedLoop:
		for {
			switch {
			case isPool(served):
				route = chatPoolMembers(s.choosePoolMember(ctx, r, body, event, served.Managed)).claim()
				switch {
				case route != nil:
					defer route.end()
					served.Model = route.current()
				case served.Fallback != nil:
					served = served.WithFallback(store.FallbackTriggerPoolExhausted)
				case !pendRoute.decision.IsDefault():
					// Routing never fails a request: a route whose pool has
					// every member out of service hands it to the default.
					pendRoute.fallToDefault()
					served, body = s.applyRoute(ctx, w, pendRoute, event, preRoute, resolved)
					continue servedLoop
				default:
					s.rejectProxyEvent(w, r, ErrManagedModelUnavailable(modelName, "its default has every pool member out of service"), event, started)
					return
				}
			case served.Managed != nil:
				served = s.applyManagedFallback(ctx, served)
			}
			break
		}
		if served.FellBack {
			w.Header().Set(headerFallbackReason, served.FallbackReason)
			event.FallbackReason = served.FallbackReason
		}
		if served.Managed != nil && served.Managed.ID != router.ID {
			servedManaged = served.Managed
			quotaAlso = append(quotaAlso, served.Managed.ID)
			// Recorded on the event so the alias's quota is consumed (and
			// rebuilds from the event log count it), not only checked.
			event.ServedManagedModelID = served.Managed.ID
		}
		model = served.Model
		poolBase = served
		if model != nil && model.ClassifierRole != "" {
			s.rejectProxyEvent(w, r, errClassifierServes(modelName), event, started)
			return
		}
		s.stampServedModel(ctx, event, model)
		if rewritten, ok := rewriteBodyModelField(body, r.Header.Get("Content-Type"), model.Name); ok {
			body = rewritten
		}
		// Policies bound to the served model or its upstream apply too.
		// Re-resolve, and inspect again only if that changes the checks.
		if eff2 := secgwEng.Resolve(secgwSubjectFor(event, groupIDs, router, served)); effectiveDiffers(secgwEff, eff2) {
			// Only the checks the served model's bindings add or change
			// run again: the rest already inspected this body, and running
			// them twice would repeat classifier calls and record every
			// violation twice.
			added := addedChecks(secgwEff, eff2)
			secgwEff = eff2
			if !added.Empty() {
				var dec secgw.Decision
				var derr error
				again := secgw.Request{Body: body, ContentType: r.Header.Get("Content-Type"), IsServiceToken: serviceToken != nil}
				if words := added.ReadsText(); unredacted != nil && !words.Empty() {
					// What the first pass removed may be what a rule of
					// these policies blocks.
					before := again
					before.Body = unredacted
					dec, derr = secgwEng.Ingress(ctx, words, before)
				}
				if derr == nil && dec.Action != store.SecgwActionBlocked {
					dec, derr = secgwEng.Ingress(ctx, added, again)
				}
				// This pass ran after the first: the request waited for
				// both, and its classifier calls count too.
				guardStats.Elapsed += dec.Model.Elapsed
				guardStats.Calls += dec.Model.Calls
				if derr != nil {
					s.Logger.ErrorContext(ctx, "secgw: ingress (routed model)", "error", derr.Error(), "request_id", event.RequestID)
					s.rejectProxyEvent(w, r, ErrInternal(), event, started)
					return
				}
				secgwViolations = append(secgwViolations, dec.Violations...)
				if dec.Action != "" && !(dec.Action == store.SecgwActionObserved && unredacted != nil) {
					event.SecgwAction = dec.Action
				}
				event.SecgwViolations = secgw.Recorded(secgwViolations)
				if dec.Action == store.SecgwActionBlocked {
					s.attachSecgwViolations(event, secgwEff.Policy, secgwViolations)
					s.writeSecgwBlock(w, r, event, secgwEff.Policy, dec, started)
					return
				}
				if dec.Action == store.SecgwActionRedacted {
					body = dec.Body
				}
				secgwActionHeader(w, event.SecgwAction, redactions+dec.Redactions)
			}
		}
		// Router instructions go on the final body, exactly once: after
		// both ingress passes (the guards judge the caller's text only)
		// and after any fall back to the default chose who serves.
		insightsBody = body
		body = s.applyRouteInstructions(w, pendRoute, event, body)
		pendRoute.keepForReply(ctx)
		switch {
		case pendRoute.mode != store.RouterModeLive && pendRoute.sameReply:
			// The reply was counted with its first step.
		case pendRoute.mode == store.RouterModeLive || pendRoute.extra == nil:
			defer s.recordRouteDecision(pendRoute, event, model)
		default:
			routedBody := body
			defer s.shadowRoute(ctx, pendRoute, event, routedBody)
		}
		w, evalCap = s.evalSample(w, pendRoute, event, body)
		// Every exit from here on, early refusals included, hands the
		// evaluation slot on or releases it.
		defer func() { s.finishEvalSample(evalCap, event) }()
	}

	if insightsBody == nil {
		insightsBody = body
	}
	// Child Safety: a route the router picked may be a model the child's
	// age range blocks; then the instructions go on the final body.
	if familyOn {
		names := []string{}
		if model != nil {
			names = append(names, model.ID, model.PublicName(), model.Name)
		}
		if servedManaged != nil {
			names = append(names, servedManaged.ID, servedManaged.Name)
		}
		if len(names) > 0 && familyModelBlocked(secgwEng, event.UserID, names...) {
			event.SecgwAction = store.SecgwActionBlocked
			s.rejectProxyEvent(w, r, errFamily(familyModelNotice), event, started)
			return
		}
		out, ok := injectChildInstructions(r.URL.Path, body, childInstr)
		if !ok {
			event.SecgwAction = store.SecgwActionBlocked
			s.rejectProxyEvent(w, r, errFamily(familyEndpointNotice), event, started)
			return
		}
		body = out
	}

	// 4. Quota enforcement, ahead of any upstream contact so a breached
	//    principal can never incur provider spend. quotaSubject carries
	//    whichever principal kind is calling, so a service token is bounded
	//    by its own rules exactly as a user is bounded by theirs.
	quotaStart := time.Now()
	var decision quota.Decision
	if event.ChatSubcall {
		// Request-count quotas admitted the user's message already.
		decision, err = s.Quota.CheckIgnoring(ctx, quotaSubject, model.ID, store.MetricRequests, quotaAlso...)
	} else {
		decision, err = s.Quota.Check(ctx, quotaSubject, model.ID, quotaAlso...)
	}
	s.Metrics.QuotaCheckLatency.Observe(time.Since(quotaStart).Seconds())
	trace.Child("quota.check", telemetry.SpanKindInternal, quotaStart, time.Now())
	if err != nil {
		// Fail closed: a quota that cannot be checked refuses the request
		// (a retryable 503 while the database is unreachable).
		s.rejectProxyEvent(w, r, s.lookupError(ctx, "quota", err), event, started)
		return
	}
	if !decision.Allowed {
		event.QuotaViolated = true
		breached := decision.Breached
		s.Metrics.QuotaBreaches.WithLabelValues(breached.Quota.Metric, breached.Quota.SubjectType).Inc()
		s.rejectProxyEvent(w, r, ErrQuotaExceeded(quotaBreachMessage("Your", breached)).WithReset(breached.ResetAt), event, started)
		return
	}

	// 4b. Prompt classification, on admitted requests only and on the body
	//     the upstream will see (after any Security Gateway redaction).
	//     Async mode queues and returns at once; inline mode waits at most
	//     the configured timeout. Neither can fail the request.
	classifyStart := time.Now()
	if pendingClass != nil && (classExtra == nil || !classExtra.Ran) {
		// Not answered on a guard call: classify exactly the body the
		// upstream will see (after any Security Gateway redaction).
		pendingClass = s.prepareClassificationUnsampled(ctx, pendingClass, insightsBody)
	}
	cs := s.finishClassification(ctx, w, pendingClass)
	trace.Child("classification", telemetry.SpanKindInternal, classifyStart, time.Now())
	// classifier_ms: what this request waited on classifiers before it was
	// forwarded (guards in parallel count once, plus any inline label).
	event.ClassifierMs = int((guardStats.Elapsed + cs.waited).Milliseconds())
	event.ClassifierCalls = guardStats.Calls + cs.calls
	if pendRoute != nil {
		// The routing call ran alongside the guards (or after them when a
		// policy redacts); the request waited for whichever finished last.
		event.ClassifierCalls += pendRoute.calls
		if ms := int(pendRoute.waited.Milliseconds()); ms > event.ClassifierMs {
			event.ClassifierMs = ms
		}
	}
	event.Classification = cs.label

	// 5–6. Resolve the upstream and forward. For a pool this is a loop over
	// members: a member that fails BEFORE anything reaches the client
	// (connection refused, 502/503/504/429) hands the request to the next
	// member. Nothing generated means nothing billed, so this is not the
	// "second bill" a generative retry would be. Plain models and personal
	// subscriptions make exactly one attempt, as before.
	//
	// A personal subscription has no upstream row: its "upstream" is the
	// provider's inference API and its credential is the user's own
	// (refreshed on demand) access token.
	var (
		upstream        *store.Upstream
		providerAdapter adapter.Adapter
		adapterReq      *adapter.Request
		prepared        *adapter.Prepared
		resp            *http.Response
		upstreamStart   time.Time
		apiKey          string
		reasoning       reasoningFit
		// cfit is what Janus changed to fit a catalog model's limits
		// (provider_quirks.go).
		cfit   catalogFit
		isChat = strings.HasPrefix(r.URL.Path, "/v1/chat/completions")
		// mediaJob is set when Janus runs this video create as its own
		// job (media_jobs.go): billed when it finishes, result kept.
		mediaJob mediajob.Adapter
		// mediaReserved: the media quota reservation ran (once).
		mediaReserved bool
	)
	// poolMemberEligible decides whether a retry may move the request onto
	// another pool member. Every check the first member passed must hold
	// for it too: it is skipped (never tried) when the Security Gateway
	// would apply different checks to it than the ones this body already
	// passed, when Child Safety blocks it for this caller, or when one of
	// the caller's quotas on it is used up. Skipping rather than re-running
	// ingress keeps the egress checks (resolved once, above) exactly right.
	poolMemberEligible := func(next *store.Model) bool {
		if next.ClassifierRole != "" {
			return false
		}
		served := poolBase
		served.Model = next
		if effectiveDiffers(secgwEff, step.checks(secgwEng.Resolve(secgwSubjectFor(event, groupIDs, router, served)))) {
			return false
		}
		if (familyOn || step != nil) && familyModelBlocked(secgwEng, event.UserID, next.ID, next.PublicName(), next.Name) {
			return false
		}
		d, qerr := s.Quota.Check(ctx, quotaSubject, next.ID, quotaAlso...)
		return qerr == nil && d.Allowed
	}
	// callerBody is the request as the checks above left it. Every member's
	// body is made from it, never from one fitted to the member before.
	callerBody, firstModel := body, model
	// refused is the first member's reason for not carrying the request,
	// failed the last member that could carry it but did not answer.
	var refused, failed *APIError
	var failedModel *store.Model
	// passOver deals with a request the current member cannot carry (tools
	// on Bedrock, a tool its provider does not run): the next member that may
	// serve gets it, and nothing counts against this one. It returns false
	// when none is left and the caller has been answered: with the failure of
	// a member that could have served, so a client tries again, or else with
	// the refusal.
	passOver := func(why *APIError) bool {
		if refused == nil {
			refused = why
		}
		if route != nil && !bodyOverflows && route.passOver(poolMemberEligible) {
			model = s.poolRetry(ctx, route, event)
			return true
		}
		if failed != nil {
			s.stampServedModel(ctx, event, failedModel)
			s.failProxyEvent(w, r, failed, event, started, quotaSubject, failedModel)
			return false
		}
		s.rejectProxyEvent(w, r, refused, event, started)
		return false
	}
	for {
		body = callerBody
		if model != firstModel {
			// Members may have different native names; the body was
			// rewritten for the first one.
			if rewritten, ok := rewriteBodyModelField(body, r.Header.Get("Content-Type"), model.Name); ok {
				body = rewritten
			}
		}
		if personal != nil {
			upstream = &store.Upstream{
				ID: model.UpstreamID, Name: personal.provider.DisplayName(), AdapterType: personal.provider.AdapterType(),
				BaseURL: personal.baseURL(), Enabled: true,
			}
			token, apiErr := s.subscriptionAccessToken(ctx, personal)
			if apiErr != nil {
				s.rejectProxyEvent(w, r, apiErr, event, started)
				return
			}
			apiKey = token
		} else {
			upstream, err = s.cachedUpstreamByID(ctx, model.UpstreamID)
			if err == nil && !upstream.Enabled {
				s.rejectProxyEvent(w, r, ErrUpstreamDisabled(modelName, model.UpstreamName), event, started)
				return
			}
			if err != nil {
				s.rejectProxyEvent(w, r, s.upstreamLookupError(ctx, model.UpstreamName, err), event, started)
				return
			}
		}
		providerAdapter, err = adapter.Get(upstream.AdapterType)
		if err != nil {
			s.rejectProxyEvent(w, r, ErrUpstreamUnavailable(upstream.Name), event, started)
			return
		}
		if gemini != nil {
			// A native Gemini call: relayed as is to a Gemini upstream,
			// translated to and from a chat completion for any other.
			providerAdapter = adapter.ForGeminiNative(providerAdapter)
			if front, ok := providerAdapter.(*adapter.GeminiFront); ok {
				if verr := front.Validate(body); verr != nil {
					if passOver(ErrInvalidRequest(verr.Error() + ".")) {
						continue
					}
					return
				}
				if gemini.method == adapter.GeminiCountTokens {
					s.answerGeminiCountTokens(w, r, event, body, quotaSubject, model, upstream.Name, started, trace)
					return
				}
			}
		}
		if personal == nil {
			apiKey, err = s.Cipher.Decrypt(upstream.EncryptedKey())
			if err != nil {
				s.Logger.ErrorContext(ctx, "decrypt upstream credential", "upstream", upstream.Name, "error", err.Error())
				s.rejectProxyEvent(w, r, ErrUpstreamUnavailable(upstream.Name), event, started)
				return
			}
		}
		// Personal plans: fit the requested reasoning effort to what the
		// model accepts (catalog or learned facts), so a client's default
		// "medium" does not fail on a model that takes none or only "high".
		if personal != nil && !bodyOverflows {
			facts := connReasoning(personal.conn)
			var f *subscription.Reasoning
			if r, ok := facts[model.Name]; ok {
				f = &r
			}
			body, reasoning = fitReasoningBody(body, f)
		}
		// A chat reply that may search the web: now that the model is
		// known, add its provider's search or Janus's (never both).
		if turn := chatSearchTurnFrom(ctx); turn != nil && isChat && !bodyOverflows {
			plan := ""
			if personal != nil {
				plan = personal.provider.ID()
			}
			body = s.placeChatSearch(turn, body, upstream, model, plan, !s.chatAdmin(ctx).ProviderSearch || searchMustBeRead(secgwEng, event.UserID))
			if fit, ok := turn.raised(); ok && personal != nil {
				reasoning.sent = fit.sent
			}
		}
		// Catalog models: apply what earlier refusals taught about this
		// model (a reasoning value it refuses, a sampling hint it refuses,
		// tools that only work through the Responses API).
		if personal == nil && !bodyOverflows && isChat {
			var viaResponses bool
			cfit = catalogFit{}
			if turn := chatSearchTurnFrom(ctx); turn != nil {
				cfit.reasoning, _ = turn.raised()
			}
			body, viaResponses, cfit = s.fitCatalogBody(model, body, cfit)
			if viaResponses && upstream.AdapterType == "openai_compatible" {
				providerAdapter = adapter.ResponsesFallback()
			}
		}
		// Provider-run tools (web search, X search) exist only on the
		// Responses API: serve such a chat request through the Responses
		// translation, and refuse a tool the provider does not run rather
		// than send it to fail upstream or silently drop it.
		if isChat && !bodyOverflows {
			if hosted := adapter.HostedTools(body); len(hosted) > 0 {
				runs := adapter.HostedToolsFor(upstream.AdapterType, upstream.BaseURL)
				if personal != nil {
					runs = adapter.HostedToolSupport(personal.provider.InferenceBaseURL())
				}
				if i := slices.IndexFunc(hosted, func(h string) bool { return !runs[h] }); i >= 0 {
					if passOver(ErrInvalidRequest(fmt.Sprintf("%s does not run the %s tool, and Janus never runs code or tools itself for a provider. Remove it, or use a model whose provider runs it.", upstream.Name, hosted[i])).WithParam("tools")) {
						continue
					}
					return
				}
				if upstream.AdapterType == "openai_compatible" {
					providerAdapter = adapter.ResponsesFallback()
				}
			}
		}
		// adapterReq is handed to Prepare AND to the response-side hooks
		// (TransformResponse / NewStreamTransformer), so an adapter that
		// translated the request knows to translate the response back.
		// Header policy: rewrite the CALLER's headers for this upstream
		// (or personal-subscription provider) before the adapter adds its
		// own credentials and identity headers, which always win.
		callerHeaders := r.Header.Clone()
		hpTargetType, hpTargetID := store.HeaderTargetUpstream, upstream.ID
		if personal != nil {
			hpTargetType, hpTargetID = store.HeaderTargetPersonal, personal.provider.ID()
		}
		headerRW := s.applyHeaderPolicy(ctx, callerHeaders, hpTargetType, hpTargetID)
		// What a request billed by images, seconds or characters will use,
		// read from what the caller sent; priced in applyUsage.
		event.Measured, event.StatusCheck, event.BilledOnResult = measureRequest(r.Method, event.EndpointPath, r.Header.Get("Content-Type"), body, adapter.MetadataProvider(upstream.AdapterType, upstream.BaseURL))
		if event.StatusCheck && track != nil && track.record != nil {
			event.ClaimResultBill = func() bool { return s.claimResultBill(ctx, track.record) }
		}
		if mediaJob = s.mediaJobAdapterFor(ctx, r.Method, event.EndpointPath, upstream, model, personal != nil); mediaJob != nil {
			event.BilledOnResult = true // billed when the job finishes
		}
		// Media quotas (media_quota.go): reserve what this request plans
		// to make before the upstream is called, once (a pool retry keeps
		// the first member's hold). Released when the usage event is
		// written, or handed to the video job this request starts.
		if !mediaReserved {
			mediaReserved = true
			if kind := mediaKindOf(r.Method, event.EndpointPath, model.Name, event.RequestedModelName); kind != "" {
				planRates := usage.Rates{}
				if personal == nil {
					planRates = s.modelRates(ctx, model)
				}
				plan := mediaPlan(kind, event.Measured, max(len(body), int(r.ContentLength)), planRates)
				if event.SpokenPart && kind == store.MediaKindSound {
					plan.Count = 0
				}
				if apiErr := s.reserveMedia(ctx, quotaSubject, model.ID, quotaAlso, plan, event); apiErr != nil {
					s.rejectProxyEvent(w, r, apiErr, event, started)
					return
				}
				defer s.releaseMediaHold(ctx, event)
			}
		}
		upstreamBody, reqCtx := body, ctx
		// A caller asking for image links gets Janus links (keepGeneratedImages):
		// ask the engine for the bytes, never its own link.
		if !bodyOverflows && isImageGenerationPath(r.Method, event.EndpointPath) &&
			requestedResponseFormat(r.Header.Get("Content-Type"), body) == "url" && s.mediaSetting(ctx).StoreFiles {
			if b, _, ok := withResponseFormat(r.Header.Get("Content-Type"), body, "b64_json"); ok {
				upstreamBody, reqCtx = b, withKeepAsURL(ctx)
			}
		}
		// xAI takes image edits as JSON only: an OpenAI-style form is
		// translated (xai_image_edit.go). Pricing, quotas and image checks
		// read the caller's own body above and the reply below, unchanged.
		if !bodyOverflows && isImageEditPath(r.Method, event.EndpointPath) && isXAIUpstream(upstream, personal) {
			if b, ok := xaiImageEditJSON(r.Header.Get("Content-Type"), upstreamBody); ok {
				upstreamBody = b
				callerHeaders.Set("Content-Type", "application/json")
				callerHeaders.Del("Content-Length")
			}
		}
		// A self-hosted OpenAI videos engine takes the create as a form
		// (video_create_form.go); a JSON create is sent as the same fields.
		if !bodyOverflows && personal == nil && isSelfHostedVideoCreate(r.Method, event.EndpointPath, upstream) {
			if b, ct, ok := videoCreateForm(r.Header.Get("Content-Type"), upstreamBody); ok {
				upstreamBody = b
				callerHeaders.Set("Content-Type", ct)
				callerHeaders.Del("Content-Length")
			}
		}
		adapterReq = &adapter.Request{
			Method: r.Method, Path: r.URL.Path, Header: callerHeaders,
			// Model is always the native upstream name: adapters that embed the
			// model in the URL (Bedrock, Vertex) must never see a display name.
			Body: upstreamBody, Model: model.Name, Streaming: event.Streaming,
			MaxOutput: model.CapabilityProfile().Int(adapter.CapMaxOutput),
			// Side-channel calls (e.g. Vertex token minting) must follow the
			// caller's cancellation and the gateway's CA/proxy configuration.
			Context: reqCtx, Client: s.upstreamHTTPClient(ctx),
		}
		prepared, err = providerAdapter.Prepare(adapter.Upstream{
			ID: upstream.ID, Name: upstream.Name, BaseURL: upstream.BaseURL, APIKey: apiKey, AdapterType: upstream.AdapterType,
		}, adapterReq)
		var badRequest *adapter.RequestError
		if errors.As(err, &badRequest) {
			// The caller asked for something this provider cannot do.
			if passOver(ErrInvalidRequest(badRequest.Message).WithParam(badRequest.Param)) {
				continue
			}
			return
		}
		if err != nil {
			// Nothing was sent, but the member cannot be used: its sign-in
			// failed (Vertex), or its key or address is not usable.
			if route != nil && !clientGone(ctx, err) {
				s.poolFailure(ctx, route, "not ready: "+safehttp.WithoutURL(err).Error())
				if !bodyOverflows && route.advanceTo(poolMemberEligible) {
					failed, failedModel = ErrUpstreamUnavailable(upstream.Name).WithReason(err.Error()), model
					model = s.poolRetry(ctx, route, event)
					continue
				}
			}
			s.rejectProxyEvent(w, r, ErrUpstreamUnavailable(upstream.Name).WithReason(err.Error()), event, started)
			return
		}
		prepared.AddQuery(r.URL.RawQuery)
		if isComfyUpstream(upstream) && personal == nil {
			// A ComfyUI workflow template: Janus runs the prompt itself
			// (comfyui.go) and answers in the OpenAI shape.
			if bodyOverflows {
				s.rejectProxyEvent(w, r, ErrPayloadTooLarge(maxInMemoryBody), event, started)
				return
			}
			upstreamStart = time.Now()
			var apiErr *APIError
			if resp, apiErr = s.comfySend(ctx, r, upstream, apiKey, model, modelName, event, body); apiErr != nil {
				s.rejectProxyEvent(w, r, apiErr, event, started)
				return
			}
			break
		}
		if isCustomEngineUpstream(upstream) && personal == nil {
			// A custom engine template: Janus translates the standard
			// request into the engine's own API (custom_engine.go) and
			// answers in the OpenAI shape; a video becomes a Janus job.
			if bodyOverflows {
				s.rejectProxyEvent(w, r, ErrPayloadTooLarge(maxInMemoryBody), event, started)
				return
			}
			upstreamStart = time.Now()
			var apiErr *APIError
			var job mediajob.Adapter
			var reported *adapter.Usage
			var chat adapter.Adapter
			if resp, job, reported, chat, apiErr = s.customEngineSend(ctx, r, upstream, apiKey, model, modelName, event, body); apiErr != nil {
				s.rejectProxyEvent(w, r, apiErr, event, started)
				return
			}
			if chat != nil {
				// Chat: the engine's answer is read and translated by
				// the template-aware adapter (custom_engine_chat.go).
				providerAdapter = chat
			}
			if job != nil {
				mediaJob = job
			}
			if reported != nil {
				// The engine's own count (tokens, seconds of audio):
				// the answer is Janus's, so it is not read from there.
				providerAdapter = customEngineUsage{Adapter: providerAdapter, usage: *reported}
			}
			break
		}

		// Bodies that fit the in-memory buffer are sent from the (possibly
		// adapter-rewritten) buffer. Larger bodies are relayed unbuffered: the
		// buffered prefix is replayed and the rest streams from the client, so
		// uploads of any size reach the provider byte-for-byte. That is only
		// possible when the adapter forwards bodies verbatim; an adapter that must
		// rewrite the body (chat translation) cannot act on a partial buffer, so
		// that combination is refused with an explicit 413 rather than forwarding
		// a corrupted payload.
		var outboundBody io.Reader = bytes.NewReader(prepared.Body)
		outboundLength := int64(len(prepared.Body))
		if bodyOverflows {
			if !bytes.Equal(prepared.Body, body) {
				s.rejectProxyEvent(w, r, ErrPayloadTooLarge(maxInMemoryBody), event, started)
				return
			}
			outboundBody = io.MultiReader(bytes.NewReader(body), references.guard(reqModel.guardTail(bodyRemainder)))
			outboundLength = r.ContentLength // -1 (chunked) when the client did not declare one
			if outboundLength == 0 {
				outboundLength = -1
			}
		}
		upstreamStart = time.Now()
		outbound, err := http.NewRequestWithContext(ctx, r.Method, prepared.URL, outboundBody)
		if err != nil {
			s.rejectProxyEvent(w, r, ErrUpstreamUnavailable(upstream.Name), event, started)
			return
		}
		outbound.Header = prepared.Header
		outbound.ContentLength = outboundLength
		s.recordHeaderLog(event, headerRW, outbound.Header)

		// The upstream may bill an attempt even if the connection fails.
		if !s.Config.LocalOnly {
			event.CostStatus = "unknown"
		}
		if route != nil {
			route.begin()
		}
		resp, err = s.sendUpstream(ctx, outbound, prepared, event, adapterReq)
		if errors.Is(err, errModelFieldRepeated) {
			// The caller's own body was cut off; the upstream is not at fault.
			s.rejectProxyEvent(w, r, errAmbiguousModel("the \"model\" field appears more than once"), event, started)
			return
		}
		if errors.Is(err, errReferenceInTail) {
			s.rejectProxyEvent(w, r, ErrInvalidRequest("In a request body this large, put fields that refer to stored objects (such as previous_response_id or file_id) before the large content, so the gateway can check them."), event, started)
			return
		}
		if err != nil {
			reason := "unreachable"
			if clientGone(ctx, err) {
				// The caller stopped: the upstream did nothing wrong, so
				// no upstream error is counted (it feeds alerting).
				reason = "stopped"
			} else {
				s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, "unreachable").Inc()
			}
			trace.Child("upstream.call", telemetry.SpanKindClient, upstreamStart, time.Now(),
				telemetry.String("upstream", upstream.Name), telemetry.String("error", reason))
			if route != nil && !clientGone(ctx, err) && !slowBufferedReply(event, err) {
				s.poolFailure(ctx, route, "unreachable: "+safehttp.WithoutURL(err).Error())
				if !bodyOverflows && route.advanceTo(poolMemberEligible) {
					failed, failedModel = ErrUpstreamUnavailable(upstream.Name), model
					model = s.poolRetry(ctx, route, event)
					continue
				}
			}
			s.failProxyEvent(w, r, ErrUpstreamUnavailable(upstream.Name), event, started, quotaSubject, model)
			return
		}
		if route != nil && retryableUpstreamStatus(resp.StatusCode) {
			if memberFaultStatus(resp.StatusCode) {
				s.poolFailure(ctx, route, "HTTP "+strconv.Itoa(resp.StatusCode))
			}
			if !bodyOverflows && route.advanceTo(poolMemberEligible) {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
				_ = resp.Body.Close()
				failed, failedModel = errMemberStatus(upstream.Name, resp.StatusCode), model
				model = s.poolRetry(ctx, route, event)
				continue
			}
		} else if route != nil && resp.StatusCode < 500 {
			s.poolSuccess(ctx, route)
		}
		break
	}
	defer func() { _ = resp.Body.Close() }()
	if route != nil {
		event.PoolReason = route.reason
		event.PoolAttempts = route.attempts()
		w.Header().Set(headerPoolMember, model.PublicName()+"@"+model.UpstreamName)
		w.Header().Set(headerPoolReason, route.reason)
	}

	// A personal plan refused the reasoning value Janus sent (a model the
	// catalog was silent about): learn the model's limits from the refusal
	// and resend once, fitted. Nothing has been relayed yet, and a 400 is
	// not billed, so this is not the "retry is a second bill" case.
	if personal != nil && resp.StatusCode == http.StatusBadRequest && reasoning.sent != "" && !bodyOverflows {
		var learned *subscription.Reasoning
		if use, refused := s.higherSearchEffort(ctx, reasoning.sent, readRefusal(resp)); !refused {
			var refusal []byte
			learned, refusal = s.learnReasoningRefusal(ctx, personal, reasoning.sent, resp.Body)
			resp.Body = io.NopCloser(bytes.NewReader(refusal))
		} else if use != "" {
			// Only for this request: the plan's model takes the effort.
			learned = subscription.ReasoningLevels([]string{use}, "")
		}
		if learned != nil {
			refit, fit := fitReasoningBody(body, learned)
			// body still carries the first fitted value; fit.requested is it.
			fit.requested = reasoning.requested
			if fit.sent != reasoning.sent {
				retryReq := *adapterReq
				retryReq.Body = refit
				if again, perr := providerAdapter.Prepare(adapter.Upstream{
					ID: upstream.ID, Name: upstream.Name, BaseURL: upstream.BaseURL, APIKey: apiKey, AdapterType: upstream.AdapterType,
				}, &retryReq); perr == nil {
					again.AddQuery(r.URL.RawQuery)
					if out, rerr := http.NewRequestWithContext(ctx, r.Method, again.URL, bytes.NewReader(again.Body)); rerr == nil {
						out.Header = again.Header
						out.ContentLength = int64(len(again.Body))
						if second, derr := s.sendUpstream(ctx, out, again, event, &retryReq); derr == nil {
							_ = resp.Body.Close()
							resp = second
							defer func() { _ = second.Body.Close() }()
							adapterReq, prepared, body, reasoning = &retryReq, again, refit, fit
						}
					}
				}
			}
		}
	}
	// Auto-routing forced a thinking level the model refused (it lists the
	// values it takes): remember them for this model and resend once,
	// fitted. Nothing has been relayed yet and a 400 is not billed.
	if personal == nil && pendRoute != nil && pendRoute.thinkingSent != "" && resp.StatusCode == http.StatusBadRequest && !bodyOverflows {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody))
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		_, besideSearch := s.higherSearchEffort(ctx, pendRoute.thinkingSent, raw) // sent again below
		if learned, ok := subscription.LearnFromRefusal(s.modelReasoning(model), pendRoute.thinkingSent, raw); ok && !besideSearch {
			if profileReasoning(model) == nil {
				s.rememberRoutedReasoning(model.ID, learned)
			}
			s.probeAfterRefusal(ctx, model)
			if refit, fit := fitReasoningBody(body, &learned); fit.sent != pendRoute.thinkingSent {
				retryReq := *adapterReq
				retryReq.Body = refit
				if again, perr := providerAdapter.Prepare(adapter.Upstream{
					ID: upstream.ID, Name: upstream.Name, BaseURL: upstream.BaseURL, APIKey: apiKey, AdapterType: upstream.AdapterType,
				}, &retryReq); perr == nil {
					again.AddQuery(r.URL.RawQuery)
					if out, rerr := http.NewRequestWithContext(ctx, r.Method, again.URL, bytes.NewReader(again.Body)); rerr == nil {
						out.Header = again.Header
						out.ContentLength = int64(len(again.Body))
						if second, derr := s.sendUpstream(ctx, out, again, event, &retryReq); derr == nil {
							_ = resp.Body.Close()
							resp = second
							defer func() { _ = second.Body.Close() }()
							adapterReq, prepared, body = &retryReq, again, refit
							to := fit.sent
							if to == "" {
								to = "omitted"
							}
							event.ReasoningAdjustment = strings.Replace(event.ReasoningAdjustment, "->"+pendRoute.thinkingSent+" ", "->"+to+" ", 1)
						}
					}
				}
			}
		}
	}
	// A catalog model refused a setting it names (a reasoning value, a
	// sampling hint, tools on chat completions): learn it, fix the body and
	// resend, before anything is relayed (provider_quirks.go).
	if personal == nil && !bodyOverflows && isChat && resp.StatusCode == http.StatusBadRequest {
		up := adapter.Upstream{ID: upstream.ID, Name: upstream.Name, BaseURL: upstream.BaseURL, APIKey: apiKey, AdapterType: upstream.AdapterType}
		for i := 0; i < maxQuirkRetries && resp.StatusCode == http.StatusBadRequest; i++ {
			raw := readRefusal(resp)
			_, viaResponses := providerAdapter.(*adapter.OpenAIResponses)
			retry, ok := s.learnCatalogRefusal(ctx, model, upstream.AdapterType, adapterReq.Body, raw, viaResponses, &cfit)
			if !ok {
				break
			}
			second, a, req2, sent := s.resendFitted(ctx, r, providerAdapter, up, adapterReq, retry, event)
			if !sent {
				break
			}
			s.Logger.InfoContext(ctx, "fitted a request to the model's limits", "model", model.PublicName(), "upstream", upstream.Name,
				"change", cfit.label(), "status", second.StatusCode, "request_id", event.RequestID)
			resp = second
			providerAdapter, adapterReq = a, req2
		}
	}
	if reasoning.changed() {
		event.ReasoningAdjustment = reasoning.label()
		w.Header().Set(headerReasoningAdjusted, reasoning.label())
	}
	if l := cfit.label(); l != "" {
		if event.ReasoningAdjustment != "" {
			event.ReasoningAdjustment += " " + l
		} else {
			event.ReasoningAdjustment = l
		}
		w.Header().Set(headerReasoningAdjusted, l)
	}

	event.TTFBMs = int(time.Since(upstreamStart).Milliseconds())
	event.HTTPStatus = resp.StatusCode
	if personal != nil {
		s.notePersonalResponse(ctx, personal, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, "rate_limit").Inc()
		event.ErrorCode = CodeUpstreamLimit
	} else if resp.StatusCode >= 500 {
		s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, "5xx").Inc()
	}

	rates := usage.Rates{
		InNano: model.RateInNano, OutNano: model.RateOutNano, CachedNano: model.RateCachedNano,
		CacheWrite5mNano: model.RateCacheWrite5mNano, CacheWrite1hNano: model.RateCacheWrite1hNano,
		Lines: model.PriceLines(),
	}
	card := s.cachedRateCard(ctx, model.ID)
	if card.OK {
		rates = card.rates()
	}

	if personal != nil {
		// The organization pays nothing for a user's own plan.
		rates, card = usage.Rates{}, cachedRates{}
	}
	stampReportingCost(event, rates, card.OK, s.Config.LocalOnly)
	if personal != nil && !s.Config.LocalOnly {
		event.CostStatus = "known_free"
	}
	streaming := isEventStream(resp.Header) || event.Streaming
	if b, ok := providerAdapter.(adapter.EventStreamBufferer); ok && b.BuffersEventStream(adapterReq) {
		// The upstream streams even though the caller asked for one JSON
		// body: buffer it and let the adapter fold the stream.
		streaming = false
		resp.Header.Set("Content-Type", "application/json")
	}
	// A request can stream without saying `stream: true` (TTS with
	// stream_format: sse); the recorded event reflects how the response was
	// actually relayed, which is what the throughput derivation keys on.
	event.Streaming = streaming

	// Stored objects: record the owner of what was just created, filter a
	// list to the caller's own, note a delete. Before anything is relayed.
	if !s.adoptMediaJob(ctx, mediaJob, track, resp, model, accessID, modelName, event, newVideoCheck(secgwEff, familyOn, event.UserID)) {
		s.interceptTracked(ctx, track, resp, model, accessID, modelName)
	}
	if gemini != nil && gemini.method == adapter.GeminiCountTokens {
		// Counting tokens runs no inference.
		event.AccountingMode = usage.AccountingNone
	}
	if ep.Class == endpoints.Tracked && ep.Creates != endpoints.FamilyVideo && !event.StatusCheck {
		// Reading, listing, uploading and deleting stored objects, and
		// starting a job that is metered when it ends, run no inference.
		// Without this their JSON replies were costed as generated text.
		event.AccountingMode = usage.AccountingNone
	}

	var extracted adapter.Usage
	// family is the Family safety reply gate for a covered user.
	var family *familyEgress
	// outputEstimateBytes is what the byte-count fallback divides by four
	// when the upstream reported no usage: the generated text for a stream
	// (see streamTextCounter), the whole body for a buffered response.
	var outputEstimateBytes int64 = -1
	// replyUnread: a reply check applies and part of the reply was not text
	// it could read.
	replyUnread := false
	if streaming {
		// The transformer is created before headers are copied: an adapter
		// whose native stream is not SSE (Bedrock's binary event-stream)
		// corrects Content-Type to text/event-stream for the translated output.
		transformer := providerAdapter.NewStreamTransformer(adapterReq, resp.Header)
		copyResponseHeaders(w, resp.Header)
		hardKill := decision.HardKill || s.Quota.HardKillActive(ctx, quotaSubject, model.ID, quotaAlso...)
		var hold *stream.Holdback
		if hasEgressChecks(secgwEff) && resp.StatusCode < 300 {
			replyUnread = isMediaStream(resp.Header)
		}
		if hasEgressChecks(secgwEff) && resp.StatusCode < 300 && !replyUnread {
			hold = newSecgwHold(secgwEng, secgwEff)
		}
		if familyOn && resp.StatusCode < 300 {
			family = newFamilyEgress(secgwEng, event, r.URL.Path, adapterReq.Body, &secgwViolations)
		}
		media := newMediaWatch(secgwEff, resp.Header)
		// A stream counts as pending work until its usage event is queued
		// (recordEvent below), so a shutdown that has to cut it (CutStreams)
		// waits in Drain for the row instead of exiting under it.
		s.pending.Add(1)
		defer s.pending.Done()
		extracted, outputEstimateBytes = s.relayStream(w, r, resp, providerAdapter, transformer, event, hardKill, quotaSubject, rates, hold, &secgwViolations, family, media)
		// A content guard judges only replies that are not streamed.
		_, guarded := secgwEff.Has(store.SecgwCheckContentSafety, store.SecgwDirectionEgress)
		replyUnread = replyUnread || guarded || media.seen || (hold != nil && hold.Unread)
		if event.ErrorCode == CodeUpstreamInterrupted {
			s.Metrics.UpstreamErrors.WithLabelValues(upstream.Name, "stream_interrupted").Inc()
		}
	} else if step.relaysSpeech(r, resp, upstream.AdapterType) {
		extracted = s.relaySpeech(ctx, w, resp, event, rates)
	} else {
		var egress *secgwEgress
		if hasEgressChecks(secgwEff) && resp.StatusCode < 300 {
			egress = &secgwEgress{eng: secgwEng, eff: secgwEff, sink: &secgwViolations, reqBody: adapterReq.Body, unread: &replyUnread}
		}
		if familyOn && resp.StatusCode < 300 {
			family = newFamilyEgress(secgwEng, event, r.URL.Path, adapterReq.Body, &secgwViolations)
		}
		// Image safety: pictures in the reply are judged before it is
		// returned (Child Safety always; a policy's image_safety check).
		var media *mediaSafety
		if resp.StatusCode < 300 {
			media = s.newMediaSafety(ctx, secgwEff, event, familyOn, &secgwViolations, family)
		}
		copyResponseHeaders(w, resp.Header)
		var inline *mediaInline
		if personal == nil {
			// The body sent (an xAI edit is JSON, not the caller's form).
			sentType := r.Header.Get("Content-Type")
			if ct := adapterReq.Header.Get("Content-Type"); ct != "" {
				sentType = ct
			}
			inline = s.imageInlineFor(ctx, r.Method, event.EndpointPath, adapterReq.Body, sentType, upstream, prepared)
		}
		extracted = s.relayBuffered(w, resp, providerAdapter, adapterReq, event, rates, upstreamStart, egress, family, inline, media)
	}
	if len(secgwViolations) > 0 {
		event.SecgwViolations = secgw.Recorded(secgwViolations)
		if event.SecgwAction == "" {
			event.SecgwAction = store.SecgwActionObserved
		}
	} else if (familyOn || (secgwEff != nil && !secgwEff.Empty())) && event.SecgwAction == "" {
		// A policy covered this request and found nothing. Recorded so the
		// log can distinguish "inspected, clean" from "never inspected".
		event.SecgwAction = store.SecgwActionChecked
		if replyUnread {
			event.SecgwAction = store.SecgwActionPartlyChecked
		}
	}

	event.LatencyMs = int(time.Since(started).Milliseconds())
	event.UpstreamMs = int(time.Since(upstreamStart).Milliseconds())
	trace.Child("upstream.call", telemetry.SpanKindClient, upstreamStart, time.Now(),
		telemetry.String("upstream", upstream.Name),
		telemetry.String("http.status_code", strconv.Itoa(resp.StatusCode)))
	if bodyOverflows {
		// The remainder has been consumed by the upstream write; only now is
		// the true request size known.
		event.RequestBytes = bodyRemainder.total
	}
	event.FinishReason = extracted.FinishReason
	// Failed requests ran no inference, so they must never be costed: without
	// this guard the byte-count fallback meters the upstream ERROR body as if
	// it were model output. The event is still recorded (status, latency,
	// bytes, error_code) — it is just marked non-billable, so a non-billed
	// event stays distinguishable from one billed at zero.
	// A reply the caller stopped before it was read in full (buffered
	// relay) delivered nothing and is not costed either.
	if resp.StatusCode < 300 && event.HTTPStatus != StatusClientClosedRequest {
		if event.AccountingMode == "" {
			// The buffered path already ran applyUsage (it needs the cost
			// before flushing headers); running it twice would double the
			// unmetered-gap log line and counter.
			s.applyUsage(event, extracted, rates, outputEstimateBytes)
		}
		if event.Streaming {
			// A stream's headers were flushed long ago; throughput is only
			// knowable at the end, so it travels as HTTP trailers (the
			// TrailerPrefix form needs no advance declaration). The buffered
			// path computed and set its headers inside relayBuffered, before
			// WriteHeader, so the recorded and returned figures match.
			applyThroughput(event, extracted, time.Since(upstreamStart), time.Duration(event.TTFBMs)*time.Millisecond)
			for k, v := range throughputHeaders(event) {
				w.Header().Set(http.TrailerPrefix+k, v)
			}
		}
	} else {
		stopped := resp.StatusCode < 300 && event.AccountingMode == ""
		event.AccountingMode = usage.AccountingNone
		if stopped {
			s.billStoppedRequest(event, rates)
		}
	}

	s.attachSecgwViolations(event, secgwEff.Policy, secgwViolations)
	if family != nil {
		s.attachFamilyNotice(event, family.notice)
	}
	s.recordEvent(ctx, event, quotaSubject, model, trace)
	s.observeProxyMetrics(event, upstream.Name, started)
}

// effectiveUpstreamTimeouts resolves the timeout set in force right now: the
// environment defaults (JANUS_UPSTREAM_*_TIMEOUT_SECONDS) with any
// administrator override from the database layered on top. Overrides are
// read through the config cache, so the hot path costs one map lookup per
// request and a change made on another replica is picked up within the cache
// TTL. A storage failure falls back to the environment defaults — the proxy
// must keep serving during a database blip — and is logged so it is not silent.
func (s *Server) effectiveUpstreamTimeouts(ctx context.Context) config.UpstreamTimeouts {
	defaults := s.Config.UpstreamTimeoutDefaults()
	if s.Store == nil {
		return defaults
	}
	overrides, err := s.cachedUpstreamTimeoutOverrides(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "read upstream timeout overrides; using environment defaults", "error", err.Error())
		return defaults
	}
	return defaults.WithOverrides(overrides.ConnectSeconds, overrides.TTFBSeconds, overrides.TotalSeconds)
}

// upstreamHTTPClient returns the shared client used for every upstream call,
// built for the timeouts currently in effect. Connections are pooled across
// requests: the client is only rebuilt when the effective timeout set changes
// (an administrator saved new values, or the environment defaults were the
// only thing in force and an override just landed). The previous client's
// idle connections are released; requests already in flight on it finish
// undisturbed under the timeouts they started with.
//
// All three timeout knobs are wired into the transport:
//   - the dialer timeout bounds connection establishment,
//   - ResponseHeaderTimeout bounds time-to-first-byte after the request is sent,
//   - the client timeout bounds the whole exchange — except a streamed
//     proxy reply, which doUpstream bounds by silence instead.
//
// TLSClientConfig carries the JANUS_CA_BUNDLE trust store so internally-signed
// upstreams (corporate vLLM/Ollama behind a private CA) verify; it is nil —
// default verification — when no bundle is configured.
func (s *Server) upstreamHTTPClient(ctx context.Context) *http.Client {
	timeouts := s.effectiveUpstreamTimeouts(ctx)
	if current := s.upstreamClient.Load(); current != nil && current.timeouts == timeouts {
		return current.client
	}
	s.upstreamClientMu.Lock()
	defer s.upstreamClientMu.Unlock()
	current := s.upstreamClient.Load()
	if current != nil && current.timeouts == timeouts {
		return current.client // another request rebuilt it while we waited
	}
	next := &upstreamClientState{timeouts: timeouts, client: s.buildUpstreamClient(timeouts)}
	s.upstreamClient.Store(next)
	if current != nil {
		current.client.CloseIdleConnections()
		s.Logger.InfoContext(ctx, "upstream timeouts changed; rebuilt upstream HTTP client",
			"connect_seconds", int(timeouts.Connect.Seconds()),
			"ttfb_seconds", int(timeouts.TTFB.Seconds()),
			"total_seconds", int(timeouts.Total.Seconds()))
	}
	return next.client
}

// upstreamHTTPClientFor is upstreamHTTPClient for a request of the given
// modality. Media generation sends no byte until the media (or its first
// chunk) is ready: OpenAI's gpt-image models take 30–120 s, and a streamed
// gpt-4o-mini-tts was measured at 59–82 s to first byte on 5 of 6 direct
// calls. For image, video, speech and other audio the time-to-first-byte
// limit is the total timeout; the default 30 s TTFB cut every such request
// off with a 503 although the provider was working normally. Everything
// else keeps the configured TTFB, which is what catches a hung text
// upstream early.
func (s *Server) upstreamHTTPClientFor(ctx context.Context, modality string) *http.Client {
	switch modality {
	case adapter.ModalityImage, adapter.ModalityVideo, adapter.ModalityTTS, adapter.ModalityAudio:
	default:
		return s.upstreamHTTPClient(ctx)
	}
	timeouts := s.effectiveUpstreamTimeouts(ctx)
	if timeouts.Total > timeouts.TTFB || timeouts.Total == 0 {
		timeouts.TTFB = timeouts.Total
	}
	if current := s.upstreamMediaClient.Load(); current != nil && current.timeouts == timeouts {
		return current.client
	}
	s.upstreamClientMu.Lock()
	defer s.upstreamClientMu.Unlock()
	current := s.upstreamMediaClient.Load()
	if current != nil && current.timeouts == timeouts {
		return current.client
	}
	next := &upstreamClientState{timeouts: timeouts, client: s.buildUpstreamClient(timeouts)}
	s.upstreamMediaClient.Store(next)
	if current != nil {
		current.client.CloseIdleConnections()
	}
	return next.client
}

// buildUpstreamClient constructs a pooled client for one timeout set.
// TLS verification comes from the trust store (truststore.Transport): it
// follows certificate uploads and directory changes without a restart, and
// sends upstreams marked "allow untrusted certificate" (where the edition
// and profile permit it) through a non-verifying pool.
func (s *Server) buildUpstreamClient(timeouts config.UpstreamTimeouts) *http.Client {
	transport := &truststore.Transport{Fallback: s.Config.TLSClientConfig, Tune: func(t *http.Transport) {
		t.Proxy = http.ProxyFromEnvironment
		t.DialContext = (&net.Dialer{
			Timeout:   timeouts.Connect,
			KeepAlive: 30 * time.Second,
		}).DialContext
		t.TLSHandshakeTimeout = 10 * time.Second
		t.ResponseHeaderTimeout = timeouts.TTFB
		t.ExpectContinueTimeout = 1 * time.Second
		t.MaxIdleConns = 100
		t.MaxIdleConnsPerHost = 32
		t.IdleConnTimeout = 90 * time.Second
		t.ForceAttemptHTTP2 = true
	}}
	return &http.Client{Transport: transport, Timeout: timeouts.Total, CheckRedirect: safehttp.CheckRedirect(nil)}
}

// applyUsage fills token counts and cost from the upstream's report, or falls
// back to byte estimation when nothing was reported AND the modality is text.
//
// Precedence:
//
//  1. A provider-QUOTED cost (xAI cost_in_usd_ticks, OpenRouter/Requesty
//     usage.cost, Perplexity usage.cost.total_cost, DeepInfra
//     usage.estimated_cost, LiteLLM x-litellm-response-cost) is the exact
//     bill and wins outright, over the rate card AND over administrator
//     price lines (owner ruling); token counts, if any, are kept for the
//     record. AccountingUpstreamCost. Only a personal subscription (paid by
//     its owner) and local-only mode record $0 instead.
//  2. Provider-reported token counts priced by the rate card.
//     AccountingUpstream.
//     A stream cut before its final count keeps what was reported and adds
//     an estimate of the output streamed since (streamMeter). AccountingBytes.
//  3. Text-shaped modality with no usage: ~bytes/4, files sent inside the
//     request left out (usage.PromptTextBytes). AccountingBytes.
//  4. Anything else: zero tokens, zero cost. AccountingUnmetered.
//
// The byte fallback is a ~4-bytes-per-token approximation for ENGLISH TEXT. It
// is meaningless for a binary or media response: a 30 KB MP3 becomes 7,680
// phantom "output tokens" against a real 48 (a measured 159x overcharge), and
// the same image billed as a URL vs base64 differs by three orders of magnitude
// purely because the response encoding changed. Worse, those invented tokens
// feed the quota engine, so a user can be hard-killed at a fraction of their
// real budget on fabricated numbers.
//
// So the fallback is applied only to text-shaped modalities. Anything else
// records zero tokens and zero cost under AccountingUnmetered — distinct from
// AccountingNone (error responses) and from AccountingBytes (legitimate text
// estimates) so the admin view can list exactly which models lack real usage
// extraction. The gap is logged and counted (janus_unmetered_requests_total)
// because it is a configuration problem, not a billing outcome.
//
// outputBytes is the byte count the output estimate is based on; a negative
// value means event.ResponseBytes. Streams pass the generated text they
// carried, never their raw SSE bytes (see streamTextCounter).
func (s *Server) applyUsage(event *store.UsageEvent, extracted adapter.Usage, rates usage.Rates, outputBytes int64) {
	if event.AccountingMode == usage.AccountingNone {
		return // marked up front as a call that runs no inference
	}
	s.applyUsageMetered(event, extracted, rates, outputBytes)
	s.meterMusic(event, rates)
	s.priceRequest(event, rates)
	settleReportingCost(event, s.Config.LocalOnly)
	if event.SubscriptionID != "" {
		// A personal subscription is paid by its owner, not the
		// organization. Some providers (xAI) still report a list-price
		// cost; it is not the organization's spend and is not recorded.
		event.CostNano = 0
		event.EstimatedCostNano = nil
		if event.AccountingMode == usage.AccountingUpstreamCost {
			event.AccountingMode = usage.AccountingUpstream
			if !s.Config.LocalOnly {
				event.CostStatus = "known_free"
			}
		}
	}
}

func (s *Server) applyUsageMetered(event *store.UsageEvent, extracted adapter.Usage, rates usage.Rates, outputBytes int64) {
	event.BillingConditions = billingConditions(event.BillingConditions, extracted.BillingConditions)
	alreadyBilled := event.StatusCheck && extracted.CostReported && event.ClaimResultBill != nil && !event.ClaimResultBill()
	switch {
	case extracted.CostReported && !alreadyBilled:
		event.TokensIn, event.TokensOut, event.TokensCached = extracted.TokensIn, extracted.TokensOut, extracted.TokensCached
		event.TokensCacheWrite5m, event.TokensCacheWrite1h = extracted.TokensCacheWrite5m, extracted.TokensCacheWrite1h
		event.AccountingMode = usage.AccountingUpstreamCost
		event.CostNano = extracted.CostNano
		if s.Config.LocalOnly {
			event.CostNano = 0
			return
		}
		// The provider priced the call itself, so it is priced even when the
		// model has no rate card (an OpenRouter router, xAI video): it must
		// not count as "unpriced" in reports. A quoted $0 is a known price.
		event.CostStatus = "priced"
		if event.CostNano == 0 {
			event.CostStatus = "known_free"
		}
		// What was measured is a fact about the call whoever priced it.
		if m := event.Measured; m != nil && !event.BilledOnResult {
			event.BilledUnit, event.BilledQuantity = m.Unit(), m.Quantity
		}
		// Janus's own price for the same call, kept beside the quote for
		// the pricing accuracy report. It never changes what is billed.
		if estimate, ok := janusEstimate(event, extracted, rates); ok {
			event.EstimatedCostNano = &estimate
		}
		// The quote is the bill: the detail keeps only the facts (slices,
		// conditions, searches), no Janus rates.
		searches, _, _ := searchCost(extracted, rates, event.BillingConditions, event.SearchFeeNano)
		event.BillingDetail = billingDetail(event, extracted, tokenCounts(event, extracted), nil, searches, 0, "")
		return
	case event.StatusCheck:
		// Asked how a provider job is going, or fetched its result: no
		// inference ran on this request. The job is billed where it
		// started, or here when the provider reports its cost on the
		// finished job (xAI video: case above). Tokens are never read here.
		event.TokensIn, event.TokensOut, event.TokensCached = 0, 0, 0
		event.TokensCacheWrite5m, event.TokensCacheWrite1h = 0, 0
		event.AccountingMode = usage.AccountingNone
		event.CostNano = 0
		if alreadyBilled && !s.Config.LocalOnly {
			event.CostStatus = "known_free"
		}
		return
	case extracted.Reported:
		event.TokensIn, event.TokensOut, event.TokensCached = extracted.TokensIn, extracted.TokensOut, extracted.TokensCached
		event.TokensCacheWrite5m, event.TokensCacheWrite1h = extracted.TokensCacheWrite5m, extracted.TokensCacheWrite1h
		event.AccountingMode = usage.AccountingUpstream
		if extracted.OutputEstimated {
			event.AccountingMode = usage.AccountingBytes
		}
	case usage.ByteEstimatable(event.Modality):
		event.TokensIn = usage.EstimateTokensFromBytes(estimatedPromptBytes(event))
		if event.Modality == adapter.ModalitySTT {
			// The request is an audio upload: ~bytes/4 of it is tens of
			// thousands of phantom tokens (a 4-second WAV = 46,586).
			// Whisper's text/srt/vtt formats carry no usage block; only the
			// transcript is countable.
			event.TokensIn = 0
		}
		if outputBytes < 0 {
			outputBytes = event.ResponseBytes
		}
		event.TokensOut = usage.EstimateTokensFromBytes(outputBytes)
		if !usage.ByteEstimatableOutput(event.Modality) {
			// Embeddings return vectors and moderation a verdict, never
			// generated text: no provider bills output tokens for them, and
			// ~bytes/4 of a float array (190 KB from Gemini for two lines)
			// is tens of thousands of phantom tokens fed into quotas.
			event.TokensOut = 0
		}
		// Byte estimation cannot see cache writes; they stay zero so the
		// cost formula degrades to exactly the pre-cache-write arithmetic.
		event.TokensCacheWrite5m, event.TokensCacheWrite1h = 0, 0
		event.AccountingMode = usage.AccountingBytes
	case event.Measured != nil || pricedPerRequest(event, rates):
		// Billed by a measured unit (images, seconds, characters), priced
		// below, or by the request (priceRequest).
		event.TokensIn, event.TokensOut, event.TokensCached = 0, 0, 0
		event.TokensCacheWrite5m, event.TokensCacheWrite1h = 0, 0
		event.AccountingMode = usage.AccountingMeasured
	default:
		event.TokensIn, event.TokensOut, event.TokensCached = 0, 0, 0
		event.TokensCacheWrite5m, event.TokensCacheWrite1h = 0, 0
		event.AccountingMode = usage.AccountingUnmetered
		event.CostNano = 0
		s.Logger.Warn("usage not metered: media response carried no usage the adapter could read; fix the upstream's usage extraction (configuration gap)",
			"modality", event.Modality,
			"model", event.ModelName,
			"upstream_id", event.UpstreamID,
			"endpoint", event.EndpointPath,
			"streaming", event.Streaming,
			"response_bytes", event.ResponseBytes,
			"request_id", event.RequestID)
		if s.Metrics != nil && s.Metrics.UnmeteredRequests != nil {
			s.Metrics.UnmeteredRequests.WithLabelValues(event.UpstreamID, event.ModelName, event.Modality).Inc()
		}
		return
	}
	if m := event.Measured; m != nil {
		event.BilledUnit, event.BilledQuantity = m.Unit(), m.Quantity
	}
	if s.Config.LocalOnly {
		// Local-only mode (JANUS_LOCAL_ONLY): cost tracking is off, so the
		// event records zero cost while token counts stay fully metered.
		event.CostNano = 0
		return
	}
	counts, unit := billOnce(event, extracted, rates)
	// A provider that charges more for long prompts charges the whole
	// request at the higher rates once the whole prompt (TokensIn, cache
	// reads and writes included) passes the threshold; a model without such
	// lines keeps its rates. Audio, image and video parts the provider
	// reports bill at their own rates, and the request's service tier and
	// location pick the lines that name them (usage.TokenPrice).
	var charges []usage.TokenCharge
	event.CostNano, charges = usage.TokenPriceDetail(counts, rates)
	// Hosted web searches are part of what the request cost: at the
	// model's per-search line when it has one, else at the provider's
	// published per-search fee (searchCost).
	searches, searchNano, searchLine := searchCost(extracted, rates, event.BillingConditions, event.SearchFeeNano)
	event.CostNano += searchNano
	event.BillingDetail = billingDetail(event, extracted, counts, charges, searches, searchNano, searchLine)
	s.priceMeasured(event, unit, rates)
}

// claimResultBill makes the first read of a finished job's quoted cost the
// one that is billed. If that cannot be recorded the read is billed: a
// repeated charge can be seen and corrected, a missing one cannot.
func (s *Server) claimResultBill(ctx context.Context, record *store.UpstreamObject) bool {
	first, err := s.Store.ClaimObjectBill(context.WithoutCancel(ctx), record.UpstreamID, record.ObjectID)
	if err != nil {
		s.Logger.WarnContext(ctx, "note that a finished job was billed; a later read may bill it again", "error", err.Error(), "object_id", record.ObjectID)
		return true
	}
	return first
}

// janusEstimate is what Janus would have charged for a call whose cost the
// provider quoted: the same arithmetic as an unquoted call (token rates for
// the prompt's size, hosted tool fees, the measured unit's line) at the
// rates in force now. 0 means Janus has no price that applies: the model has
// no rate card or no line for what was measured. ok is false for a job
// result (an xAI video poll quoting the finished job): Janus measured the
// job where it started, so this request alone has nothing to price and no
// estimate is recorded rather than a misleading $0.
func janusEstimate(event *store.UsageEvent, extracted adapter.Usage, rates usage.Rates) (int64, bool) {
	if event.StatusCheck && event.Measured == nil && event.TokensIn == 0 && event.TokensOut == 0 {
		return 0, false
	}
	_, searchNano, _ := searchCost(extracted, rates, event.BillingConditions, event.SearchFeeNano)
	counts, m := billOnce(event, extracted, rates)
	nano := usage.TokenPrice(counts, rates) + searchNano
	if m != nil && !event.BilledOnResult {
		if unit, _, _, ok := priceUse(rates, m.WithConditions(event.BillingConditions)); ok {
			nano += unit
		}
	}
	if request, _, ok := requestPrice(event, rates); ok && !event.BilledOnResult {
		nano += request
	}
	return nano, true
}

// billOnce is what TokenPrice and priceMeasured bill for an event. Speech to
// text is sold by its tokens or by the time of the audio, and a model can
// carry both prices (gpt-4o-transcribe): the tokens the provider reports are
// the bill, and the time is for replies that report none. Seconds reported in
// place of tokens (Whisper) and tokens Janus only estimated are then not
// billed beside the time. unit is nil when the tokens pay for the audio.
func billOnce(event *store.UsageEvent, extracted adapter.Usage, rates usage.Rates) (counts usage.TokenCounts, unit *usage.UnitUse) {
	counts, unit = tokenCounts(event, extracted), event.Measured
	if unit != nil && unit.Base == usage.LineCharacters {
		return counts, speechUnit(event, counts, extracted, rates)
	}
	if unit == nil || unit.Base != usage.LineAudioMinute {
		return counts, unit
	}
	if _, _, _, ok := priceUse(rates, unit.WithConditions(event.BillingConditions)); !ok {
		return counts, unit
	}
	switch {
	case !extracted.Reported || extracted.DurationBilled:
		counts.In, counts.Out = 0, 0
	case usage.TokenPrice(counts, rates) > 0:
		return counts, nil
	}
	return counts, unit
}

// speechUnit is what speech is billed by beside reported tokens: its
// characters or, when the model has no price for those, the time of the sound.
// Like the time of a transcription, that is for replies without tokens.
func speechUnit(event *store.UsageEvent, counts usage.TokenCounts, extracted adapter.Usage, rates usage.Rates) *usage.UnitUse {
	unit := event.Measured
	if _, _, ok := rates.PriceUnit(unit.WithConditions(event.BillingConditions)); ok || extracted.Reported && usage.TokenPrice(counts, rates) > 0 {
		return unit
	}
	timed := usage.UnitUse{Base: usage.LineAudioMinute, Quantity: event.SoundSeconds / 60, Attrs: unit.Attrs, Source: usage.MeasureResponse}
	if event.SoundSeconds == 0 {
		// A format Janus cannot measure: as long as it takes to say the text.
		timed.Quantity, timed.Source = math.Ceil(unit.Quantity/soundCharsPerSecond)/60, usage.MeasureDefault
	}
	if _, _, _, ok := priceUse(rates, timed.WithConditions(event.BillingConditions)); ok {
		return &timed
	}
	return unit
}

// tokenCounts is what TokenPrice bills for an event: its token counts,
// the audio, image and video parts the provider reported for them, and the
// request's billing conditions. Parts are taken only when the counts are
// the provider's own (a byte estimate has none).
func tokenCounts(event *store.UsageEvent, extracted adapter.Usage) usage.TokenCounts {
	c := usage.TokenCounts{
		In: event.TokensIn, Out: event.TokensOut, Cached: event.TokensCached,
		CacheWrite5m: event.TokensCacheWrite5m, CacheWrite1h: event.TokensCacheWrite1h,
		Conditions: event.BillingConditions,
	}
	if (extracted.Reported || extracted.CostReported) && len(extracted.Modalities) > 0 && event.TokensIn == extracted.TokensIn {
		c.Modalities = make(map[string]usage.TokenSlice, len(extracted.Modalities))
		for k, p := range extracted.Modalities {
			c.Modalities[k] = usage.TokenSlice{In: p.In, Out: p.Out, Cached: p.Cached, CacheWrite5m: p.CacheWrite5m, CacheWrite1h: p.CacheWrite1h}
		}
	}
	return c
}

// billingConditions joins what Janus knows about how a request is billed
// (the upstream's or model's set conditions) with what the response says
// (which wins). Nil when neither says anything.
func billingConditions(known, reported map[string]string) map[string]string {
	if len(reported) == 0 {
		return known
	}
	out := make(map[string]string, len(known)+len(reported))
	for k, v := range known {
		out[k] = v
	}
	for k, v := range reported {
		out[k] = v
	}
	return out
}

// priceMeasured adds the cost of a measured unit (images, seconds of video,
// characters) at the model's price line for it. Tokens the provider also
// reported keep their own price: the line covers the unit, the rates the
// tokens. A unit the model has no line for is recorded as measured and
// unpriced when nothing else priced the request. m is billOnce's: nil when
// the tokens are the whole bill.
func (s *Server) priceMeasured(event *store.UsageEvent, m *usage.UnitUse, rates usage.Rates) {
	if m == nil {
		return
	}
	if event.BilledOnResult {
		// The provider reports this job's cost when its result is fetched;
		// billing the start too would charge it twice.
		if event.AccountingMode == usage.AccountingMeasured {
			event.AccountingMode = usage.AccountingOnResult
		}
		return
	}
	nano, key, use, ok := priceUse(rates, m.WithConditions(event.BillingConditions))
	if ok {
		event.CostNano += nano
		event.BilledUnit, event.BilledQuantity, event.BilledLine = use.Unit(), use.Quantity, key
		return
	}
	if event.AccountingMode == usage.AccountingMeasured {
		event.AccountingMode = usage.AccountingMeasuredUnpriced
		if s.Metrics != nil && s.Metrics.UnmeteredRequests != nil {
			s.Metrics.UnmeteredRequests.WithLabelValues(event.UpstreamID, event.ModelName, event.Modality).Inc()
		}
	}
}

// chooseGrantedCandidate returns the first of preferred+alternatives that the
// caller holds a grant for, or preferred when none is granted (the caller is
// then refused on the unchanged grant check that follows). Candidates arrive
// in preference order from store.ModelsByName, so among several granted copies
// the most recently discovered one serves.
func chooseGrantedCandidate(preferred *store.Model, alternatives []*store.Model, granted map[string]string) *store.Model {
	if _, ok := granted[preferred.ID]; ok || len(alternatives) == 0 {
		return preferred
	}
	for _, m := range alternatives {
		if _, ok := granted[m.ID]; ok {
			return m
		}
	}
	return preferred
}

// burstWindow is the time after a stream's first byte below which, when it is
// also under a tenth of the call, the reply counts as sent in one piece.
const burstWindow = 20 * time.Millisecond

// applyThroughput fills the event's tokens-per-second figures. Provider-measured
// throughput is forwarded as-is (ThroughputUpstream). Otherwise the gateway
// derives it from its own clock (ThroughputCalculated): for a stream, prompt
// processing is approximated by time-to-first-byte and generation by the
// remainder; for a buffered response only the total is known, so both phases
// share it. Calculated figures include network and proxy time and are
// therefore a lower bound on the provider's real speed — which is why the
// headers that carry them say "Calculated".
func applyThroughput(event *store.UsageEvent, extracted adapter.Usage, upstreamElapsed, ttfb time.Duration) {
	if extracted.ThroughputReported {
		event.TokensInPerSecond = extracted.TokensInPerSecond
		event.TokensOutPerSecond = extracted.TokensOutPerSecond
		event.ThroughputSource = usage.ThroughputUpstream
		return
	}
	if event.TokensIn == 0 && event.TokensOut == 0 {
		return
	}
	if upstreamElapsed <= 0 {
		return
	}
	inWindow, outWindow := upstreamElapsed, upstreamElapsed
	// Unstreamed reasoning (Gemini thinking) is generated before the first
	// visible byte: splitting at TTFB would credit it to prompt processing
	// and divide all output by the last few milliseconds. Both phases then
	// share the whole call, as for a buffered response. The same goes for a
	// reply that arrived in one burst (a tool call, sent whole once it was
	// written): the time after its first byte is network timing, and dividing
	// by it showed tens of thousands of tokens per second.
	after := upstreamElapsed - ttfb
	burst := after < burstWindow && after < upstreamElapsed/10
	if event.Streaming && ttfb > 0 && ttfb < upstreamElapsed && !extracted.HiddenReasoning && !burst {
		inWindow, outWindow = ttfb, upstreamElapsed-ttfb
	}
	// Input speed counts only what the provider processed: cache reads are
	// excluded (cache writes stay in) so a mostly-cached prompt does not
	// report a prefill rate the model never achieved.
	event.TokensInPerSecond = usage.TokensPerSecond(usage.ProcessedInputTokens(usage.TokenCounts{
		In: event.TokensIn, Cached: event.TokensCached,
		CacheWrite5m: event.TokensCacheWrite5m, CacheWrite1h: event.TokensCacheWrite1h,
	}), inWindow)
	event.TokensOutPerSecond = usage.TokensPerSecond(event.TokensOut, outWindow)
	event.ThroughputSource = usage.ThroughputCalculated
}

// Throughput response headers. Reported and calculated figures use DIFFERENT
// header names so a client can never mistake a gateway-clock estimate for a
// provider measurement; X-Janus-Throughput-Source names which pair is present.
const (
	headerThroughputSource       = "X-Janus-Throughput-Source"
	headerTokensInPerSecond      = "X-Janus-Tokens-In-Per-Second"
	headerTokensOutPerSecond     = "X-Janus-Tokens-Out-Per-Second"
	headerCalcTokensInPerSecond  = "X-Janus-Calculated-Tokens-In-Per-Second"
	headerCalcTokensOutPerSecond = "X-Janus-Calculated-Tokens-Out-Per-Second"
)

// throughputHeaders renders the event's throughput as response headers. Empty
// when no throughput was determined (unmetered response, zero tokens).
func throughputHeaders(event *store.UsageEvent) map[string]string {
	if event.ThroughputSource == "" {
		return nil
	}
	inKey, outKey := headerTokensInPerSecond, headerTokensOutPerSecond
	if event.ThroughputSource == usage.ThroughputCalculated {
		inKey, outKey = headerCalcTokensInPerSecond, headerCalcTokensOutPerSecond
	}
	return map[string]string{
		headerThroughputSource: event.ThroughputSource,
		inKey:                  strconv.FormatFloat(event.TokensInPerSecond, 'f', 2, 64),
		outKey:                 strconv.FormatFloat(event.TokensOutPerSecond, 'f', 2, 64),
	}
}

// refuseOversizedGuarded decides what happens to a non-streaming response
// larger than MaxResponseBytes when a reply-side check applies. Such a body
// cannot be judged whole, so it is never passed through unchecked:
//
//   - Child Safety covers the caller: the reply is withheld (the child gets
//     the stop notice). A reply that cannot be judged is never shown to a
//     covered child.
//   - A Business egress policy applies: its deterministic detectors scan the
//     retained prefix. A hit in block or redact mode withholds the response
//     (a body relayed unbuffered cannot be rewritten); observe-mode hits are
//     recorded and the response is relayed as before.
//
// It returns true when it answered the request. Unguarded traffic (large
// image payloads) is relayed byte-for-byte by the caller.
func (s *Server) refuseOversizedGuarded(w http.ResponseWriter, resp *http.Response, event *store.UsageEvent, payload []byte, egress *secgwEgress, family *familyEgress) bool {
	if resp.StatusCode >= 300 || (egress == nil && family == nil) {
		return false
	}
	refuse := func(apiErr *APIError, action string, sink []secgw.Violation) {
		event.ResponseBytes = int64(len(payload))
		event.SecgwAction = action
		event.SecgwViolations = secgw.Recorded(sink)
		// The body says why (a security refusal); the log agrees with it.
		event.ErrorCode = apiErr.Code
		apiErr.RequestID = event.RequestID
		event.HTTPStatus = apiErr.Status()
		s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(apiErr.Status())
		_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
	}
	if family != nil {
		s.Logger.Warn("child safety: oversized reply withheld, it cannot be judged", "bytes_read", len(payload), "request_id", event.RequestID)
		refuse(errFamily(familyReplyStopNotice), store.SecgwActionBlocked, *family.sink)
		return true
	}
	*egress.unread = true // what is over the limit is not looked at
	vs := egress.eng.ScanEgressText(egress.eff, string(payload), 0)
	stop := store.SecgwCheckKind("")
	for i := range vs {
		vs[i].Action = store.SecgwActionObserved
		if vs[i].Mode != store.SecgwModeObserve {
			vs[i].Action = store.SecgwActionBlocked
			if stop == "" {
				stop = vs[i].Kind
			}
		}
	}
	*egress.sink = append(*egress.sink, vs...)
	if stop == "" {
		if len(vs) > 0 && event.SecgwAction == "" {
			event.SecgwAction = store.SecgwActionObserved
		}
		event.SecgwViolations = secgw.Recorded(*egress.sink)
		return false
	}
	apiErr := ErrSecurityBlocked(stop, false)
	apiErr.Message = "The model's response was withheld: it is too large to be checked in full, and the part that was checked matched your organization's security policy."
	refuse(apiErr, store.SecgwActionBlocked, *egress.sink)
	return true
}

// relayBuffered forwards a non-streaming response and extracts token counts.
//
// Bodies are buffered up to MaxResponseBytes+1: the extra byte detects
// responses that overflow the cap (large base64 image-generation payloads)
// without consuming the remainder. An oversized body is relayed unbuffered —
// the buffered prefix is replayed and the rest streams straight from the
// upstream — so the client receives it byte-for-byte. Usage extraction is
// skipped for those (the prefix is unparseable JSON); metering falls back to
// byte counting. What must never happen is the pre-fix behavior: a truncated
// body delivered under the upstream's success status with no error signal.
func (s *Server) relayBuffered(w http.ResponseWriter, resp *http.Response, providerAdapter adapter.Adapter, adapterReq *adapter.Request, event *store.UsageEvent, rates usage.Rates, upstreamStart time.Time, egress *secgwEgress, family *familyEgress, inline *mediaInline, media *mediaSafety) adapter.Usage {
	payload, err := io.ReadAll(io.LimitReader(resp.Body, s.Config.MaxResponseBytes+1))
	if err != nil {
		if callerStopped(adapterReq.Context) {
			// The caller stopped while the reply was being read: recorded
			// as stopped, not as the upstream's status.
			event.HTTPStatus = StatusClientClosedRequest
			event.ErrorCode = CodeRequestStopped
			w.WriteHeader(http.StatusBadGateway)
			return adapter.Usage{}
		}
		// The connection broke, or the time limit passed, partway through
		// the reply. The caller gets none of it, so none of it is billed.
		s.Logger.Warn("upstream reply broke off", "error", err.Error(), "bytes_read", len(payload), "model", event.ModelName, "request_id", event.RequestID)
		event.ResponseBytes = int64(len(payload))
		s.refuseCutReply(w, event)
		return adapter.Usage{}
	}
	if int64(len(payload)) > s.Config.MaxResponseBytes {
		if s.refuseOversizedGuarded(w, resp, event, payload, egress, family) {
			return adapter.Usage{}
		}
		if resp.StatusCode < 300 && s.refuseOversizedVideo(w, media, event, resp.Header, payload) {
			return adapter.Usage{}
		}
		if resp.StatusCode < 300 && s.refuseOversizedMedia(w, media, event) {
			return adapter.Usage{}
		}
		if t, ok := providerAdapter.(adapter.ResponseTyper); ok && resp.StatusCode < 300 && t.ResponseContentType(adapterReq) != "" {
			// The provider's own JSON is not the audio the caller asked
			// for, and too much of it to translate.
			apiErr := newError(http.StatusBadGateway, CodeResponseTooLarge, "server_error",
				"The audio is larger than this gateway accepts in one response. Send shorter text.")
			apiErr.RequestID = event.RequestID
			event.ErrorCode, event.HTTPStatus = apiErr.Code, apiErr.Status()
			event.ResponseBytes = int64(len(payload))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(apiErr.Status())
			_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
			return adapter.Usage{}
		}
		w.WriteHeader(resp.StatusCode)
		total, err := io.Copy(w, io.MultiReader(bytes.NewReader(payload), resp.Body))
		if err != nil {
			s.Logger.Warn("relay oversized proxied response", "error", err.Error(), "request_id", event.RequestID)
		}
		event.ResponseBytes = total
		return adapter.Usage{}
	}
	event.ResponseBytes = int64(len(payload))
	extracted, _ := providerAdapter.ExtractUsage(payload)
	if resp.StatusCode < 300 {
		// A cost quoted in a response header (a LiteLLM proxy's
		// x-litellm-response-cost) when the body quoted none.
		extracted.ApplyHeaderQuote(resp.Header)
	}

	// Metering has read the provider's native body; now translate it into
	// the OpenAI shape the caller speaks (a no-op for OpenAI-wire providers).
	// A body that cannot be translated is never relayed as-is — the client
	// could not read it — so the failure is reported as a gateway error
	// instead (translate-or-fail-loudly).
	translated, err := providerAdapter.TransformResponse(adapterReq, payload)
	if err != nil {
		s.Logger.Warn("translate proxied response", "error", err.Error(), "adapter", providerAdapter.Type(), "request_id", event.RequestID)
		if errors.Is(err, errReplyCut) {
			s.refuseCutReply(w, event)
			return adapter.Usage{}
		}
		apiErr := replyError(err)
		if apiErr != nil {
			// The provider said yes and sent nothing: the log shows the
			// failure the caller got, not the provider's 200.
			event.HTTPStatus = apiErr.Status()
		} else {
			apiErr = newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
				"The upstream response could not be translated to the OpenAI format: "+err.Error())
		}
		apiErr.RequestID = event.RequestID
		event.ErrorCode = apiErr.Code
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(apiErr.Status())
		_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
		return extracted
	}
	payload = translated
	translatedType := ""
	if t, ok := providerAdapter.(adapter.ResponseTyper); ok && resp.StatusCode < 300 {
		if translatedType = t.ResponseContentType(adapterReq); translatedType != "" {
			w.Header().Set("Content-Type", translatedType)
		}
	}
	if inline != nil && resp.StatusCode < 300 {
		// Images linked on the upstream's own host are fetched and
		// returned inline: the caller never gets an internal address.
		out, n, err := inline.inline(adapterReq.Context, payload)
		if err != nil {
			s.Logger.Warn("fetch an upstream's own image link", "error", err.Error(), "request_id", event.RequestID)
			apiErr := newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
				"The upstream returned its image as a link only the gateway can reach, and fetching it failed: "+err.Error())
			apiErr.RequestID = event.RequestID
			event.ErrorCode = CodeUpstreamDown
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
			return extracted
		}
		if n > 0 {
			payload = out
		}
	}
	event.Measured = refineFromResponse(event.Measured, adapterReq.Method, event.EndpointPath, payload)
	if resp.StatusCode < 300 && mediaKindOf(adapterReq.Method, event.EndpointPath, event.ModelName, event.RequestedModelName) == store.MediaKindSound {
		// The sound's own length, for the sound-minutes quota, and for
		// music the tracks the reply carries (metered per track).
		var tracks int
		event.SoundSeconds, tracks = replySound(event.EndpointPath, payload)
		if translatedType == "audio/pcm" {
			// No header to read, but the adapter's PCM is always the same.
			event.SoundSeconds = float64(len(payload)) / adapter.SpeechPCMBytesPerSecond
		}
		if strings.HasSuffix(strings.TrimRight(event.EndpointPath, "/"), "/chat/completions") {
			event.MusicReply, event.MusicTracks = true, tracks
		}
	}

	// Security Gateway, egress. The body is OpenAI-shaped now, so one scan
	// covers every provider. A block replaces the body with the refusal
	// shape; a redaction rewrites the spans in place and says so in a
	// header. Tokens the upstream generated are metered regardless: the
	// spend happened, and hiding it would misstate what the filter costs.
	if egress != nil && resp.StatusCode < 300 {
		res := secgw.EgressResult{Body: payload, Unread: true}
		if !isMediaStream(resp.Header) || utf8.Valid(payload) { // sound, a picture
			res = egress.eng.Egress(egress.eff, payload)
		}
		*egress.sink = append(*egress.sink, res.Violations...)
		*egress.unread = res.Unread
		// Content safety on egress is observe-only (v1 ruling): judged and
		// recorded, never withheld. Streaming responses are not judged at
		// all — this is the buffered path only.
		if cs := egress.eng.EgressContentSafety(adapterReq.Context, egress.eff, egress.reqBody, payload); len(cs) > 0 {
			*egress.sink = append(*egress.sink, cs...)
			if res.Action == "" {
				res.Action = store.SecgwActionObserved
			}
		}
		switch res.Action {
		case store.SecgwActionBlocked:
			s.applyUsage(event, extracted, rates, -1)
			event.SecgwAction = store.SecgwActionBlocked
			event.SecgwViolations = secgw.Recorded(*egress.sink)
			event.ErrorCode = CodeSecurityBlocked
			apiErr := ErrSecurityBlocked(res.BlockKind, false)
			apiErr.Message = "The model's response was withheld: it matched your organization's security policy."
			apiErr.RequestID = event.RequestID
			event.HTTPStatus = apiErr.Status()
			s.Metrics.PolicyRejections.WithLabelValues(CodeSecurityBlocked).Inc()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(apiErr.Status())
			_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
			return extracted
		case store.SecgwActionRedacted:
			payload = res.Body
			event.SecgwAction = store.SecgwActionRedacted
			chatSearchTurnFrom(adapterReq.Context).replyRedacted()
			secgwActionHeader(w, res.Action, res.Redactions)
		case store.SecgwActionObserved:
			if event.SecgwAction == "" {
				event.SecgwAction = store.SecgwActionObserved
			}
		}
	}

	// Family safety, reply side: the whole reply is judged before a byte
	// of it is returned. Unlike Business content safety this blocks.
	if family != nil && resp.StatusCode < 300 {
		stopped := family.judge(adapterReq.Context, s, event, "", secgw.FamilyReplyText(payload))
		if stopped && family.withheld {
			// The whole reply gave the answer away: the child gets the
			// tutor's note instead (a normal 200 reply).
			s.applyUsage(event, extracted, rates, -1)
			event.SecgwAction = store.SecgwActionWithheld
			event.SecgwViolations = secgw.Recorded(*family.sink)
			WriteJSON(w, http.StatusOK, map[string]any{"id": "chatcmpl-" + event.RequestID, "object": "chat.completion", "created": time.Now().Unix(),
				"model": event.ModelName, "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": familyWithheldNote}, "finish_reason": "stop"}},
				"usage": map[string]any{"prompt_tokens": extracted.TokensIn, "completion_tokens": extracted.TokensOut, "total_tokens": extracted.TokensIn + extracted.TokensOut}})
			return extracted
		}
		if stopped {
			s.applyUsage(event, extracted, rates, -1)
			event.SecgwAction = store.SecgwActionBlocked
			event.SecgwViolations = secgw.Recorded(*family.sink)
			event.ErrorCode = CodeSecurityBlocked
			msg := familyReplyStopNotice
			if family.notice != nil && family.notice.failed {
				msg = familyUnavailableNotice
			}
			apiErr := errFamily(msg)
			apiErr.RequestID = event.RequestID
			event.HTTPStatus = apiErr.Status()
			s.Metrics.PolicyRejections.WithLabelValues(CodeSecurityBlocked).Inc()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(apiErr.Status())
			_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
			return extracted
		}
	}

	// Image safety: every picture in the reply is judged before a byte of
	// it is returned (media_safety.go).
	if media != nil && resp.StatusCode < 300 {
		if s.mediaOutputBlocked(w, adapterReq.Context, media, event, payload, func() { s.applyUsage(event, extracted, rates, -1) }) {
			return extracted
		}
		// Video safety: a video body (or the provider's link to one) is
		// judged the same way (video_safety.go).
		if s.videoOutputBlocked(w, adapterReq.Context, media, event, resp.Header, payload, func() { s.applyUsage(event, extracted, rates, -1) }) {
			return extracted
		}
	}
	// Generated images the caller asked to get as links are kept and
	// answered with Janus links (media_files.go).
	payload = s.keepGeneratedImages(adapterReq, event, resp.StatusCode, payload)

	// Cost is only knowable after the body is parsed, so this header is
	// meaningful on buffered responses only (streams carry no trailer here).
	// It must carry the same value the metering pipeline records, so the
	// usage/cost computation runs here, before the header is flushed.
	if resp.StatusCode < 300 {
		s.applyUsage(event, extracted, rates, -1)
		w.Header().Set("X-Janus-Cost-USD", strconv.FormatFloat(usage.USD(event.CostNano), 'f', -1, 64))
		w.Header().Set("X-Janus-Token-Accounting", event.AccountingMode)
		// Throughput for a buffered response: the whole upstream exchange is
		// the only window the gateway can measure, so a calculated figure
		// here covers prompt + generation together.
		applyThroughput(event, extracted, time.Since(upstreamStart), 0)
		for k, v := range throughputHeaders(event) {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(payload); err != nil {
		s.Logger.Warn("write proxied response", "error", err.Error())
	}
	return extracted
}

// errReplyCut marks a buffered reply folded from a stream that ended before
// it was finished.
var errReplyCut = errors.New("the stream ended before the reply was finished")

// refuseCutReply answers a request whose buffered reply broke off: a 502 the
// caller can read, logged as one and not billed (nothing was delivered).
func (s *Server) refuseCutReply(w http.ResponseWriter, event *store.UsageEvent) {
	apiErr := newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
		"The provider's reply broke off before it was complete. Try again.")
	apiErr.RequestID = event.RequestID
	event.HTTPStatus, event.ErrorCode, event.AccountingMode = apiErr.Status(), apiErr.Code, usage.AccountingNone
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(apiErr.Status())
	_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
}

// hardKillRecheckInterval bounds how often a hard-kill stream re-evaluates its
// quotas. Without a floor, every relayed SSE line triggers a quota check —
// several DB queries each — once the collector has usage (Anthropic reports
// input tokens on the first frame), which is unbounded DB load on long
// streams. A breach is still enforced within one interval.
const hardKillRecheckInterval = 250 * time.Millisecond

// relayStream forwards Server-Sent Events line by line without buffering, so the
// client sees tokens as they are produced. userID and teamIDs are resolved once
// by the caller so mid-stream quota checks never re-query the principal.
//
// Each upstream line is fed to the adapter's usage collector in its native
// form (metering reads what the provider actually sent), then passed through
// the adapter's stream transformer, which rewrites provider-native events
// into OpenAI chat.completion.chunk frames — a pass-through for providers
// that already speak the OpenAI wire format. ResponseBytes counts upstream
// bytes, the quantity the byte-estimate metering fallback is calibrated on.
//
// The second result is the byte count the no-usage token estimate should use
// (the generated text, not the SSE framing around it).
//
// A stream the UPSTREAM ends early is recorded as a failure: the read fails
// (connection reset, truncated chunked body) or the body ends with no
// terminal signal at all (no [DONE], no finish_reason, no closing usage; a
// count sent along with or before the text closes nothing), or the provider
// sends an error event, or the transformer knows it was cut short
// (adapter.StreamOutcome). The client
// already has a 200, so the event keeps that status but carries
// upstream.stream_interrupted, and the client gets the same in-band error
// frame as every other cut instead of a stream that just stops.
func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, resp *http.Response, providerAdapter adapter.Adapter, transformer adapter.StreamTransformer, event *store.UsageEvent, hardKill bool, subject quota.Subject, rates usage.Rates, hold *stream.Holdback, violations *[]secgw.Violation, family *familyEgress, media *mediaWatch) (adapter.Usage, int64) {
	s.Metrics.StreamsActive.Inc()
	defer s.Metrics.StreamsActive.Dec()

	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	w = &sseStream{ResponseWriter: w, anthropic: event.EndpointPath == anthropicMessagesPath}
	collector := providerAdapter.NewStreamCollector()
	if transformer == nil {
		transformer = adapter.PassthroughStream{}
	}
	// A shutdown whose grace period ran out ends the stream here (see
	// CutStreams) instead of the process exiting under it: closing the
	// upstream body unblocks the read below, the client gets an in-band
	// error, and the tokens already relayed are metered like any other cut.
	var cutByShutdown atomic.Bool
	relayDone := make(chan struct{})
	defer close(relayDone)
	go func() {
		select {
		case <-s.streamCutSignal():
			cutByShutdown.Store(true)
			_ = resp.Body.Close()
		case <-relayDone:
		}
	}()

	// write hands a transformed frame to the client, through the Security
	// Gateway hold-back when one applies. The hold-back keeps a reassembled
	// plaintext buffer per channel and releases frames only once their
	// text is older than the hold window and scanned clean; on a blocking
	// match it drops everything held (never written) and reports a cut.
	// Returns false when the stream must stop.
	// The Family safety gate sits after the Business hold-back: a frame
	// leaves only once both have cleared it. The gate holds whole judged
	// paragraphs, so it only ever releases text a classifier has passed.
	var gate *stream.ParagraphGate
	if family != nil {
		gate = family.gate(r.Context(), s, event)
	}
	familyCut := func() {
		s.Logger.InfoContext(r.Context(), "stream cut by family safety", "request_id", event.RequestID)
		msg := familyReplyStopNotice
		if family.notice != nil && family.notice.failed {
			msg = familyUnavailableNotice
		}
		s.writeFamilyStreamCut(w, flusher, event, msg, family.withheld)
	}
	// emit writes frames the Business hold-back released, through the
	// family gate when one applies. Returns false when the stream must stop.
	emit := func(frames [][]byte, final bool) bool {
		if gate != nil {
			var out [][]byte
			for _, f := range frames {
				if streamedPicture(f) {
					// The image check reads whole replies only, so a child
					// gets no picture from a stream.
					s.Logger.InfoContext(r.Context(), "stream cut by family safety: a picture in a streamed reply cannot be checked", "request_id", event.RequestID)
					s.writeFamilyStreamCut(w, flusher, event, childImageStreamed, false)
					return false
				}
				gr := gate.Feed(f)
				if gr.Cut {
					familyCut()
					return false
				}
				out = append(out, gr.Release...)
			}
			if final {
				gr := gate.Flush()
				if gr.Cut {
					familyCut()
					return false
				}
				out = append(out, gr.Release...)
			}
			frames = out
		}
		for _, f := range frames {
			if _, err := w.Write(f); err != nil {
				return false
			}
		}
		if len(frames) > 0 && flusher != nil {
			flusher.Flush()
		}
		return true
	}
	// deliver acts on what the hold-back decided. Returns false when the
	// stream must stop.
	deliver := func(res stream.Result, final bool) bool {
		if violations != nil {
			secgwCollectStreamViolations(res, violations)
		}
		if res.Cut {
			event.SecgwAction = store.SecgwActionStreamCut
			event.ErrorCode = CodeSecurityBlocked
			s.Logger.InfoContext(r.Context(), "stream cut by security policy", "request_id", event.RequestID)
			s.Metrics.PolicyRejections.WithLabelValues(CodeSecurityBlocked).Inc()
			var kind store.SecgwCheckKind
			if violations != nil {
				kind = streamCutKind(*violations)
			}
			s.writeStreamSecurityError(w, flusher, kind, event.RequestID)
			return false
		}
		if res.Redactions > 0 {
			chatSearchTurnFrom(r.Context()).replyRedacted()
		}
		if res.Redactions > 0 && (event.SecgwAction == "" || event.SecgwAction == store.SecgwActionObserved) {
			event.SecgwAction = store.SecgwActionRedacted
		}
		return emit(res.Release, final)
	}
	write := func(out []byte) bool {
		media.look(out)
		if hold == nil {
			return emit([][]byte{out}, false)
		}
		return deliver(hold.Feed(out), false)
	}
	// finish releases what is still held: the hold-back decides its last
	// words, the family gate judges its last chunk. Returns false when the
	// stream was stopped there instead.
	finish := func() bool {
		var res stream.Result
		if hold != nil {
			res = hold.Finish()
			hold = nil
		}
		ok := deliver(res, true)
		gate = nil
		return ok
	}
	// finishHeld is finish for a stream Janus itself is about to end with an
	// error: the held text comes before the error, where clients still read.
	// With a family gate nothing unjudged is ever released.
	finishHeld := func() bool {
		if gate != nil {
			hold, gate = nil, nil
			return true
		}
		return finish()
	}

	// The response cap must hold even when the upstream never emits a
	// newline: ReadBytes accumulates until it sees one, so without this
	// LimitReader a misbehaving upstream sending one endless "line" would
	// grow gateway memory without bound (the total check below only runs
	// between complete lines). With it, a single line can occupy at most
	// MaxResponseBytes+1 bytes before the loop observes the overrun and cuts
	// the stream.
	reader := bufio.NewReaderSize(io.LimitReader(resp.Body, s.Config.MaxResponseBytes+1), 32<<10)
	var total int64
	var nextQuotaCheck time.Time
	meter := &streamMeter{collector: collector}
	// stopped is set when the gateway itself ended the relay (cut, cap,
	// client gone); only a stream nobody here stopped can be an upstream
	// truncation.
	stopped := false
	sawDone := false
	var readErr error
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			total += int64(len(line))
			if err != nil && cutLine(resp.Header, line, err) {
				line = nil // half an event is never valid; the error below says why it stops
			}
			collector.Feed(line)
			if bytes.Equal(bytes.TrimSpace(line), []byte("data: [DONE]")) {
				sawDone = true
			}
			out, transformErr := transformer.TransformStreamLine(line)
			meter.feed(out)
			if transformErr != nil {
				// The provider's stream can no longer be translated; relaying
				// its raw frames would hand the client something unreadable.
				// Cut the stream with an in-band error, exactly like the
				// hard-kill and cap paths, so the failure is attributable.
				s.Logger.WarnContext(r.Context(), "translate proxied stream", "error", transformErr.Error(), "adapter", providerAdapter.Type(), "request_id", event.RequestID)
				event.ErrorCode = CodeUpstreamDown
				if apiErr := replyError(transformErr); apiErr != nil {
					event.ErrorCode = apiErr.Code
				}
				if finishHeld() {
					s.writeStreamTranslateError(w, flusher, transformErr, event.RequestID)
				}
				stopped = true
				break
			}
			if len(out) > 0 {
				if !write(out) {
					stopped = true
					break // client disconnected or policy cut; stop relaying but still meter
				}
			}
			if hardKill && !time.Now().Before(nextQuotaCheck) {
				nextQuotaCheck = time.Now().Add(hardKillRecheckInterval)
				if breached := s.streamExceededLimit(r.Context(), event, meter, meter.text.estimateBase(total), subject, rates); breached != nil {
					// A hard-kill quota cuts the stream the moment the limit
					// falls. The cut must be attributable: the recorded event
					// carries quota_violated + error_code (the troubleshooting
					// docs tell users to check them), and the client receives
					// a final OpenAI-style SSE error frame so a deliberate
					// kill is distinguishable from a network failure.
					event.QuotaViolated = true
					event.ErrorCode = CodeQuotaExceeded
					s.Logger.InfoContext(r.Context(), "stream cut by hard-kill quota", "request_id", event.RequestID)
					if finishHeld() {
						s.writeStreamQuotaError(w, flusher, breached, event.RequestID)
					}
					stopped = true
					break
				}
			}
			if total > s.Config.MaxResponseBytes {
				// The cut must be signaled in-band, exactly like the
				// hard-kill path above: without a final error frame the
				// client cannot distinguish this deliberate cut from a
				// network failure.
				s.Logger.WarnContext(r.Context(), "stream exceeded response cap", "request_id", event.RequestID)
				event.ErrorCode = CodeResponseTooLarge
				if finishHeld() {
					s.writeStreamCapError(w, flusher, event.RequestID)
				}
				stopped = true
				break
			}
		}
		if err != nil && cutByShutdown.Load() {
			s.Logger.WarnContext(r.Context(), "stream cut: shutdown grace period ended",
				"request_id", event.RequestID, "model", event.ModelName, "relayed_bytes", total)
			event.ErrorCode = CodeServerError
			if finishHeld() {
				s.writeStreamShutdownError(w, flusher, event.RequestID)
			}
			stopped = true
			break
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			if err == io.EOF && !stopped {
				// A translation whose provider sends no [DONE] closes the
				// stream itself (Gemini native).
				if fin, ok := transformer.(adapter.StreamFinisher); ok {
					if out := fin.FinishStream(); len(out) > 0 {
						meter.feed(out)
						sawDone = true
						stopped = !write(out)
					}
				}
			}
			break
		}
	}
	got := meter.Usage()
	outcome, _ := transformer.(adapter.StreamOutcome)
	if outcome != nil {
		event.SoundSeconds = outcome.SoundSeconds()
	}
	if !stopped && resp.StatusCode < 300 && r.Context().Err() == nil {
		if sawDone || meter.text.closed {
			// The whole answer arrived; how the connection was closed
			// after it does not matter.
			readErr = nil
		}
		finished := sawDone || got.FinishReason != "" || meter.ended(got)
		if meter.text.failed || (readErr == nil && outcome != nil && outcome.Interrupted()) {
			// The client has already been told, by the provider's own error
			// event or by the transformer. A policy cut on that last frame
			// keeps its own code.
			cause := "the upstream closed the stream before it finished"
			if meter.text.failed {
				cause = "the upstream sent an error event"
			}
			s.Logger.WarnContext(r.Context(), "upstream stream interrupted",
				"request_id", event.RequestID, "upstream_id", event.UpstreamID, "model", event.ModelName,
				"relayed_bytes", total, "cause", cause)
			if event.ErrorCode == "" {
				event.ErrorCode = CodeUpstreamInterrupted
			}
		} else if readErr != nil || !finished {
			cause := "the upstream closed the stream before it finished"
			if readErr != nil {
				cause = "the upstream connection failed mid-stream: " + readErr.Error()
			}
			s.Logger.WarnContext(r.Context(), "upstream stream interrupted",
				"request_id", event.RequestID, "upstream_id", event.UpstreamID, "model", event.ModelName,
				"relayed_bytes", total, "cause", cause)
			event.ErrorCode = CodeUpstreamInterrupted
			// Release what the hold window still holds before the error so
			// the client sees everything the model actually produced (that
			// Family safety, when it applies, has judged).
			if finish() {
				s.writeStreamInterruptedError(w, flusher, cause, event.RequestID)
			}
			stopped = true
		}
	}
	if !stopped {
		// End of stream: release whatever the hold window still holds,
		// and judge what the family gate still holds.
		_ = finish()
	} else if hold != nil && violations != nil {
		// The client is gone: nothing more is sent, but what the last words
		// matched is recorded.
		secgwCollectStreamViolations(hold.Finish(), violations)
	}
	event.ResponseBytes = total
	return got, meter.text.estimateBase(total)
}

// rateLimitExceeded consults the configured requests-per-minute rules for this
// user and path. It is a no-op while the per_user_rate_limits_enabled feature
// flag is off, and fails open on storage errors: a broken flag table must not
// take the proxy down.
func (s *Server) rateLimitExceeded(ctx context.Context, userID, path string) (bool, time.Time) {
	flags, err := s.cachedFeatureFlags(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "read feature flags for rate limiting", "error", err.Error())
		return false, time.Time{}
	}
	if !flags["per_user_rate_limits_enabled"] {
		return false, time.Time{}
	}
	rules, err := s.cachedRateLimitRules(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "list rate limit rules", "error", err.Error())
		return false, time.Time{}
	}
	// Every rule that applies is asked first; the request counts against them
	// only when all of them allow it.
	var rates []quota.Rate
	for _, rule := range rules {
		if quota.MatchRateLimitRule(rule, userID, path) {
			rates = append(rates, quota.Rate{Key: rule.ID + "|" + userID, RPM: rule.RequestsPerMinute})
		}
	}
	allowed, resetAt := s.RateLimits.AllowAll(rates, time.Now())
	return !allowed, resetAt
}

// streamExceededLimit re-evaluates quotas mid-stream for hard-kill rules only.
// The principal context is resolved once by relayStream's caller. The stream's
// own in-flight consumption is recorded only after it finishes, so the check
// must add the collector's running counts (and their estimated cost) on top of
// recorded consumption — otherwise a single large stream that started
// under-quota would never be cut by what it is itself consuming.
// It returns the breached quota status (nil when the stream may continue) so
// the caller can tell the client which limit was hit and when it resets.
//
// Not every upstream reports usage mid-stream: the OpenAI wire format
// (openai_compatible/vlm/llama_cpp with stream_options.include_usage) carries
// the usage block only on the FINAL frame, so waiting for reported usage would
// mean a hard-kill quota could never sever such a stream in flight.
// When usage is not yet reported, the stream's in-flight consumption is
// estimated from the bytes relayed so far — the same byte-count fallback the
// post-flight accounting applies (usage.EstimateTokensFromBytes) — and under
// the same rule: ONLY for text-shaped modalities. A streamed TTS or image
// response is not estimated from its bytes mid-flight any more than it is
// afterwards; its in-flight delta is zero until the upstream reports usage
// (speech.audio.done carries exact counts), so the re-check still cuts the
// stream for consumption recorded by OTHER requests but never on invented
// tokens.
//
// running is the stream's streamMeter: an early count (Anthropic's first
// event) has the text streamed since added to it.
func (s *Server) streamExceededLimit(ctx context.Context, event *store.UsageEvent, running interface{ Usage() adapter.Usage }, relayedBytes int64, subject quota.Subject, rates usage.Rates) *quota.Status {
	u := running.Usage()
	if !u.Reported && !u.CostReported {
		u.TokensIn, u.TokensOut, u.TokensCached = 0, 0, 0
		if usage.ByteEstimatable(event.Modality) {
			u.TokensIn = usage.EstimateTokensFromBytes(estimatedPromptBytes(event))
			u.TokensOut = usage.EstimateTokensFromBytes(relayedBytes)
		}
	}
	// Local-only mode disables cost tracking, so the in-flight delta carries
	// zero cost — USD quotas are inert and never sever a stream.
	var pendingCost int64
	if !s.Config.LocalOnly && event.SubscriptionID == "" {
		if u.CostReported {
			pendingCost = u.CostNano
		} else {
			// Priced like the final bill (long-prompt prices, tiers).
			pendingCost = usage.TokenPrice(usage.TokenCounts{
				In: u.TokensIn, Out: u.TokensOut, Cached: u.TokensCached,
				CacheWrite5m: u.TokensCacheWrite5m, CacheWrite1h: u.TokensCacheWrite1h,
				Conditions: billingConditions(event.BillingConditions, u.BillingConditions),
			}, rates)
			perRequest, _, _ := requestPrice(event, rates)
			pendingCost += perRequest
		}
	}
	pending := quota.Delta{
		TokensIn:  u.TokensIn,
		TokensOut: u.TokensOut,
		CostNano:  pendingCost,
		// Requests is deliberately zero: this request was already admitted by
		// the pre-flight check, and a stream consumes no further requests.
	}
	decision, err := s.Quota.CheckWithPending(ctx, subject, event.ModelID, pending, event.ManagedModelID, event.ServedManagedModelID)
	if err != nil {
		// Deliberate fail-open, documented posture: this stream was admitted
		// by the fail-closed pre-flight check, so a storage error here means
		// choosing between severing every in-flight stream during a database
		// blip or letting already-admitted streams run to completion
		// unmetered by hard-kill rules. We choose the latter — but never
		// silently: the operator sees a warn log per failed check and the
		// janus_stream_quota_check_errors_total counter (alertable) moving.
		s.Metrics.StreamQuotaCheckErrors.Inc()
		s.Logger.WarnContext(ctx, "mid-stream hard-kill quota check failed; stream continues (fail-open)",
			"error", err.Error(), "request_id", event.RequestID)
		return nil
	}
	if decision.Allowed {
		return nil
	}
	return decision.Breached
}

// writeStreamQuotaError emits a final OpenAI-style SSE error frame before a
// hard-kill cut, so the client sees an explicit policy.quota_exceeded error
// (with reset_at) instead of an unexplained truncation. The HTTP status is
// already committed at this point, so the error can only travel in-band.
func (s *Server) writeStreamQuotaError(w http.ResponseWriter, flusher http.Flusher, breached *quota.Status, requestID string) {
	message := "This stream was stopped by a hard-kill quota."
	if breached != nil && breached.Quota != nil {
		message = "This stream was stopped: " + quotaBreachMessage("your", breached)
	}
	apiErr := ErrQuotaExceeded(message)
	if breached != nil {
		apiErr = apiErr.WithReset(breached.ResetAt)
	}
	apiErr.RequestID = requestID
	payload, err := json.Marshal(map[string]any{"error": apiErr})
	if err != nil {
		s.Logger.Warn("encode stream quota error frame", "error", err.Error(), "request_id", requestID)
		return
	}
	if err := writeStreamError(w, payload); err != nil {
		return // client already gone; nothing left to tell it
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// quotaBreachMessage renders the user-facing breach copy. Calendar windows
// reset at a fixed instant. Rolling windows recover gradually as the oldest
// in-window events age out, so promising "access resumes at now+width" can
// overstate the wait by up to the full width — the reset is
// framed as an upper bound instead. possessive is "Your" or "your" so the
// same copy serves both the pre-flight rejection and the mid-stream frame.
func quotaBreachMessage(possessive string, breached *quota.Status) string {
	base := fmt.Sprintf("%s %s quota of %s %s has been used up.",
		possessive,
		quota.WindowLabel(breached.Quota.Window),
		formatLimit(breached.Quota.Metric, breached.Limit),
		quota.MetricLabel(breached.Quota.Metric))
	if quota.IsRolling(breached.Quota.Window) {
		return fmt.Sprintf("%s Capacity frees up gradually as older usage leaves the rolling window — at the latest by %s.",
			base, breached.ResetAt.Format(time.RFC3339))
	}
	return fmt.Sprintf("%s Access resumes at %s.", base, breached.ResetAt.Format(time.RFC3339))
}

// writeStreamCapError emits a final in-band SSE error frame when the response
// size cap cuts a stream, mirroring writeStreamQuotaError: truncation must
// never be silent. The HTTP status is already committed, so in-band is the
// only channel left.
func (s *Server) writeStreamCapError(w http.ResponseWriter, flusher http.Flusher, requestID string) {
	apiErr := newError(http.StatusInternalServerError, CodeResponseTooLarge, "server_error",
		fmt.Sprintf("This stream was stopped: the response exceeded the gateway's %d MB response size cap (JANUS_MAX_RESPONSE_BYTES).",
			s.Config.MaxResponseBytes>>20))
	apiErr.RequestID = requestID
	payload, err := json.Marshal(map[string]any{"error": apiErr})
	if err != nil {
		s.Logger.Warn("encode stream cap error frame", "error", err.Error(), "request_id", requestID)
		return
	}
	if err := writeStreamError(w, payload); err != nil {
		return // client already gone; nothing left to tell it
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// writeStreamInterruptedError tells the client, in-band, that the upstream
// ended the stream early, so a truncated answer is never mistaken for a
// complete one.
func (s *Server) writeStreamInterruptedError(w http.ResponseWriter, flusher http.Flusher, cause, requestID string) {
	apiErr := newError(http.StatusBadGateway, CodeUpstreamInterrupted, "server_error",
		"This stream is incomplete: "+cause+". The response above is truncated.")
	apiErr.RequestID = requestID
	payload, err := json.Marshal(map[string]any{"error": apiErr})
	if err != nil {
		s.Logger.Warn("encode stream interrupted error frame", "error", err.Error(), "request_id", requestID)
		return
	}
	if err := writeStreamError(w, payload); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// writeStreamShutdownError tells the client, in-band, that this replica is
// shutting down (a restart, upgrade or node drain) and ended the stream
// because it outlasted the shutdown grace period.
func (s *Server) writeStreamShutdownError(w http.ResponseWriter, flusher http.Flusher, requestID string) {
	apiErr := newError(http.StatusServiceUnavailable, CodeServerError, "server_error",
		"This stream was stopped because the Janus replica serving it is shutting down and the stream outlasted the shutdown grace period. The response above is truncated; retry the request.")
	apiErr.RequestID = requestID
	payload, err := json.Marshal(map[string]any{"error": apiErr})
	if err != nil {
		s.Logger.Warn("encode stream shutdown error frame", "error", err.Error(), "request_id", requestID)
		return
	}
	if err := writeStreamError(w, payload); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// replyError is the refusal for a provider answer that holds nothing to
// return (adapter.ReplyError), nil for any other error: 400 when the
// provider's content filter stopped it, 502 when it produced nothing.
func replyError(err error) *APIError {
	var empty *adapter.ReplyError
	if !errors.As(err, &empty) {
		return nil
	}
	if empty.Refused {
		return ErrInvalidRequest(empty.Message)
	}
	return newError(http.StatusBadGateway, CodeUpstreamDown, "server_error", empty.Message)
}

// writeStreamTranslateError tells the client, in-band, that the upstream
// stream could not be rewritten into the OpenAI format and was cut.
func (s *Server) writeStreamTranslateError(w http.ResponseWriter, flusher http.Flusher, cause error, requestID string) {
	apiErr := replyError(cause)
	if apiErr == nil {
		apiErr = newError(http.StatusBadGateway, CodeUpstreamDown, "server_error",
			"This stream was stopped: the upstream response could not be translated to the OpenAI format: "+cause.Error())
	}
	apiErr.RequestID = requestID
	payload, err := json.Marshal(map[string]any{"error": apiErr})
	if err != nil {
		s.Logger.Warn("encode stream translate error frame", "error", err.Error(), "request_id", requestID)
		return
	}
	if err := writeStreamError(w, payload); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// recordEvent persists metering and applies quota consumption. It runs after the
// response has been delivered so it never adds to client-visible latency.
func (s *Server) recordEvent(ctx context.Context, event *store.UsageEvent, subject quota.Subject, model *store.Model, trace *telemetry.TraceContext) {
	writeStart := time.Now()
	if event.MediaKind == "" {
		stampMediaUse(event)
	}
	// The media quota hold is released only once the event (which now
	// counts what was made) is written, so the two never both miss.
	holdRef := event.QuotaHoldRef
	event.QuotaHoldRef = ""
	counted := s.Quota != nil && (subject.UserID != "" || subject.ServiceTokenID != "")
	modelID := ""
	if model != nil {
		modelID = model.ID
	}
	requests := int64(1)
	if event.ChatSubcall {
		requests = 0 // counted once, on the reply's first call
	}
	used := quota.Delta{
		TokensIn: event.TokensIn, TokensOut: event.TokensOut, CostNano: event.CostNano, Requests: requests,
		Media: mediaDelta(event),
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC()
	}
	s.writeUsageWith(ctx, event, "write usage event", func(bg context.Context) {
		if !counted {
			return
		}
		// The quota counters go into the event's own transaction, so a
		// counter rebuilt from the log at the same moment is never off by
		// this request. If the rules cannot be read, Recorded repairs it.
		var err error
		if event.Ledger, err = s.Quota.LedgerAdds(bg, subject, modelID, used, event.CreatedAt, event.ManagedModelID, event.ServedManagedModelID); err != nil {
			s.Logger.WarnContext(bg, "read quota rules for a usage event", "error", err.Error(), "request_id", event.RequestID)
		}
	}, func(bg context.Context) {
		// In performance mode this span includes the time queued for the batch.
		trace.Child("db.usage_event.insert", telemetry.SpanKindInternal, writeStart, time.Now())
		event.RunAfterInsert(bg)
		// Troubleshooting capture rides on the (uncancelled) context and is
		// a no-op unless beginCapture marked this request as a candidate.
		s.finishCapture(bg, event)
		if holdRef != "" && s.Quota != nil {
			if err := s.Quota.Release(bg, holdRef); err != nil {
				s.Logger.WarnContext(bg, "release media quota hold (it expires on its own)", "error", err.Error(), "request_id", event.RequestID)
			}
		}
		if !counted {
			return
		}
		if err := s.Quota.Recorded(bg, subject, modelID, used, event.Ledger, event.ManagedModelID, event.ServedManagedModelID); err != nil {
			s.Logger.ErrorContext(bg, "record quota consumption", "error", err.Error(), "request_id", event.RequestID)
		}
	})
}

func (s *Server) observeProxyMetrics(event *store.UsageEvent, upstreamName string, started time.Time) {
	if started.IsZero() { // a conversation: its length is not a latency
		s.Metrics.CountGateway("/v1/*", event.Modality, upstreamName, event.HTTPMethod, event.HTTPStatus)
	} else {
		s.Metrics.ObserveGateway("/v1/*", event.Modality, upstreamName, event.HTTPMethod, event.HTTPStatus, time.Since(started))
	}
	statusClass := telemetry.StatusClass(event.HTTPStatus)
	s.Metrics.ModelRequestsTotal.WithLabelValues(event.ModelName, event.Modality, upstreamName, statusClass).Inc()
	s.Metrics.TokensIn.WithLabelValues(event.ModelName, event.Modality, upstreamName).Add(float64(event.TokensIn))
	s.Metrics.TokensOut.WithLabelValues(event.ModelName, event.Modality, upstreamName).Add(float64(event.TokensOut))
	s.Metrics.TokensCached.WithLabelValues(event.ModelName, event.Modality, upstreamName).Add(float64(event.TokensCached))
	s.Metrics.TokensCacheWrite5m.WithLabelValues(event.ModelName, event.Modality, upstreamName).Add(float64(event.TokensCacheWrite5m))
	s.Metrics.TokensCacheWrite1h.WithLabelValues(event.ModelName, event.Modality, upstreamName).Add(float64(event.TokensCacheWrite1h))
	s.Metrics.CostTotal.WithLabelValues(event.ModelName, upstreamName).Add(usage.USD(event.CostNano))
	if event.UpstreamMs > 0 {
		s.Metrics.UpstreamLatency.WithLabelValues(upstreamName).Observe(float64(event.UpstreamMs) / 1000)
	}
	if event.TTFBMs > 0 {
		s.Metrics.TTFB.WithLabelValues(upstreamName).Observe(float64(event.TTFBMs) / 1000)
	}
}

// rejectProxy answers a refused request without a usage event (no principal yet).
func (s *Server) rejectProxy(w http.ResponseWriter, r *http.Request, apiErr *APIError, _ *store.User, started time.Time) {
	s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
	s.Metrics.ObserveGateway("/v1/*", "", "", r.Method, apiErr.Status(), time.Since(started))
	WriteError(w, r, apiErr)
}

// rejectProxyEvent answers a refused request and still records the attempt, so
// blocked traffic is visible in analytics and audit.
func (s *Server) rejectProxyEvent(w http.ResponseWriter, r *http.Request, apiErr *APIError, event *store.UsageEvent, started time.Time) {
	s.answerRejected(w, r, apiErr, event, started)
	event.Refused = true
	s.writeUsage(r.Context(), event, "write rejected usage event", func(bg context.Context) {
		event.RunAfterInsert(bg)
		s.finishCapture(bg, event)
	})
}

// failProxyEvent answers a request whose provider could not be reached or
// broke off. Unlike a refusal it was sent on, so it uses request quotas.
func (s *Server) failProxyEvent(w http.ResponseWriter, r *http.Request, apiErr *APIError, event *store.UsageEvent, started time.Time, subject quota.Subject, model *store.Model) {
	s.answerRejected(w, r, apiErr, event, started)
	s.recordEvent(r.Context(), event, subject, model, nil)
}

func (s *Server) answerRejected(w http.ResponseWriter, r *http.Request, apiErr *APIError, event *store.UsageEvent, started time.Time) {
	// A failure caused only by the caller stopping (a Chat reply stopped,
	// a client that hung up) is recorded as stopped (499), not as a 5xx.
	apiErr = stoppedInstead(r.Context(), apiErr)
	event.HTTPStatus = apiErr.Status()
	event.ErrorCode = apiErr.Code
	event.LatencyMs = int(time.Since(started).Milliseconds())
	// Pre-proxy rejections have always been zero-cost; the label just makes
	// that honest in the data instead of claiming a byte-count estimate.
	event.AccountingMode = usage.AccountingNone

	if apiErr.Code != CodeRequestStopped {
		// A stop is not a rejection: it must not feed the rejection alert.
		s.Metrics.PolicyRejections.WithLabelValues(apiErr.Code).Inc()
	}
	s.Metrics.ObserveGateway("/v1/*", event.Modality, "", r.Method, apiErr.Status(), time.Since(started))

	// The error envelope is written before the event is recorded so that a
	// troubleshooting capture (which runs after the insert) sees the
	// response the client actually received.
	WriteError(w, r, apiErr)
}

// recordCrashedRequest writes the usage event of a request whose handling
// panicked, unless it was written before the panic. The status stays what the
// client saw when a response had already begun.
func (s *Server) recordCrashedRequest(r *http.Request, event *store.UsageEvent, started time.Time) {
	if event.WriteQueued {
		return
	}
	if event.HTTPStatus == 0 {
		event.HTTPStatus = http.StatusInternalServerError
	}
	event.ErrorCode = CodeServerError
	event.LatencyMs = int(time.Since(started).Milliseconds())
	event.Refused = true // Janus failed, not the provider: nobody's quota pays
	if event.AccountingMode == "" {
		event.AccountingMode = usage.AccountingNone
	}
	s.Metrics.ObserveGateway("/v1/*", event.Modality, "", r.Method, event.HTTPStatus, time.Since(started))
	s.writeUsage(r.Context(), event, "write usage event of a crashed request", event.RunAfterInsert)
}

// handleProxyModels answers GET /v1/models in the OpenAI list shape, filtered
// to this caller's grants. Both principal kinds may call it: a service token
// needs to discover what it may use just as much as a person does.
//
// Managed models are listed alongside real ones and are deliberately
// transparent: each carries a janus.managed block naming the model it
// currently resolves to. Hiding the target would leave a caller unable to
// reason about context windows, capabilities, or provider behavior — the
// point of the alias is to spare users the bookkeeping, not to keep a secret.
func (s *Server) handleProxyModels(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	serviceToken := ServiceTokenFrom(r.Context())
	if user == nil && serviceToken == nil {
		if unavailable := authUnavailableFrom(r.Context()); unavailable != nil {
			WriteError(w, r, unavailable)
			return
		}
		WriteError(w, r, ErrTokenInvalid(""))
		return
	}
	// Bearer callers are checked when the token resolves; a browser session
	// reaches here too, and a disabled person's session lists nothing.
	if user != nil && !user.IsActive {
		WriteError(w, r, ErrUserDisabled())
		return
	}
	catalog, err := s.grantedCatalog(r.Context(), user, serviceToken)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) {
			apiErr = s.lookupError(r.Context(), "model catalog", err)
		}
		WriteError(w, r, apiErr)
		return
	}
	var noPersonal []map[string]any
	s.childFilterCatalog(r.Context(), user, &catalog, &noPersonal)
	data := make([]map[string]any, 0, len(catalog.Models)+len(catalog.Managed))
	for _, m := range catalog.Models {
		// The listed id is the caller-facing catalog name (the admin-set
		// display name when one exists); the native upstream name stays
		// available under janus.native_name so callers can correlate with
		// provider documentation. Both names route (documented backward compat).
		info := map[string]any{
			"upstream": m.UpstreamName, "adapter_type": m.AdapterType, "modalities": m.Modalities,
			"usd_per_mtok_in": usage.USD(m.RateInNano), "usd_per_mtok_out": usage.USD(m.RateOutNano),
			"grant_source": m.GrantSource, "native_name": m.Name,
			"context_window": m.ContextWindow,
			"managed":        false,
			"kind":           "chat",
		}
		// The accepted reasoning_effort values, when known (an empty list:
		// the model takes none). Anything else a client sends is fitted.
		if facts := profileReasoning(m); facts != nil {
			if efforts := facts.Efforts(); efforts != nil {
				info["reasoning_efforts"] = efforts
			}
		}
		if m.ClassifierRole == store.ClassifierRoleDecision {
			// Decision models are called on the decision endpoints, in
			// either dialect (Janus translates). One reserved for security
			// checks would only answer 403, so it is not listed.
			if ok, _ := s.decisionStillGrantable(r.Context(), m); !ok {
				continue
			}
			info["kind"] = "decision"
			info["endpoints"] = []string{"/v1/decisions", "/v1/systemone", "/api/alpha/decisions"}
		} else if m.ClassifierRole != "" {
			continue
		}
		data = append(data, map[string]any{
			"id": m.PublicName(), "object": "model", "created": m.DiscoveredAt.Unix(), "owned_by": m.UpstreamName,
			"janus": info,
		})
	}
	if personalModels, err := s.personalCatalog(r.Context(), user); err != nil {
		s.Logger.WarnContext(r.Context(), "list personal subscription models", "error", err.Error())
	} else {
		var empty GrantedCatalog
		s.childFilterCatalog(r.Context(), user, &empty, &personalModels)
		data = append(data, personalModels...)
	}
	for _, mm := range catalog.Managed {
		kind := s.managedModelKind(r.Context(), mm)
		if kind == "" {
			continue
		}
		data = append(data, map[string]any{
			"id": mm.Name, "object": "model", "created": mm.CreatedAt.Unix(), "owned_by": mm.TargetUpstreamName,
			"janus": map[string]any{
				"upstream": mm.TargetUpstreamName, "modalities": mm.Modalities,
				"grant_source": mm.GrantSource, "context_window": mm.ContextWindow,
				"managed":     true,
				"kind":        kind,
				"description": mm.Description,
				// The alias is an indirection, not a disguise: say plainly
				// what it resolves to right now, and warn that it may change.
				"managed_model": map[string]any{
					"resolves_to":      mm.TargetPublicName,
					"native_name":      mm.TargetName,
					"upstream":         mm.TargetUpstreamName,
					"may_change":       true,
					"managed_by_admin": true,
				},
			},
		})
	}
	WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// --- helpers -----------------------------------------------------------------

// rewriteJSONModelField replaces the top-level "model" field of a JSON object
// body with the given native name, leaving every other field byte-for-byte
// intact (values are carried as json.RawMessage; only the model string and the
// top-level framing are re-encoded). ok is false when the body is not a JSON
// object carrying a string model field — the caller refuses such requests
// rather than guessing at a body it cannot parse.
func rewriteJSONModelField(body []byte, nativeName string) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, false
	}
	raw, exists := fields["model"]
	if !exists {
		return nil, false
	}
	var current string
	if err := json.Unmarshal(raw, &current); err != nil {
		return nil, false
	}
	encoded, err := json.Marshal(nativeName)
	if err != nil {
		return nil, false
	}
	fields["model"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return out, true
}

// errAliasRewriteImpossible refuses a request that addressed a renamed model by
// its display name through a body the gateway cannot rewrite (overflowed the
// in-memory buffer, or not a JSON object). The message names the native model
// name so the caller can retry immediately without administrator help.
func errAliasRewriteImpossible(alias, nativeName, why string) *APIError {
	return ErrInvalidRequest(fmt.Sprintf(
		"%q is the catalog display name for the upstream model %q, and %s. Retry using the native model name %q in your request.",
		alias, nativeName, why, nativeName)).WithParam("model")
}

// countingReader counts every byte read through it, so the gateway can meter
// request bodies it forwards without buffering them.
type countingReader struct {
	r     io.Reader
	total int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.total += int64(n)
	return n, err
}

// geminiCustomToolsSuffix marks Gemini CLI's tool-tuned model ids
// (gemini-3.1-pro-preview-customtools). An undefined suffixed name resolves to
// the model without the suffix.
const geminiCustomToolsSuffix = "-customtools"

// clientAppName identifies the calling application — the agent harness, IDE
// plugin, or app — as distinct from the SDK, which is all User-Agent can tell
// you. Every OpenAI-compatible SDK reports only itself ("OpenAI/Python
// 2.24.0"), so a fleet of different agents is indistinguishable from the user
// agent alone.
//
// There is no standard for this. OpenRouter's attribution headers are the
// de-facto convention and many clients already send them, so those are
// honored; X-Janus-Agent is an explicit escape hatch for a client that wants
// to name itself unambiguously to this gateway.
//
// The value is caller-supplied and therefore untrusted: it is a reporting
// label, never an authorization input, and it is length-capped by the caller.
// An empty result simply means the client did not identify itself.
func clientAppName(r *http.Request) string {
	for _, header := range []string{
		"X-Janus-Agent",      // explicit, Janus-specific
		"X-OpenRouter-Title", // current OpenRouter attribution header
		"X-Title",            // the widely adopted older spelling
	} {
		if v := strings.TrimSpace(r.Header.Get(header)); v != "" {
			return v
		}
	}
	// HTTP-Referer is OpenRouter's companion attribution header. The standard
	// Referer is captured separately and is a page URL rather than an app
	// name, so only the OpenRouter spelling is treated as an identity.
	if v := strings.TrimSpace(r.Header.Get("HTTP-Referer")); v != "" {
		return v
	}
	// Coding tools that name themselves in their own User-Agent (Claude
	// Code's claude-cli/…, Codex's codex_exec/…, GeminiCLI/…) or in Codex's
	// originator header get the same canonical id the inspecting proxy
	// records. A bare SDK user agent stays blank: it names the library, not
	// the application.
	if id := clientid.KnownTool(r.Header.Get("User-Agent")); id != "" {
		return id
	}
	return clientid.FromOriginator(r.Header.Get("Originator"))
}

// usesHostedTools reports a request that asks the provider to run tools
// itself (any tool type other than a client-side function).
func usesHostedTools(body []byte) bool {
	var probe struct {
		Tools []struct {
			Type string `json:"type"`
		} `json:"tools"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return false
	}
	for _, t := range probe.Tools {
		if t.Type != "" && t.Type != "function" && t.Type != "custom" {
			return true
		}
	}
	return false
}

func isStreamingRequest(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &probe) == nil && probe.Stream
}

func isEventStream(h http.Header) bool {
	return strings.Contains(strings.ToLower(h.Get("Content-Type")), "text/event-stream")
}

func countMultipartSections(body []byte) int {
	return bytes.Count(body, []byte("Content-Disposition: form-data"))
}

// countJSONImageParts counts image_url content parts in an OpenAI-style JSON
// chat body, so vision requests are attributable in usage data. Only part
// TYPES are decoded — image payloads are discarded, never retained or logged.
// Plain-string content, non-chat shapes, and malformed JSON all count zero.
func countJSONImageParts(body []byte) int {
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0
	}
	count := 0
	for _, msg := range doc.Messages {
		var parts []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(msg.Content, &parts); err != nil {
			continue // plain-string content or an unknown shape: no image parts
		}
		for _, part := range parts {
			if part.Type == "image_url" {
				count++
			}
		}
	}
	return count
}

// copyResponseHeaders relays the upstream's headers. Its cookies stay behind:
// the browser would file them under Janus's own address.
func copyResponseHeaders(w http.ResponseWriter, src http.Header) {
	hop := adapter.HopHeaders(src)
	for key, values := range src {
		switch lower := strings.ToLower(key); {
		case hop[lower], lower == "content-length", lower == "content-encoding", lower == "set-cookie":
			continue
		}
		for _, v := range values {
			w.Header().Add(key, v)
		}
	}
}

// trustedForwardedFor is the X-Forwarded-For chain when it came through a
// trusted proxy, "" otherwise (what policy rules may match on).
func (s *Server) trustedForwardedFor(r *http.Request) string {
	if !s.trustsForwardedFor(r) {
		return ""
	}
	return r.Header.Get("X-Forwarded-For")
}

func (s *Server) trustsForwardedFor(r *http.Request) bool {
	if len(s.Config.TrustedProxies) == 0 {
		return false
	}
	return ClientIP(r, s.Config.TrustedProxies) != stripPort(r.RemoteAddr)
}

// stripPort returns the host part of a host:port address. It must produce the
// exact same string ClientIP derives from RemoteAddr — net.SplitHostPort strips
// IPv6 brackets ("[::1]:80" → "::1") where a naive LastIndex(":") would not,
// which previously made trustsForwardedFor treat every IPv6 peer as a trusted
// proxy.
func stripPort(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// truncate caps v at n bytes without cutting a character in half, and
// replaces bytes that are not valid UTF-8. Header values arrive as raw bytes;
// a row holding an invalid sequence is refused by PostgreSQL, which would
// drop the usage record of a request that was already served.
func truncate(v string, n int) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	if len(v) <= n {
		return v
	}
	for n > 0 && !utf8.RuneStart(v[n]) {
		n--
	}
	return v[:n]
}

// FormatQuotaAmount renders a stored quota figure for people: dollars for a
// spend, minutes for a time, a plain count otherwise.
func FormatQuotaAmount(metric string, v int64) string { return formatLimit(metric, v) }

func formatLimit(metric string, limit int64) string {
	if store.IsCostMetric(metric) {
		return fmt.Sprintf("$%.2f", usage.USD(limit))
	}
	if store.IsTimeMetric(metric) {
		// Stored in seconds, set and shown in minutes.
		return strconv.FormatFloat(math.Round(float64(limit)*100/60)/100, 'f', -1, 64)
	}
	return strconv.FormatInt(limit, 10)
}

// quotaLimitFromInput turns a limit as an admin enters it (dollars for a
// spend, minutes for a time, a count otherwise) into the stored value
// (nano-USD, seconds, the count).
func quotaLimitFromInput(metric string, v float64) int64 {
	switch {
	case store.IsCostMetric(metric):
		return usage.NanoFromUSD(v)
	case store.IsTimeMetric(metric):
		return int64(math.Round(v * 60))
	default:
		return int64(v)
	}
}

// quotaLimitForDisplay is the stored limit in the unit it is entered in.
func quotaLimitForDisplay(metric string, v int64) float64 {
	switch {
	case store.IsCostMetric(metric):
		return usage.USD(v)
	case store.IsTimeMetric(metric):
		return float64(v) / 60
	default:
		return float64(v)
	}
}

// stampServedModel records which real model serves the request.
//
// Usage is recorded under the caller-facing catalog name — the admin-set
// display name when one exists — so the request log and dashboards match
// what users see in /v1/models. model_id stays the stable native key that
// grants, quotas, and rate cards join on.
//
// For a managed alias this deliberately records the UNDERLYING model:
// model reporting must always reflect what actually ran. The alias the
// caller asked for is preserved separately in requested_model_name so
// alias adoption stays visible without contaminating model reports. A pool
// retry calls this again for the member that finally serves.
func (s *Server) stampServedModel(ctx context.Context, event *store.UsageEvent, model *store.Model) {
	event.ModelID = model.ID
	event.UpstreamID = model.UpstreamID
	event.ModelName = model.PublicName()
	event.ModelFamily, event.ModelProvider, event.ModelHosting = "", "", ""
	// Read on every request (an edit applies at once); while the database
	// is unreachable the answer read for this model within configStaleGrace
	// (including "not classified") is used, so requests served during a
	// switchover keep their report attribution.
	classification, classificationErr := fallbackRead(&s.configCache, "report_classification|"+model.ID, func() (*store.ReportModelClassification, error) {
		c, err := s.Store.GetReportModelClassification(ctx, model.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		return c, err
	})
	if classificationErr == nil && classification != nil {
		event.ModelFamily = classification.Family
		event.ModelProvider = classification.Provider
		event.ModelHosting = classification.Hosting
	} else if classificationErr != nil {
		// Reporting must not make a healthy inference path unavailable. Missing
		// metadata is explicit in coverage, and an operator gets the real error.
		s.Logger.ErrorContext(ctx, "reporting classification unavailable", "model_id", model.ID, "error", classificationErr)
	}
	s.stampBillingConditions(ctx, event, model)
}
