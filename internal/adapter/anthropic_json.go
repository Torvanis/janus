package adapter

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

// Structured JSON output on Anthropic.
//
// Claude enforces a JSON schema sent as output_config.format
// (platform.claude.com/docs/en/build-with-claude/structured-outputs). It
// refuses a schema outside the subset it documents, which OpenAI clients do
// send (no additionalProperties:false, minimum, oneOf, …). Those requests
// keep what they always got: the schema as an instruction in the prompt.

// claudeOutputFormat returns the output_config.format for an OpenAI
// response_format, or nil when the schema must stay in the prompt: another
// kind of format, a model without structured outputs, a schema Claude would
// refuse, or a conversation that ends on an assistant turn (JSON outputs
// cannot continue a prefilled answer).
func claudeOutputFormat(model string, responseFormat json.RawMessage, messages []map[string]any) map[string]any {
	var format struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if len(responseFormat) == 0 || json.Unmarshal(responseFormat, &format) != nil || format.Type != "json_schema" {
		return nil
	}
	if !claudeStructuredOutputs(model) || !claudeTakesSchema(format.JSONSchema.Schema) {
		return nil
	}
	if n := len(messages); n > 0 && messages[n-1]["role"] == "assistant" {
		return nil
	}
	return map[string]any{"type": "json_schema", "schema": format.JSONSchema.Schema}
}

// claudeStructuredOutputs reports a model that takes output_config.format
// without a beta header: Claude 4.5 and later. Ids that are not Claude's
// (another vendor's Anthropic-compatible endpoint) are not assumed to.
func claudeStructuredOutputs(model string) bool {
	major, minor, ok := claudeVersion(model)
	return ok && (major > 4 || (major == 4 && minor >= 5))
}

// Anthropic's limits for Claude 5.5 and earlier; later models have no fixed
// number, so the same ones keep a schema on the safe side.
const (
	claudeMaxOptionalProperties = 24
	claudeMaxUnions             = 16
	claudeMaxStrictTools        = 20
)

var claudeStringFormats = map[string]bool{
	"date-time": true, "time": true, "date": true, "duration": true, "email": true,
	"hostname": true, "uri": true, "ipv4": true, "ipv6": true, "uuid": true,
}

// claudeHardPattern matches the regex features Claude's pattern keyword does
// not take: lookaround and other (?…) groups, word boundaries,
// backreferences, and counted repeats, which it takes only when simple.
var claudeHardPattern = regexp.MustCompile(`\(\?|\\[bB1-9]|\{`)

// claudeTakesSchema reports whether a schema stays inside the subset
// Anthropic documents (structured-outputs/schema-rules). When in doubt it
// says no.
func claudeTakesSchema(raw json.RawMessage) bool {
	_, _, ok := claudeSchemaCost(raw)
	return ok
}

// claudeSchemaCost is claudeTakesSchema with what the schema uses of the
// limits, which hold for all enforced schemas of a request together.
func claudeSchemaCost(raw json.RawMessage) (optional, unions int, ok bool) {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root["type"] != "object" {
		return 0, 0, false
	}
	c := claudeSchemaCheck{root: root, open: map[string]bool{}, done: map[string]bool{}}
	ok = c.schema(root) && c.optional <= claudeMaxOptionalProperties && c.unions <= claudeMaxUnions
	return c.optional, c.unions, ok
}

// claudeStrictTools marks the function tools the caller sent with strict:true
// (raw, in the order of tools) so Claude enforces their schema. A tool Claude
// would refuse as strict (its schema, or the request's limits) goes without,
// as every tool did before. outputFormat is the enforced answer format, which
// counts against the same limits.
func claudeStrictTools(model string, raw []json.RawMessage, tools []map[string]any, outputFormat map[string]any) {
	if !claudeStructuredOutputs(model) {
		return
	}
	optional, unions, strict := 0, 0, 0
	if schema, ok := outputFormat["schema"].(json.RawMessage); ok {
		optional, unions, _ = claudeSchemaCost(schema)
	}
	for i, tool := range tools {
		var asked struct {
			Function struct {
				Strict bool `json:"strict"`
			} `json:"function"`
		}
		if json.Unmarshal(raw[i], &asked) != nil || !asked.Function.Strict || strict == claudeMaxStrictTools {
			continue
		}
		schema, _ := tool["input_schema"].(json.RawMessage)
		o, u, ok := claudeSchemaCost(schema)
		if !ok || optional+o > claudeMaxOptionalProperties || unions+u > claudeMaxUnions {
			continue
		}
		optional, unions, strict = optional+o, unions+u, strict+1
		tool["strict"] = true
	}
}

// claudeJSONIsLast reports a request whose answer Claude enforces as JSON
// while it may run tools at the provider. The JSON is then the last text of
// the reply: an earlier text block holds what Claude wrote around a tool call
// (structured-outputs, "Server tools").
func claudeJSONIsLast(req *Request) bool {
	if !bytes.Contains(req.Body, []byte("json_schema")) {
		return false
	}
	sent, err := chatToMessages(req.Body)
	if err != nil {
		return false
	}
	var out struct {
		OutputConfig struct {
			Format json.RawMessage `json:"format"`
		} `json:"output_config"`
		Tools []struct {
			Type string `json:"type"` // function tools are sent without one
		} `json:"tools"`
	}
	if json.Unmarshal(sent, &out) != nil || len(out.OutputConfig.Format) == 0 {
		return false
	}
	for _, t := range out.Tools {
		if t.Type != "" {
			return true
		}
	}
	return false
}

type claudeSchemaCheck struct {
	root             map[string]any
	open, done       map[string]bool // $defs being walked, and walked
	optional, unions int
}

func (c *claudeSchemaCheck) schema(v any) bool {
	s, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for key, val := range s {
		if !c.keyword(s, key, val) {
			return false
		}
	}
	if s["type"] == nil && s["anyOf"] == nil && s["$ref"] == nil && s["enum"] == nil && s["const"] == nil {
		return false // says nothing about the value
	}
	if hasType(s["type"], "object") || s["properties"] != nil {
		if closed, ok := s["additionalProperties"].(bool); !ok || closed {
			return false
		}
		props, _ := s["properties"].(map[string]any)
		required, _ := s["required"].([]any)
		c.optional += max(0, len(props)-len(required))
	}
	return true
}

func (c *claudeSchemaCheck) keyword(s map[string]any, key string, val any) bool {
	switch key {
	case "title", "description", "default", "$schema", "$id", "$comment",
		"required", "additionalProperties", "minLength", "maxLength":
		return true // additionalProperties is checked with its object
	case "type":
		if list, ok := val.([]any); ok && len(list) > 1 {
			c.unions++
		}
		return true
	case "properties":
		return c.each(val)
	case "$defs", "definitions":
		// Walked where they are referenced; a definition nobody uses is
		// still sent, so it is checked too.
		defs, ok := val.(map[string]any)
		for name := range defs {
			ok = ok && c.ref("#/"+key+"/"+name)
		}
		return ok
	case "items":
		return c.schema(val)
	case "anyOf":
		for sibling := range s {
			switch sibling {
			case "anyOf", "title", "description", "default", "$defs", "definitions":
			default:
				return false
			}
		}
		c.unions++
		branches, ok := val.([]any)
		for _, b := range branches {
			ok = ok && c.schema(b)
		}
		return ok
	case "$ref":
		name, ok := val.(string)
		return ok && c.ref(name)
	case "enum":
		values, ok := val.([]any)
		for _, e := range values {
			ok = ok && isScalar(e)
		}
		return ok
	case "const":
		return isScalar(val)
	case "format":
		name, _ := val.(string)
		return claudeStringFormats[name]
	case "pattern":
		p, ok := val.(string)
		return ok && !claudeHardPattern.MatchString(p)
	case "minItems":
		n, ok := val.(float64)
		return ok && (n == 0 || n == 1)
	}
	return false
}

func (c *claudeSchemaCheck) each(v any) bool {
	m, ok := v.(map[string]any)
	for _, s := range m {
		ok = ok && c.schema(s)
	}
	return ok
}

// ref follows a reference to one of the schema's own definitions once. A
// definition that is still being walked refers to itself: recursion, which
// Claude refuses, like any reference that points elsewhere.
func (c *claudeSchemaCheck) ref(ref string) bool {
	if c.done[ref] {
		return true
	}
	group, name, ok := strings.Cut(strings.TrimPrefix(ref, "#/"), "/")
	if !ok || !strings.HasPrefix(ref, "#/") || (group != "$defs" && group != "definitions") || c.open[ref] {
		return false
	}
	defs, _ := c.root[group].(map[string]any)
	def, found := defs[name]
	if !found {
		return false
	}
	c.open[ref] = true
	ok = c.schema(def)
	delete(c.open, ref)
	c.done[ref] = ok
	return ok
}

func hasType(v any, name string) bool {
	if list, ok := v.([]any); ok {
		for _, t := range list {
			if t == name {
				return true
			}
		}
		return false
	}
	return v == name
}

func isScalar(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	}
	return true
}
