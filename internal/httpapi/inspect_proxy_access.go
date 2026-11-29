package httpapi

import (
	"context"
	"fmt"
	"strings"

	"github.com/torvanis/janus/internal/inspectproxy"
)

// Inspect proxy access reasons (inspect_proxy_event.policy_reason).
const (
	inspectReasonSubscriptionTools = "subscription_tools_blocked"
	inspectReasonChildSafety       = "child_safety"
)

// Access decides whether the caller may use AI tools signed in with a
// vendor subscription through the inspecting proxy at all. It refuses a
// person who is in any group set to block them, and every person Child
// Safety covers (switched on and assigned to them or to one of their
// teams), whatever their groups allow: a child is sent to Janus Chat or
// to a Janus key instead, where Child Safety applies to every turn. A
// refusal covers every request on a decrypted host, so nothing reaches
// the vendor. Service tokens belong to no group and no child, so they are
// never refused here.
//
// The refusal is recorded on the inspect_proxy_event row only (decision
// block, policy_reason subscription_tools_blocked or child_safety). No
// secgw_violation row is written: those record a content finding of a
// check (kind, policy, match), and this is a rule about who may use the
// path, not something found in the request.
func (p inspectPolicy) Access(ctx context.Context, req inspectproxy.AccessRequest) (inspectproxy.PolicyDecision, error) {
	s := p.s
	uid := req.Principal.UserID
	if uid == "" {
		return inspectproxy.PolicyDecision{}, nil
	}
	child, err := s.childCoveredForAccess(ctx, uid)
	if err != nil {
		return inspectproxy.PolicyDecision{}, fmt.Errorf("child safety coverage: %w", err)
	}
	if child {
		return inspectproxy.PolicyDecision{Block: true, Reason: inspectReasonChildSafety, Message: s.subscriptionToolsBlockedMessage()}, nil
	}
	blocked, err := s.Store.SubscriptionToolsBlockedFor(ctx, uid)
	if err != nil {
		return inspectproxy.PolicyDecision{}, err
	}
	if blocked {
		return inspectproxy.PolicyDecision{Block: true, Reason: inspectReasonSubscriptionTools, Message: s.subscriptionToolsBlockedMessage()}, nil
	}
	return inspectproxy.PolicyDecision{}, nil
}

// childCoveredForAccess reports whether Child Safety covers the user: it
// is switched on and assigned to them directly or through a live team.
// Unlike the content checks it does not wait for a safety model: turning
// a vendor tool off needs no classifier, so a parent half-way through
// setup already has it. Read from the cached Security Gateway snapshot;
// straight from the database when the snapshot cannot be built.
func (s *Server) childCoveredForAccess(ctx context.Context, userID string) (bool, error) {
	if eng, err := s.secgwEngine(ctx); err == nil && eng != nil {
		if snap := eng.Snapshot(); snap != nil && snap.Family != nil {
			f := snap.Family
			return f.Config != nil && f.Config.Enabled && f.Covered[userID] != nil, nil
		}
	}
	covered, err := s.Store.ChildCovered(ctx)
	if err != nil {
		return false, err
	}
	return covered[userID], nil
}

// subscriptionToolsBlockedMessage is what a refused person's tool shows
// after "Blocked by Janus: ": where to go instead. It names Janus pages
// only, never a key or a setting.
func (s *Server) subscriptionToolsBlockedMessage() string {
	base := strings.TrimRight(s.Config.PublicURL, "/")
	return "AI subscription tools are turned off for your account. Use Janus Chat at " + base +
		"/chat, or point your tool at Janus with a Janus API key (see " + base + "/docs/getting-started)."
}

var _ inspectproxy.AccessPolicy = inspectPolicy{}
