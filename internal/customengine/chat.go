package customengine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
)

// Chat (POST /v1/chat/completions) through a template: the conversation
// goes out as {{messages}} (the OpenAI messages, content as text) or
// {{prompt_text}} (the conversation rendered as one prompt in the
// section's chat_format), and the reply is read with a text result, an
// optional finish path and usage paths. A section may also describe how
// the engine streams (Stream): Server-Sent Events or newline-delimited
// JSON, each event read with a delta path, a finish path and a done
// marker. Everything here is pure; the gateway does the HTTP
// (internal/httpapi/custom_engine_chat.go).

// Chat formats (Section.ChatFormat) for {{prompt_text}}.
const (
	ChatFormatPlain  = "plain"
	ChatFormatChatML = "chatml"
)

// Stream formats (Stream.Format).
const (
	StreamSSE    = "sse"
	StreamNDJSON = "ndjson"
	StreamNone   = "none"
)

// Chat usage units (Section.Usage and Stream.Usage keys).
const (
	UsagePromptTokens     = "prompt_tokens"
	UsageCompletionTokens = "completion_tokens"
)

// Finish reasons a reply can end with.
const (
	FinishStop          = "stop"
	FinishLength        = "length"
	FinishContentFilter = "content_filter"
)

// FinishReasons are the values finish_map may map to.
var FinishReasons = []string{FinishStop, FinishLength, FinishContentFilter}

// Stream describes how an engine streams a chat reply.
type Stream struct {
	// Format is sse, ndjson or none (the engine does not stream; a caller
	// that asks for a stream gets the whole reply as one).
	Format string `json:"format"`
	// Path, when set, replaces the request path for a streamed call (for
	// example /generate_stream).
	Path string `json:"path,omitempty"`
	// Body is merged into the request body (top-level keys) for a
	// streamed call, for example {"stream": true}.
	Body map[string]any `json:"body,omitempty"`
	// Delta is the JSONPath of the new text in one event.
	Delta string `json:"delta,omitempty"`
	// Finish is the JSONPath of the finish reason in an event (mapped
	// with the section's response.finish_map).
	Finish string `json:"finish,omitempty"`
	// Done is a marker payload that ends the stream, for example [DONE].
	Done string `json:"done,omitempty"`
	// DonePath is a JSONPath that is true on the last event (Ollama's
	// $.done).
	DonePath string `json:"done_path,omitempty"`
	// Usage maps prompt_tokens and completion_tokens to JSONPaths read on
	// the events (the last value wins). Empty: the section's usage paths.
	Usage map[string]string `json:"usage,omitempty"`
	// Error is a JSONPath of an error message inside an event.
	Error string `json:"error,omitempty"`
	// Always says the engine only answers streaming: a caller that asks
	// for one JSON reply gets the stream folded into it.
	Always bool `json:"always,omitempty"`
}

// Streams reports a stream format Janus reads (sse or ndjson).
func (st *Stream) Streams() bool {
	return st != nil && (st.Format == StreamSSE || st.Format == StreamNDJSON)
}

// StreamSection is the section to render for a streamed call: the stream
// path and body overrides applied to a copy. The section itself when it
// does not stream.
func (s *Section) StreamSection() *Section {
	if s == nil || !s.Stream.Streams() {
		return s
	}
	c := *s
	if s.Stream.Path != "" {
		c.Request.Path = s.Stream.Path
	}
	if len(s.Stream.Body) > 0 {
		body, _ := c.Request.Body.(map[string]any)
		merged := make(map[string]any, len(body)+len(s.Stream.Body))
		maps.Copy(merged, body)
		maps.Copy(merged, s.Stream.Body)
		c.Request.Body = merged
	}
	return &c
}

// ChatMessage is one conversation turn as text.
type ChatMessage struct {
	Role    string
	Content string
}

// RenderTranscript writes a conversation as one prompt ending where the
// assistant's reply starts. plain: "System: …\nUser: …\nAssistant:";
// chatml: <|im_start|>role\n…<|im_end|> blocks then <|im_start|>assistant.
func RenderTranscript(messages []ChatMessage, format string) string {
	var b strings.Builder
	if format == ChatFormatChatML {
		for _, m := range messages {
			b.WriteString("<|im_start|>" + roleOf(m.Role) + "\n" + m.Content + "<|im_end|>\n")
		}
		b.WriteString("<|im_start|>assistant\n")
		return b.String()
	}
	for _, m := range messages {
		role := roleOf(m.Role)
		b.WriteString(strings.ToUpper(role[:1]) + role[1:] + ": " + m.Content + "\n")
	}
	b.WriteString("Assistant:")
	return b.String()
}

func roleOf(r string) string {
	r = strings.ToLower(strings.TrimSpace(r))
	switch r {
	case "":
		return "user"
	case "developer":
		return "system"
	}
	return r
}

// MapFinish turns an engine's finish value into stop, length or
// content_filter: the template's map first, then common spellings; stop
// when unknown or empty.
func MapFinish(raw string, m map[string]string) string {
	raw = strings.TrimSpace(raw)
	if v, ok := m[raw]; ok && v != "" {
		return v
	}
	switch strings.ToLower(raw) {
	case "length", "max_tokens", "max_length", "max_new_tokens", "limit", "token_limit", "max_tokens_reached":
		return FinishLength
	case "content_filter", "safety", "filtered":
		return FinishContentFilter
	}
	return FinishStop
}

// ChatReply is what a buffered chat answer holds.
type ChatReply struct {
	Text string
	// Finish is the engine's raw finish value ("" when not given).
	Finish string
	// PromptTokens and CompletionTokens are nil when the engine did not
	// report them.
	PromptTokens, CompletionTokens *int64
}

// ParseChatReplyBody reads a buffered chat answer. A text result without
// a path takes the whole answer (JSON string or plain text).
func ParseChatReplyBody(body []byte, sec *Section) (ChatReply, error) {
	doc, err := DecodeJSON(body)
	if err != nil {
		if sec.Response.Result.Path == "" {
			return ChatReply{Text: string(body)}, nil
		}
		return ChatReply{}, fmt.Errorf("the answer is not JSON")
	}
	return ParseChatReply(doc, sec)
}

// ParseChatReply reads a decoded buffered chat answer.
func ParseChatReply(doc any, sec *Section) (ChatReply, error) {
	var out ChatReply
	path := sec.Response.Result.Path
	if path == "" {
		s, ok := doc.(string)
		if !ok {
			return out, fmt.Errorf("the answer is JSON but the template gives no path to the reply text")
		}
		out.Text = s
	} else {
		text, found, err := stringAt(doc, path)
		if err != nil {
			return out, err
		}
		if !found {
			if msg, ok := ExtractString(doc, sec.Response.Error); ok && sec.Response.Error != "" {
				return out, errors.New(msg)
			}
			return out, fmt.Errorf("the answer has no text at %s", path)
		}
		out.Text = text
	}
	out.Finish, _ = ExtractString(doc, sec.Response.Finish)
	out.PromptTokens, out.CompletionTokens = chatUsage(doc, sec.Usage)
	return out, nil
}

// stringAt reads the text at a path; an empty string is found.
func stringAt(doc any, path string) (string, bool, error) {
	p, err := Compile(path)
	if err != nil {
		return "", false, err
	}
	v, ok := p.GetOne(doc)
	if !ok || v == nil {
		return "", false, nil
	}
	switch x := v.(type) {
	case string:
		return x, true, nil
	case json.Number, float64, bool:
		return stringify(x), true, nil
	}
	return "", false, fmt.Errorf("the value at %s is not text", path)
}

func chatUsage(doc any, paths map[string]string) (in, out *int64) {
	read := func(unit string) *int64 {
		if f, ok := ExtractNumber(doc, paths[unit]); ok && f >= 0 {
			n := int64(f)
			return &n
		}
		return nil
	}
	return read(UsagePromptTokens), read(UsageCompletionTokens)
}

// ChatEvent is what one streamed event says.
type ChatEvent struct {
	Delta string
	// Finish is the engine's raw finish value ("" when the event has
	// none).
	Finish string
	// Done reports the last event (the done marker or done_path true).
	Done bool
	// Error is an error message the event carries.
	Error string
	// PromptTokens and CompletionTokens are nil when the event has none.
	PromptTokens, CompletionTokens *int64
}

// ParseChatEvent reads one streamed line: an SSE line (only data: lines
// carry events; event:, id:, retry:, comments and blank lines are not
// events) or one NDJSON line. ok is false for lines that are no event.
// usage is the section's usage paths, used when the stream names none.
func ParseChatEvent(line []byte, st *Stream, usage map[string]string) (ev ChatEvent, ok bool, err error) {
	payload := bytes.TrimSpace(line)
	if len(payload) == 0 || st == nil {
		return ev, false, nil
	}
	if st.Format == StreamSSE {
		rest, isData := bytes.CutPrefix(payload, []byte("data:"))
		if !isData {
			return ev, false, nil
		}
		payload = bytes.TrimSpace(rest)
		if len(payload) == 0 {
			return ev, false, nil
		}
	}
	if st.Done != "" && string(payload) == st.Done {
		return ChatEvent{Done: true}, true, nil
	}
	doc, derr := DecodeJSON(payload)
	if derr != nil {
		return ev, false, fmt.Errorf("a streamed event is not JSON: %s", truncate(string(payload), 120))
	}
	if st.Error != "" {
		if msg, found := ExtractString(doc, st.Error); found {
			ev.Error = msg
		}
	}
	if st.Delta != "" {
		text, _, perr := stringAt(doc, st.Delta)
		if perr != nil {
			return ev, false, perr
		}
		ev.Delta = text
	}
	ev.Finish, _ = ExtractString(doc, st.Finish)
	if st.DonePath != "" {
		if p, cerr := Compile(st.DonePath); cerr == nil {
			if v, found := p.GetOne(doc); found {
				switch x := v.(type) {
				case bool:
					ev.Done = x
				case string:
					ev.Done, _ = strconv.ParseBool(x)
				}
			}
		}
	}
	paths := st.Usage
	if len(paths) == 0 {
		paths = usage
	}
	ev.PromptTokens, ev.CompletionTokens = chatUsage(doc, paths)
	return ev, true, nil
}

// validateChat checks a chat section's chat parts.
func (v *validator) chat(t *Template, s *Section, at string) {
	placed := s.Placed()
	if !placed[PhMessages] && !placed[PhPromptText] {
		v.fail(at, "place {{messages}} or {{prompt_text}}: the conversation must go somewhere")
	}
	if placed[PhImages] && !hasModality(t.Modalities.In, "image") {
		v.fail(at, "{{images}} is placed but the modalities do not take image input")
	}
	switch s.ChatFormat {
	case "", ChatFormatPlain, ChatFormatChatML:
	default:
		v.fail(at+".chat_format", "unknown chat_format %q; use plain or chatml", s.ChatFormat)
	}
	if s.Response.Finish != "" {
		v.jsonPath(at+".response.finish", s.Response.Finish, false)
	}
	for _, k := range sortedKeys(s.Response.FinishMap) {
		if !hasModality(FinishReasons, s.Response.FinishMap[k]) {
			v.fail(at+".response.finish_map."+k, "map to stop, length or content_filter")
		}
	}
	st := s.Stream
	if st == nil {
		return
	}
	sat := at + ".stream"
	switch st.Format {
	case StreamSSE, StreamNDJSON:
	case StreamNone, "":
		if st.Path != "" || len(st.Body) > 0 || st.Delta != "" || st.Always {
			v.warn("%s: format is none, so the stream settings are ignored", sat)
		}
		return
	default:
		v.fail(sat+".format", "unknown stream format %q; use sse, ndjson or none", st.Format)
		return
	}
	if st.Path != "" {
		v.path(OpChat, sat+".path", st.Path)
	}
	walkStrings(st.Body, sat+".body", func(where, str string) { v.refs(OpChat, where, str) })
	if len(st.Body) > 0 {
		if _, ok := s.Request.Body.(map[string]any); !ok && s.Request.Body != nil {
			v.fail(sat+".body", "the request body is not an object, so the stream body cannot be merged into it")
		}
		if ct := s.Request.ContentType; ct != "" && ct != ContentJSON {
			v.fail(sat+".body", "a stream body needs a json request")
		}
	}
	if st.Delta == "" {
		v.fail(sat+".delta", "the JSONPath of each event's new text is required (for example $.token.text)")
	} else {
		v.jsonPath(sat+".delta", st.Delta, false)
	}
	for _, p := range []struct{ name, path string }{{"finish", st.Finish}, {"done_path", st.DonePath}, {"error", st.Error}} {
		if p.path != "" {
			v.jsonPath(sat+"."+p.name, p.path, false)
		}
	}
	if strings.ContainsAny(st.Done, "\r\n") {
		v.fail(sat+".done", "the done marker must be one line")
	}
	for _, unit := range sortedKeys(st.Usage) {
		if !hasModality(UsageUnits[OpChat], unit) {
			v.fail(sat+".usage."+unit, "unknown usage unit %q; use prompt_tokens or completion_tokens", unit)
		}
		v.jsonPath(sat+".usage."+unit, st.Usage[unit], false)
	}
	if st.Done == "" && st.DonePath == "" && st.Finish == "" {
		v.warn("%s: no done marker, done_path or finish path; a stream that ends early cannot be told from a finished one", sat)
	}
}

// TruncateText shortens s to n bytes with an ellipsis.
func TruncateText(s string, n int) string { return truncate(s, n) }

func hasModality(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
