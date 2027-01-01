package httpapi

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/inspectproxy"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
)

// InspectProxyPolicy is the inspecting proxy's policy: the Security Gateway
// ingress checks /v1 runs, for the same person. The proxy forwards the
// client's own bytes or nothing, so a check that would redact on /v1
// blocks here.
func (s *Server) InspectProxyPolicy() inspectproxy.Policy { return inspectPolicy{s} }

type inspectPolicy struct{ s *Server }

// inspectViolationRecordTimeout bounds writing the violation rows of one
// proxied request.
const inspectViolationRecordTimeout = 5 * time.Second

// Check runs the caller's Security Gateway ingress checks on the whole
// request body (outsideContentCheck) and records what they found against
// the inspect_proxy_event.
func (p inspectPolicy) Check(ctx context.Context, req inspectproxy.PolicyRequest) (inspectproxy.PolicyDecision, error) {
	res, err := p.s.outsideContentCheck(ctx, outsideCheck{EventID: req.EventID, Principal: req.Principal, Body: req.Body,
		Incomplete: req.Incomplete,
		// Claude Code signed in to claude.ai writes that account's email
		// into the first user turn; it is not a PII finding there.
		ClientAccountContext: req.Protocol == "messages"})
	if err != nil {
		return inspectproxy.PolicyDecision{}, err
	}
	model := req.Model
	if model == "" {
		model = req.Host
	}
	p.s.recordOutsideViolations(ctx, store.SecgwSourceInspectProxy, req.EventID, req.Principal, model, res.Policy, res.Violations)
	return res.Decision, nil
}

// Applies reports whether any Security Gateway check covers the caller's
// requests (inspectproxy.UpgradePolicy).
func (p inspectPolicy) Applies(ctx context.Context, principal inspectproxy.Principal) (bool, error) {
	_, eff, err := p.s.outsideChecks(ctx, principal)
	return !eff.Empty(), err
}

// outsideChecks resolves the checks that cover a caller outside /v1. The
// result is nil when no policy is bound anywhere.
func (s *Server) outsideChecks(ctx context.Context, principal inspectproxy.Principal) (*secgw.Engine, *secgw.Effective, error) {
	eng, err := s.secgwEngine(ctx)
	if err != nil {
		// A policy that does not compile: /v1 fails closed on it; here the
		// caller's fail mode decides.
		return nil, nil, fmt.Errorf("security policy engine: %w", err)
	}
	if eng.Snapshot().Empty() {
		// No policy is bound anywhere: nothing to look up.
		return eng, nil, nil
	}
	sub := secgw.Subject{UserID: principal.UserID, ServiceTokenID: principal.ServiceTokenID}
	if sub.UserID != "" {
		if sub.GroupIDs, err = s.Store.GroupIDsForUser(ctx, sub.UserID); err != nil {
			return eng, nil, fmt.Errorf("groups of the caller: %w", err)
		}
	}
	return eng, eng.Resolve(sub), nil
}

// outsideCheck is content Janus did not relay through /v1 (a call the
// inspecting proxy holds, or a prompt or tool call a coding tool's
// built-in check sent) to judge with the caller's Security Gateway policy.
type outsideCheck struct {
	// EventID is the record the call is kept under; classifier calls and
	// violation rows point at it.
	EventID   string
	Principal inspectproxy.Principal
	// Body is a request body of any layout secgw reads (readRequest).
	Body []byte
	// Incomplete reports a body that could not be read in full.
	Incomplete           bool
	ClientAccountContext bool
}

// outsideResult is the outcome of outsideContentCheck. Violations carry
// their enforced action and still need recording (recordOutsideViolations).
type outsideResult struct {
	Decision   inspectproxy.PolicyDecision
	Policy     *store.SecgwPolicy
	Violations []secgw.Violation
}

// outsideContentCheck resolves the caller's effective checks (org, their
// groups, their service token; there is no Janus model or upstream) and
// runs secgw.Engine.Ingress on the body, which reads every string of any
// layout: Anthropic system and messages (tool_result blocks included),
// OpenAI chat and Responses input, Gemini contents. Hits in replayed
// history are enforced and recorded once, as on /v1. Nothing outside /v1
// rewrites content, so a check that would redact blocks instead. An error
// means the check could not be made; the caller's fail mode decides.
func (s *Server) outsideContentCheck(ctx context.Context, req outsideCheck) (outsideResult, error) {
	res := outsideResult{}
	eng, eff, err := s.outsideChecks(ctx, req.Principal)
	if err != nil {
		return res, err
	}
	if eff.Empty() {
		return res, nil
	}
	if req.Incomplete {
		// /v1 refuses a body it cannot inspect in full when a policy
		// applies; so does every path outside it, whatever the fail mode.
		res.Decision = inspectproxy.PolicyDecision{Block: true, Reason: "request_not_inspectable",
			Message: "the request could not be read in full for your organization's security policy (too large or an unsupported encoding)."}
		return res, nil
	}
	// Classifier calls made for this request carry its event id.
	ctx = context.WithValue(ctx, ctxRequestID, req.EventID)
	var user *store.User
	if req.Principal.UserID != "" {
		user = &store.User{ID: req.Principal.UserID}
	}
	ctx = s.withCallerRuns(ctx, store.UsageEvent{UserID: req.Principal.UserID, TokenID: req.Principal.TokenID, ServiceTokenID: req.Principal.ServiceTokenID}, user)
	dec, err := eng.Ingress(ctx, eff, secgw.Request{Body: req.Body, IsServiceToken: req.Principal.ServiceTokenID != "",
		ClientAccountContext: req.ClientAccountContext})
	if err != nil {
		return res, fmt.Errorf("security policy check: %w", err)
	}
	vs, kind := proxyEnforcement(dec)
	res.Policy, res.Violations = eff.Policy, vs
	if kind == "" {
		res.Decision = inspectproxy.PolicyDecision{Reason: observedKinds(vs)}
		return res, nil
	}
	reason := string(kind)
	if dec.ClassifierFailed {
		reason = "classifier_unavailable"
	}
	res.Decision = inspectproxy.PolicyDecision{Block: true, Reason: reason, Message: blockMessage(kind, dec.ClassifierFailed)}
	return res, nil
}

// proxyEnforcement applies the proxy's rule to an ingress decision: a
// redact-mode hit blocks, because the proxy never rewrites a request. It
// returns the violations with their recorded action and the kind that
// blocks ("" = forward).
func proxyEnforcement(dec secgw.Decision) ([]secgw.Violation, store.SecgwCheckKind) {
	vs := dec.Violations
	var kind store.SecgwCheckKind
	if dec.Action == store.SecgwActionBlocked {
		kind = dec.BlockKind
	}
	for i := range vs {
		// Ingress reports a redact-mode hit as "redacted", or as
		// "observed" when the body could not be rewritten; the mode of
		// the policy it belongs to is what counts.
		if vs[i].Mode == store.SecgwModeRedact &&
			(vs[i].Action == store.SecgwActionRedacted || vs[i].Action == store.SecgwActionObserved) {
			vs[i].Action = store.SecgwActionBlocked
			if kind == "" {
				kind = vs[i].Kind
			}
		}
	}
	if kind == "" && dec.Action == store.SecgwActionBlocked {
		kind = "policy"
	}
	return vs, kind
}

// blockMessage is the /v1 refusal text (ErrSecurityBlocked) with the check
// named, as /v1 names it in error.param. Never the matched text or rule.
func blockMessage(kind store.SecgwCheckKind, classifierFailed bool) string {
	msg := ErrSecurityBlocked(kind, classifierFailed).Message
	if kind != "" {
		msg += " (check: " + string(kind) + ")"
	}
	return msg
}

// observedKinds lists the kinds an allowed request matched in observe mode,
// e.g. "observed:pii,terms".
func observedKinds(vs []secgw.Violation) string {
	seen := map[string]bool{}
	for _, v := range vs {
		seen[string(v.Kind)] = true
	}
	if len(seen) == 0 {
		return ""
	}
	kinds := make([]string, 0, len(seen))
	for k := range seen {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	return "observed:" + strings.Join(kinds, ",")
}

// recordOutsideViolations writes the rows the /v1 path writes (same
// capture matrix, keyed match hash, metrics), marked with the path that
// found them (source) and pointing at that path's event through
// request_id. It runs before the caller is answered and is bounded, so the
// record exists when the client sees the block.
func (s *Server) recordOutsideViolations(ctx context.Context, source, eventID string, principal inspectproxy.Principal, model string, policy *store.SecgwPolicy, vs []secgw.Violation) {
	if len(vs) == 0 {
		return
	}
	captureOf := s.secgwCapture(ctx, policy)
	var encrypt func(string) (string, error)
	if s.Cipher != nil {
		encrypt = func(text string) (string, error) { return s.Cipher.Encrypt(text) }
	}
	rows := make([]*store.SecgwViolation, 0, len(vs))
	for _, v := range vs {
		if !v.Record {
			continue
		}
		row := v.ToStore(captureOf(v), encrypt, s.matchHashKey())
		row.RequestID, row.Source = eventID, source
		row.UserID, row.ServiceTokenID, row.ModelName = principal.UserID, principal.ServiceTokenID, model
		rows = append(rows, row)
	}
	if len(rows) > 0 {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inspectViolationRecordTimeout)
		defer cancel()
		if err := s.Store.InsertSecgwViolations(wctx, rows); err != nil {
			s.Logger.Error("persist violations", "error", err.Error(), "source", source, "event_id", eventID)
		}
	}
	if s.Metrics != nil {
		for _, v := range vs {
			s.Metrics.SecgwViolations.WithLabelValues(string(v.Kind), v.Action, v.Direction).Inc()
		}
	}
}
