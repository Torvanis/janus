// Package jsontext finds the text in a JSON document whatever its layout,
// and writes changed text back.
//
// The Security Gateway's checks read text. A request or reply reaches the
// gateway as JSON whose layout depends on the endpoint (chat messages, a
// Responses input, a prompt, an embeddings input, a provider's own format).
// Scanning the raw bytes misses text that JSON escaping disguises (a secret
// written with \u escapes) and cannot rewrite anything; reading only the
// layouts the gateway knows misses the rest. Parse decodes the document and
// lists every string value in it, so a check sees the text as the provider
// will and a redaction can replace exactly that value. In a tool's own data
// numbers and keys are listed too.
//
// A document is never re-encoded: Marshal replaces the bytes of the changed
// values and copies everything else as it came.
package jsontext

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text is one string value of a document, or a number in a tool's data.
type Text struct {
	// Path is the keys and array indexes that lead to the value.
	Path []string
	// Value is the decoded string.
	Value string
	// Role is the "role" of the nearest enclosing object that has one
	// ("user", "assistant", "system", "tool"), or "" when none does.
	Role string
	// Tool marks text inside a tool result (what a tool fed the model).
	Tool bool
	// Type is the "type" of the object the value sits in directly, or "".
	Type string
	// Number marks a number; Value is how it is written.
	Number bool
	// Message is the element of Doc.Messages the value belongs to, or -1.
	Message int

	in         *object
	direct     bool // a member of in, not an element of an array in it
	start, end int  // the value's bytes in the document, quotes included
	edited     bool
}

// Message is one element of the top-level "messages" array.
type Message struct {
	Role string
	in   *object
}

// Doc is a decoded document and its text.
type Doc struct {
	// Texts are the string values that are read, in document order.
	Texts []*Text
	// Media are the values taken for encoded media and not read. Their
	// Value is left empty.
	Media []*Text
	// Fixed are texts that are read but cannot be rewritten: the keys of a
	// tool's data and of a JSON schema (each distinct key once), and a role
	// the APIs do not define.
	Fixed []*Text
	// Tokens is the top-level key ("input" or "prompt") whose value holds
	// numbers: text already split into a model's tokens, which cannot be
	// read ("" when none does).
	Tokens string
	// Messages are the elements of the top-level "messages" array; Chat
	// says the document has one.
	Messages []Message
	Chat     bool
	// Repeated is a key that the top level, a message or a content part
	// has twice, ignoring case ("" when none does). Parsers disagree on
	// which copy counts, so what the provider reads cannot be known.
	Repeated string

	body    []byte
	top     map[string]string
	objects []*object
	keys    map[string]bool
	changed bool
}

// object is a JSON object and what its members say about the text in it.
type object struct {
	parent *object
	depth  int    // length of the path to it
	role   string // its own "role", then the inherited one
	system bool   // in a top-level member that holds the system prompt
	kind   string // its "type"
	tool   bool
	index  string // its own "index" number, "" when it has none
	// data marks a tool's own data (its arguments, its result) and schema a
	// JSON schema: their keys are a caller's words, not an API's, so every
	// key and value in them is read.
	data, schema bool
}

// Parse decodes a JSON object or array and lists its text. ok is false for
// anything else (not JSON, or a bare scalar).
func Parse(body []byte) (*Doc, bool) {
	p := parser{doc: &Doc{body: body, top: map[string]string{}}, message: -1}
	p.space()
	if p.pos >= len(body) || (body[p.pos] != '{' && body[p.pos] != '[') || !json.Valid(body) {
		return nil, false
	}
	p.value(nil, false)
	p.doc.resolve()
	return p.doc, true
}

// Set replaces a text's value in the document.
func (d *Doc) Set(t *Text, value string) {
	if t.Value == value {
		return
	}
	t.Value = value
	t.edited = true
	d.changed = true
}

// Around returns up to n bytes of the document as it came on each side of a
// text, its own quotes left out, and no more than belongs to it: not what is
// in an object that ended before it or begins after it.
func (d *Doc) Around(t *Text, n int) (before, after string) {
	if t.end == 0 {
		return "", ""
	}
	b, a := d.body[max(0, t.start-n):t.start], d.body[t.end:min(len(d.body), t.end+n)]
	b = b[bytes.LastIndexByte(b, '}')+1:]
	if i := bytes.IndexAny(a, "{}"); i >= 0 {
		a = a[:i]
	}
	return string(b), string(a)
}

// Changed reports whether any text was replaced.
func (d *Doc) Changed() bool { return d.changed }

// Marshal returns the document with the replaced texts written in; every
// other byte is the original's.
func (d *Doc) Marshal() ([]byte, error) {
	if !d.changed {
		return d.body, nil
	}
	out := make([]byte, 0, len(d.body))
	at := 0
	for _, t := range d.Texts {
		if !t.edited {
			continue
		}
		enc, err := Quote(t.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, d.body[at:t.start]...)
		out = append(out, enc...)
		at = t.end
	}
	return append(out, d.body[at:]...), nil
}

// Quote encodes a string as JSON without escaping HTML characters.
func Quote(s string) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Top returns a string or number member of the top-level object, or "".
func (d *Doc) Top(key string) string { return d.top[key] }

// Indexed is t's path with each array position replaced by the "index" the
// element itself carries, when it has one: the element's identity across the
// frames of a stream.
func (t *Text) Indexed() []string {
	out := append([]string(nil), t.Path...)
	for o := t.in; o != nil; o = o.parent {
		if o.index != "" && o.depth > 0 && isPosition(out[o.depth-1]) {
			out[o.depth-1] = o.index
		}
	}
	return out
}

// toolResultTypes are the "type" values of objects that hold a tool's
// output, across the provider layouts.
var toolResultTypes = map[string]bool{
	"tool_result": true, "function_call_output": true, "computer_call_output": true,
	"local_shell_call_output": true, "custom_tool_call_output": true, "mcp_call_output": true,
	"web_search_tool_result": true, "web_fetch_tool_result": true, "code_execution_tool_result": true,
	"functionResponse": true,
}

// step is one element of a path: a key, or a position in an array.
type step struct {
	key string
	pos int // -1 for a key
}

// parser walks a document json.Valid accepted, so it never meets a syntax
// error.
type parser struct {
	doc     *Doc
	pos     int
	path    []step
	message int
}

func (p *parser) space() {
	for p.pos < len(p.doc.body) {
		switch p.doc.body[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

// value reads the value at pos. in is the object it belongs to; direct says
// it is a member of in itself.
func (p *parser) value(in *object, direct bool) {
	switch p.doc.body[p.pos] {
	case '{':
		p.object(in)
	case '[':
		p.array(in)
	case '"':
		start := p.pos
		s := p.str()
		key := p.field()
		if s == "" {
			return
		}
		if direct && structural(key) && !in.reads(key) {
			if key == "role" && !knownRoles[s] {
				p.fixed(s, in, start, p.pos)
			}
			return
		}
		t := &Text{Path: p.steps(), Message: p.message, in: in, direct: direct, start: start, end: p.pos}
		if !holdsText(key) && Binary(s) {
			p.doc.Media = append(p.doc.Media, t)
			return
		}
		t.Value = s
		p.doc.Texts = append(p.doc.Texts, t)
	default:
		p.number(in, direct)
	}
}

// number reads a value that is not text. Numbers are read in a tool's data,
// and in the values a JSON schema lists (not its limits).
func (p *parser) number(in *object, direct bool) string {
	start := p.pos
	s := p.scalar()
	if s[0] != '-' && (s[0] < '0' || s[0] > '9') {
		return s
	}
	if len(p.path) > 1 && (p.path[0].key == "input" || p.path[0].key == "prompt") && p.inLists(1) {
		p.doc.Tokens = p.path[0].key
	}
	if in != nil && (in.data || (in.schema && schemaValues[p.field()])) {
		p.doc.Texts = append(p.doc.Texts, &Text{Path: p.steps(), Value: s, Number: true, Message: p.message, in: in, direct: direct, start: start, end: p.pos})
	}
	return s
}

// inLists reports that the path from step from on is only array positions.
func (p *parser) inLists(from int) bool {
	for _, s := range p.path[from:] {
		if s.pos < 0 {
			return false
		}
	}
	return true
}

func (p *parser) fixed(s string, in *object, start, end int) {
	if p.doc.keys[s] {
		return
	}
	if p.doc.keys == nil {
		p.doc.keys = map[string]bool{}
	}
	p.doc.keys[s] = true
	p.doc.Fixed = append(p.doc.Fixed, &Text{Path: p.steps(), Value: s, Message: p.message, in: in, start: start, end: end})
}

// reads reports that a key which names an identifier or an enumeration in an
// API is read in this object.
func (o *object) reads(key string) bool {
	return o != nil && (o.data || (o.schema && key != "type"))
}

// kindOf says whether the object at the parser's path begins a tool's data or
// a JSON schema.
func (p *parser) kindOf() (data, schema bool) {
	n := len(p.path)
	if n < 2 || p.path[n-1].pos >= 0 {
		return false, false
	}
	switch p.path[n-1].key {
	case "input", "arguments", "args":
		return true, false
	case "response":
		return p.path[n-2].key == "functionResponse" || p.path[n-2].key == "function_response", false
	case "parameters", "parametersJsonSchema", "parameters_json_schema", "input_schema", "inputSchema", "output_schema", "outputSchema",
		"schema", "responseSchema", "response_schema", "responseJsonSchema", "response_json_schema":
		return false, true
	}
	return false, false
}

// schemaValues are the keywords of a JSON schema that hold values a caller
// chose; its other numbers are limits.
var schemaValues = map[string]bool{"enum": true, "const": true, "default": true, "examples": true, "example": true}

// schemaWords are the keywords of a JSON schema itself.
var schemaWords = map[string]bool{"type": true, "properties": true, "required": true, "items": true, "description": true, "title": true,
	"enum": true, "const": true, "default": true, "examples": true, "format": true, "additionalProperties": true, "anyOf": true, "oneOf": true, "allOf": true}

// knownRoles are the roles the APIs define.
var knownRoles = map[string]bool{"user": true, "assistant": true, "system": true, "developer": true, "tool": true, "function": true, "model": true}

func (p *parser) scalar() string {
	start := p.pos
	for p.pos < len(p.doc.body) {
		switch p.doc.body[p.pos] {
		case ',', ']', '}', ' ', '\t', '\r', '\n':
			return string(p.doc.body[start:p.pos])
		}
		p.pos++
	}
	return string(p.doc.body[start:p.pos])
}

func (p *parser) str() string {
	body, start := p.doc.body, p.pos
	plain := true
	for p.pos++; body[p.pos] != '"'; p.pos++ {
		switch {
		case body[p.pos] == '\\':
			plain = false
			p.pos++
		case body[p.pos] >= utf8.RuneSelf:
			plain = false
		}
	}
	p.pos++
	raw := body[start:p.pos]
	if plain {
		return string(raw[1 : len(raw)-1])
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func (p *parser) object(parent *object) {
	o := &object{parent: parent, depth: len(p.path)}
	o.system = parent != nil && parent.depth == 0 && systemKeys[p.path[0].key]
	o.data, o.schema = p.kindOf()
	if parent != nil && (parent.data || parent.schema) {
		o.data, o.schema = parent.data, parent.schema
	}
	p.doc.objects = append(p.doc.objects, o)
	message := p.message
	if len(p.path) == 2 && p.path[1].pos >= 0 && strings.EqualFold(p.path[0].key, "messages") {
		p.message = len(p.doc.Messages)
		p.doc.Messages = append(p.doc.Messages, Message{in: o})
	}
	var seen map[string]bool
	if p.doc.Repeated == "" && p.turn() {
		seen = map[string]bool{}
	}
	p.pos++
	for p.space(); p.doc.body[p.pos] != '}'; p.space() {
		if p.doc.body[p.pos] == ',' {
			p.pos++
			continue
		}
		at := p.pos
		key := p.str()
		end := p.pos
		p.space()
		p.pos++ // the colon
		p.space()
		if seen != nil {
			if f := foldKey(key); seen[f] {
				p.doc.Repeated = key
				seen = nil
			} else {
				seen[f] = true
			}
		}
		if o.data || (o.schema && !schemaWords[key]) {
			p.fixed(key, o, at, end)
		}
		p.member(o, key)
	}
	p.pos++
	p.message = message
}

func (p *parser) member(o *object, key string) {
	start := p.pos
	p.path = append(p.path, step{key: key, pos: -1})
	switch c := p.doc.body[p.pos]; {
	case c == '"' && (key == "role" || key == "type" || o.depth == 0):
		s := p.str()
		switch key {
		case "role":
			o.role = s
		case "type":
			o.kind = s
		}
		if o.depth == 0 && len(s) <= topMax {
			p.doc.top[key] = s
		}
		p.pos = start
		p.value(o, true)
	case c == '"' || c == '{' || c == '[':
		if key == "functionResponse" {
			o.tool = true
		}
		if o.depth == 0 && c == '[' && strings.EqualFold(key, "messages") {
			p.doc.Chat = true
		}
		p.value(o, true)
	default:
		s := p.number(o, true)
		if key == "functionResponse" {
			o.tool = true
		}
		if key == "index" && isPosition(s) {
			o.index = s
		}
		if o.depth == 0 && len(s) <= topMax {
			p.doc.top[key] = s
		}
	}
	p.path = p.path[:len(p.path)-1]
}

// topMax bounds a value Top keeps: a type or an identifier, never a text.
const topMax = 256

func (p *parser) array(in *object) {
	p.pos++
	p.path = append(p.path, step{pos: 0})
	for p.space(); p.doc.body[p.pos] != ']'; p.space() {
		if p.doc.body[p.pos] == ',' {
			p.pos++
			p.path[len(p.path)-1].pos++
			continue
		}
		if len(p.path) == 2 && strings.EqualFold(p.path[0].key, "messages") && p.doc.body[p.pos] != '{' {
			p.doc.Messages = append(p.doc.Messages, Message{}) // keeps the positions
		}
		p.value(in, false)
	}
	p.pos++
	p.path = p.path[:len(p.path)-1]
}

// field is the key a value is written under; the elements of an array are
// under the array's key.
func (p *parser) field() string {
	for i := len(p.path) - 1; i >= 0; i-- {
		if p.path[i].pos < 0 {
			return p.path[i].key
		}
	}
	return ""
}

func (p *parser) steps() []string {
	out := make([]string, len(p.path))
	for i, s := range p.path {
		if s.pos < 0 {
			out[i] = s.key
		} else {
			out[i] = strconv.Itoa(s.pos)
		}
	}
	return out
}

// turn reports that the object being read is the document itself, a message
// or a content part: the objects whose keys an API defines. Tool arguments
// and JSON schemas are a caller's own data, where "id" and "ID" can both be
// real.
func (p *parser) turn() bool {
	n := len(p.path)
	if n != 0 && n != 2 && n != 4 {
		return false
	}
	if n >= 2 && (p.path[1].pos < 0 || !conversationKey(p.path[0].key)) {
		return false
	}
	return n < 4 || (p.path[3].pos >= 0 && (strings.EqualFold(p.path[2].key, "content") || strings.EqualFold(p.path[2].key, "parts")))
}

func conversationKey(key string) bool {
	return strings.EqualFold(key, "messages") || strings.EqualFold(key, "input") || strings.EqualFold(key, "contents")
}

// foldKey is key with every letter replaced by one form of it, so two keys
// that differ only in case are equal (the rule encoding/json matches by).
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		low := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			low = min(low, f)
		}
		return low
	}, key)
}

// systemKeys are the top-level members that hold the system prompt.
var systemKeys = map[string]bool{"instructions": true, "system": true, "systemInstruction": true, "system_instruction": true}

// resolve fills in what an object says about the text in it, once every
// object has been read whole ("role" may come after "content").
func (d *Doc) resolve() {
	for _, o := range d.objects {
		tool := o.tool
		if o.role != "" {
			tool = tool || o.role == "tool" || o.role == "function"
		} else if o.parent != nil {
			o.role = o.parent.role
			if o.system {
				o.role = "system"
			}
			tool = tool || o.parent.tool
		}
		o.tool = tool || toolResultTypes[o.kind]
	}
	for i := range d.Messages {
		if in := d.Messages[i].in; in != nil {
			d.Messages[i].Role = in.role
		}
	}
	for _, list := range [][]*Text{d.Texts, d.Media, d.Fixed} {
		for _, t := range list {
			if t.in != nil {
				t.Role, t.Tool = t.in.role, t.in.tool
				if t.direct {
					t.Type = t.in.kind
				}
			}
			if len(t.Path) > 0 && t.in != nil && t.in.depth == 0 && systemKeys[t.Path[0]] {
				t.Role = "system"
			}
		}
	}
}

// structural reports a key whose value is an identifier or an enumeration
// and never text: scanning it finds nothing a person wrote, and rewriting
// it would break the request (a redacted file id names no file).
func structural(key string) bool {
	switch key {
	case "id", "model", "type", "role", "object", "status", "signature", "encrypted_content", "system_fingerprint":
		return true
	}
	return strings.HasSuffix(key, "_id") || strings.HasSuffix(key, "_ids")
}

// holdsText reports a key whose value is always text: it is read however
// much it looks like encoded media.
func holdsText(key string) bool {
	switch key {
	case "text", "input", "prompt", "content", "system", "instructions", "arguments", "output":
		return true
	}
	return false
}

// binaryMin is the length from which an unbroken run of base64 characters
// is taken for encoded media, not text.
const binaryMin = 1024

// Binary reports a string that is encoded media from beginning to end (a
// data: URL, or a long unbroken base64 run such as an inline image or
// sound), which no text check can read. One character that is not base64
// makes the whole value text.
func Binary(s string) bool {
	if strings.HasPrefix(s, "data:") {
		if i := strings.Index(s[:min(len(s), 128)], ";base64,"); i >= 0 && isBase64(s[i+len(";base64,"):], true) {
			return true
		}
	}
	return len(s) >= binaryMin && isBase64(s, false)
}

// isBase64 reports whether s is only base64 characters. A data: URL may also
// be wrapped or percent-encoded.
func isBase64(s string, url bool) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/', c == '=', c == '-', c == '_':
		case url && (c == '%' || c == '\r' || c == '\n'):
		default:
			return false
		}
	}
	return true
}

func isPosition(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// At returns the path element at i, or "".
func (t *Text) At(i int) string {
	if i < 0 || i >= len(t.Path) {
		return ""
	}
	return t.Path[i]
}

// Index returns the path element at i as an array index, or -1.
func (t *Text) Index(i int) int {
	n, err := strconv.Atoi(t.At(i))
	if err != nil || n < 0 {
		return -1
	}
	return n
}
