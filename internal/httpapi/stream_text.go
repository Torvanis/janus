package httpapi

import (
	"bytes"
	"encoding/json"
	"sync"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// promptTextBytes sizes the prompt for the byte estimate, once and only when
// an estimate is needed. What a very large request streams past the kept body
// counts as text unless the body ends inside a file.
func promptTextBytes(event *store.UsageEvent, body []byte) func() int64 {
	read := sync.OnceValues(func() (int64, bool) { return usage.PromptTextBytes(body) })
	return func() int64 {
		size, cut := read()
		if !cut {
			size += max(0, event.RequestBytes-int64(len(body)))
		}
		return size
	}
}

func estimatedPromptBytes(event *store.UsageEvent) int64 {
	if event.PromptBytes != nil {
		return event.PromptBytes()
	}
	return event.RequestBytes
}

// streamMeter follows a stream's text and its usage reports together, to tell
// what a report covers. Providers differ: OpenAI sends one count after the
// text, Gemini a running count with every chunk, Anthropic one before the text
// (1 output token) and the real one at the end. When a stream is cut, only the
// text no report covers is estimated; a reported count is never replaced.
type streamMeter struct {
	collector adapter.StreamCollector
	text      streamTextCounter
	frames    int
	// covered is the text already streamed when the last report came, and
	// final whether that report came with or after the end of the answer.
	covered int64
	final   bool
	// closing: the last report came after text and carried none itself, the
	// shape of a closing usage frame.
	closing bool
}

// feed takes in what one upstream line became for the client. The collector
// has already read the line.
func (m *streamMeter) feed(out []byte) {
	before := m.text.bytes
	m.text.Feed(out)
	if k, ok := m.collector.(*customChatCollector); ok && k.c.mode == customChatSynthetic {
		return // its Usage parses the whole reply each time
	}
	u := m.collector.Usage()
	if u.UsageFrames != m.frames {
		m.frames, m.covered = u.UsageFrames, m.text.bytes
		m.final = m.text.ended || u.FinishReason != ""
		m.closing = before > 0 && m.text.bytes == before
	} else if m.text.bytes > before {
		m.closing = false
	}
}

// Usage is the collector's usage, plus an estimate of the output streamed
// after the last count when that was not the final one.
func (m *streamMeter) Usage() adapter.Usage {
	u := m.collector.Usage()
	if u.Reported && !u.CostReported && !m.final && m.frames > 0 {
		if tail := usage.EstimateTokensFromBytes(m.text.bytes - m.covered); tail > 0 {
			u.TokensOut += tail
			u.OutputEstimated = true
		}
	}
	return u
}

// ended reports whether the stream's own frames say it was finished. A usage
// report counts only as a closing frame: one that came first or along with the
// text says nothing about the end. In a stream whose text Janus cannot read
// (sound), any report counts.
func (m *streamMeter) ended(u adapter.Usage) bool {
	if m.text.ended {
		return true
	}
	return (u.Reported || u.CostReported) && (!m.text.measured || m.closing)
}

// streamTextCounter measures the generated text a stream carried, for the
// byte-count metering fallback.
//
// The fallback estimates output tokens as bytes/4, a ratio calibrated on
// natural-language TEXT. Applied to the raw SSE bytes of a stream it is badly
// wrong: every token arrives wrapped in its own ~150-byte
// `data: {"id":…,"choices":[{"delta":{"content":"…"}}]}` frame, so a stream
// that never delivered its usage block (cut mid-flight, or an upstream that
// ignores include_usage) was billed 10-20x the tokens it produced. Counting
// only the text inside the frames puts the estimate back on the scale the
// ratio was calibrated for.
//
// It reads the gateway's OUTPUT frames (after the adapter's transformer), so
// every provider is measured in one shape: chat.completion.chunk (content,
// reasoning, tool-call arguments), legacy completions (`text`) and the
// Responses API (`delta` strings). measured stays false until a recognizable
// frame is seen, so an unknown stream shape keeps the old raw-byte estimate
// rather than being metered as zero.
type streamTextCounter struct {
	bytes    int64
	measured bool
	// ended: a frame closed the answer (a finish reason, [DONE], or the
	// Responses and Messages end events). closed: nothing follows that
	// frame (a finish reason may still be followed by the usage). failed:
	// the provider sent an error event, or ended the answer as failed.
	ended, closed, failed bool
}

type streamTextFrame struct {
	Type    string          `json:"type"`
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		FinishReason *string `json:"finish_reason"`
		Text         *string `json:"text"`
		Delta        *struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
			ToolCalls        []struct {
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	// Responses API text/argument deltas carry the text as a string.
	Delta json.RawMessage `json:"delta"`
	// Native Gemini chunks (the /v1beta API).
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text         string          `json:"text"`
				FunctionCall json.RawMessage `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

// Feed counts the text in one chunk of transformed output, which may hold
// several SSE frames.
func (c *streamTextCounter) Feed(out []byte) {
	for len(out) > 0 {
		var line []byte
		if i := bytes.IndexByte(out, '\n'); i >= 0 {
			line, out = out[:i], out[i+1:]
		} else {
			line, out = out, nil
		}
		payload, ok := sseDataPayload(line)
		if !ok {
			if bytes.Equal(bytes.TrimSpace(line), []byte("data: [DONE]")) {
				c.ended, c.closed = true, true
			}
			continue
		}
		var frame streamTextFrame
		if err := json.Unmarshal(payload, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "response.completed", "response.incomplete", "message_stop":
			c.ended, c.closed = true, true
		case "response.failed":
			c.ended, c.closed, c.failed = true, true, true
		case "error":
			c.failed = true
		}
		if len(frame.Error) > 0 && frame.Error[0] == '{' {
			c.failed = true
		}
		if len(frame.Choices) > 0 {
			c.measured = true
		}
		for _, ch := range frame.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				c.ended = true
			}
			if ch.Text != nil {
				c.bytes += int64(len(*ch.Text))
			}
			if d := ch.Delta; d != nil {
				for _, s := range []*string{d.Content, d.ReasoningContent, d.Reasoning} {
					if s != nil {
						c.bytes += int64(len(*s))
					}
				}
				for _, tc := range d.ToolCalls {
					c.bytes += int64(len(tc.Function.Name) + len(tc.Function.Arguments))
				}
			}
		}
		for _, cand := range frame.Candidates {
			c.measured = true
			for _, p := range cand.Content.Parts {
				c.bytes += int64(len(p.Text) + len(p.FunctionCall))
			}
		}
		if len(frame.Delta) > 0 && frame.Delta[0] == '"' {
			var s string
			if json.Unmarshal(frame.Delta, &s) == nil {
				c.bytes += int64(len(s))
				c.measured = true
			}
		}
	}
}

// estimateBase is the byte count the token estimate should use: the text
// measured inside the frames when the stream shape was recognized, otherwise
// the raw relayed bytes.
func (c *streamTextCounter) estimateBase(rawBytes int64) int64 {
	if c.measured {
		return c.bytes
	}
	return rawBytes
}

func sseDataPayload(line []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return nil, false
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if len(payload) == 0 || payload[0] != '{' {
		return nil, false
	}
	return payload, true
}
