// Package httpapi holds the HTTP surface: the shared error envelope, request
// middleware, and every route handler. Handlers stay thin — decode, validate,
// call a service, encode.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Error codes. Every failure the gateway originates carries one of these so a
// downstream client can branch on `error.code` instead of parsing prose.
const (
	CodeQuotaExceeded   = "policy.quota_exceeded"
	CodeUserDisabled    = "policy.user_disabled"
	CodeModelNotGranted = "policy.model_not_granted"
	CodeEndpointBlocked = "policy.endpoint_blocked"
	CodeTokenInvalid    = "policy.token_invalid"
	CodeRateLimit       = "policy.rate_limit"
	CodeUpstreamDown    = "upstream.unavailable"
	// CodeResponseTooLarge marks a response (or stream) cut by the gateway's
	// JANUS_MAX_RESPONSE_BYTES cap.
	CodeResponseTooLarge = "policy.response_too_large"
	CodeUpstreamLimit    = "upstream.rate_limit"
	// CodeUpstreamInterrupted marks a stream the upstream ended early (connection
	// lost, or closed with no [DONE], finish_reason or usage). The client already
	// had a 200, so the code — not the status — is what marks it failed.
	CodeUpstreamInterrupted = "upstream.stream_interrupted"
	// CodeRequestStopped marks a request the caller stopped before it
	// finished: a Chat reply the person stopped, or an API client that
	// closed the connection. It is recorded with status 499 and is not an
	// error: it never counts against an upstream or toward error rates.
	CodeRequestStopped = "request.stopped"
	// CodeServiceTokenScope marks an attempt to use a service token outside
	// the /v1 proxy surface it is scoped to.
	CodeServiceTokenScope = "policy.service_token_scope"
	// CodeServiceTokenExpired marks a credential whose configured lifetime
	// has elapsed. It is distinct from a revocation so an operator can tell
	// "someone turned this off" from "this aged out".
	CodeServiceTokenExpired = "policy.service_token_expired"
	// CodeManagedModelBroken marks a managed model whose underlying target
	// is missing or disabled — a configuration fault, not a caller error.
	CodeManagedModelBroken = "policy.managed_model_unavailable"
	// CodeManagedModelFallbackExhausted marks a managed model whose target
	// AND configured fallback are both unavailable: the admin set up a safety
	// net for exactly this case and it has failed too.
	CodeManagedModelFallbackExhausted = "policy.managed_model_fallback_exhausted"
	// CodeSubscriptionReauth marks a personal provider subscription whose
	// stored sign-in no longer works: the owner must connect it again.
	CodeSubscriptionReauth = "policy.subscription_reauth_required"
	// CodeVoiceLimit marks a voice call refused or ended by the voice
	// limits: calls at once, the longest call, the idle cut-off.
	CodeVoiceLimit = "policy.voice_limit"
	// CodeVoiceEvent marks an event Janus did not pass on during a voice
	// call (another model, a tool that runs at the provider). The call goes
	// on.
	CodeVoiceEvent     = "policy.voice_event_refused"
	CodeInvalidRequest = "invalid_request_error"
	CodeAuthentication = "authentication_error"
	CodePermission     = "permission_error"
	CodeNotFound       = "not_found_error"
	CodeServerError    = "server_error"
)

// APIError is the OpenAI-compatible error envelope. It is the only shape any
// failure may take, on both the proxy surface and the app API.
type APIError struct {
	Message    string `json:"message"`
	Code       string `json:"code"`
	Type       string `json:"type"`
	Param      string `json:"param,omitempty"`
	Reason     string `json:"reason,omitempty"`
	RetryAfter int    `json:"retry_after,omitempty"`
	ResetAt    string `json:"reset_at,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	DocsURL    string `json:"docs_url,omitempty"`

	status int
}

// Error implements the error interface.
func (e *APIError) Error() string { return e.Message }

// Status reports the HTTP status this error maps to.
func (e *APIError) Status() int {
	if e.status == 0 {
		return http.StatusInternalServerError
	}
	return e.status
}

// WithReason attaches an operator-authored explanation (used by policy rules).
func (e *APIError) WithReason(reason string) *APIError { e.Reason = reason; return e }

// WithParam names the offending request field for validation failures.
func (e *APIError) WithParam(param string) *APIError { e.Param = param; return e }

// WithReset attaches the instant a quota or rate limit frees up.
func (e *APIError) WithReset(at time.Time) *APIError {
	if at.IsZero() {
		return e
	}
	e.ResetAt = at.UTC().Format(time.RFC3339)
	if secs := int(time.Until(at).Seconds()); secs > 0 {
		e.RetryAfter = secs
	}
	return e
}

// errorBody is the envelope as a map, for handlers whose errors carry fields
// APIError does not have (extra). An empty code gets the general one of the
// status. The request id is read from the header the middleware set.
func errorBody(w http.ResponseWriter, status int, code, message string, extra map[string]any) map[string]any {
	general, errType := CodeInvalidRequest, "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		general, errType = CodeAuthentication, "authentication_error"
	case status == http.StatusForbidden:
		general, errType = CodePermission, "permission_error"
	case status == http.StatusNotFound:
		general = CodeNotFound
	case status == http.StatusTooManyRequests:
		errType = "rate_limit_error"
	case status >= http.StatusInternalServerError:
		general, errType = CodeServerError, "server_error"
	}
	if code == "" {
		code = general
	}
	body := map[string]any{"code": code, "message": message, "type": errType, "docs_url": "/docs/api/errors#" + code}
	if id := w.Header().Get("X-Janus-Request-ID"); id != "" {
		body["request_id"] = id
	}
	for k, v := range extra {
		body[k] = v
	}
	return map[string]any{"error": body}
}

func newError(status int, code, errType, message string) *APIError {
	return &APIError{Message: message, Code: code, Type: errType, status: status, DocsURL: "/docs/api/errors#" + code}
}

// Errorf builders. Messages always tell the caller what to do next.

// ErrQuotaExceeded reports a breached usage limit.
func ErrQuotaExceeded(message string) *APIError {
	return newError(http.StatusTooManyRequests, CodeQuotaExceeded, "rate_limit_error", message)
}

// ErrUserDisabled reports a deactivated account.
func ErrUserDisabled() *APIError {
	return newError(http.StatusForbidden, CodeUserDisabled, "permission_error",
		"Your account has been disabled. Contact a Janus administrator to restore access.")
}

// ErrModelNotGranted reports a missing model grant.
func ErrModelNotGranted(model string) *APIError {
	msg := "You do not have access to this model. Ask an administrator to grant it, or call /v1/models to list the models available to you."
	if model != "" {
		msg = "You do not have access to the model " + model + ". Ask an administrator to grant it, or call /v1/models to list the models available to you."
	}
	return newError(http.StatusForbidden, CodeModelNotGranted, "permission_error", msg)
}

// ErrEndpointBlocked reports a policy-rule match.
func ErrEndpointBlocked() *APIError {
	return newError(http.StatusForbidden, CodeEndpointBlocked, "permission_error",
		"This request was blocked by a gateway policy rule. Contact a Janus administrator if you believe this is a mistake.")
}

// ErrTokenInvalid reports a missing, malformed, or revoked credential.
func ErrTokenInvalid(detail string) *APIError {
	if detail == "" {
		detail = "The API token is missing, revoked, or invalid. Generate a new token from the Janus tokens page."
	}
	return newError(http.StatusUnauthorized, CodeTokenInvalid, "authentication_error", detail)
}

// authUnavailableRetryAfter is the Retry-After (seconds) sent when a
// credential could not be checked because the database did not answer. A
// CloudNativePG switchover or failover takes a few seconds to tens of
// seconds; a short hint lets clients with backoff ride it out.
const authUnavailableRetryAfter = 2

// ErrAuthUnavailable reports that a credential (API token, service token or
// browser session) could not be checked because the database is unreachable,
// for example while the PostgreSQL primary is switched over. It is a
// retryable 503, deliberately not a 401: the credential may be perfectly
// valid, and a client told "your token is no longer active" stops retrying
// and alarms its operator for nothing.
func ErrAuthUnavailable() *APIError {
	e := newError(http.StatusServiceUnavailable, CodeServerError, "server_error",
		"Janus could not verify your credentials because its database is temporarily unreachable. Retry in a few seconds.")
	e.RetryAfter = authUnavailableRetryAfter
	return e
}

// ErrDatabaseUnavailable reports that a request could not be decided
// (group and team membership, model grants, quota counters, policy rules)
// because the database is temporarily unreachable, for example while the
// PostgreSQL primary fails over. It is the same retryable 503 as
// ErrAuthUnavailable, not a 500: nothing is wrong with the request or the
// gateway, and the same request will succeed seconds later. Quotas still
// fail closed: a request whose quota cannot be checked is refused with this.
func ErrDatabaseUnavailable() *APIError {
	e := newError(http.StatusServiceUnavailable, CodeServerError, "server_error",
		"Janus could not check this request because its database is temporarily unreachable. Retry in a few seconds.")
	e.RetryAfter = authUnavailableRetryAfter
	return e
}

// ErrRateLimited reports a per-endpoint rate-limit breach.
func ErrRateLimited(message string) *APIError {
	return newError(http.StatusTooManyRequests, CodeRateLimit, "rate_limit_error", message)
}

// ErrServiceTokenScope reports a service token used outside the inference
// surface it is scoped to. Service tokens authenticate unattended integrations
// against /v1 only; they deliberately cannot read dashboards, list users, or
// reach any administrative endpoint.
func ErrServiceTokenScope() *APIError {
	return newError(http.StatusForbidden, CodeServiceTokenScope, "permission_error",
		"Service tokens may only be used on the /v1 inference API. Sign in with a user account to use the Janus web API.")
}

// ErrServiceTokenExpired reports a credential past its configured expiry.
func ErrServiceTokenExpired(expiredAt time.Time) *APIError {
	err := newError(http.StatusUnauthorized, CodeServiceTokenExpired, "authentication_error",
		"This service token expired on "+expiredAt.UTC().Format(time.RFC3339)+
			". Ask a Janus administrator to issue a replacement.")
	return err
}

// ErrManagedModelUnavailable reports that a managed model exists but cannot
// serve traffic because its underlying model is missing or not enabled.
//
// This is deliberately NOT "model not found": the caller's configuration is
// correct and there is nothing they can do about it, so the message names the
// alias, says the fault is in the gateway's configuration, and points at the
// administrator rather than implying a typo.
func ErrManagedModelUnavailable(alias, reason string) *APIError {
	msg := "The managed model " + alias + " is not currently available: " + reason +
		". This is a gateway configuration issue — contact a Janus administrator."
	return newError(http.StatusServiceUnavailable, CodeManagedModelBroken, "server_error", msg)
}

// ErrManagedModelFallbackExhausted reports that a managed model's target is
// unavailable and the fallback configured for that case cannot take over
// either. Both reasons are spelled out so the administrator reading the
// request log knows which two things to fix.
func ErrManagedModelFallbackExhausted(alias, primaryReason, fallbackReason string) *APIError {
	msg := "The managed model " + alias + " is not currently available: " + primaryReason +
		", and its fallback cannot take over: " + fallbackReason +
		". This is a gateway configuration issue — contact a Janus administrator."
	return newError(http.StatusServiceUnavailable, CodeManagedModelFallbackExhausted, "server_error", msg)
}

// ErrUpstreamUnavailable reports an unreachable provider.
func ErrUpstreamUnavailable(name string) *APIError {
	return newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error",
		"The upstream provider "+name+" could not be reached. Retry shortly; if this persists, contact a Janus administrator.")
}

// ErrUpstreamDisabled reports a request for a model whose upstream an
// administrator has turned off. Same code and status as an unreachable
// upstream (clients already handle it), with a message that says retrying
// will not help. Such models are left out of /v1/models and the catalog.
func ErrUpstreamDisabled(model, upstream string) *APIError {
	return newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error",
		"The model "+model+" is not available because its upstream provider "+upstream+
			" is turned off. Ask a Janus administrator, or call /v1/models to list the models available to you.")
}

// StatusClientClosedRequest is the conventional "client closed request"
// status (nginx's 499). Janus records it for a request the caller stopped.
const StatusClientClosedRequest = 499

// ErrRequestStopped reports a request the caller stopped before it finished.
// The caller has usually gone, so the envelope is mostly for the record.
func ErrRequestStopped() *APIError {
	return newError(StatusClientClosedRequest, CodeRequestStopped, "request_stopped",
		"The request was stopped before it finished: the caller closed the connection or stopped it.")
}

// callerStopped reports whether ctx (the inbound request's, or a Chat
// run's) was cancelled because the caller went away or the person stopped
// the reply. A Janus deadline (context.DeadlineExceeded) is not a stop.
func callerStopped(ctx context.Context) bool {
	return ctx != nil && errors.Is(ctx.Err(), context.Canceled)
}

// stoppedInstead swaps a server-side failure for ErrRequestStopped when the
// failure only happened because the caller stopped the request (the
// upstream call was cancelled, a read was cut). Policy refusals and caller
// errors (4xx) keep their own answer: they were decided, not interrupted.
func stoppedInstead(ctx context.Context, apiErr *APIError) *APIError {
	if apiErr != nil && apiErr.Status() >= 500 && callerStopped(ctx) {
		return ErrRequestStopped()
	}
	return apiErr
}

// ErrPayloadTooLarge reports a request body that exceeds what the gateway can
// buffer for an adapter that must rewrite it before forwarding.
func ErrPayloadTooLarge(limit int64) *APIError {
	return newError(http.StatusRequestEntityTooLarge, CodeInvalidRequest, "invalid_request_error",
		"The request body exceeds the "+itoa(int(limit>>20))+" MB limit this provider adapter can rewrite. Reduce the payload size.")
}

// ErrInvalidRequest reports a malformed or incomplete request body.
func ErrInvalidRequest(message string) *APIError {
	return newError(http.StatusBadRequest, CodeInvalidRequest, "invalid_request_error", message)
}

// ErrConflict reports a request that is well-formed but cannot proceed
// because of the current state of other resources (dependents that must be
// dealt with first). Callers name the dependents in the message and, where
// the operation supports it, the explicit override that bypasses the check.
func ErrConflict(message string) *APIError {
	return newError(http.StatusConflict, CodeInvalidRequest, "invalid_request_error", message)
}

// ErrUnauthenticated reports a missing session.
func ErrUnauthenticated() *APIError {
	return newError(http.StatusUnauthorized, CodeAuthentication, "authentication_error",
		"You are not signed in. Sign in with your corporate account to continue.")
}

// ErrForbidden reports insufficient role.
func ErrForbidden(message string) *APIError {
	if message == "" {
		message = "You do not have permission to perform this action."
	}
	return newError(http.StatusForbidden, CodePermission, "permission_error", message)
}

// ErrNotFoundf reports a missing resource.
func ErrNotFoundf(what string) *APIError {
	return newError(http.StatusNotFound, CodeNotFound, "invalid_request_error", what+" was not found.")
}

// ErrInternal reports an unexpected failure without leaking internals.
func ErrInternal() *APIError {
	return newError(http.StatusInternalServerError, CodeServerError, "server_error",
		"Something went wrong inside the gateway. Retry, and quote the request ID if you contact support.")
}

// WriteError renders any error as the canonical envelope. Non-APIError values
// are logged with their detail and reported to the client as a generic 500, so
// stack traces and internal messages never reach a browser.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) && callerStopped(r.Context()) && errors.Is(err, context.Canceled) {
		// The person left the page: the work was stopped, nothing failed.
		slog.DebugContext(r.Context(), "request stopped by the caller", "error", err.Error(), "path", r.URL.Path, "request_id", RequestIDFrom(r.Context()))
		apiErr = ErrRequestStopped()
	} else if apiErr == nil && errors.Is(err, store.ErrNotFound) {
		// A handler that passes the store's "no such row" straight through
		// means the caller named something that does not exist, not that the
		// gateway failed.
		apiErr = ErrNotFoundf("That item")
	} else if apiErr == nil {
		slog.ErrorContext(r.Context(), "unhandled error", "error", err.Error(), "path", r.URL.Path, "request_id", RequestIDFrom(r.Context()))
		apiErr = ErrInternal()
	}
	apiErr.RequestID = RequestIDFrom(r.Context())
	if apiErr.RetryAfter > 0 {
		w.Header().Set("Retry-After", itoa(apiErr.RetryAfter))
	}
	if s := apiErr.Status(); s == http.StatusUnauthorized || s == http.StatusForbidden {
		// The same credential will fail again. Anthropic's and OpenAI's SDKs
		// honor x-should-retry; without it Claude Code retried a bad key
		// ten times over about three minutes before giving up (measured:
		// ~176s and 11 requests without the header, ~1.2s and 1 with it).
		w.Header().Set("X-Should-Retry", "false")
	}
	if isGeminiNativePath(r.URL.Path) {
		msg := apiErr.Message
		if apiErr.Reason != "" {
			msg += " " + apiErr.Reason
		}
		writeJSON(w, apiErr.Status(), googleError(apiErr.Status(), msg, apiErr.Code, apiErr.RequestID))
		return
	}
	if isAnthropicNativeRoute(r.URL.Path) && r.URL.Path != "/v1/models" && r.URL.Path != "/v1/models/" {
		// Anthropic's envelope is {"type":"error","error":{"type":…,
		// "message":…}}. The canonical error already carries type and
		// message; the top-level type makes Anthropic SDKs (Claude Code)
		// recognize it, e.g. fail fast on authentication_error.
		writeJSON(w, apiErr.Status(), map[string]any{"type": "error", "error": apiErr})
		return
	}
	writeJSON(w, apiErr.Status(), map[string]any{"error": apiErr})
}

// WriteJSON renders a successful response.
func WriteJSON(w http.ResponseWriter, status int, payload any) { writeJSON(w, status, payload) }

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		if clientLeft(err) {
			slog.Debug("write json response: the client is gone", "error", err.Error())
			return
		}
		slog.Error("write json response", "error", err.Error())
	}
}

// clientLeft reports whether a response could not be written because the
// client closed the connection. Anything else (a value that cannot be encoded,
// say) is a fault of ours.
func clientLeft(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) || errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
		return true
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "http2: stream closed") || strings.HasPrefix(msg, "client disconnected")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := [20]byte{}
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
