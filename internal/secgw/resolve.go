// Package secgw is the Security Gateway: policy-driven ingress and egress
// filtering on the proxy path. This file resolves which checks apply to a
// request and where each one came from.
//
// Resolution walks bindings from least to most specific scope
// (org → group → model → managed_model → service_token) and merges per
// check kind, so several policies can apply to one request. Only ENABLED
// checks take part: a section an admin switched off contributes nothing —
// it neither runs nor hides the same kind from another policy. For an
// enabled kind, a later scope overrides an earlier one, EXCEPT that a check contributed by a Mandatory
// org-scope policy is a floor: later bindings may add checks or tighten
// mode/fail/hold, never relax or remove, and what each of them looks for
// keeps that policy's mode (parts.go). Every decision is recorded in a
// Trace so the admin UI can show why a check is on — precedence you cannot
// see is precedence you cannot audit.
package secgw

import (
	"encoding/json"
	"sort"

	"github.com/torvanis/janus/internal/store"
)

// Subject is everything about the caller and target the resolver may inspect.
type Subject struct {
	UserID         string
	ServiceTokenID string
	GroupIDs       []string
	ModelID        string
	ManagedModelID string
	// RouterID is the auto-routing router the caller addressed, when the
	// request came through one. Bindings on the router apply alongside
	// those on the alias or model its chosen route serves from.
	RouterID string
	// UpstreamID is the provider the resolved model belongs to, so one
	// binding can cover every model from that provider.
	UpstreamID string
	// PersonalProvider is set when the request goes through the caller's
	// own connected vendor plan ("xai"); empty for organization traffic.
	PersonalProvider string
}

// ResolvedCheck is a check plus its provenance.
type ResolvedCheck struct {
	store.SecgwCheck
	PolicyID   string `json:"policy_id"`
	PolicyName string `json:"policy_name"`
	BindingID  string `json:"binding_id"`
	ScopeType  string `json:"scope_type"`
	// Floor reports that this check is held by a mandatory org policy and
	// may only be tightened by more specific bindings.
	Floor bool `json:"floor"`
	// Parts are the policies' own checks when several are combined, the
	// strictest mode first; empty when one policy's check applies as it is.
	Parts []ResolvedCheck `json:"parts,omitempty"`
	// requests and replies combine the parts that look at that direction.
	requests, replies *ResolvedCheck
	// nth is the place of a part, from the least to the most specific.
	nth int
}

// TraceEntry records one binding's contribution.
type TraceEntry struct {
	BindingID  string `json:"binding_id"`
	PolicyID   string `json:"policy_id"`
	PolicyName string `json:"policy_name"`
	ScopeType  string `json:"scope_type"`
	ScopeID    string `json:"scope_id,omitempty"`
	// Outcome is one of: applied, skipped_disabled, overridden_by_mandatory
	// (with Detail naming the check and the relaxation that was refused).
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
	// Kinds lists the enabled checks this binding contributed (on an
	// applied entry), so the explain view shows what each policy adds.
	Kinds []store.SecgwCheckKind `json:"kinds,omitempty"`
}

// Effective is the merged check set for a subject.
type Effective struct {
	Checks map[store.SecgwCheckKind]ResolvedCheck `json:"checks"`
	Trace  []TraceEntry                           `json:"trace"`
	// Policy is the most specific policy that contributed an enabled
	// check, used for request-level settings (synthetic refusal shape,
	// capture config).
	Policy *store.SecgwPolicy `json:"-"`
}

// Empty reports that no check applies.
func (e *Effective) Empty() bool { return e == nil || len(e.Checks) == 0 }

// Has reports whether a check kind is enabled for the given direction. Where
// policies are combined it returns only what looks at that direction.
func (e *Effective) Has(kind store.SecgwCheckKind, direction string) (ResolvedCheck, bool) {
	if e == nil {
		return ResolvedCheck{}, false
	}
	c, ok := e.Checks[kind]
	if !ok || !c.Enabled {
		return ResolvedCheck{}, false
	}
	if !c.covers(direction) {
		return ResolvedCheck{}, false
	}
	if c.requests != nil || c.replies != nil {
		own := c.requests
		if direction == store.SecgwDirectionEgress {
			own = c.replies
		}
		if own == nil {
			return ResolvedCheck{}, false
		}
		return *own, true
	}
	return c, true
}

// Resolve computes the effective checks for sub over snap. It is pure and
// allocation-light; the snapshot is refreshed by the caller on the config
// cache cadence.
func Resolve(snap *store.SecgwSnapshot, sub Subject) *Effective {
	eff := &Effective{Checks: map[store.SecgwCheckKind]ResolvedCheck{}}
	if snap.Empty() {
		return eff
	}
	applicable := make([]*store.SecgwBinding, 0, 4)
	for _, b := range snap.Bindings {
		if bindingApplies(b, sub) {
			applicable = append(applicable, b)
		}
	}
	sort.SliceStable(applicable, func(i, j int) bool {
		ri, rj := store.SecgwScopeRank[applicable[i].ScopeType], store.SecgwScopeRank[applicable[j].ScopeType]
		if ri != rj {
			return ri < rj
		}
		// Within personal subscriptions, one provider is more specific
		// than every provider, so it applies later and wins.
		return applicable[i].ScopeID == store.SecgwScopeAnyProvider && applicable[j].ScopeID != store.SecgwScopeAnyProvider
	})
	parts := map[store.SecgwCheckKind][]ResolvedCheck{}
	for _, b := range applicable {
		p := snap.Policies[b.PolicyID]
		entry := TraceEntry{BindingID: b.ID, PolicyID: b.PolicyID, ScopeType: b.ScopeType, ScopeID: b.ScopeID}
		if p == nil {
			entry.Outcome = "skipped_missing_policy"
			eff.Trace = append(eff.Trace, entry)
			continue
		}
		entry.PolicyName = p.Name
		if !p.Enabled {
			entry.Outcome = "skipped_disabled"
			eff.Trace = append(eff.Trace, entry)
			continue
		}
		floor := p.Mandatory && b.ScopeType == store.SecgwScopeOrg
		entry.Outcome = "applied"
		for _, c := range p.Checks {
			// A switched-off section is absent, not "off wins": it must
			// neither run (not even observe) nor mask another policy's
			// enabled check of the same kind, nor relax a floor.
			if !c.Enabled {
				continue
			}
			entry.Kinds = append(entry.Kinds, c.Kind)
			cand := ResolvedCheck{SecgwCheck: c, PolicyID: p.ID, PolicyName: p.Name, BindingID: b.ID, ScopeType: b.ScopeType, Floor: floor}
			prev, exists := eff.Checks[c.Kind]
			if !exists || !prev.Floor {
				eff.Checks[c.Kind], parts[c.Kind] = cand, []ResolvedCheck{cand}
				continue
			}
			// prev is a floor: only tightening is allowed.
			merged, relaxed := tighten(prev, cand)
			cand.nth = len(parts[c.Kind])
			eff.Checks[c.Kind], parts[c.Kind] = merged, append(parts[c.Kind], cand)
			if relaxed != "" {
				eff.Trace = append(eff.Trace, TraceEntry{BindingID: b.ID, PolicyID: p.ID, PolicyName: p.Name, ScopeType: b.ScopeType, ScopeID: b.ScopeID,
					Outcome: "overridden_by_mandatory", Detail: string(c.Kind) + ": " + relaxed})
			}
		}
		// A floor also protects against REMOVAL: a later policy that omits
		// a floored kind, or lists it switched off, leaves it in place,
		// which the loop above guarantees by never deleting.
		if len(entry.Kinds) > 0 {
			eff.Policy = p
		}
		eff.Trace = append(eff.Trace, entry)
	}
	for kind, list := range parts {
		if len(list) > 1 {
			eff.Checks[kind] = combine(list)
		}
	}
	return eff
}

func bindingApplies(b *store.SecgwBinding, sub Subject) bool {
	switch b.ScopeType {
	case store.SecgwScopeOrg:
		return true
	case store.SecgwScopeGroup:
		for _, g := range sub.GroupIDs {
			if g == b.ScopeID {
				return true
			}
		}
		return false
	case store.SecgwScopeUpstream:
		return sub.UpstreamID != "" && sub.UpstreamID == b.ScopeID
	case store.SecgwScopeServiceToken:
		return sub.ServiceTokenID != "" && sub.ServiceTokenID == b.ScopeID
	case store.SecgwScopeModel:
		return sub.ModelID != "" && sub.ModelID == b.ScopeID
	case store.SecgwScopeManagedModel:
		return (sub.ManagedModelID != "" && sub.ManagedModelID == b.ScopeID) || (sub.RouterID != "" && sub.RouterID == b.ScopeID)
	case store.SecgwScopePersonalSubscription:
		return sub.PersonalProvider != "" && (b.ScopeID == store.SecgwScopeAnyProvider || b.ScopeID == sub.PersonalProvider)
	}
	return false
}

var modeRank = map[string]int{store.SecgwModeObserve: 0, store.SecgwModeRedact: 1, store.SecgwModeBlock: 2}

// tighten merges cand onto a floored prev. It returns the union of the two
// (see parts.go for what keeps whose mode) and a description of the first
// relaxation that was refused ("" when none).
func tighten(prev, cand ResolvedCheck) (ResolvedCheck, string) {
	// Resolve only passes enabled checks here, so a switched-off section
	// never reaches tighten: there is no "disable" to refuse.
	out := prev
	relaxed := ""
	if modeRank[cand.Mode] > modeRank[prev.Mode] {
		out.Mode = cand.Mode
		out.PolicyID, out.PolicyName, out.BindingID, out.ScopeType = cand.PolicyID, cand.PolicyName, cand.BindingID, cand.ScopeType
	} else if modeRank[cand.Mode] < modeRank[prev.Mode] && sameItems(prev.Kind, prev.Options, cand.Options) {
		relaxed = "cannot relax mode " + prev.Mode + " to " + cand.Mode
	}
	if cand.Fail == store.SecgwFailClosed && prev.Fail == store.SecgwFailOpen {
		out.Fail = store.SecgwFailClosed
	} else if cand.Fail == store.SecgwFailOpen && prev.Fail == store.SecgwFailClosed && relaxed == "" {
		relaxed = "cannot relax fail-closed to fail-open"
	}
	// Direction: "both" is a superset of either; widening is tightening.
	if cand.Direction != prev.Direction && prev.Direction != store.SecgwDirectionBoth {
		// Requests in one policy and replies in the other, or both.
		out.Direction = store.SecgwDirectionBoth
	} else if prev.Direction == store.SecgwDirectionBoth && cand.Direction != store.SecgwDirectionBoth && relaxed == "" {
		relaxed = "cannot narrow direction from both to " + cand.Direction
	}
	if cand.HoldBytes != prev.HoldBytes {
		// 0 is the default window, not a shorter one.
		held := func(n int) int {
			if n == 0 {
				return store.SecgwDefaultHoldBytes
			}
			return n
		}
		out.HoldBytes = max(held(prev.HoldBytes), held(cand.HoldBytes))
		if cand.HoldBytes != 0 && cand.HoldBytes < held(prev.HoldBytes) && relaxed == "" {
			relaxed = "cannot lower hold_bytes"
		}
	}
	// Options are combined: a more specific policy may add to what a floored
	// check looks for, never take away. It may change WHICH classifier backs
	// the check, but not whether the check runs.
	if prev.Kind != store.SecgwCheckContentSafety {
		merged, refused := floorOptions(prev.Kind, prev.Options, cand.Options)
		out.Options = merged
		if refused != "" && relaxed == "" {
			relaxed = refused
		}
	} else if len(cand.Options) > 0 {
		// content_safety categories are part of the floor: a team policy
		// may ADD hazard categories to a mandatory org set, never drop one.
		// Otherwise a group-scoped binding could quietly un-block S4.
		// A policy that asks by another method is asked separately.
		merged, dropped, _ := mergeCategories(prev.Options, cand.Options)
		if dropped != "" && relaxed == "" {
			relaxed = "cannot remove mandatory category " + dropped
		}
		out.Options = merged
	}
	// A decision guard's wider coverage (whole conversation, whole text) is
	// part of the floor too: a team policy cannot narrow it.
	if merged, narrowed := floorCoverage(prev.Options, out.Options); narrowed != "" {
		out.Options = merged
		if relaxed == "" {
			relaxed = narrowed
		}
	}
	if cand.ClassifierModelID != "" {
		out.ClassifierModelID = cand.ClassifierModelID
	}
	out.Floor = true
	return out, relaxed
}

// floorCoverage keeps a floor's wider decision-guard coverage (judge_scope
// conversation, long_text windows) on the merged options and reports the
// first narrowing it refused.
func floorCoverage(floor, merged json.RawMessage) (json.RawMessage, string) {
	var f, m GuardCoverage
	_ = json.Unmarshal(floor, &f)
	_ = json.Unmarshal(merged, &m)
	narrowed := ""
	var set map[string]any
	if f.JudgeScope == store.SecgwJudgeConversation && m.JudgeScope != store.SecgwJudgeConversation {
		narrowed = "cannot narrow judge_scope from conversation"
		set = map[string]any{"judge_scope": store.SecgwJudgeConversation}
	}
	if f.LongText == store.SecgwLongTextWindows && m.LongText != store.SecgwLongTextWindows {
		if narrowed == "" {
			narrowed = "cannot narrow long_text from windows"
		}
		if set == nil {
			set = map[string]any{}
		}
		set["long_text"] = store.SecgwLongTextWindows
	}
	if set == nil {
		return merged, ""
	}
	obj := map[string]any{}
	_ = json.Unmarshal(merged, &obj)
	for k, v := range set {
		obj[k] = v
	}
	out, _ := json.Marshal(obj)
	return out, narrowed
}

// ContentSafetyOptions is the content_safety check's kind-specific config.
type ContentSafetyOptions struct {
	// Categories are the S-codes that ENFORCE (block/observe per mode) with
	// the Llama Guard compatible method. A verdict naming only codes
	// outside this set is still recorded as observed so the admin can see
	// what the guard flagged, but never blocks. Empty means "every
	// category" — the safe default when an admin has not narrowed it.
	Categories []string `json:"categories"`
	TimeoutMs  int      `json:"timeout_ms,omitempty"`
	// Method is how the check asks: store.SecgwMethodCategories (security
	// categories, decision models only) or store.SecgwMethodLlamaGuard.
	// Empty is Llama Guard compatible, so checks saved before categories
	// existed behave exactly as before.
	Method string `json:"method,omitempty"`
	// Safety are the security category slugs a categories check asks.
	Safety []string `json:"safety,omitempty"`
	// Ask is store.SecgwAskTogether (one question, the default) or
	// store.SecgwAskSeparately (one yes/no question per category).
	Ask string `json:"ask,omitempty"`
}

// Enforces reports whether any of the verdict's codes is selected. An
// empty selection enforces everything.
func (o ContentSafetyOptions) Enforces(codes []string) bool {
	if len(o.Categories) == 0 {
		return len(codes) > 0
	}
	for _, c := range codes {
		for _, sel := range o.Categories {
			if c == sel {
				return true
			}
		}
	}
	return false
}

// methodOf normalizes a check's method: empty is Llama Guard compatible.
func methodOf(o ContentSafetyOptions) string {
	if o.Method == "" {
		return store.SecgwMethodLlamaGuard
	}
	return o.Method
}

// mergeCategories unions the floor's categories into the candidate's and
// reports the first floor category the candidate tried to drop. Non-
// category fields (timeout) follow the candidate. An EMPTY floor means
// "everything", which a candidate can only tighten to — never narrow.
//
// With security categories the union is of slugs. Options of a candidate
// that asks with a different method than the floor cannot be joined to it:
// the floor's stay as they are, and forced reports it.
func mergeCategories(floor, cand json.RawMessage) (merged json.RawMessage, dropped string, forced bool) {
	var f, c ContentSafetyOptions
	_ = json.Unmarshal(floor, &f)
	_ = json.Unmarshal(cand, &c)
	if methodOf(f) != methodOf(c) {
		if len(floor) == 0 {
			// A floor with no options at all is Llama Guard compatible
			// over every category.
			return json.RawMessage(`{"categories":null}`), "", true
		}
		return floor, "", true
	}
	if f.usesCategories() {
		have := map[string]bool{}
		for _, x := range c.Safety {
			have[x] = true
		}
		for _, x := range f.Safety {
			if !have[x] {
				if dropped == "" {
					dropped = x
				}
				have[x] = true
				c.Safety = append(c.Safety, x)
			}
		}
		if dropped == "" {
			return cand, "", false
		}
		out, _ := json.Marshal(c)
		return out, dropped, false
	}
	if len(f.Categories) == 0 {
		// Floor enforces all categories; the candidate cannot narrow it.
		if len(c.Categories) > 0 {
			c.Categories = nil
			out, _ := json.Marshal(c)
			return out, "(all categories are mandatory)", false
		}
		return cand, "", false
	}
	have := map[string]bool{}
	for _, x := range c.Categories {
		have[x] = true
	}
	if len(c.Categories) == 0 {
		// Candidate says "all": that is a superset, nothing dropped.
		return cand, "", false
	}
	for _, x := range f.Categories {
		if !have[x] {
			if dropped == "" {
				dropped = x
			}
			c.Categories = append(c.Categories, x)
		}
	}
	out, _ := json.Marshal(c)
	return out, dropped, false
}
