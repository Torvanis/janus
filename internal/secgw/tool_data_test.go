package secgw

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/secgw/jsontext"
	"github.com/torvanis/janus/internal/store"
)

func piiEngine(t *testing.T, mode string) (*Engine, *Effective) {
	t.Helper()
	eng, err := NewEngine(&store.SecgwSnapshot{
		Policies: map[string]*store.SecgwPolicy{"p": {ID: "p", Name: "p", Enabled: true, Checks: []store.SecgwCheck{
			{Kind: store.SecgwCheckPII, Enabled: true, Mode: mode, Direction: store.SecgwDirectionBoth}}}},
		Bindings: []*store.SecgwBinding{{ID: "b", PolicyID: "p", ScopeType: store.SecgwScopeOrg}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, eng.Resolve(Subject{})
}

// A match in a tool's number or identifier is redacted and the JSON stays
// valid; one in a key, which cannot be rewritten, blocks.
func TestToolDataIsRedactedOrBlocked(t *testing.T) {
	eng, eff := piiEngine(t, store.SecgwModeRedact)
	const value = `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"pay","input":{"card":4111111111111111,"owner_id":"bob@example.com","n":7}}]}]}`
	d, err := eng.Ingress(context.Background(), eff, Request{Body: []byte(value)})
	if err != nil || d.Action != store.SecgwActionRedacted || !json.Valid(d.Body) ||
		strings.Contains(string(d.Body), "4111111111111111") || strings.Contains(string(d.Body), "bob@") || !strings.Contains(string(d.Body), `"n":7}`) {
		t.Errorf("request: %s, body %s, %v", d.Action, d.Body, err)
	}
	const key = `{"content":[{"type":"tool_use","id":"t","name":"pay","input":{"bob@example.com":1}}]}`
	if d, _ := eng.Ingress(context.Background(), eff, Request{Body: []byte(`{"messages":[{"role":"assistant",` + key[1:] + `]}`)}); d.Action != store.SecgwActionBlocked {
		t.Errorf("request with a match in a key: %q, want blocked", d.Action)
	}
	if r := eng.Egress(eff, []byte(key)); r.Action != store.SecgwActionBlocked {
		t.Errorf("reply with a match in a key: %q, want blocked", r.Action)
	}
	if r := eng.Egress(eff, []byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"pay","args":{"card":4111111111111111}}}]}}]}`)); r.Action != store.SecgwActionRedacted || !json.Valid(r.Body) {
		t.Errorf("reply with a match in a number: %q %s", r.Action, r.Body)
	}
}

// Only a tool's data and schemas are read that way: an API's own identifiers,
// numbers and keywords, and a schema's limits, are left out.
func TestOnlyToolDataIsReadWhole(t *testing.T) {
	doc, ok := jsontext.Parse([]byte(`{"model":"m","seed":4111111111111111,"user_id":"u","input":[{"type":"function_call","call_id":"c","arguments":"{}"}],
	"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"id":{"type":"integer","maximum":4294967295,"enum":[7]}}}}}],
	"messages":[{"role":"user","content":"hi","tool_call_id":"x"}]}`))
	if !ok {
		t.Fatal("not read")
	}
	var texts, fixed []string
	for _, x := range doc.Texts {
		texts = append(texts, x.Value)
	}
	for _, x := range doc.Fixed {
		fixed = append(fixed, x.Value)
	}
	if got := strings.Join(texts, "|"); got != "{}|f|7|hi" {
		t.Errorf("texts read: %s", got)
	}
	if got := strings.Join(fixed, "|"); got != "id|maximum" {
		t.Errorf("keys read: %s", got)
	}
}
