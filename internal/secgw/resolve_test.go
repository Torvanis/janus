package secgw

import (
	"testing"

	"github.com/torvanis/janus/internal/store"
)

func snapWith(policies []*store.SecgwPolicy, bindings []*store.SecgwBinding) *store.SecgwSnapshot {
	snap := &store.SecgwSnapshot{Policies: map[string]*store.SecgwPolicy{}, Bindings: bindings}
	for _, p := range policies {
		snap.Policies[p.ID] = p
	}
	return snap
}

func check(kind store.SecgwCheckKind, mode string) store.SecgwCheck {
	return store.SecgwCheck{Kind: kind, Enabled: true, Mode: mode, Fail: store.SecgwFailClosed, Direction: store.SecgwDirectionIngress}
}

func TestResolveEmptySnapshotIsNoop(t *testing.T) {
	eff := Resolve(&store.SecgwSnapshot{}, Subject{UserID: "u"})
	if !eff.Empty() {
		t.Fatalf("expected no checks, got %+v", eff.Checks)
	}
	if _, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); ok {
		t.Fatal("Has on empty effective")
	}
}

func TestResolveMostSpecificWins(t *testing.T) {
	org := &store.SecgwPolicy{ID: "p-org", Name: "org", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeBlock)}}
	grp := &store.SecgwPolicy{ID: "p-grp", Name: "grp", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeObserve)}}
	snap := snapWith([]*store.SecgwPolicy{org, grp}, []*store.SecgwBinding{
		{ID: "b-grp", PolicyID: "p-grp", ScopeType: store.SecgwScopeGroup, ScopeID: "g1"},
		{ID: "b-org", PolicyID: "p-org", ScopeType: store.SecgwScopeOrg},
	})
	// Non-mandatory org policy: the group relaxes it.
	eff := Resolve(snap, Subject{UserID: "u", GroupIDs: []string{"g1"}})
	c, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress)
	if !ok || c.Mode != store.SecgwModeObserve || c.BindingID != "b-grp" || c.Floor {
		t.Fatalf("group should override non-mandatory org: %+v", c)
	}
	// A user outside the group gets the org policy.
	eff = Resolve(snap, Subject{UserID: "u2"})
	c, _ = eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress)
	if c.Mode != store.SecgwModeBlock || c.BindingID != "b-org" {
		t.Fatalf("org policy expected: %+v", c)
	}
	if eff.Policy == nil || eff.Policy.ID != "p-org" {
		t.Fatalf("effective policy: %+v", eff.Policy)
	}
}

func TestResolveMandatoryFloorTightensNeverRelaxes(t *testing.T) {
	org := &store.SecgwPolicy{ID: "p-org", Name: "org", Enabled: true, Mandatory: true, Checks: []store.SecgwCheck{
		check(store.SecgwCheckSecrets, store.SecgwModeRedact),
		check(store.SecgwCheckPII, store.SecgwModeBlock),
	}}
	tokenPol := &store.SecgwPolicy{ID: "p-tok", Name: "tok", Enabled: true, Checks: []store.SecgwCheck{
		check(store.SecgwCheckSecrets, store.SecgwModeBlock), // tighten: allowed
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeObserve, Fail: store.SecgwFailOpen, Direction: store.SecgwDirectionIngress}, // relax: refused
		check(store.SecgwCheckShape, store.SecgwModeBlock), // add: allowed
	}}
	snap := snapWith([]*store.SecgwPolicy{org, tokenPol}, []*store.SecgwBinding{
		{ID: "b-org", PolicyID: "p-org", ScopeType: store.SecgwScopeOrg},
		{ID: "b-tok", PolicyID: "p-tok", ScopeType: store.SecgwScopeServiceToken, ScopeID: "svc1"},
	})
	eff := Resolve(snap, Subject{ServiceTokenID: "svc1"})

	sec, _ := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress)
	if sec.Mode != store.SecgwModeBlock || !sec.Floor || sec.BindingID != "b-tok" {
		t.Fatalf("tightening should apply and keep floor: %+v", sec)
	}
	pii, _ := eff.Has(store.SecgwCheckPII, store.SecgwDirectionIngress)
	if pii.Mode != store.SecgwModeBlock || pii.Fail != store.SecgwFailClosed || pii.BindingID != "b-org" {
		t.Fatalf("relaxation must be refused: %+v", pii)
	}
	if _, ok := eff.Has(store.SecgwCheckShape, store.SecgwDirectionIngress); !ok {
		t.Fatal("added check missing")
	}
	var refused *TraceEntry
	for i := range eff.Trace {
		if eff.Trace[i].Outcome == "overridden_by_mandatory" {
			refused = &eff.Trace[i]
		}
	}
	if refused == nil || refused.BindingID != "b-tok" || refused.Detail == "" {
		t.Fatalf("trace must name the refused relaxation: %+v", eff.Trace)
	}
	if eff.Policy.ID != "p-tok" {
		t.Fatalf("most specific policy owns request-level settings: %s", eff.Policy.ID)
	}
}

func TestResolveFloorProtectsAgainstDisableAndNarrowing(t *testing.T) {
	org := &store.SecgwPolicy{ID: "p-org", Name: "org", Enabled: true, Mandatory: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: store.SecgwModeBlock, Fail: store.SecgwFailClosed, Direction: store.SecgwDirectionBoth, HoldBytes: 512},
	}}
	model := &store.SecgwPolicy{ID: "p-m", Name: "m", Enabled: true, Checks: []store.SecgwCheck{
		{Kind: store.SecgwCheckSecrets, Enabled: false, Mode: store.SecgwModeBlock, Fail: store.SecgwFailClosed, Direction: store.SecgwDirectionIngress, HoldBytes: 64},
	}}
	snap := snapWith([]*store.SecgwPolicy{org, model}, []*store.SecgwBinding{
		{ID: "b-org", PolicyID: "p-org", ScopeType: store.SecgwScopeOrg},
		{ID: "b-m", PolicyID: "p-m", ScopeType: store.SecgwScopeModel, ScopeID: "m1"},
	})
	eff := Resolve(snap, Subject{UserID: "u", ModelID: "m1"})
	c, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionEgress)
	if !ok || !c.Enabled || c.Direction != store.SecgwDirectionBoth || c.HoldBytes != 512 {
		t.Fatalf("floor breached: %+v", c)
	}
}

func TestResolveDisabledPolicySkippedAndManagedScope(t *testing.T) {
	off := &store.SecgwPolicy{ID: "p-off", Name: "off", Enabled: false, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeBlock)}}
	mm := &store.SecgwPolicy{ID: "p-mm", Name: "mm", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckTerms, store.SecgwModeBlock)}}
	snap := snapWith([]*store.SecgwPolicy{off, mm}, []*store.SecgwBinding{
		{ID: "b-off", PolicyID: "p-off", ScopeType: store.SecgwScopeOrg},
		{ID: "b-mm", PolicyID: "p-mm", ScopeType: store.SecgwScopeManagedModel, ScopeID: "alias1"},
	})
	eff := Resolve(snap, Subject{UserID: "u", ManagedModelID: "alias1"})
	if _, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); ok {
		t.Fatal("disabled policy applied")
	}
	if _, ok := eff.Has(store.SecgwCheckTerms, store.SecgwDirectionIngress); !ok {
		t.Fatal("managed-model binding not applied")
	}
	if eff.Trace[0].Outcome != "skipped_disabled" {
		t.Fatalf("trace: %+v", eff.Trace)
	}
	// Egress-only check is not reported for ingress.
	eg := &store.SecgwPolicy{ID: "p-eg", Name: "eg", Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeRedact, Direction: store.SecgwDirectionEgress}}}
	snap = snapWith([]*store.SecgwPolicy{eg}, []*store.SecgwBinding{{ID: "b", PolicyID: "p-eg", ScopeType: store.SecgwScopeOrg}})
	eff = Resolve(snap, Subject{UserID: "u"})
	if _, ok := eff.Has(store.SecgwCheckPII, store.SecgwDirectionIngress); ok {
		t.Fatal("egress check reported on ingress")
	}
	if _, ok := eff.Has(store.SecgwCheckPII, store.SecgwDirectionEgress); !ok {
		t.Fatal("egress check missing on egress")
	}
}

// An upstream binding covers every model from that provider and sits
// between group and model in specificity: broader than one model, so a
// model binding still wins; narrower than a group, so it overrides one.
func TestResolveUpstreamScopeCoversEveryModelFromProvider(t *testing.T) {
	observe := &store.SecgwPolicy{ID: "obs", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeObserve)}}
	block := &store.SecgwPolicy{ID: "blk", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeBlock)}}
	redact := &store.SecgwPolicy{ID: "red", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeRedact)}}
	snap := snapWith([]*store.SecgwPolicy{observe, block, redact}, []*store.SecgwBinding{
		{ID: "b-grp", PolicyID: "obs", ScopeType: store.SecgwScopeGroup, ScopeID: "g1"},
		{ID: "b-up", PolicyID: "blk", ScopeType: store.SecgwScopeUpstream, ScopeID: "up-openai"},
		{ID: "b-model", PolicyID: "red", ScopeType: store.SecgwScopeModel, ScopeID: "m-gpt4"},
	})

	// Any model from up-openai gets the upstream policy over the group's.
	eff := Resolve(snap, Subject{UserID: "u", GroupIDs: []string{"g1"}, ModelID: "m-gpt35", UpstreamID: "up-openai"})
	if c, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); !ok || c.Mode != store.SecgwModeBlock || c.BindingID != "b-up" {
		t.Fatalf("upstream binding must beat group: %+v", c)
	}
	// A model binding is more specific than its upstream.
	eff = Resolve(snap, Subject{UserID: "u", GroupIDs: []string{"g1"}, ModelID: "m-gpt4", UpstreamID: "up-openai"})
	if c, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); !ok || c.Mode != store.SecgwModeRedact || c.BindingID != "b-model" {
		t.Fatalf("model binding must beat upstream: %+v", c)
	}
	// A model from a different provider is untouched by it.
	eff = Resolve(snap, Subject{UserID: "u", GroupIDs: []string{"g1"}, ModelID: "m-claude", UpstreamID: "up-anthropic"})
	if c, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); !ok || c.Mode != store.SecgwModeObserve || c.BindingID != "b-grp" {
		t.Fatalf("other provider must fall through to group: %+v", c)
	}
}

// Personal-subscription bindings apply only to traffic through a user's own
// plan; one provider beats "every provider"; a mandatory org floor still
// holds.
func TestResolvePersonalSubscriptionScope(t *testing.T) {
	floor := &store.SecgwPolicy{ID: "floor", Enabled: true, Mandatory: true, Checks: []store.SecgwCheck{check(store.SecgwCheckSecrets, store.SecgwModeRedact)}}
	observe := &store.SecgwPolicy{ID: "obs", Enabled: true, Checks: []store.SecgwCheck{check(store.SecgwCheckPII, store.SecgwModeObserve)}}
	block := &store.SecgwPolicy{ID: "blk", Enabled: true, Checks: []store.SecgwCheck{
		check(store.SecgwCheckPII, store.SecgwModeBlock), check(store.SecgwCheckSecrets, store.SecgwModeObserve)}}
	// Specific binding listed first: order in the snapshot must not matter.
	snap := snapWith([]*store.SecgwPolicy{floor, observe, block}, []*store.SecgwBinding{
		{ID: "b-xai", PolicyID: "blk", ScopeType: store.SecgwScopePersonalSubscription, ScopeID: "xai"},
		{ID: "b-any", PolicyID: "obs", ScopeType: store.SecgwScopePersonalSubscription, ScopeID: store.SecgwScopeAnyProvider},
		{ID: "b-org", PolicyID: "floor", ScopeType: store.SecgwScopeOrg},
	})

	eff := Resolve(snap, Subject{UserID: "u"})
	if _, ok := eff.Has(store.SecgwCheckPII, store.SecgwDirectionIngress); ok {
		t.Fatal("organization traffic must not pick up personal bindings")
	}
	eff = Resolve(snap, Subject{UserID: "u", PersonalProvider: "openai"})
	if c, ok := eff.Has(store.SecgwCheckPII, store.SecgwDirectionIngress); !ok || c.BindingID != "b-any" {
		t.Fatalf("every-provider binding: %+v", c)
	}
	eff = Resolve(snap, Subject{UserID: "u", PersonalProvider: "xai"})
	if c, ok := eff.Has(store.SecgwCheckPII, store.SecgwDirectionIngress); !ok || c.BindingID != "b-xai" || c.Mode != store.SecgwModeBlock {
		t.Fatalf("provider binding must beat every-provider: %+v", c)
	}
	if c, _ := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); c.Mode != store.SecgwModeRedact {
		t.Fatalf("mandatory floor relaxed by a personal binding: %+v", c)
	}
}

// off returns a switched-off section the way the policy editor saves it:
// every kind is listed, the ones the admin did not turn on carry
// Enabled=false (and the editor's default mode, observe).
func off(kind store.SecgwCheckKind) store.SecgwCheck {
	return store.SecgwCheck{Kind: kind, Enabled: false, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionIngress}
}

// Reported bug: an org floor with the secrets section switched off hid an
// upstream policy's secrets redaction, and explain showed secrets in
// observe mode even though no policy had it on.
func TestResolveSwitchedOffSectionNeverMasksAnotherPolicy(t *testing.T) {
	floor := &store.SecgwPolicy{ID: "p-floor", Name: "floor", Enabled: true, Mandatory: true, Checks: []store.SecgwCheck{
		off(store.SecgwCheckSecrets), off(store.SecgwCheckPII), check(store.SecgwCheckTerms, store.SecgwModeBlock),
	}}
	up := &store.SecgwPolicy{ID: "p-up", Name: "upstream", Enabled: true, Checks: []store.SecgwCheck{
		check(store.SecgwCheckSecrets, store.SecgwModeRedact), off(store.SecgwCheckPII), off(store.SecgwCheckTerms),
	}}
	snap := snapWith([]*store.SecgwPolicy{floor, up}, []*store.SecgwBinding{
		{ID: "b-floor", PolicyID: "p-floor", ScopeType: store.SecgwScopeOrg},
		{ID: "b-up", PolicyID: "p-up", ScopeType: store.SecgwScopeUpstream, ScopeID: "u1"},
	})
	eff := Resolve(snap, Subject{UserID: "u", UpstreamID: "u1"})
	sec, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress)
	if !ok || sec.Mode != store.SecgwModeRedact || sec.PolicyID != "p-up" || sec.Floor {
		t.Fatalf("upstream secrets redaction must apply under a floor that has secrets off: %+v ok=%v", sec, ok)
	}
	terms, ok := eff.Has(store.SecgwCheckTerms, store.SecgwDirectionIngress)
	if !ok || terms.PolicyID != "p-floor" || !terms.Floor {
		t.Fatalf("floor terms must still apply alongside: %+v ok=%v", terms, ok)
	}
	// A section no policy enabled is absent: not even observe.
	if c, ok := eff.Checks[store.SecgwCheckPII]; ok {
		t.Fatalf("switched-off pii must not appear in the effective set: %+v", c)
	}
	if len(eff.Checks) != 2 {
		t.Fatalf("want exactly secrets+terms, got %+v", eff.Checks)
	}
}

// Same bug without a floor: a more specific policy that has a section
// switched off must not remove a less specific policy's enabled check.
func TestResolveSwitchedOffSectionDoesNotOverrideLessSpecific(t *testing.T) {
	org := &store.SecgwPolicy{ID: "p-org", Name: "Secrets", Enabled: true, Checks: []store.SecgwCheck{
		check(store.SecgwCheckSecrets, store.SecgwModeRedact), off(store.SecgwCheckPromptInjection),
	}}
	up := &store.SecgwPolicy{ID: "p-up", Name: "Prompt Injection", Enabled: true, Checks: []store.SecgwCheck{
		off(store.SecgwCheckSecrets), check(store.SecgwCheckPromptInjection, store.SecgwModeObserve),
	}}
	snap := snapWith([]*store.SecgwPolicy{org, up}, []*store.SecgwBinding{
		{ID: "b-org", PolicyID: "p-org", ScopeType: store.SecgwScopeOrg},
		{ID: "b-up", PolicyID: "p-up", ScopeType: store.SecgwScopeUpstream, ScopeID: "u1"},
	})
	eff := Resolve(snap, Subject{UserID: "u", UpstreamID: "u1"})
	sec, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress)
	if !ok || sec.Mode != store.SecgwModeRedact || sec.PolicyID != "p-org" {
		t.Fatalf("org secrets redaction must survive a switched-off upstream section: %+v ok=%v", sec, ok)
	}
	if pi, ok := eff.Has(store.SecgwCheckPromptInjection, store.SecgwDirectionIngress); !ok || pi.PolicyID != "p-up" {
		t.Fatalf("upstream prompt injection must apply too: %+v ok=%v", pi, ok)
	}
	// The trace names what each policy contributed.
	got := map[string][]store.SecgwCheckKind{}
	for _, e := range eff.Trace {
		got[e.PolicyID] = e.Kinds
	}
	if len(got["p-org"]) != 1 || got["p-org"][0] != store.SecgwCheckSecrets || len(got["p-up"]) != 1 || got["p-up"][0] != store.SecgwCheckPromptInjection {
		t.Fatalf("trace kinds: %+v", got)
	}
	// Request-level settings follow the most specific CONTRIBUTING policy.
	if eff.Policy == nil || eff.Policy.ID != "p-up" {
		t.Fatalf("effective policy: %+v", eff.Policy)
	}
	// A more specific policy with every section off contributes nothing
	// and does not take over request-level settings.
	none := &store.SecgwPolicy{ID: "p-none", Name: "none", Enabled: true, Checks: []store.SecgwCheck{off(store.SecgwCheckSecrets)}}
	snap.Policies["p-none"] = none
	snap.Bindings = append(snap.Bindings, &store.SecgwBinding{ID: "b-none", PolicyID: "p-none", ScopeType: store.SecgwScopeServiceToken, ScopeID: "t1"})
	eff = Resolve(snap, Subject{ServiceTokenID: "t1", UpstreamID: "u1"})
	if _, ok := eff.Has(store.SecgwCheckSecrets, store.SecgwDirectionIngress); !ok || eff.Policy.ID != "p-up" {
		t.Fatalf("all-off token policy must not mask or own: %+v policy=%s", eff.Checks, eff.Policy.ID)
	}
}
