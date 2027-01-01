package secgw

import (
	"encoding/json"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// How much of the end of a growing text may still become a match.
func TestUnfinished(t *testing.T) {
	engine := func(mode string, kinds ...store.SecgwCheckKind) (*Engine, *Effective) {
		t.Helper()
		p := &store.SecgwPolicy{ID: "p", Name: "p", Enabled: true}
		for _, k := range kinds {
			c := store.SecgwCheck{Kind: k, Enabled: true, Mode: mode, Direction: store.SecgwDirectionBoth}
			if k == store.SecgwCheckTerms {
				c.Options = json.RawMessage(`{"term_list_ids":["l","f"]}`)
			}
			p.Checks = append(p.Checks, c)
		}
		snap := snapWith([]*store.SecgwPolicy{p}, []*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}})
		snap.TermLists = []*store.SecgwTermList{
			{ID: "l", Name: "l", MatchMode: store.SecgwTermExact, Terms: []string{"Project Falcon launch"}},
			{ID: "f", Name: "f", MatchMode: store.SecgwTermFuzzy, Terms: []string{"blue heron"}}}
		eng, err := NewEngine(snap, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return eng, eng.Resolve(Subject{})
	}
	for _, tc := range []struct {
		kind store.SecgwCheckKind
		text string
		want string // what waits
	}{
		{store.SecgwCheckTerms, "All about project ", "project "},
		{store.SecgwCheckTerms, "All about project falcon ", "project falcon "},
		{store.SecgwCheckTerms, "All about project plans ", ""},
		{store.SecgwCheckTerms, "All about projects", "projects"},
		{store.SecgwCheckTerms, "It is a Blu3 - ", "Blu3 - "},
		{store.SecgwCheckPII, "Call me on 555 01 ", "555 01 "},
		{store.SecgwCheckPII, "Call me on 555 01 today ", ""},
		{store.SecgwCheckSecrets, "the key is sk-abc", "sk-abc"},
		{store.SecgwCheckSecrets, "the key is ", ""},
	} {
		eng, eff := engine(store.SecgwModeBlock, tc.kind)
		if n := eng.Unfinished(eff, store.SecgwDirectionEgress, tc.text); tc.text[len(tc.text)-n:] != tc.want {
			t.Errorf("%s %q: %q waits, want %q", tc.kind, tc.text, tc.text[len(tc.text)-n:], tc.want)
		}
	}
	eng, eff := engine(store.SecgwModeObserve, store.SecgwCheckTerms, store.SecgwCheckPII, store.SecgwCheckSecrets)
	if n := eng.Unfinished(eff, store.SecgwDirectionEgress, "about project "); n != 0 || eff.BlocksText(store.SecgwDirectionEgress) {
		t.Errorf("a check that only reports holds %d bytes", n)
	}
	var none *Effective
	if none.BlocksText(store.SecgwDirectionEgress) {
		t.Error("no policy blocks text")
	}
}
