package secgw

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// floorEngine is an engine with a mandatory organization policy and a team
// policy that observes, both with one check of the same kind.
func floorEngine(t *testing.T, kind store.SecgwCheckKind, org, team string) (*Engine, *Effective) {
	t.Helper()
	check := func(mode, options string) []store.SecgwCheck {
		return []store.SecgwCheck{{Kind: kind, Enabled: true, Mode: mode, Direction: store.SecgwDirectionIngress, Fail: store.SecgwFailClosed,
			ClassifierModelID: "guard", Options: json.RawMessage(options)}}
	}
	snap := &store.SecgwSnapshot{
		TermLists: []*store.SecgwTermList{
			{ID: "org-list", Name: "org-list", MatchMode: store.SecgwTermExact, Severity: "high", Terms: []string{"blueberry"}},
			{ID: "team-list", Name: "team-list", MatchMode: store.SecgwTermExact, Severity: "high", Terms: []string{"cranberry"}},
		},
		Policies: map[string]*store.SecgwPolicy{
			"org":  {ID: "org", Name: "org", Enabled: true, Mandatory: true, Checks: check(store.SecgwModeBlock, org)},
			"team": {ID: "team", Name: "team", Enabled: true, Checks: check(store.SecgwModeObserve, team)},
		},
		Bindings: []*store.SecgwBinding{{ID: "b1", PolicyID: "org", ScopeType: store.SecgwScopeOrg}, {ID: "b2", PolicyID: "team", ScopeType: store.SecgwScopeGroup, ScopeID: "g"}},
	}
	eng, err := NewEngine(snap, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, eng.Resolve(Subject{GroupIDs: []string{"g"}})
}

func floorBody(texts ...string) []byte {
	msgs := []map[string]string{}
	for _, s := range texts {
		msgs = append(msgs, map[string]string{"role": "user", "content": s})
	}
	b, _ := json.Marshal(map[string]any{"messages": msgs})
	return b
}

// A team policy adds to what a mandatory organization check looks for and
// takes nothing away. What it adds keeps its own mode, here observe.
func TestTeamPolicyAddsToAMandatoryCheck(t *testing.T) {
	const teamRule = `[[rules]]\nid = \"ticket\"\nregex = \"TICKET-[0-9]{4}\"\n`
	const orgRule = `[[rules]]\nid = \"badge\"\nregex = \"BADGE-[0-9]{4}\"\n`
	key := "AKIA" + "IOSFODNN7EXAMPLF"
	for _, c := range []struct {
		name      string
		kind      store.SecgwCheckKind
		org, team string
		blocked   []string
		observed  []string
		allowed   []string
		refused   string
	}{
		{"terms", store.SecgwCheckTerms, `{"term_list_ids":["org-list"]}`, `{"term_list_ids":["team-list"]}`, []string{"the blueberry plan"}, []string{"the cranberry plan"}, []string{"the apple plan"}, "org-list"},
		{"terms, every list", store.SecgwCheckTerms, `{}`, `{"term_list_ids":["team-list"]}`, []string{"the blueberry plan", "the cranberry plan"}, nil, []string{"the apple plan"}, "narrow"},
		{"personal data", store.SecgwCheckPII, `{"classes":["email"],"allow_bare_ssn":true}`, `{"classes":["ssn_us"]}`, []string{"write to bob@example.com"}, []string{"my number is 536-22-1234"}, []string{"hello", "my number is 536221234"}, "email"},
		{"secrets", store.SecgwCheckSecrets, `{"extra_rules_toml":"` + orgRule + `"}`, `{"disable_rules":["aws-access-key-id"],"extra_rules_toml":"` + teamRule + `"}`,
			[]string{"use " + key, "open BADGE-1234"}, []string{"close TICKET-1234"}, []string{"hello"}, "aws-access-key-id"},
		{"shape", store.SecgwCheckShape, `{"max_messages":2}`, `{"max_messages":500,"max_body_bytes":200}`, []string{"a|b|c"}, []string{strings.Repeat("long ", 60)}, []string{"a|b"}, "max_messages"},
	} {
		t.Run(c.name, func(t *testing.T) {
			eng, eff := floorEngine(t, c.kind, c.org, c.team)
			action := func(text string) string {
				d, err := eng.Ingress(context.Background(), eff, Request{Body: floorBody(strings.Split(text, "|")...)})
				if err != nil {
					t.Fatal(err)
				}
				return d.Action
			}
			for _, text := range c.blocked {
				if got := action(text); got != store.SecgwActionBlocked {
					t.Errorf("%q: action %q, want blocked; options in force %s", text, got, eff.Checks[c.kind].Options)
				}
			}
			for _, text := range c.observed {
				if got := action(text); got != store.SecgwActionObserved {
					t.Errorf("%q: action %q, want observed; options in force %s", text, got, eff.Checks[c.kind].Options)
				}
			}
			for _, text := range c.allowed {
				if got := action(text); got != "" {
					t.Errorf("%q is found; options in force %s", text, eff.Checks[c.kind].Options)
				}
			}
			if _, refused := floorOptions(c.kind, json.RawMessage(c.org), json.RawMessage(c.team)); !strings.Contains(refused, c.refused) {
				t.Errorf("the explanation %q does not name what was refused (%s)", refused, c.refused)
			}
		})
	}
}

// Thresholds take the lower value, a missing one being the classifier's
// default, and a classifier keeps the longer time to answer.
func TestTeamPolicyCannotLoosenAMandatoryClassifierCheck(t *testing.T) {
	for _, c := range []struct {
		org, team string
		def, want float64
		timeout   int64
	}{
		{`{"threshold":0.4,"timeout_ms":900}`, `{"threshold":0.99,"timeout_ms":1}`, 0.9, 0.4, 900},
		{`{"threshold":0.8}`, `{"threshold":0.5,"timeout_ms":600}`, 0.9, 0.5, 600},
		{``, `{"threshold":0.99,"timeout_ms":1}`, 0.9, 0.9, 250},
		{``, `{"threshold":0.7}`, 0.3, 0.3, 250},
		{`{"threshold":0.95}`, ``, 0.9, 0.9, 250},
	} {
		_, eff := floorEngine(t, store.SecgwCheckPromptInjection, c.org, c.team)
		check := eff.Checks[store.SecgwCheckPromptInjection]
		if got := thresholdIn(check.Options, c.def); got != c.want {
			t.Errorf("org %s, team %s: threshold %v, want %v", c.org, c.team, got, c.want)
		}
		if got := GuardTimeout(check).Milliseconds(); got != c.timeout {
			t.Errorf("org %s, team %s: timeout %d ms, want %d", c.org, c.team, got, c.timeout)
		}
	}
	_, eff := floorEngine(t, store.SecgwCheckImageSafety, `{"categories":["gore"],"threshold":0.3}`, `{"categories":["weapons"],"threshold":0.9}`)
	o := store.ParseImageSafetyOptions(eff.Checks[store.SecgwCheckImageSafety].Options)
	if joined := strings.Join(o.Categories, " "); !strings.Contains(joined, "gore") || !strings.Contains(joined, "weapons") || o.Threshold != 0.3 {
		t.Errorf("image safety in force: %+v", o)
	}
}

// One policy for requests and one for replies are a check on both.
func TestMandatoryAndTeamDirectionsAreCombined(t *testing.T) {
	prev := ResolvedCheck{SecgwCheck: store.SecgwCheck{Kind: store.SecgwCheckTerms, Enabled: true, Mode: store.SecgwModeBlock, Direction: store.SecgwDirectionIngress}, Floor: true}
	cand := prev
	cand.Direction = store.SecgwDirectionEgress
	if got, refused := tighten(prev, cand); got.Direction != store.SecgwDirectionBoth || refused != "" {
		t.Errorf("direction %q (%s), want both", got.Direction, refused)
	}
}
