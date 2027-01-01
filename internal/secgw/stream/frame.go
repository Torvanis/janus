package stream

import (
	"bytes"
	"strings"

	"github.com/torvanis/janus/internal/secgw/jsontext"
)

// A stream frame is read like a buffered reply: every string in it is
// listed, and nothing is left out because its field is not known. What the
// streaming adds is that some of the strings are pieces of a longer text.
// Those are the ones under "delta" (and a completion's "text", a Gemini
// part): each place they arrive at is a channel, joined across the frames.
// Every other string is complete in its frame.

// piece is one text of a frame.
type piece struct {
	value string
	// text is the value in the frame's document; nil when the frame's whole
	// payload is the text.
	text *jsontext.Text
	// channel is the text this is a piece of; "" for a text that is
	// complete in this frame.
	channel string
	// group is the answer the channel belongs to. An answer is written one
	// channel after another (reasoning, then content, then tool calls).
	group string
	// json marks a piece of a JSON text (tool-call arguments).
	json bool
	// repeats marks a text that also arrives in another field.
	repeats bool
	// shown marks text of an answer that a person reads: not a tool call.
	shown bool
	// fixed marks a text that cannot be rewritten (a key): a match that
	// would be redacted stops the stream.
	fixed bool
}

// event is one frame, or one line of a frame that arrives line by line.
type event struct {
	raw            []byte
	prefix, suffix []byte // around the payload
	doc            *jsontext.Doc
	pieces         []piece
	// lead is a line that names the data line after it.
	lead bool
	// unread says part of the frame is not text: a picture or sound. sound
	// says it is part of a spoken answer.
	unread, sound bool
	// ended are the answers (piece.group) that end with this frame.
	ended []string
}

// readEvents splits what a transformer returned into its frames: it may
// hold one line of a frame, or several frames.
func readEvents(raw []byte) []event {
	var out []event
	start, data := 0, false
	for at := 0; at < len(raw); {
		end := len(raw)
		if i := bytes.IndexByte(raw[at:], '\n'); i >= 0 {
			end = at + i + 1
		}
		blank := len(bytes.TrimSpace(raw[at:end])) == 0
		if data && !blank {
			out = append(out, readEvent(raw[start:at]))
			start, data = at, false
		}
		data = data || (!blank && !isField(raw[at:end]))
		at = end
	}
	if start < len(raw) {
		out = append(out, readEvent(raw[start:]))
	}
	return out
}

// isField reports a line of an event stream that carries no data.
func isField(line []byte) bool {
	for _, name := range []string{"event:", "id:", "retry:", ":"} {
		if bytes.HasPrefix(line, []byte(name)) {
			return true
		}
	}
	return false
}

func readEvent(raw []byte) event {
	e := event{raw: raw}
	at := 0
	for at < len(raw) && (isField(raw[at:]) || raw[at] == '\n' || raw[at] == '\r') {
		i := bytes.IndexByte(raw[at:], '\n')
		if i < 0 {
			i = len(raw) - at - 1
		}
		at += i + 1
	}
	if at == len(raw) {
		e.lead = (bytes.HasPrefix(raw, []byte("event:")) || bytes.HasPrefix(raw, []byte("id:"))) && !bytes.Contains(bytes.ReplaceAll(raw, []byte("\r"), nil), []byte("\n\n"))
		return e
	}
	inData := bytes.HasPrefix(raw[at:], []byte("data:"))
	end := len(raw)
	if inData {
		at += len("data:")
		if at < len(raw) && raw[at] == ' ' {
			at++
		}
		end = at + len(bytes.TrimRight(raw[at:], "\r\n"))
	}
	payload := raw[at:end]
	if trimmed := bytes.TrimSpace(payload); len(trimmed) == 0 || (inData && string(trimmed) == "[DONE]") {
		return e
	}
	e.prefix, e.suffix = raw[:at], raw[end:]
	doc, ok := jsontext.Parse(payload)
	if !ok {
		if bytes.IndexByte(payload, 0) >= 0 {
			e.unread = true // not text
			return e
		}
		e.pieces = []piece{{value: string(payload), channel: "text", group: "text", json: !inData && jsontext.IsContainer(string(payload)), shown: true}}
		return e
	}
	e.doc = doc
	kind := doc.Top("type")
	for _, t := range doc.Media {
		e.media(t)
	}
	for _, t := range doc.Texts {
		if isMedia(t, kind) {
			e.media(t)
			continue
		}
		if p, ok := place(doc, kind, t); ok {
			p.shown = p.shown && !isState(t)
			e.pieces = append(e.pieces, p)
		}
		switch {
		case len(t.Path) != 3:
		case t.At(0) == "choices" && t.At(2) == "finish_reason":
			e.ended = append(e.ended, "c"+t.Indexed()[1])
		case t.At(0) == "candidates" && t.At(2) == "finishReason":
			e.ended = append(e.ended, "g"+t.Indexed()[1])
		}
	}
	for _, t := range doc.Fixed {
		e.pieces = append(e.pieces, piece{value: t.Value, text: t, fixed: true})
	}
	return e
}

func (e *event) media(t *jsontext.Text) {
	last := t.At(len(t.Path) - 1)
	if last == "embedding" {
		return // numbers, not text
	}
	e.unread = true
	e.sound = e.sound || (last == "data" && t.At(len(t.Path)-2) == "audio")
}

// isMedia reports a chunk of encoded media, too short to be told by its
// length, by the field APIs send it in.
func isMedia(t *jsontext.Text, kind string) bool {
	last, parent := t.At(len(t.Path)-1), t.At(len(t.Path)-2)
	switch last {
	case "b64_json", "partial_image_b64":
	case "data":
		if parent != "audio" && parent != "inlineData" && parent != "inline_data" && parent != "source" {
			return false
		}
	case "delta", "audio":
		if len(t.Path) != 1 || !strings.HasSuffix(kind, "audio.delta") {
			return false
		}
	default:
		return false
	}
	return !strings.ContainsAny(t.Value, " \t\r\n")
}

// place says what text of the stream a string of a frame belongs to. ok is
// false for a string that is not text: an enumeration of the API, or the
// fragments a text's probabilities are listed by.
func place(doc *jsontext.Doc, kind string, t *jsontext.Text) (piece, bool) {
	p := piece{value: t.Value, text: t}
	path := t.Indexed()
	last := path[len(path)-1]
	if isEnumeration(t, last) {
		return p, false
	}
	switch path[0] {
	case "choices":
		if len(path) < 3 {
			return p, true
		}
		base := "c" + path[1]
		p.shown = path[2] != "logprobs" && !within(path, "tool_calls", "function_call")
		p.group = base
		switch rest := path[3:]; path[2] {
		case "text":
			p.channel = base
		case "delta":
			if len(rest) == 0 {
				p.channel = base
				break
			}
			p.channel = deltaChannel(base, rest, t)
			p.json = last == "arguments"
			p.repeats = rest[0] == "reasoning" || rest[0] == "reasoning_details"
		case "logprobs":
			return p, probability(&p, path, base)
		}
	case "candidates":
		if len(path) == 6 && path[2] == "content" && path[3] == "parts" && last == "text" {
			p.channel, p.group = "g"+path[1], "g"+path[1]
		}
		p.shown = len(path) > 2 && path[2] == "content" && !within(path, "functionCall", "function_call")
		if within(path, "logprobsResult") {
			return p, false
		}
	case "delta":
		switch {
		case len(path) == 1:
			p.channel, p.group = eventChannel(doc, kind)
			p.json = strings.Contains(kind, "arguments")
		case kind == "content_block_delta":
			p.channel, p.group = blockChannel(doc, path[1:]), "a"
			p.json = last == "partial_json"
		default:
			p.channel, p.group = "o:"+strings.Join(path[1:], "."), "o"
		}
	case "content_block":
		// A block may begin with its first words.
		if kind == "content_block_start" && len(path) == 2 && (last == "text" || last == "thinking") {
			p.channel, p.group = blockChannel(doc, path[1:]), "a"
		}
	case "logprobs":
		channel, group := eventChannel(doc, kind)
		p.group = group
		return p, probability(&p, path, channel)
	default:
		if within(path, "logprobs") {
			return p, false // of a text the same frame repeats whole
		}
	}
	return p, true
}

// isState reports a provider's encoded state, which comes back with the next
// request: no one reads it. (A "signature" and "encrypted_content" are not
// listed as text at all.)
func isState(t *jsontext.Text) bool {
	last := t.At(len(t.Path) - 1)
	switch last {
	case "thoughtSignature", "thought_signature":
		return true
	}
	return last == "data" && t.Type == "reasoning.encrypted"
}

// deltaChannel is the channel of a string of a chat delta.
func deltaChannel(base string, rest []string, t *jsontext.Text) string {
	switch {
	case rest[0] == "content" && within(rest, "thinking"):
		return base + ":r" // a content list of a model that thinks
	case rest[0] == "content" && (len(rest) < 3 || (len(rest) == 3 && rest[2] == "text")) && (t.Type == "" || t.Type == "text" || t.Type == "output_text" || len(rest) == 1):
		return base
	case rest[0] == "reasoning_content" && len(rest) == 1:
		return base + ":r"
	case rest[0] == "tool_calls" && len(rest) == 4 && rest[3] == "arguments":
		return base + ":t" + rest[1]
	}
	return base + ":" + strings.Join(rest, ".")
}

// eventChannel is the channel of an event whose "delta" is the text itself
// (the Responses API, transcriptions).
func eventChannel(doc *jsontext.Doc, kind string) (channel, group string) {
	number := func(key string) string {
		if v := doc.Top(key); v != "" {
			return v
		}
		return "0"
	}
	return "r" + number("output_index") + ":" + number("content_index") + ":" + doc.Top("item_id") + ":" + kind, "r"
}

// blockChannel is the channel of a string of an Anthropic content block.
func blockChannel(doc *jsontext.Doc, rest []string) string {
	base := "a" + doc.Top("index")
	switch rest[0] {
	case "text":
		return base
	case "partial_json":
		return base + ":t"
	case "thinking":
		return base + ":r"
	}
	return base + ":" + strings.Join(rest, ".")
}

// probability places a token of a text's probabilities. The tokens chosen
// make up the text again, so they are read joined; the ones not chosen are
// fragments of no text.
func probability(p *piece, path []string, base string) bool {
	last := path[len(path)-1]
	chosen := last == "token" || (len(path) > 1 && path[len(path)-2] == "tokens")
	if !chosen || within(path, "top_logprobs") {
		return false
	}
	p.channel, p.repeats = base+":logprobs", true
	return true
}

// isEnumeration reports a short identifier in one of the places where an API
// says how an answer ended or was served.
func isEnumeration(t *jsontext.Text, last string) bool {
	if len(t.Path) > 3 || len(t.Value) > 64 {
		return false
	}
	switch last {
	case "finish_reason", "native_finish_reason", "stop_reason", "finishReason", "service_tier", "provider", "obfuscation", "modelVersion", "responseId":
	default:
		return false
	}
	for _, c := range []byte(t.Value) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' || c == ':') {
			return false
		}
	}
	return true
}

func within(path []string, keys ...string) bool {
	for _, p := range path {
		for _, k := range keys {
			if p == k {
				return true
			}
		}
	}
	return false
}

// Answers returns the text a buffered reply shows a person, whatever field
// it is in: of every chat choice or Gemini candidate, the content first.
// Tool calls are not shown.
func Answers(doc *jsontext.Doc) []string {
	var content, rest []string
	seen := map[string]bool{}
	for _, t := range doc.Texts {
		p, ok := place(doc, "", t)
		if !ok || !p.shown || isState(t) || isMedia(t, "") {
			continue
		}
		if seen[t.Value] {
			continue // the same words in a second field
		}
		seen[t.Value] = true
		switch {
		case t.At(0) == "candidates", t.At(2) == "text", t.At(2) == "message" && t.At(3) == "content":
			content = append(content, t.Value)
		default:
			rest = append(rest, t.Value)
		}
	}
	return append(content, rest...)
}
