package voice

import (
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
)

// openingID marks the session.update Janus sends itself: its instructions,
// and what turns on transcription.
const openingID = "janus_transcription"

// realtime is OpenAI's Realtime protocol (/v1/realtime?model=). Usage comes
// per response in response.done, whose input counts the conversation so far
// again (that is how it is billed: summed), and per utterance for the
// transcription model.
type realtime struct {
	mu     sync.Mutex
	format string
	rate   int
	// events are the client events that may pass, with their fields, and
	// settings checks a session.update. They differ between the providers
	// that speak the protocol.
	events   map[string][]string
	settings func(session map[string]any, r Rules) *Refusal
	// interrupts mirrors turn_detection.interrupt_response: whether the
	// caller talking stops the model.
	interrupts bool
	// active are responses the provider is still producing.
	active map[string]bool
	// untranscribed are utterances whose transcription is still to come.
	untranscribed map[string]time.Time
	transcribing  string
	// steered is set while the caller's own hints shape the transcript.
	steered bool
	// own is how many answers to Janus's own session.update are still to
	// come; they are not the caller's.
	own int
	// partial are the items whose transcript came in pieces, so its full
	// text at the end is not read twice.
	partial map[string]bool
	// finishing is set once Finish was called.
	finishing bool
	// spoken is how much speech has come so far, in ms.
	spoken float64
	// rules are the gateway's instructions, and briefed is set once the
	// provider was sent them.
	rules   string
	briefed bool
	// hushed are the unfinished responses that were stopped, and note what
	// stands in place of their text.
	hushed map[string]bool
	note   string
	// from is where in the speech each item of the model begins, in ms, and
	// spoke the item each unfinished response speaks in.
	from  map[string]float64
	spoke map[string]string
	// asks is what a conversation Janus conducts needs (ask.go).
	asks
}

func newRealtime() *realtime {
	c := &realtime{interrupts: true, active: map[string]bool{}, untranscribed: map[string]time.Time{}, partial: map[string]bool{}, hushed: map[string]bool{},
		from: map[string]float64{}, spoke: map[string]string{}, events: realtimeClient}
	c.settings = c.session
	return c
}

func (c *realtime) Protocol() Protocol { return OpenAIRealtime }
func (c *realtime) Path(model string) string {
	return "/v1/realtime?model=" + url.QueryEscape(model)
}
func (c *realtime) ModelInFirstEvent() bool { return false }
func (c *realtime) ByDuration() bool        { return false }

// Update puts the gateway's instructions in place, and turns on transcription
// of the caller when checks need it and the caller has not asked for it, or
// asked for one it steers.
func (c *realtime) Update(r Rules) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rules = r.Instructions
	session := map[string]any{"type": "realtime"}
	if r.Instructions != "" && !c.briefed {
		c.briefed = true
		session["instructions"] = r.Instructions
	}
	if r.Transcription != "" && (c.transcribing == "" || c.steered) {
		c.transcribing, c.steered = r.Transcription, false
		session["audio"] = map[string]any{"input": map[string]any{"transcription": map[string]any{"model": r.Transcription}}}
	}
	if len(session) == 1 {
		return nil
	}
	c.own++
	return Encode(map[string]any{"type": "session.update", "event_id": openingID, "session": session})
}

// realtimeClient are the client events Janus passes on, and their fields.
var realtimeClient = map[string][]string{
	"session.update":            {"session"},
	"input_audio_buffer.append": {"audio"}, "input_audio_buffer.commit": {}, "input_audio_buffer.clear": {},
	"conversation.item.create": {"item", "previous_item_id"}, "conversation.item.truncate": {"item_id", "content_index", "audio_end_ms"},
	"conversation.item.delete": {"item_id"}, "conversation.item.retrieve": {"item_id"},
	"response.create": {"response"}, "response.cancel": {"response_id"}, "output_audio_buffer.clear": {},
}

func (c *realtime) Client(ev map[string]any, r Rules) (ClientEvent, *Refusal) {
	kind := Str(ev, "type")
	out := ClientEvent{Type: kind}
	fields, known := c.events[kind]
	if !known {
		return out, refuse("type", "Voice calls through this gateway do not take the event %q.", kind)
	}
	if ref := checkEvent(ev, fields); ref != nil {
		return out, ref
	}
	if id := Str(ev, "event_id"); id == openingID || id == hushID {
		return out, refuse("event_id", "The event id %q is reserved.", id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch kind {
	case "input_audio_buffer.append":
		if ref := checkAudio(ev); ref != nil {
			return out, ref
		}
		out.Audio = true
	case "session.update":
		s, ref := object(ev, "session", "session")
		if ref == nil && s != nil {
			ref = c.settings(s, r)
		}
		if ref == nil && s != nil {
			ref = setInstructions(s, "session", r, false)
		}
		if ref != nil {
			return out, ref
		}
	case "conversation.item.create":
		item, ref := object(ev, "item", "item")
		if ref == nil {
			ref = spokenItem(item, "item", r)
		}
		if ref == nil && r.Instructions != "" {
			out.Messages, ref = childItem(ev["item"], "item")
		}
		if ref != nil {
			return out, ref
		}
		for i := range out.Messages {
			// Janus's own note is nobody's words.
			out.Messages[i].Tool = out.Messages[i].Tool || (c.on && Str(ev, "event_id") == noteID)
		}
	case "response.create":
		resp, ref := object(ev, "response", "response")
		if ref == nil {
			ref = response(resp, r)
		}
		if ref == nil && resp != nil {
			ref = setInstructions(resp, "response", r, false)
		}
		if ref == nil && r.Instructions != "" {
			out.Messages, ref = childItems(resp["input"], "response.input")
		}
		if ref != nil {
			return out, ref
		}
	case "response.cancel", "conversation.item.truncate", "output_audio_buffer.clear":
		out.Interrupts = true
	}
	out.Activity = !out.Audio
	out.Forward = Encode(ev)
	return out, nil
}

func (c *realtime) session(s map[string]any, r Rules) *Refusal {
	if kind := Str(s, "type"); kind != "" && kind != "realtime" {
		return refuse("session.type", "Only realtime sessions are available. For transcription use /v1/audio/transcriptions.")
	}
	if ref := checkModel(s, "session.model", r); ref != nil {
		return ref
	}
	if ref := checkTools(s, "session.tools", r); ref != nil {
		return ref
	}
	if s["tracing"] != nil {
		// A trace is a copy of the conversation kept at the provider.
		return refuse("session.tracing", "Calls through this gateway are never recorded. Remove tracing.")
	}
	if ref := checkFields(s, "session", "type", "model", "audio", "include", "instructions", "max_output_tokens", "output_modalities", "parallel_tool_calls",
		"reasoning", "tool_choice", "tools", "tracing", "truncation"); ref != nil {
		return ref
	}
	audio, ref := object(s, "audio", "session.audio")
	if ref != nil {
		return ref
	}
	if ref := checkFields(audio, "session.audio", "input", "output"); ref != nil {
		return ref
	}
	in, ref := object(audio, "input", "session.audio.input")
	if ref != nil {
		return ref
	}
	if ref := checkFields(in, "session.audio.input", "format", "noise_reduction", "transcription", "turn_detection"); ref != nil {
		return ref
	}
	return c.transcript(in, r)
}

// transcript checks how the caller wants its speech written down.
func (c *realtime) transcript(in map[string]any, r Rules) *Refusal {
	if _, set := in["transcription"]; !set {
		return nil
	}
	const param = "session.audio.input.transcription"
	t, ref := object(in, "transcription", param)
	if ref != nil {
		return ref
	}
	if t == nil {
		c.transcribing, c.steered = r.Transcription, false
		if r.Transcription != "" {
			// A check reads what is said: transcription stays on.
			in["transcription"] = map[string]any{"model": r.Transcription}
		}
		return nil
	}
	steered := t["prompt"] != nil || t["keywords"] != nil
	if steered && r.Transcription != "" {
		// What the checks read must be what was said, not what the caller
		// told the transcriber to expect.
		return refuse(param, "Your organization checks what is said in calls, so the transcription takes no prompt or keywords.")
	}
	name := Str(t, "model")
	if name == "" && r.Transcription != "" && c.transcribing == "" {
		name = r.Transcription
		t["model"] = name
	}
	if name != "" {
		if m := adapter.GuessModalities(name); len(m) != 1 || m[0] != adapter.ModalitySTT {
			return refuse(param+".model", "%q is not a transcription model.", name)
		}
		c.transcribing = name
	}
	c.steered = c.steered || steered // hints stay until the transcription is replaced
	return nil
}

// response checks a response.create.
func response(resp map[string]any, r Rules) *Refusal {
	if ref := checkModel(resp, "response.model", r); ref != nil {
		return ref
	}
	if ref := checkTools(resp, "response.tools", r); ref != nil {
		return ref
	}
	if ref := checkFields(resp, "response", "model", "audio", "conversation", "input", "instructions", "max_output_tokens", "metadata", "output_modalities",
		"parallel_tool_calls", "reasoning", "tool_choice", "tools"); ref != nil {
		return ref
	}
	items, _ := resp["input"].([]any)
	for _, it := range items {
		item, _ := it.(map[string]any)
		if ref := spokenItem(item, "response.input", r); ref != nil {
			return ref
		}
	}
	return nil
}

// spokenItem refuses recorded speech inside a text event while a policy
// reads what is said: the provider does not transcribe it, so it would
// reach the model unread.
func spokenItem(item map[string]any, param string, r Rules) *Refusal {
	if r.Transcription == "" {
		return nil
	}
	parts, _ := item["content"].([]any)
	for _, p := range parts {
		part, _ := p.(map[string]any)
		if _, audio := part["audio"]; audio || strings.HasSuffix(Str(part, "type"), "audio") {
			return refuse(param, "Your organization checks what is said in calls, and recorded speech sent this way cannot be checked. Stream it with input_audio_buffer.append instead.")
		}
	}
	return nil
}

type realtimeUsage struct {
	Type         string  `json:"type"`
	Seconds      float64 `json:"seconds"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	In           struct {
		Audio  int64 `json:"audio_tokens"`
		Image  int64 `json:"image_tokens"`
		Cached int64 `json:"cached_tokens"`
		Split  struct {
			Audio int64 `json:"audio_tokens"`
			Image int64 `json:"image_tokens"`
		} `json:"cached_tokens_details"`
	} `json:"input_token_details"`
	Out struct {
		Audio int64 `json:"audio_tokens"`
	} `json:"output_token_details"`
}

func (u realtimeUsage) tokens() adapter.Usage {
	out := adapter.Usage{Reported: true, TokensIn: u.InputTokens, TokensOut: u.OutputTokens, TokensCached: u.In.Cached,
		Modalities: map[string]adapter.ModalityTokens{}}
	if a := (adapter.ModalityTokens{In: u.In.Audio, Out: u.Out.Audio, Cached: u.In.Split.Audio}); a != (adapter.ModalityTokens{}) {
		out.Modalities["audio"] = a
	}
	if i := (adapter.ModalityTokens{In: u.In.Image, Cached: u.In.Split.Image}); i != (adapter.ModalityTokens{}) {
		out.Modalities["image"] = i
	}
	return out
}

type realtimeEvent struct {
	Type       string `json:"type"`
	Delta      string `json:"delta"`
	ItemID     string `json:"item_id"`
	ResponseID string `json:"response_id"`
	Transcript string `json:"transcript"`
	Text       string `json:"text"`
	Arguments  string `json:"arguments"`
	Session    *struct {
		ExpiresAt int64 `json:"expires_at"`
		Audio     struct {
			Input struct {
				TurnDetection *struct {
					Interrupt *bool `json:"interrupt_response"`
				} `json:"turn_detection"`
			} `json:"input"`
			Output struct {
				Format struct {
					Type string `json:"type"`
					Rate int    `json:"rate"`
				} `json:"format"`
			} `json:"output"`
		} `json:"audio"`
	} `json:"session"`
	CallID   string `json:"call_id"`
	Response struct {
		ID     string         `json:"id"`
		Status string         `json:"status"`
		Usage  *realtimeUsage `json:"usage"`
	} `json:"response"`
	Usage *realtimeUsage `json:"usage"`
	Error struct {
		EventID string `json:"event_id"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// textItem tells an item's text from its transcript in partial.
const textItem = "/text"

func (c *realtime) Server(raw []byte) Event {
	var ev realtimeEvent
	_ = json.Unmarshal(raw, &ev)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := Event{Type: ev.Type, Raw: WithoutRules(raw, c.rules)}
	switch ev.Type {
	case "session.created", "session.updated":
		c.configured(ev, &out)
	case "error":
		if ev.Error.EventID == openingID {
			out.Raw = nil
			out.Unchecked = "the call's settings could not be put in place: " + ev.Error.Code
			c.own = max(0, c.own-1)
		}
		if ev.Error.Code == "response_cancel_not_active" && c.finishing {
			clear(c.active) // nothing was left to cancel
			out.Raw = nil
		}
		if ev.Error.EventID == hushID {
			out.Raw = nil
		}
		if ev.Error.Code == "conversation_already_has_active_response" && c.refused() {
			out.Raw = nil
		}
	case "input_audio_buffer.speech_started":
		out.Activity, out.Interrupts = true, c.interrupts
		c.hears(true)
	case "input_audio_buffer.speech_stopped":
		c.hears(false)
	case "input_audio_buffer.committed":
		out.Activity = true
		c.hears(false)
		c.heard, c.paused = time.Now(), time.Time{}
		if c.transcribing != "" && ev.ItemID != "" {
			c.untranscribed[ev.ItemID] = time.Now()
			out.Utterance = ev.ItemID
		}
	case "conversation.item.input_audio_transcription.delta":
		out.Activity = true
		c.partial[ev.ItemID] = true
		out.Transcripts = []Transcript{{Speaker: Caller, Text: ev.Delta, Item: ev.ItemID}}
	case "conversation.item.input_audio_transcription.completed":
		out.Activity = true
		out.Transcripts = []Transcript{{Speaker: Caller, Text: c.rest(ev), Final: true, Item: ev.ItemID}}
		delete(c.untranscribed, ev.ItemID)
		out.Usage = c.transcription(ev.Usage)
	case "conversation.item.input_audio_transcription.failed":
		delete(c.untranscribed, ev.ItemID)
		out.Unchecked = "an utterance could not be transcribed: " + ev.Error.Code
	case "response.created":
		out.Ordered, out.Activity, out.Begins = true, true, true
		c.active[ev.Response.ID] = true
		c.begins(ev.Response.ID)
	case "response.done":
		out.Ordered, out.Activity, out.Closes = true, true, true
		delete(c.active, ev.Response.ID)
		if item := c.spoke[ev.Response.ID]; item != "" {
			// It was cut off: no transcript.done says how far it got.
			out.Transcripts = []Transcript{c.saidAll(item, ev.Response.ID, "")}
		}
		c.ends(ev.Response.ID, ev.Response.Status == "cancelled" && !c.hushed[ev.Response.ID])
		if ev.Response.Usage != nil {
			out.Usage = []Usage{{Kind: UsageResponse, Tokens: ev.Response.Usage.tokens()}}
		}
	case "response.output_audio.delta", "response.audio.delta":
		out.Ordered, out.Activity, out.Passes = true, true, true
		out.AudioMs, out.Speech = audioMs(len(ev.Delta), c.format, c.rate), ev.Delta
		c.speaks(ev)
		c.spoken += out.AudioMs
	case "response.output_audio_transcript.delta", "response.audio_transcript.delta":
		out.Ordered, out.Activity = true, true
		c.partial[ev.ItemID] = true
		c.speaks(ev)
		out.Transcripts = []Transcript{{Speaker: Model, Text: ev.Delta, Item: ev.ItemID, StartMs: int64(c.spoken), EndMs: int64(c.spoken), Answers: c.answering[ev.ResponseID]}}
	case "response.output_audio_transcript.done", "response.audio_transcript.done":
		out.Ordered = true
		c.speaks(ev)
		out.Transcripts = []Transcript{c.saidAll(ev.ItemID, ev.ResponseID, c.rest(ev))}
	case "response.output_text.delta", "response.text.delta", "response.function_call_arguments.delta", "response.mcp_call_arguments.delta":
		out.Ordered, out.Activity = true, true
		c.partial[ev.ItemID+textItem] = true
		out.Written = []Written{{Item: ev.ItemID, Text: ev.Delta, Call: strings.Contains(ev.Type, "_call_")}}
	case "response.output_text.done", "response.text.done", "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		out.Ordered = true
		text := ev.Text + ev.Arguments
		if c.partial[ev.ItemID+textItem] {
			delete(c.partial, ev.ItemID+textItem)
			text = ""
		}
		out.Written = []Written{{Item: ev.ItemID, Text: text, Final: true, Call: strings.Contains(ev.Type, "_call_")}}
		if ev.Type == "response.function_call_arguments.done" {
			out.Delegation = c.called(ev.ResponseID, ev.CallID, ev.Arguments)
		}
	default:
		// Everything else about a response, and the items it adds, stays
		// in line with its audio.
		out.Ordered = strings.HasPrefix(ev.Type, "response.") || strings.HasPrefix(ev.Type, "conversation.item.")
		out.Passes = strings.HasSuffix(ev.Type, ".added")
		out.Closes = ev.Type == "response.content_part.done" || ev.Type == "response.output_item.done"
	}
	c.withhold(ev, &out)
	return out
}

// configured reads the session settings the provider confirms.
func (c *realtime) configured(ev realtimeEvent, out *Event) {
	out.Started = true
	if s := ev.Session; s != nil {
		out.ExpiresAt = s.ExpiresAt
		c.format, c.rate = s.Audio.Output.Format.Type, s.Audio.Output.Format.Rate
		td := s.Audio.Input.TurnDetection
		c.interrupts = td != nil && (td.Interrupt == nil || *td.Interrupt)
	}
	if ev.Type == "session.updated" && c.own > 0 {
		c.own--
		out.Raw = nil
	}
}

// speaks notes where in the speech an item of the model begins.
func (c *realtime) speaks(ev realtimeEvent) {
	if ev.ItemID == "" {
		return
	}
	delete(c.mute, ev.ResponseID)
	if _, known := c.from[ev.ItemID]; !known {
		c.from[ev.ItemID] = c.spoken
		c.spoke[ev.ResponseID] = ev.ItemID
	}
}

// saidAll ends an item's transcript and says from where to where it was
// spoken. The words themselves come without times, ahead of the speech or
// behind it by up to three seconds.
func (c *realtime) saidAll(item, response, rest string) Transcript {
	t := Transcript{Speaker: Model, Text: rest, Final: true, Item: item, StartMs: int64(c.from[item]), EndMs: int64(c.spoken), Answers: c.answering[response]}
	delete(c.from, item)
	delete(c.spoke, response)
	return t
}

// rest is the part of a finished transcript that did not come in pieces.
func (c *realtime) rest(ev realtimeEvent) string {
	if c.partial[ev.ItemID] {
		delete(c.partial, ev.ItemID)
		return ""
	}
	return ev.Transcript
}

func (c *realtime) transcription(u *realtimeUsage) []Usage {
	if u == nil {
		return nil
	}
	out := Usage{Kind: UsageTranscription, Model: c.transcribing}
	if u.Type == "duration" {
		out.Seconds = u.Seconds
	} else {
		out.Tokens = u.tokens()
	}
	return []Usage{out}
}

func (c *realtime) Finish() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishing = true
	if len(c.active) == 0 {
		return nil
	}
	return []byte(`{"type":"response.cancel"}`)
}

// Finished waits for the usage of every response begun and every utterance
// being transcribed.
func (c *realtime) Finished() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.active) == 0 && len(c.untranscribed) == 0
}

// Unheard is the age of the oldest utterance without a transcript.
func (c *realtime) Unheard() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var oldest time.Duration
	for _, since := range c.untranscribed {
		oldest = max(oldest, time.Since(since))
	}
	return oldest
}

// Unreported counts responses begun whose usage never arrived.
func (c *realtime) Unreported() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.active)
}

// Discard is the event clients already know as "drop what you have buffered".
func (c *realtime) Discard() [][]byte {
	return [][]byte{[]byte(`{"type":"output_audio_buffer.cleared","event_id":"janus_discard","response_id":""}`)}
}

// Hush cancels what the provider is still producing.
func (c *realtime) Hush(note string) (out [][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.note = note
	for id := range c.active {
		c.hushed[id] = true
		out = append(out, Encode(map[string]any{"type": "response.cancel", "event_id": hushID, "response_id": id}))
	}
	return out
}

// withhold takes the answer out of what still arrives of a stopped response.
func (c *realtime) withhold(ev realtimeEvent, out *Event) {
	id := ev.ResponseID
	if ev.Type == "response.done" {
		id = ev.Response.ID
	}
	if out.Raw == nil || !c.hushed[id] {
		return
	}
	out.Speech = ""
	call := len(out.Written) > 0 && out.Written[0].Call
	if out.Raw = Withhold(out.Raw, c.note); !call {
		out.Transcripts, out.Written = nil, nil
	}
	if ev.Type == "response.done" {
		delete(c.hushed, id)
	}
}
