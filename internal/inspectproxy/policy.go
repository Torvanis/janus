package inspectproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// Policy decides whether a recognized model request may be forwarded. The
// gateway implements it with the same Security Gateway checks /v1 runs.
// A proxy never rewrites a request, so a check that would redact must come
// back as a block. An error means the check could not be made; the
// proxy's fail mode then decides.
type Policy interface {
	Check(ctx context.Context, req PolicyRequest) (PolicyDecision, error)
}

// PolicyRequest is one recognized request awaiting a decision.
type PolicyRequest struct {
	// EventID is the inspect_proxy_event id the call is recorded under;
	// violation rows point at it.
	EventID   string
	Principal Principal
	Host      string
	Provider  string
	Protocol  string
	Model     string
	// Body is the request body with any Content-Encoding undone. It is
	// read only; the client's original bytes are what get forwarded.
	Body []byte
	// Incomplete reports a body that could not be read in full for
	// inspection (over the inspection cap, or an encoding Janus cannot
	// decode).
	Incomplete bool
}

// PolicyDecision is the outcome of a check.
type PolicyDecision struct {
	Block bool
	// Message is what the client is shown after "Blocked by Janus: ". It
	// names the check, never the matched text.
	Message string
	// Reason is the short value recorded in policy_reason: the check kind
	// that blocked (secrets, pii, …) or why the request could not be
	// judged. On an allowed request it lists what was only observed.
	Reason string
}

const (
	// defaultPolicyTimeout bounds one policy check, model-backed guards
	// included.
	defaultPolicyTimeout = 30 * time.Second
	// policyBodyCap is the most of a request body read for a policy check
	// (the /v1 in-memory body limit).
	policyBodyCap = 32 << 20

	reasonUnavailable = "policy_check_unavailable"
	msgUnavailable    = "policy check unavailable"
)

// AccessPolicy is optionally implemented by a Policy. It decides whether
// the caller may use the decrypted AI hosts at all (an administrator can
// turn subscription tools off for a group; Child Safety turns them off for
// the children it covers). It runs on EVERY decrypted request, model
// calls and side calls (model lists, token counts, telemetry) alike,
// before the policy check and before anything is sent upstream.
type AccessPolicy interface {
	Access(ctx context.Context, req AccessRequest) (PolicyDecision, error)
}

// AccessRequest is one decrypted request awaiting an access decision.
type AccessRequest struct {
	EventID   string
	Principal Principal
	Host      string
	Method    string
	Path      string
}

// UpgradePolicy is optionally implemented by a Policy. It reports whether any
// check applies to the caller. A WebSocket cannot be checked, so it is refused
// where one applies; a Policy without it always applies.
type UpgradePolicy interface {
	Applies(ctx context.Context, principal Principal) (bool, error)
}

// Reasons recorded for a WebSocket: refused because a check applies and
// nothing sent over it can be read, or relayed unread.
const (
	reasonUpgradeRefused = "websocket_refused"
	reasonNotInspected   = "not_inspected"
)

// errorStyle is the error body a protocol's clients understand.
type errorStyle int

const (
	errorsOpenAI errorStyle = iota
	errorsAnthropic
	errorsGoogle
)

// hostErrorStyle is the error body for a request on a decrypted host that
// no recognizer matched (a model list, telemetry…): the vendor's own
// shape, so its client shows the message.
func hostErrorStyle(host string) errorStyle {
	switch {
	case host == "api.anthropic.com":
		return errorsAnthropic
	case strings.HasSuffix(host, ".googleapis.com"):
		return errorsGoogle
	}
	return errorsOpenAI
}

// blockStatus is the HTTP status of a block, per error style. Each was
// picked by running the vendor's own CLI against a stub returning every
// candidate (skill reference inspecting-proxy.md has the table):
//   - Anthropic 451: Claude Code shows "API Error: 451 <message>" once and
//     exits. A 403 is shown as "Failed to authenticate. API Error: 403 …",
//     which sends people to their sign-in; 400/422 are re-sent five more
//     times and 409/429/5xx/529 are retried with backoff.
//   - OpenAI 400: Codex shows the error body once and exits. It retries
//     403, 404, 422 and 451 five times ("Reconnecting... 5/5").
//   - Google 403 PERMISSION_DENIED, Google's own shape for a refused call.
func blockStatus(style errorStyle) int {
	switch style {
	case errorsAnthropic:
		return http.StatusUnavailableForLegalReasons
	case errorsOpenAI:
		return http.StatusBadRequest
	}
	return http.StatusForbidden
}

// blockBody is the protocol-native error body a blocked request gets
// instead of the upstream's answer (status: blockStatus).
func blockBody(style errorStyle, message string) []byte {
	msg := "Blocked by Janus: " + message
	var v any
	switch style {
	case errorsAnthropic:
		v = map[string]any{"type": "error", "error": map[string]any{"type": "permission_error", "message": msg}}
	case errorsGoogle:
		v = map[string]any{"error": map[string]any{"code": http.StatusForbidden, "message": msg, "status": "PERMISSION_DENIED"}}
	default:
		v = map[string]any{"error": map[string]any{"message": msg, "type": "permission_error", "code": "janus_policy_block"}}
	}
	b, _ := json.Marshal(v)
	return b
}

// writeBlock answers a blocked request in the protocol's own shape.
func writeBlock(w http.ResponseWriter, style errorStyle, message string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Janus-Security-Action", "blocked")
	w.WriteHeader(blockStatus(style))
	_, _ = w.Write(blockBody(style, message))
}

// errorStyle is the error body this request's client understands.
func (o *observation) errorStyle() errorStyle {
	if o.proto != nil {
		return o.proto.errors
	}
	return hostErrorStyle(o.info.host)
}

// checkAccess asks the AccessPolicy whether the caller may use this host
// at all and answers the request here when not. Nothing is sent upstream
// for a refused caller, whatever the path.
func (p *Proxy) checkAccess(w http.ResponseWriter, r *http.Request, o *observation, ap AccessPolicy) (answered bool) {
	ctx, cancel := context.WithTimeout(r.Context(), p.policyTimeout)
	defer cancel()
	dec, err := p.safeAccess(ctx, ap, AccessRequest{
		EventID: o.id, Principal: o.info.principal, Host: o.info.host, Method: r.Method, Path: r.URL.Path,
	})
	if err != nil {
		if p.opts.FailOpen {
			p.log.Warn("inspect proxy access check failed; forwarding (fail mode open)", "host", o.info.host,
				"user_id", o.info.principal.logID(), "error", err.Error())
			o.decide(store.InspectDecisionError, reasonUnavailable)
			return false
		}
		p.log.Warn("inspect proxy access check failed; blocking (fail mode closed)", "host", o.info.host,
			"user_id", o.info.principal.logID(), "error", err.Error())
		dec = PolicyDecision{Block: true, Message: msgUnavailable, Reason: reasonUnavailable}
	}
	if !dec.Block {
		return false
	}
	// Refused: the upstream is never dialled. A model request is recorded
	// from what the client sent (model, size).
	if o.proto != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, observeCap))
		o.requestChunk(raw)
	}
	o.decide(store.InspectDecisionBlock, dec.Reason)
	style := o.errorStyle()
	o.setStatus(blockStatus(style))
	o.finish()
	writeBlock(w, style, dec.Message)
	return true
}

// safeAccess contains a panicking access check as an error.
func (p *Proxy) safeAccess(ctx context.Context, ap AccessPolicy, req AccessRequest) (dec PolicyDecision, err error) {
	defer func() {
		if v := recover(); v != nil {
			dec, err = PolicyDecision{}, errors.New("access check panicked")
		}
	}()
	dec, err = ap.Access(ctx, req)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return dec, err
}

// refuseUpgrade answers a request for a WebSocket with 426 where a check
// applies to the caller, and reports whether it did. Codex opens one first and
// goes on over plain HTTPS, which is checked, when it gets a 426 (openai/codex
// codex-rs/core/src/client.rs, FallbackToHttp). Others are relayed and
// recorded as not inspected.
func (p *Proxy) refuseUpgrade(w http.ResponseWriter, r *http.Request, o *observation) (answered bool) {
	applies := p.opts.Policy != nil
	if up, ok := p.opts.Policy.(UpgradePolicy); ok {
		ctx, cancel := context.WithTimeout(r.Context(), p.policyTimeout)
		defer cancel()
		var err error
		if applies, err = up.Applies(ctx, o.info.principal); err != nil {
			p.log.Warn("inspect proxy could not tell whether a policy applies to a WebSocket", "host", o.info.host,
				"user_id", o.info.principal.logID(), "error", err.Error(), "fail_open", p.opts.FailOpen)
			if p.opts.FailOpen {
				o.decide(store.InspectDecisionError, reasonUnavailable)
				return false
			}
			applies = true
		}
	}
	if !applies {
		o.decide("", reasonNotInspected)
		return false
	}
	o.decide("", reasonUpgradeRefused)
	o.setStatus(http.StatusUpgradeRequired)
	o.finish()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Upgrade", "HTTP/1.1")
	h.Set("Connection", "Upgrade")
	w.WriteHeader(http.StatusUpgradeRequired)
	_, _ = w.Write(blockBody(o.errorStyle(), "a WebSocket cannot be checked against your organization's security policy. Send the request over HTTPS instead."))
	return true
}

// checkPolicy runs the policy on a recognized request before anything is
// sent upstream. It buffers the body (up to policyBodyCap), puts the same
// bytes back on r for the relay, and reports whether the request was
// answered here (blocked or unreadable) instead of forwarded.
func (p *Proxy) checkPolicy(w http.ResponseWriter, r *http.Request, o *observation) (answered bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, policyBodyCap+1))
	if err != nil {
		// The client went away or sent a broken body; nothing was
		// forwarded and there is nothing to judge.
		o.requestChunk(raw)
		o.setStatus(http.StatusBadRequest)
		o.note("request_read_error")
		o.finish()
		http.Error(w, "Janus inspecting proxy: the request body could not be read", http.StatusBadRequest)
		return true
	}
	incomplete := len(raw) > policyBodyCap
	rest := r.Body
	if incomplete {
		// Forwarded in full if allowed: what was read, then the rest.
		r.Body = readCloser{io.MultiReader(bytes.NewReader(raw), rest), rest}
	} else {
		r.Body = readCloser{bytes.NewReader(raw), rest}
	}
	body, ok := decode(o.reqEncoding, raw)
	if !ok || incomplete {
		incomplete = true
	}
	if len(body) > policyBodyCap {
		body = body[:policyBodyCap]
		incomplete = true
	}
	info := o.proto.ParseRequest(o.reqHeader, o.path, body)

	ctx, cancel := context.WithTimeout(r.Context(), p.policyTimeout)
	defer cancel()
	dec, err := p.safeCheck(ctx, PolicyRequest{
		EventID: o.id, Principal: o.info.principal, Host: o.info.host,
		Provider: o.proto.Provider, Protocol: o.proto.Name, Model: info.Model,
		Body: body, Incomplete: incomplete,
	})
	if err != nil {
		if p.opts.FailOpen {
			p.log.Warn("inspect proxy policy check failed; forwarding (fail mode open)", "host", o.info.host,
				"user_id", o.info.principal.logID(), "error", err.Error())
			o.decide(store.InspectDecisionError, reasonUnavailable)
			return false
		}
		p.log.Warn("inspect proxy policy check failed; blocking (fail mode closed)", "host", o.info.host,
			"user_id", o.info.principal.logID(), "error", err.Error())
		dec = PolicyDecision{Block: true, Message: msgUnavailable, Reason: reasonUnavailable}
	}
	if !dec.Block {
		o.decide(store.InspectDecisionAllow, dec.Reason)
		return false
	}
	// Blocked: the upstream is never dialled. The request is recorded
	// from what the client sent.
	o.requestChunk(raw)
	o.decide(store.InspectDecisionBlock, dec.Reason)
	o.setStatus(blockStatus(o.proto.errors))
	o.finish()
	writeBlock(w, o.proto.errors, dec.Message)
	return true
}

// safeCheck contains a panicking policy as an error, so the fail mode
// decides instead of the connection dying.
func (p *Proxy) safeCheck(ctx context.Context, req PolicyRequest) (dec PolicyDecision, err error) {
	defer func() {
		if v := recover(); v != nil {
			dec, err = PolicyDecision{}, errors.New("policy check panicked")
		}
	}()
	dec, err = p.opts.Policy.Check(ctx, req)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return dec, err
}

type readCloser struct {
	io.Reader
	io.Closer
}
