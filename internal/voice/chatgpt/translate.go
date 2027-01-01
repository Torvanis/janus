//go:build !fips

package chatgpt

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/voice"
)

const (
	// maxAppend is the most text one append may carry.
	maxAppend = 500
	// maxOpening bounds what a session starts with, in bytes. OpenAI takes
	// 8,192 tokens in 128 messages.
	maxOpening = 24_000
	maxItems   = 120
)

type part struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type message struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content []part `json:"content"`
}

// session is what the call is created with, from the public API's
// session.start. Only what the route is known to take is passed on.
func session(start []byte) (map[string]any, error) {
	var ev struct {
		Session struct {
			Model        string    `json:"model"`
			Instructions string    `json:"instructions"`
			Input        []message `json:"input"`
			Audio        struct {
				Output struct {
					Voice string `json:"voice"`
				} `json:"output"`
			} `json:"audio"`
		} `json:"session"`
	}
	if err := json.Unmarshal(start, &ev); err != nil {
		return nil, fmt.Errorf("read session.start: %w", err)
	}
	s := ev.Session
	room := maxOpening - len(s.Instructions)
	if room < 0 {
		return nil, fmt.Errorf("the instructions are longer than %d bytes", maxOpening)
	}
	// The newest of the conversation, as much as fits.
	var items []message
	for _, m := range slices.Backward(s.Input) {
		for _, p := range m.Content {
			room -= len(p.Text)
		}
		if room < 0 || len(items) == maxItems {
			break
		}
		items = append(items, m)
	}
	if s.Instructions != "" {
		items = append(items, message{Type: "message", Role: "developer", Content: []part{{Type: "input_text", Text: s.Instructions}}})
	}
	slices.Reverse(items)
	speaker := s.Audio.Output.Voice
	if speaker == "" {
		speaker = voice.Voices(voice.ChatGPTLive)[0].ID
	}
	out := map[string]any{"model": s.Model, "instructions": s.Instructions, "delegation": map[string]any{"type": "client"},
		"audio": map[string]any{"output": map[string]any{"voice": speaker}}}
	if len(items) > 0 {
		out["initial_items"] = items
	}
	return out, nil
}

// toPlan translates one client event: speech for the media connection, or
// events for the control connection.
func toPlan(raw []byte) (speech []byte, events [][]byte, err error) {
	var ev struct {
		Type         string `json:"type"`
		Audio        string `json:"audio"`
		Content      string `json:"content"`
		DelegationID string `json:"delegation_id"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, nil, fmt.Errorf("read event: %w", err)
	}
	switch ev.Type {
	case "session.start": // the call was created with it
	case "session.input_audio.append":
		if speech, err = base64.StdEncoding.DecodeString(ev.Audio); err != nil {
			return nil, nil, fmt.Errorf("read audio: %w", err)
		}
	case "session.close":
		events = [][]byte{[]byte(`{"type":"session.close"}`)}
	case "session.commentary.append", "session.thinking.append":
		out := map[string]any{"type": "session.context.append", "channel": "commentary"}
		if ev.Type == "session.commentary.append" {
			out["channel"] = "speakable"
		}
		if ev.DelegationID != "" {
			out["type"], out["delegation_item_id"] = "delegation.context.append", ev.DelegationID
		}
		for _, text := range pieces(ev.Content, maxAppend) {
			out["content"] = []part{{Type: "input_text", Text: text}}
			b, err := json.Marshal(out)
			if err != nil {
				return nil, nil, err
			}
			events = append(events, b)
		}
	default:
		return nil, nil, fmt.Errorf("the plan's voice does not take the event %q", ev.Type)
	}
	return speech, events, nil
}

// pieces cuts text into parts of at most size bytes, between words where it
// can and never inside a character.
func pieces(text string, size int) (out []string) {
	for len(text) > size {
		at := size
		for at > 0 && !utf8.RuneStart(text[at]) {
			at--
		}
		for i := at; i > size/2; i-- {
			if text[i-1] == ' ' || text[i-1] == '\n' {
				at = i
				break
			}
		}
		out, text = append(out, text[:at]), text[at:]
	}
	if text != "" {
		out = append(out, text)
	}
	return out
}

// planEvent is what Janus reads of the route's events.
type planEvent struct {
	Type     string  `json:"type"`
	Delta    string  `json:"delta"`
	Audio    string  `json:"audio"`
	StartMs  int64   `json:"start_ms"`
	EndMs    int64   `json:"end_ms"`
	OffsetMs int64   `json:"offset_ms"`
	Reason   string  `json:"reason"`
	Session  started `json:"session"`
	Item     struct {
		ID     string `json:"id"`
		Text   string `json:"text"`
		Target string `json:"target"`
	} `json:"item"`
	Usage *struct {
		Milliseconds *float64 `json:"audio_duration_ms"`
	} `json:"usage"`
	Error failure `json:"error"`
}

type started struct {
	ID        string `json:"id"`
	ExpiresAt int64  `json:"expires_at"`
}

type failure struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// fromPlan translates one of the route's events. It returns nil for those the
// public API does not have. Each is built anew: nothing of an undocumented
// event reaches the caller unread.
func fromPlan(raw []byte) (kind string, event []byte) {
	var ev planEvent
	if json.Unmarshal(raw, &ev) != nil {
		return "", nil
	}
	var out map[string]any
	switch ev.Type {
	case "session.started":
		kind = ev.Type
		out = map[string]any{"session": map[string]any{"id": ev.Session.ID, "expires_at": ev.Session.ExpiresAt,
			"audio": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000}}}}
	case "session.output_audio.delta", "output_audio.delta":
		kind = "session.output_audio.delta"
		out = map[string]any{"delta": ev.Delta + ev.Audio} // one of them is set
	case "input_transcript.added", "output_transcript.added":
		kind = "session.input_transcript.delta"
		if ev.Type == "output_transcript.added" {
			kind = "session.output_transcript.delta"
		}
		out = map[string]any{"delta": ev.Item.Text, "start_ms": ev.StartMs, "end_ms": ev.EndMs}
	case "delegation.created":
		if ev.Item.Target != "client" {
			return "", nil
		}
		kind = "session.delegation.created"
		out = map[string]any{"offset_ms": ev.OffsetMs, "delegation": map[string]any{"id": ev.Item.ID}}
	case "session.usage.updated", "session.closed":
		kind, out = ev.Type, map[string]any{}
		if ev.Type == "session.closed" {
			out["reason"] = ev.Reason
		}
		if ev.Usage != nil && ev.Usage.Milliseconds != nil {
			out["usage"] = map[string]any{"seconds": *ev.Usage.Milliseconds / 1000}
		}
	case "error":
		kind, out = ev.Type, map[string]any{"error": ev.Error}
	default:
		return "", nil
	}
	out["type"] = kind
	b, err := json.Marshal(out)
	if err != nil {
		return "", nil
	}
	return kind, b
}
