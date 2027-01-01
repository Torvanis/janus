package secgw

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/secgw/jsontext"
)

// A request or reply is JSON whose layout depends on the endpoint. The chat
// layout is grouped message by message (chatMessages, replyTexts), which is
// what gives a violation its message and its turn. Everything else in a
// chat body, and every string of any other JSON body, is read by itself: a
// Responses input, a prompt, an embeddings input, an Anthropic system field,
// a tool definition. One reader (jsontext) lists all of it, so no text
// reaches a provider or a caller unread because of where in the document it
// sits, and a redaction is written to the value it was found in.

// conversationKeys are the top-level arrays whose elements are the turns of
// a conversation, in order.
var conversationKeys = map[string]bool{"messages": true, "input": true, "contents": true}

// requestBody is a request read for inspection.
type requestBody struct {
	// msgs is every text: the chat messages first (when the body has
	// them), then the rest of the document.
	msgs []Message
	// chat is how many of msgs are chat messages; isChat says the body has
	// the chat layout at all.
	chat   int
	isChat bool
	// doc is the decoded document, nil when the body is not JSON.
	doc *jsontext.Doc
}

// readRequest is readBody for a body whose Content-Type is not known.
func readRequest(body []byte) requestBody { return readBody(body, "") }

// readBody reads a request body. A multipart form (an image edit, a
// video job, a transcription upload) is read field by field: its text
// fields, its file names and any uploaded text file, never an uploaded
// binary (an image, audio, video), which is not text and would only feed
// noise to the checks. Any other body that is not JSON is one text, as sent.
// Nothing in either can be rewritten. contentType is the request's
// Content-Type, "" when it is not known.
func readBody(body []byte, contentType string) requestBody {
	doc, isJSON := jsontext.Parse(body)
	if !isJSON {
		if msgs, ok := formTexts(body, contentType); ok {
			return requestBody{msgs: msgs}
		}
		return requestBody{msgs: []Message{{Index: 0, Role: "body", Text: string(body)}}}
	}
	var chat []Message
	var read map[*jsontext.Text]bool
	if doc.Chat {
		chat, read = chatMessages(doc)
	}
	out := requestBody{msgs: chat, chat: len(chat), isChat: doc.Chat, doc: doc}
	// One past the last turn: text outside the conversation (instructions,
	// a prompt, tool definitions) is sent with every request and is always
	// part of what this request adds.
	turns := 0
	for _, t := range doc.Texts {
		if conversationKeys[t.At(0)] && t.Index(1) >= turns {
			turns = t.Index(1) + 1
		}
	}
	for _, m := range chat {
		if m.Index >= turns {
			turns = m.Index + 1
		}
	}
	for _, t := range doc.Texts {
		if read[t] {
			continue
		}
		m := Message{Index: turns, Role: docRole(t), Tool: t.Tool, outside: true, unjudged: t.Number}
		switch {
		case t.Message >= 0:
			m.Index, m.outside = t.Message, false
		case conversationKeys[t.At(0)] && t.Index(1) >= 0:
			m.Index, m.outside = t.Index(1), false
		}
		out.msgs = append(out.msgs, newMessage(m, []*jsontext.Text{t}))
	}
	// Keys and unknown roles: read, but no redaction can be written to them,
	// and they are nobody's message.
	for _, t := range doc.Fixed {
		m := Message{Index: turns, Role: docRole(t), Tool: t.Tool, outside: true, fixed: true, unjudged: true, key: t}
		switch {
		case t.Message >= 0:
			m.Index, m.outside = t.Message, false
		case conversationKeys[t.At(0)] && t.Index(1) >= 0:
			m.Index, m.outside = t.Index(1), false
		}
		m.Text = t.Value
		out.msgs = append(out.msgs, m)
	}
	return out
}

// docRole is whose words a string of a document is: the role of the object
// it sits in, the assistant for what a model wrote earlier, otherwise the
// caller.
func docRole(t *jsontext.Text) string {
	switch t.Role {
	case "model":
		return "assistant"
	case "":
		switch t.Type {
		case "function_call", "output_text", "refusal", "reasoning", "summary_text", "thinking", "tool_use":
			return "assistant"
		}
		return "user"
	}
	return t.Role
}

// judged is the part of a request the model-backed checks read: the
// conversation and the system text. Tool definitions, metadata, file names
// and the like are not anyone's message; the deterministic checks still read them.
func (b requestBody) judged() []Message {
	out := make([]Message, 0, len(b.msgs))
	for i, m := range b.msgs {
		if m.unjudged {
			continue
		}
		if i < b.chat || !m.outside || (b.doc != nil && !b.isChat) || m.Role == "system" {
			out = append(out, m)
		}
	}
	return out
}

// rewrite returns the body with every redacted text written back.
func (b requestBody) rewrite(body []byte) ([]byte, error) {
	if b.doc == nil {
		return body, nil
	}
	return b.doc.Marshal()
}

// repeatedKey is a key one of the body's own objects has twice.
func (b requestBody) repeatedKey() string {
	if b.doc == nil {
		return ""
	}
	return b.doc.Repeated
}

// TokenNumbers reports a request whose text is token numbers, which no check
// can read.
func TokenNumbers(body []byte) bool {
	doc, ok := jsontext.Parse(body)
	return ok && doc.Tokens != ""
}

// canRewrite reports whether a redaction can be applied to this body.
func (b requestBody) canRewrite() bool { return b.doc != nil }

// replyText is the answer a buffered reply shows the caller, whatever API
// it came from: the first chat choice, a Responses output, a completion, an
// Anthropic message.
func replyText(body []byte) string {
	doc, ok := jsontext.Parse(body)
	if !ok {
		return ""
	}
	for _, m := range replyTexts(doc) {
		if t := m.refs[0]; t.At(0) == "choices" && t.At(2) == "message" && isContentText(t, 3) && strings.TrimSpace(m.Text) != "" {
			return m.Text
		}
	}
	var raw struct {
		Choices []struct {
			Text string `json:"text"`
		} `json:"choices"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return ""
	}
	for _, c := range raw.Choices {
		if strings.TrimSpace(c.Text) != "" {
			return c.Text
		}
	}
	var parts []string
	for _, item := range raw.Output {
		for _, c := range item.Content {
			if c.Type == "output_text" && c.Text != "" {
				parts = append(parts, c.Text)
			}
		}
	}
	if len(parts) == 0 && doc.Top("role") == "assistant" {
		for _, t := range doc.Texts {
			if isContentText(t, 0) && (t.Type == "text" || len(t.Path) == 1) {
				parts = append(parts, t.Value)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// formTexts reads a multipart/form-data body by the boundary its Content-Type
// declares, as the provider does. When the Content-Type is not known, the
// first line stands in for it. It returns the non-empty text of every field
// and text file, and the name of every file, in order. ok is false when the
// body is not a well-formed form, which is then read as one text, as sent.
func formTexts(body []byte, contentType string) (texts []Message, ok bool) {
	boundary := ""
	if contentType != "" {
		kind, params, err := mime.ParseMediaType(contentType)
		if err != nil || !strings.HasPrefix(kind, "multipart/") {
			return nil, false
		}
		boundary = params["boundary"]
	} else if line, _, found := bytes.Cut(body, []byte("\n")); found && bytes.HasPrefix(line, []byte("--")) {
		boundary = strings.TrimSpace(string(line[2:]))
	}
	if boundary == "" || len(boundary) > 70 {
		return nil, false
	}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	parts := 0
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}
		parts++
		raw, err := io.ReadAll(part)
		// The name as sent: FileName would drop its folders.
		_, disposition, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		name := disposition["filename"]
		_ = part.Close()
		if err != nil {
			return nil, false
		}
		if name = strings.TrimSpace(name); name != "" {
			texts = append(texts, Message{Role: "user", Text: name, outside: true})
		}
		text := latin1(raw)
		if name != "" {
			if text, ok = decodeText(raw); !ok {
				continue // an image, audio, video: not text
			}
		}
		if text = strings.TrimSpace(text); text != "" {
			texts = append(texts, Message{Role: "user", Text: text})
		}
	}
	return texts, parts > 0
}

// decodeText is the text of a file, or ok=false for one that holds none: it
// has a zero byte, or it is not UTF-8 and begins like a known media format.
func decodeText(raw []byte) (text string, ok bool) {
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", false
	}
	if !utf8.Valid(raw) {
		switch kind, _, _ := strings.Cut(http.DetectContentType(raw), ";"); {
		case strings.HasPrefix(kind, "text/"), kind == "application/octet-stream":
		default:
			return "", false
		}
	}
	return latin1(raw), true
}

// latin1 decodes bytes that are not UTF-8 as Latin-1, one character a byte,
// as the servers that take forms do.
func latin1(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	out := make([]rune, len(raw))
	for i, b := range raw {
		out[i] = rune(b)
	}
	return string(out)
}
