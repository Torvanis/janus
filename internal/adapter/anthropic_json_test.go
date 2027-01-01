package adapter

import (
	"encoding/json"
	"strings"
	"testing"
)

func claudeJSONRequest(t *testing.T, model, schema, extra string) (config map[string]any, system string) {
	t.Helper()
	out, err := chatToMessages([]byte(`{"model":"` + model + `","messages":[{"role":"user","content":"x"}]` + extra +
		`,"response_format":{"type":"json_schema","json_schema":{"name":"a","strict":true,"schema":` + schema + `}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		System string         `json:"system"`
		Config map[string]any `json:"output_config"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	return m.Config, m.System
}

const plainSchema = `{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`

// Claude enforces the schema where it can; elsewhere the schema stays an
// instruction in the prompt, as before.
func TestClaudeEnforcesTheJSONSchema(t *testing.T) {
	for _, model := range []string{"claude-opus-5-6", "claude-sonnet-4-5-20250929", "claude-haiku-4-5"} {
		config, system := claudeJSONRequest(t, model, plainSchema, "")
		format, _ := config["format"].(map[string]any)
		if format["type"] != "json_schema" || format["schema"] == nil || system != "" {
			t.Errorf("%s: output_config %v, system %q", model, config, system)
		}
	}
	for _, model := range []string{"claude-3-7-sonnet-20250219", "claude-opus-4-1-20250805", "some-other-model"} {
		config, system := claudeJSONRequest(t, model, plainSchema, "")
		if config != nil || !strings.Contains(system, plainSchema) {
			t.Errorf("%s: output_config %v, system %q", model, config, system)
		}
	}
	config, _ := claudeJSONRequest(t, "claude-opus-5-6", plainSchema, `,"reasoning_effort":"high"`)
	if config["effort"] != "high" || config["format"] == nil {
		t.Errorf("effort and schema together: %v", config)
	}
	// An answer the caller started cannot be continued with a schema.
	config, system := claudeJSONRequest(t, "claude-opus-4-5", plainSchema, `,"messages":[{"role":"user","content":"x"},{"role":"assistant","content":"{"}]`)
	if config != nil || system == "" {
		t.Errorf("prefilled answer: %v, %q", config, system)
	}
}

// A schema outside the documented subset would be refused with a 400, so it
// is not sent as one.
func TestClaudeSchemaSubset(t *testing.T) {
	object := func(props string) string {
		return `{"type":"object","properties":{"a":` + props + `},"required":["a"],"additionalProperties":false}`
	}
	for schema, want := range map[string]bool{
		plainSchema: true,
		object(`{"type":["string","null"],"description":"d"}`):                                                                            true,
		object(`{"anyOf":[{"type":"string","format":"date"},{"type":"null"}]}`):                                                           true,
		object(`{"type":"array","items":{"type":"integer","enum":[1,2]},"minItems":1}`):                                                   true,
		object(`{"type":"string","pattern":"^[a-z]+$"}`):                                                                                  true,
		object(`{"$ref":"#/$defs/n"}`)[:len(object(`{"$ref":"#/$defs/n"}`))-1] + `,"$defs":{"n":{"type":"string"}}}`:                      true,
		object(`{"$ref":"#/$defs/n"}`)[:len(object(`{"$ref":"#/$defs/n"}`))-1] + `,"$defs":{"n":` + object(`{"$ref":"#/$defs/n"}`) + `}}`: false,
		object(`{"$ref":"#"}`):                                   false,
		object(`{"$ref":"https://example.com/s.json"}`):          false,
		`{"type":"object","properties":{"a":{"type":"string"}}}`: false,
		object(`{"type":"object","additionalProperties":true}`):  false,
		object(`{"type":"integer","minimum":1}`):                 false,
		object(`{"type":"array","items":{},"minItems":2}`):       false,
		object(`{"oneOf":[{"type":"string"}]}`):                  false,
		object(`{"type":"string","anyOf":[{"type":"string"}]}`):  false,
		object(`{"type":"string","format":"phone"}`):             false,
		object(`{"type":"string","pattern":"(?=x)y"}`):           false,
		object(`{"type":"string","pattern":"\\bword"}`):          false,
		object(`{"type":"string","nullable":true}`):              false,
		object(`{"description":"anything"}`):                     false,
		object(`true`):                                           false,
		`{"type":"array","items":{"type":"string"}}`:             false,
		``: false,
	} {
		if got := claudeTakesSchema([]byte(schema)); got != want {
			t.Errorf("%s: %v, want %v", schema, got, want)
		}
	}
	many := make([]string, 25)
	for i := range many {
		many[i] = `"p` + strings.Repeat("x", i) + `":{"type":"string"}`
	}
	if claudeTakesSchema([]byte(`{"type":"object","additionalProperties":false,"properties":{` + strings.Join(many, ",") + `}}`)) {
		t.Error("25 optional properties are over Claude's limit of 24")
	}
}
