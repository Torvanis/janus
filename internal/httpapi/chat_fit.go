package httpapi

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// Fitting a reply's tool rounds into the model's context window.
//
// trimChatHistory fits the conversation before the reply's first call. Each
// tool round then adds what the tools returned: a page is up to 30,000
// characters, a file 60,000, and a reply may do 8 rounds (deep research 32).
// chatFitRounds makes the next request fit again before it is sent. The
// system instructions, the person's question and every pair of tool call and
// result stay; what gives way, in this order:
//
//  1. the text of this reply's tool results, the longest first and evenly, so
//     something of every page read is left (down to half the window);
//  2. the oldest turns of the conversation;
//  3. the tools: the model is told to answer with what it has;
//  4. more of the results' text, then pictures the tools opened.

const (
	// chatMinToolResult: when results would have to be cut below this many
	// tokens each, reading more is pointless and the tools are withdrawn.
	chatMinToolResult = 400
	// chatRefitTries is how often a request the provider still finds too
	// long is cut further (Janus only estimates tokens, and may not know the
	// window at all).
	chatRefitTries = 3
)

// chatResultCutNote ends a tool result that was cut to fit.
const chatResultCutNote = "\n\n[Shortened to fit this model's context window: the rest of this result was left out. If the missing part matters, tell the user.]"

// chatRounds is the request a reply's tool rounds build up.
type chatRounds struct {
	msgs []chatWireMessage
	// base is where this reply's tool rounds start: before it the
	// conversation, ending with the person's question.
	base int
	// tools is the size of the tool definitions sent along, in tokens.
	tools int64
}

func (c *chatRounds) tokens() int64 { return chatEstimateTokens(c.msgs) + c.tools }

// fit cuts c until it takes at most budget tokens, or nothing more can go.
// It returns how many conversation turns were dropped. withdraw (nil when no
// tools are on offer) is called when the results no longer fit beside the
// tools; it returns the size of the definitions still sent.
func (c *chatRounds) fit(budget int64, withdraw func() int64) (dropped int) {
	if c.tokens() <= budget {
		return 0
	}
	c.msgs = slices.Clone(c.msgs)
	cut := c.cutResults(max(budget-(c.tokens()-c.results()), budget/2))

	head := 0
	for head < c.base-1 && c.msgs[head].Role == "system" {
		head++
	}
	total := c.tokens()
	for head+dropped < c.base-1 && (total > budget || dropped > 0 && c.msgs[head+dropped].Role == "assistant") {
		total -= chatMessageTokens(c.msgs[head+dropped])
		dropped++
	}
	c.msgs = slices.Delete(c.msgs, head, head+dropped)
	c.base -= dropped

	room := budget - (c.tokens() - c.results())
	if n := int64(c.countResults()); withdraw != nil && (cut || c.tokens() > budget) && n > 0 && room/n < chatMinToolResult {
		c.tools = withdraw()
		appendToolNote(&c.msgs[len(c.msgs)-1], chatToolsLimitNote)
		room = budget - (c.tokens() - c.results())
	}
	if c.tokens() > budget {
		c.cutResults(max(room, 0))
	}
	for i := c.base; i < len(c.msgs) && c.tokens() > budget; i++ {
		c.msgs[i] = chatWithoutPictures(c.msgs[i])
	}
	return dropped
}

// results is the size of this reply's tool results, countResults their number.
func (c *chatRounds) results() (n int64) {
	for _, m := range c.msgs[c.base:] {
		if m.Role == "tool" {
			n += chatMessageTokens(m)
		}
	}
	return n
}

func (c *chatRounds) countResults() (n int) {
	for _, m := range c.msgs[c.base:] {
		if m.Role == "tool" {
			n++
		}
	}
	return n
}

// cutResults cuts the longest tool results to one common length so that all
// of them together take at most room tokens, and reports whether it had to.
func (c *chatRounds) cutResults(room int64) bool {
	var sizes []int64
	for _, m := range c.msgs[c.base:] {
		if m.Role == "tool" {
			sizes = append(sizes, chatMessageTokens(m))
		}
	}
	slices.Sort(sizes)
	limit := int64(-1)
	for i, size := range sizes {
		if share := room / int64(len(sizes)-i); size > share {
			limit = share
			break
		}
		room -= size
	}
	if limit < 0 {
		return false // they fit as they are
	}
	for i := c.base; i < len(c.msgs); i++ {
		m := &c.msgs[i]
		if text, ok := m.Content.(string); ok && m.Role == "tool" && chatMessageTokens(*m) > limit {
			if cut := chatCutResult(text, int(4*(limit-chatContextPerMessage))); len(cut) < len(text) {
				m.Content = cut
			}
		}
	}
	return true
}

// chatCutResult cuts a tool result to about size bytes, notes included. The
// notes Janus ended it with (no more searches, no more tools) stay.
func chatCutResult(text string, size int) string {
	end := ""
	for _, note := range []string{chatToolsLimitNote, chatSearchLimitNote} {
		if rest, ok := strings.CutSuffix(text, note); ok {
			text, end = rest, note+end
		}
	}
	text = strings.TrimSuffix(text, chatResultCutNote) // cut before
	keep := min(max(size-len(chatResultCutNote)-len(end), 0), len(text))
	for keep > 0 && keep < len(text) && !utf8.RuneStart(text[keep]) {
		keep--
	}
	return text[:keep] + chatResultCutNote + end
}

// chatWithoutPictures replaces the pictures of a message with a note.
func chatWithoutPictures(m chatWireMessage) chatWireMessage {
	parts, ok := m.Content.([]chatPart)
	if !ok {
		return m
	}
	parts = slices.Clone(parts)
	for i, p := range parts {
		if p.img != nil || p.ImageURL != nil {
			parts[i] = chatPart{Type: "text", Text: "[picture left out: it does not fit this model's context window]"}
		}
	}
	m.Content = parts
	return m
}

// chatJSONTokens is the rough size of v as it is sent.
func chatJSONTokens(v any) int64 {
	b, _ := json.Marshal(v)
	return int64(len(b)) / 4
}

// chatTooLong reports a reply refused because the request is longer than the
// model takes. Providers have no common code for it; these are the words
// OpenAI, Anthropic, Google, vLLM, llama.cpp, SGLang and Ollama use.
func chatTooLong(k *chatSink) bool {
	if k.errCd == "" && k.status < 400 {
		return false
	}
	msg := strings.ToLower(k.errCd + " " + k.errMsg)
	return slices.ContainsFunc([]string{"context_length", "context length", "context window", "context size", "maximum context",
		"maximum prompt length", "prompt is too long", "input is too long", "input token count", "too many tokens"}, func(s string) bool { return strings.Contains(msg, s) })
}
