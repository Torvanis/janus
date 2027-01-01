package voice

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
)

// live is OpenAI's GPT-Live protocol (/v1/live/sessions). The first client
// event, session.start, names the model. Usage is the session's length in
// seconds, reported about every 15 s and finally in session.closed, after
// which the server ends the connection without a close frame.
type live struct {
	// plan is set for a call on a person's own ChatGPT plan, which takes
	// fewer events and settings (planSession).
	plan bool

	mu      sync.Mutex
	format  string
	sent    bool // session.start went to the provider
	closing bool // the caller asked to close
	closed  bool // session.closed arrived
	backend string
	// began is the backend each unfinished answer started on: the session
	// may change backends before the answer's usage arrives.
	began map[string]answerStart
	// partial are the backend's items whose text came in pieces, so their
	// full text at the end is not read twice.
	partial map[string]bool
	// rules are the gateway's instructions, and briefed is set once the
	// backend has them.
	rules   string
	briefed bool
	// hushed is the note in place of an answer that was stopped, until the
	// model has taken in that it was, pauses, or the caller speaks; spoke is
	// when the model last did.
	hushed string
	spoke  time.Time
}

// hushFor is how long the model has to pause before it counts as having ended
// the answer it was stopped in.
const hushFor = time.Second

// answerStart is an unfinished answer's backend and the time it began.
type answerStart struct {
	backend string
	at      time.Time
}

func newLive() *live { return &live{began: map[string]answerStart{}, partial: map[string]bool{}} }

func (l *live) Protocol() Protocol {
	if l.plan {
		return ChatGPTLive
	}
	return OpenAILive
}
func (l *live) Path(string) string      { return "/v1/live/sessions" }
func (l *live) ModelInFirstEvent() bool { return true }
func (l *live) ByDuration() bool        { return true }

// Update is empty: GPT-Live always reports both transcripts.
func (l *live) Update(Rules) []byte { return nil }

// liveClient are the client events Janus passes on, and their fields.
var liveClient = map[string][]string{
	"session.start": {"session"}, "session.update": {"session"}, "session.close": {},
	"session.input_audio.append": {"audio"}, "session.input_audio.mute": {}, "session.input_audio.unmute": {},
	"session.instructions.append": {"content", "delegation_id"}, "session.thinking.append": {"content", "delegation_id"},
	"session.commentary.append": {"content", "delegation_id"},
	// The backend is configured on the session, where it is checked.
	"response.create": {}, "response.item.create": {"item"},
}

func (l *live) Client(ev map[string]any, r Rules) (ClientEvent, *Refusal) {
	kind := Str(ev, "type")
	out := ClientEvent{Type: kind}
	fields, known := liveClient[kind]
	if !known || (l.plan && !planClient[kind]) {
		return out, refuse("type", "Voice calls through this gateway do not take the event %q.", kind)
	}
	if ref := checkEvent(ev, fields); ref != nil {
		return out, ref
	}
	if Str(ev, "event_id") == hushID {
		return out, refuse("event_id", "The event id %q is reserved.", hushID)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rules = r.Instructions
	switch kind {
	case "session.input_audio.append":
		if ref := checkAudio(ev); ref != nil {
			return out, ref
		}
		out.Audio = true
	case "session.close":
		out.Ends, l.closing = true, true
	case "session.start":
		if l.sent {
			return out, refuse("type", "The session has already started.")
		}
		if Obj(ev, "session") == nil {
			return out, refuse("session", "session.start needs a session object.")
		}
		if ref := l.session(ev, r); ref != nil {
			return out, ref
		}
		s := Obj(ev, "session")
		if l.plan {
			if ref := planSession(s); ref != nil {
				return out, ref
			}
		}
		if ref := setInstructions(s, "session", r, true); ref != nil {
			return out, ref
		}
		if r.Instructions != "" {
			var ref *Refusal
			if out.Messages, ref = childItems(s["input"], "session.input"); ref != nil {
				return out, ref
			}
		}
		l.sent = true
	case "session.update":
		if ref := l.session(ev, r); ref != nil {
			return out, ref
		}
		if s := Obj(ev, "session"); s != nil {
			if ref := setInstructions(s, "session", r, false); ref != nil {
				return out, ref
			}
		}
	case "response.item.create":
		if Str(Obj(ev, "item"), "type") == "item_reference" {
			return out, refuse("item", "Stored items cannot be referred to from a voice call.")
		}
		if r.Instructions != "" {
			var ref *Refusal
			if out.Messages, ref = childItem(ev["item"], "item"); ref != nil {
				return out, ref
			}
		}
	case "session.instructions.append":
		if r.Instructions != "" {
			return out, refuse("type", "On this account instructions cannot be added during a call. Send them in session.start.")
		}
	case "session.thinking.append", "session.commentary.append":
		if r.Instructions != "" {
			// What the caller's program found for the model to use or say.
			text, ok := ev["content"].(string)
			if !ok {
				return out, refuse("content", "content must be a string.")
			}
			out.Messages = []Message{{Text: text, Tool: true}}
		}
	}
	out.Activity = !out.Audio
	out.Forward = Encode(ev)
	return out, nil
}

// planClient are the events a call on a ChatGPT plan takes.
var planClient = map[string]bool{"session.start": true, "session.close": true, "session.input_audio.append": true,
	"session.thinking.append": true, "session.commentary.append": true}

// planSession refuses settings that a ChatGPT plan's voice does not have,
// rather than leaving them out unsaid.
func planSession(s map[string]any) *Refusal {
	if ref := checkFields(s, "session", "model", "audio", "delegation", "input", "instructions", "store"); ref != nil {
		return ref
	}
	audio := Obj(s, "audio")
	if f := Obj(audio, "format"); f != nil && (Str(f, "type") != "audio/pcm" || fmt.Sprint(f["rate"]) != "24000") {
		return refuse("session.audio.format", "The voice of a ChatGPT plan speaks 24 kHz audio/pcm only.")
	}
	if v, named := Obj(audio, "output")["voice"]; named {
		if name, _ := v.(string); !KnownVoice(ChatGPTLive, name) {
			return refuse("session.audio.output.voice", "The voice of a ChatGPT plan is one of arbor, breeze, cove, ember, juniper, maple, sol, spruce and vale.")
		}
	}
	if Str(Obj(s, "delegation"), "type") != "client" {
		return refuse("session.delegation.type", "On a ChatGPT plan your program answers the voice model's questions: set session.delegation.type to client.")
	}
	return nil
}

// session checks a session object and rewrites model names in place.
func (l *live) session(ev map[string]any, r Rules) *Refusal {
	s, ref := object(ev, "session", "session")
	if s == nil {
		return ref
	}
	if ref := checkModel(s, "session.model", r); ref != nil {
		return ref
	}
	if store, ok := s["store"]; ok && store != false && store != nil {
		return refuse("session.store", "Calls through this gateway are never recorded. Remove store.")
	}
	if ref := checkFields(s, "session", "model", "audio", "delegation", "input", "instructions", "safety_identifier", "speech_eagerness", "store"); ref != nil {
		return ref
	}
	audio, ref := object(s, "audio", "session.audio")
	if ref != nil {
		return ref
	}
	if ref := checkFields(audio, "session.audio", "format", "output"); ref != nil {
		return ref
	}
	d, ref := object(s, "delegation", "session.delegation")
	if d == nil {
		return ref
	}
	if kind := Str(d, "type"); kind != "client" && kind != "responses" {
		return refuse("session.delegation.type", "Delegation of type %q is not available through this gateway. Use client or responses.", kind)
	}
	if ref := checkFields(d, "session.delegation", "type", "responses", "acknowledgement_delay_ms"); ref != nil {
		return ref
	}
	resp, ref := object(d, "responses", "session.delegation.responses")
	if resp == nil {
		return ref
	}
	if ref := checkFields(resp, "session.delegation.responses", "model", "include_input_audio", "instructions", "max_output_tokens", "parallel_tool_calls",
		"reasoning", "service_tier", "text", "tool_choice", "tools"); ref != nil {
		return ref
	}
	if ref := checkTools(resp, "session.delegation.responses.tools", r); ref != nil {
		return ref
	}
	if v, ok := resp["model"]; ok {
		name, _ := v.(string)
		if r.Backend == nil {
			return refuse("session.delegation.responses.model", "Delegating to another model is not available.")
		}
		native, ref := r.Backend(name)
		if ref != nil {
			ref.Param = "session.delegation.responses.model"
			return ref
		}
		resp["model"] = native
		l.backend = native
	}
	if ref := setInstructions(resp, "session.delegation.responses", r, !l.briefed); ref != nil {
		return ref
	}
	l.briefed = r.Instructions != ""
	return nil
}

func (l *live) Server(raw []byte) Event {
	var ev struct {
		Type       string `json:"type"`
		Delta      string `json:"delta"`
		StartMs    int64  `json:"start_ms"`
		EndMs      int64  `json:"end_ms"`
		OffsetMs   int64  `json:"offset_ms"`
		Delegation struct {
			ID string `json:"id"`
		} `json:"delegation"`
		Session struct {
			ExpiresAt int64 `json:"expires_at"`
			Audio     struct {
				Format struct {
					Type string `json:"type"`
				} `json:"format"`
			} `json:"audio"`
		} `json:"session"`
		Usage *struct {
			Seconds float64 `json:"seconds"`
		} `json:"usage"`
		Event json.RawMessage `json:"event"`
		// Whose command this answers.
		ClientEventID string `json:"client_event_id"`
		Error         struct {
			ClientEventID string `json:"client_event_id"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &ev)
	l.mu.Lock()
	defer l.mu.Unlock()
	out := Event{Type: ev.Type, Raw: WithoutRules(raw, l.rules)}
	if ev.ClientEventID == hushID || ev.Error.ClientEventID == hushID {
		out.Raw = nil // Janus asked, not the caller
		l.hushed = "" // the model knows: what it says now is a new answer
	}
	switch ev.Type {
	case "session.started":
		l.format = ev.Session.Audio.Format.Type
		out.Started, out.Activity, out.ExpiresAt = true, true, ev.Session.ExpiresAt
	case "session.output_audio.delta":
		// Sent all the time, silence included: not a sign of activity.
		out.AudioMs, out.Ordered, out.Passes, out.Speech = audioMs(len(ev.Delta), l.format, 0), true, true, ev.Delta
		if l.hushed != "" && time.Since(l.spoke) >= hushFor {
			l.hushed = ""
		}
		if l.hushed != "" {
			// The stream goes on, so that the caller's player keeps time.
			out.Speech = silence(len(ev.Delta), l.format)
			out.Raw = Encode(map[string]any{"type": ev.Type, "delta": out.Speech})
		}
	case "session.output_transcript.delta":
		out.Ordered, out.Activity = true, true
		if l.hushed != "" && time.Since(l.spoke) >= hushFor {
			l.hushed = ""
		}
		l.spoke = time.Now()
		if l.hushed != "" {
			out.Raw = nil
			break
		}
		out.Transcripts = []Transcript{{Speaker: Model, Text: ev.Delta, StartMs: ev.StartMs, EndMs: ev.EndMs}}
	case "session.input_transcript.delta":
		out.Activity = true
		if strings.TrimSpace(ev.Delta) != "" {
			l.hushed = ""
		}
		out.Transcripts = []Transcript{{Speaker: Caller, Text: ev.Delta, StartMs: ev.StartMs, EndMs: ev.EndMs}}
	case "session.usage.updated":
		if ev.Usage != nil {
			out.Usage = []Usage{{Kind: UsageSeconds, Seconds: ev.Usage.Seconds}}
		}
	case "session.closed":
		l.closed, out.Closes = true, true
		if ev.Usage != nil {
			out.Usage = []Usage{{Kind: UsageSeconds, Seconds: ev.Usage.Seconds, Final: true}}
		}
	case "session.delegation.created":
		out.Activity = true
		out.Delegation = &Delegation{ID: ev.Delegation.ID, OffsetMs: ev.OffsetMs}
	case "response.event":
		// Under the gateway's instructions what the backend writes is
		// judged before it goes out, and has to stay in order meanwhile.
		out.Activity, out.Ordered = true, l.rules != ""
		l.delegated(ev.Event, &out)
		if l.hushed != "" && out.Raw != nil {
			out.Raw = Withhold(out.Raw, l.hushed)
			if len(out.Written) > 0 && !out.Written[0].Call {
				out.Written = nil
			}
		}
	}
	return out
}

// delegated reads an event of the backend model, nested in response.event.
func (l *live) delegated(raw json.RawMessage, out *Event) {
	var ev struct {
		Type     string          `json:"type"`
		Delta    json.RawMessage `json:"delta"`
		ItemID   string          `json:"item_id"`
		Response json.RawMessage `json:"response"`
		Item     json.RawMessage `json:"item"`
		// The whole of a text that ended.
		Text      string `json:"text"`
		Arguments string `json:"arguments"`
		Input     string `json:"input"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	switch ev.Type {
	case "response.created":
		if id, _ := responseHead(ev.Response); id != "" {
			l.began[id] = answerStart{l.backend, time.Now()}
		}
	case "response.output_item.done":
		var item struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			Arguments string `json:"arguments"`
			Input     string `json:"input"`
			Content   []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(ev.Item, &item)
		parts := []string{item.Arguments, item.Input}
		for _, c := range item.Content {
			parts = append(parts, c.Text)
		}
		text := strings.TrimSpace(strings.Join(parts, "\n"))
		if l.partial[item.ID] {
			text = ""
			delete(l.partial, item.ID)
		}
		out.Written = []Written{{Item: item.ID, Text: text, Final: true, Call: item.Arguments+item.Input != ""}}
		if item.Type == "web_search_call" {
			// Billed per search. The finished response is forwarded without
			// its output, so searches are counted here.
			out.Usage = []Usage{{Kind: UsageDelegated, Model: l.backend,
				Tokens: adapter.Usage{ToolCalls: map[string]int64{adapter.ToolWebSearch: 1}}}}
		}
	case "response.completed", "response.incomplete", "response.failed":
		id, named := responseHead(ev.Response)
		start := l.began[id]
		model := start.backend
		delete(l.began, id)
		u, ok := (&adapter.OpenAICompatible{}).ExtractUsage(ev.Response)
		if !ok || !u.Reported {
			return
		}
		if model == "" {
			model = l.backend
		}
		if model == "" {
			model = named
		}
		out.Usage = []Usage{{Kind: UsageDelegated, Model: model, Tokens: u, Final: true, Began: start.at}}
	default:
		// Text on its way: a reply, a tool call's arguments.
		var delta string
		call := strings.Contains(ev.Type, "_call_")
		switch {
		case strings.HasSuffix(ev.Type, ".delta") && json.Unmarshal(ev.Delta, &delta) == nil:
			l.partial[ev.ItemID] = true
			out.Written = []Written{{Item: ev.ItemID, Text: delta, Call: call}}
		case strings.HasSuffix(ev.Type, ".done") && ev.ItemID != "":
			// It repeats the text in full: read the last word of the
			// pieces, or all of it when there were none.
			text := ev.Text + ev.Arguments + ev.Input
			if l.partial[ev.ItemID] {
				text = ""
			}
			if text != "" {
				l.partial[ev.ItemID] = true
			}
			out.Written = []Written{{Item: ev.ItemID, Text: text, Final: true, Call: call}}
		}
	}
}

func responseHead(raw json.RawMessage) (id, model string) {
	var r struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.ID, r.Model
}

func (l *live) Finish() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.sent || l.closed || l.closing {
		return nil
	}
	return []byte(`{"type":"session.close","event_id":"janus_close"}`)
}

func (l *live) Finished() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.sent || l.closed
}

// Unheard is 0: GPT-Live transcribes everything as it hears it.
func (l *live) Unheard() time.Duration { return 0 }

// Unreported is 0: the session's length is all GPT-Live bills.
func (l *live) Unreported() int { return 0 }

// Discard is empty: the protocol has no event for it, so the call's error
// event says so itself.
func (l *live) Discard() [][]byte { return nil }

// Hush: GPT-Live has no event that stops the model, so its speech is replaced
// with silence, and it is told to stop, until it has taken that in, pauses or
// the caller speaks. What it says then is judged like any answer.
func (l *live) Hush(note string) [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hushed, l.spoke = note, time.Now()
	return [][]byte{Encode(map[string]any{"type": "session.instructions.append", "event_id": hushID, "delegation_id": nil,
		"content": "Stop talking now. You were giving away the answer to a schoolwork problem, and the child did not hear it. Do not say that answer. Say in one short sentence that they will learn more by working it out, then give one hint for the next step."})}
}

// silence is b64len of base64 audio in which nothing is heard.
func silence(b64len int, format string) string {
	quad := "AAAA"
	switch format {
	case "audio/pcmu", "g711_ulaw":
		quad = "////"
	case "audio/pcma", "g711_alaw":
		quad = "1dXV"
	}
	return strings.Repeat(quad, b64len/4)
}
