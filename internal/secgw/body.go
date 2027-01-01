package secgw

import (
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/secgw/detect"
	"github.com/torvanis/janus/internal/secgw/jsontext"
)

// parseMessages is the chat messages of a request body: the text of each
// message, and its tool-call arguments as a message of their own (they are
// model-authored on the assistant turn and user-forwarded on replay).
// Returns ok=false when the body is not a chat request.
func parseMessages(body []byte) ([]Message, bool) {
	doc, ok := jsontext.Parse(body)
	if !ok || !doc.Chat {
		return nil, false
	}
	msgs, _ := chatMessages(doc)
	return msgs, true
}

// chatMessages groups the texts of a chat body by message. read holds
// exactly the texts that are in the result, so the caller reads every other
// text itself: a message laid out in a way this does not know is never
// taken for read.
func chatMessages(doc *jsontext.Doc) (msgs []Message, read map[*jsontext.Text]bool) {
	content := make([][]*jsontext.Text, len(doc.Messages))
	arguments := make([][]*jsontext.Text, len(doc.Messages))
	read = map[*jsontext.Text]bool{}
	for _, t := range doc.Texts {
		if t.Message < 0 {
			continue
		}
		switch {
		case isContentText(t, 2):
			content[t.Message] = append(content[t.Message], t)
		case len(t.Path) == 6 && t.At(2) == "tool_calls" && t.At(4) == "function" && t.At(5) == "arguments":
			arguments[t.Message] = append(arguments[t.Message], t)
		default:
			continue
		}
		read[t] = true
	}
	msgs = make([]Message, 0, len(doc.Messages))
	for i, m := range doc.Messages {
		tool := m.Role == "tool" || m.Role == "function"
		if len(arguments[i]) > 0 {
			msgs = append(msgs, newMessage(Message{Index: i, Role: m.Role}, content[i]),
				newMessage(Message{Index: i, Role: m.Role + ".tool_calls"}, arguments[i]))
			continue
		}
		msgs = append(msgs, newMessage(Message{Index: i, Role: m.Role, Tool: tool}, content[i]))
	}
	return msgs, read
}

// isContentText reports a text of the "content" member at position at of a
// path: the content itself, or the "text" of one of its parts. Pictures and
// sound are not text and not listed at all.
func isContentText(t *jsontext.Text, at int) bool {
	if !strings.EqualFold(t.At(at), "content") {
		return false
	}
	switch len(t.Path) - at {
	case 1:
		return true
	case 2, 3:
		last := len(t.Path) - 1
		return strings.EqualFold(t.Path[last], "text") || (last-at == 1 && t.Index(last) >= 0)
	}
	return false
}

// newMessage gives m the texts it is made of. They are judged and searched
// as one text, a line each, and written back one by one.
func newMessage(m Message, refs []*jsontext.Text) Message {
	m.refs = refs
	m.join()
	return m
}

func (m *Message) join() {
	if len(m.refs) == 1 {
		m.Text = m.refs[0].Value
		return
	}
	parts := make([]string, len(m.refs))
	for i, t := range m.refs {
		parts[i] = t.Value
	}
	m.Text = strings.Join(parts, "\n")
}

// around is what stands next to m's text in the document, where that can say
// what a number in it is: a key, a name beside a value. Only a text with such
// a number has any.
func (m *Message) around(doc *jsontext.Doc) detect.Around {
	first, last := m.key, m.key
	if len(m.refs) > 0 {
		first, last = m.refs[0], m.refs[len(m.refs)-1]
	}
	if doc == nil || first == nil || !detect.NeedsLabel(m.Text) {
		return detect.Around{}
	}
	before, _ := doc.Around(first, detect.AroundReach)
	_, after := doc.Around(last, detect.AroundReach)
	return detect.Around{Before: before, After: after}
}

// plain is m's text as the checks that search text read it: where a part of
// it is JSON written as a string (tool-call arguments), with the escapes in
// it decoded. locate, nil when nothing was decoded, sets the offsets of what
// was found there to those in m.Text.
func (m *Message) plain() (text string, locate func([]Violation)) {
	escaped := func(t *jsontext.Text) bool {
		return !t.Number && jsontext.Escaped(t.Value, t.At(len(t.Path)-1) == "arguments")
	}
	if !slices.ContainsFunc(m.refs, escaped) {
		return m.Text, nil
	}
	var u jsontext.Unescaper
	for i, t := range m.refs {
		if i > 0 {
			u.Copy("\n") // as join does
		}
		if escaped(t) {
			u.Write(t.Value)
			u.End()
		} else {
			u.Copy(t.Value)
		}
	}
	return string(u.Text), func(vs []Violation) {
		for i := range vs {
			vs[i].Offset, vs[i].Length = u.Span(vs[i].Offset, vs[i].Length)
		}
	}
}

// redact replaces the matched spans of m's text, each in the value it was
// found in; values without a match are not touched.
func (m *Message) redact(doc *jsontext.Doc, spans []detect.Match) {
	if len(m.refs) == 0 || doc == nil {
		m.Text = redactText(m.Text, spans)
		return
	}
	at := 0
	for _, t := range m.refs {
		var own []detect.Match
		size := len(t.Value)
		for _, s := range spans {
			from, to := max(s.Offset-at, 0), min(s.Offset+s.Length-at, size)
			if from < to {
				s.Offset, s.Length = from, to-from
				own = append(own, s)
			}
		}
		if len(own) > 0 {
			doc.Set(t, redactText(t.Value, own))
		}
		at += size + 1
	}
	m.join()
}

// redactText replaces the matched spans of one text.
func redactText(text string, spans []detect.Match) string {
	edits := make([]jsontext.Edit, len(spans))
	for i, s := range spans {
		marker := s.Replacement
		if marker == "" {
			marker = "[REDACTED:" + s.RuleID + "]"
		}
		edits[i] = jsontext.Edit{Start: s.Offset, End: s.Offset + s.Length, Marker: marker}
	}
	return jsontext.Redact(text, edits)
}

// replyTexts is the text of a JSON reply as the checks search it: the
// content of each chat answer as one text, every other value by itself.
func replyTexts(doc *jsontext.Doc) []Message {
	var out, rest []Message
	answers := map[string]int{}
	for _, t := range doc.Texts {
		if t.At(0) == "choices" && t.At(2) == "message" && isContentText(t, 3) {
			i, ok := answers[t.At(1)]
			if !ok {
				i = len(out)
				answers[t.At(1)] = i
				out = append(out, Message{Index: max(t.Index(1), 0)})
			}
			out[i].refs = append(out[i].refs, t)
			continue
		}
		rest = append(rest, newMessage(Message{}, []*jsontext.Text{t}))
	}
	for i := range out {
		out[i].join()
	}
	return append(out, rest...)
}
