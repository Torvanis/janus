// Package voice holds what differs between real-time voice providers: how
// their WebSocket is addressed, which client events may pass, what each
// server event means (audio, transcript, usage) and how a session is ended
// so the provider reports its final usage. The gateway (internal/httpapi)
// owns everything else: who may call, limits, quotas, checks and records.
//
// A provider is one Codec. Adding one means implementing Codec and naming
// its models in ForModel.
package voice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
)

// Protocol names a provider's session protocol.
type Protocol string

// The protocols Janus relays.
const (
	// OpenAILive is GPT-Live: full duplex, billed by session second.
	OpenAILive Protocol = "openai_live"
	// OpenAIRealtime is the OpenAI Realtime API: turns, billed by token.
	OpenAIRealtime Protocol = "openai_realtime"
	// ChatGPTLive is GPT-Live on a person's own ChatGPT plan (package
	// chatgpt): OpenAILive with fewer settings and voices of its own.
	ChatGPTLive Protocol = "chatgpt_live"
	// XAIRealtime is xAI's Grok Voice: the Realtime API's events with
	// differences of its own (grok.go), billed by session second.
	XAIRealtime Protocol = "xai_realtime"
)

// Delegates reports whether the voice model asks for answers, rather than
// giving them by itself.
func (p Protocol) Delegates() bool { return p == OpenAILive || p == ChatGPTLive }

// ForModel is the protocol a model speaks, from its provider name. ok is
// false for a model that is not a voice conversation model (speech
// recognition models share the "realtime" and "live" names).
func ForModel(native string) (Protocol, bool) {
	n := strings.ToLower(native)
	for _, not := range []string{"transcribe", "whisper", "translate"} {
		if strings.Contains(n, not) {
			return "", false
		}
	}
	switch {
	case strings.HasPrefix(n, "gpt-live") && strings.HasSuffix(n, "-codex"):
		return ChatGPTLive, true
	case strings.Contains(n, "gpt-live"):
		return OpenAILive, true
	case strings.Contains(n, "gpt-realtime"), strings.Contains(n, "gpt-4o-realtime"), strings.Contains(n, "gpt-4o-mini-realtime"):
		return OpenAIRealtime, true
	case strings.Contains(n, "grok-voice"):
		return XAIRealtime, true
	}
	return "", false
}

// New returns the codec for one call.
func New(p Protocol) Codec {
	switch p {
	case OpenAILive:
		return newLive()
	case ChatGPTLive:
		l := newLive()
		l.plan = true
		return l
	case Steps:
		return steps{}
	case XAIRealtime:
		return newGrok()
	}
	return newRealtime()
}

// Speaker says whose words a transcript carries.
type Speaker string

// Speakers.
const (
	Caller Speaker = "caller"
	Model  Speaker = "model"
)

// Transcript is a piece of text the provider reported for speech.
type Transcript struct {
	Speaker Speaker
	Text    string
	// Final marks the end of an utterance: nothing more will be added to
	// its last word.
	Final bool
	// StartMs and EndMs place the words on the session's timeline. A model's
	// words are heard Dialogue.SpeechLag later in its stream of speech.
	StartMs, EndMs int64
	// Item is the utterance the words belong to, where the provider names
	// it.
	Item string
	// Place is where the text ends in all that was transcribed of the
	// speaker, in bytes. It is set by whoever checks the text.
	Place int
	// Answers is the delegation the words answer, where the provider's
	// answers can come after something else was said ("" for unknown).
	Answers string
}

// Written is a piece of text the model wrote.
type Written struct {
	// Item tells texts that arrive at the same time apart.
	Item string
	Text string
	// Final marks the end of the item.
	Final bool
	// Call marks a tool call's arguments: the caller's program reads them,
	// nobody is told them.
	Call bool
}

// UsageKind says what a Usage report measures.
type UsageKind int

// Usage kinds.
const (
	// UsageSeconds is the session's cumulative length: it replaces the
	// figure before it.
	UsageSeconds UsageKind = iota
	// UsageResponse is one model response's tokens: reports are summed.
	UsageResponse
	// UsageTranscription is one transcribed utterance, billed by the
	// transcription model: reports are summed.
	UsageTranscription
	// UsageDelegated is one response of the backend model a voice session
	// delegated to, billed by that model.
	UsageDelegated
	// UsageClock says whether the provider bills the time that passes
	// (Running) or, from now on, only the speech sent either way.
	UsageClock
	// UsageSpeech is speech of the caller, in seconds, that the provider
	// bills and has not reported yet: summed until the next UsageSeconds.
	UsageSpeech
	// UsageMessage is one text message the provider bills by itself.
	UsageMessage
	// UsageUnseen says that the provider may run tools it bills and never
	// reports.
	UsageUnseen
)

// Usage is one usage report.
type Usage struct {
	Kind UsageKind
	// Seconds is the session length (UsageSeconds) or the audio length of
	// an utterance billed by duration (UsageTranscription).
	Seconds float64
	// Final marks the provider's own closing total.
	Final bool
	// Running is set while the provider bills the time that passes
	// (UsageClock).
	Running bool
	// Tokens are the provider's counts.
	Tokens adapter.Usage
	// Model is the provider's name of the model that did the work, when it
	// is not the voice model.
	Model string
	// Began is when a delegated answer started; zero when that was not seen.
	Began time.Time
}

// Event is what one provider event means to the gateway.
type Event struct {
	Type string
	// Raw is what the caller receives; nil when the event answers something
	// Janus itself sent.
	Raw []byte
	// AudioMs is the length of the speech the event carries.
	AudioMs float64
	// Ordered keeps the event in line behind the audio before it. Other
	// events overtake queued audio.
	Ordered bool
	// Speech is the event's audio, base64 as it came.
	Speech string
	// Delegation is set when the voice model asks for an answer.
	Delegation *Delegation
	// Utterance is the item id of something the caller finished saying,
	// whose transcript is still to come.
	Utterance string
	// Passes is set when the event may go ahead of text that is still being
	// checked (Gate): speech, which never waits, and what opens the items
	// speech belongs to.
	Passes bool
	// Begins marks the start of a new answer: it waits for the text of the
	// one before.
	Begins bool
	// Closes marks an event that ends an item, or the session: text of it
	// still being checked is settled first.
	Closes bool
	// Gate holds the event back until it is opened; nil for none.
	Gate *Gate
	// Interrupts is set when the caller started talking over the model:
	// speech not yet delivered must be dropped.
	Interrupts  bool
	Transcripts []Transcript
	// Written is model output that is not speech (a text reply, a tool
	// call's arguments), as it arrives.
	Written []Written
	Usage   []Usage
	// Activity marks an event that shows the conversation is going on.
	Activity bool
	// Started is set once the provider's session runs.
	Started bool
	// Unchecked says why speech could not be transcribed, so it cannot be
	// checked.
	Unchecked string
	// ExpiresAt is the provider's own deadline (Unix seconds), 0 if none.
	ExpiresAt int64
}

// Rules are what the gateway allows on this call.
type Rules struct {
	// Names are the names the caller may use for the call's model, and
	// Native the provider's.
	Names  []string
	Native string
	// Transcription is the model that transcribes the caller when the
	// caller did not ask for transcripts but checks need them; "" when no
	// check does.
	Transcription string
	// WebSearch and MCP allow tools that run at the provider.
	WebSearch bool
	MCP       bool
	// Backend resolves the model a session wants to delegate to: the
	// provider's name for it, or why the caller may not use it.
	Backend func(name string) (string, *Refusal)
	// Instructions are the gateway's own, for a covered child ("" for
	// none). They are placed first wherever the provider takes instructions.
	// The caller can add to them, but neither leave them out nor replace
	// them, and has no other way to instruct the model.
	Instructions string
}

// Refusal is a client event Janus does not pass on.
type Refusal struct {
	// NotGranted marks a model the caller has no access to.
	NotGranted bool
	Param      string
	Message    string
}

func refuse(param, format string, args ...any) *Refusal {
	return &Refusal{Param: param, Message: fmt.Sprintf(format, args...)}
}

// ClientEvent is a client event that may be passed on.
type ClientEvent struct {
	Type string
	// Forward is what the provider receives, rebuilt from what was
	// checked, so two JSON readers can never see different things.
	Forward []byte
	// Audio marks caller audio: nothing in it can be read as text.
	Audio bool
	// Interrupts is set when the caller told the provider to stop talking.
	Interrupts bool
	// Activity marks an event that shows the conversation is going on.
	Activity bool
	// Ends is set when the caller asked to end the session.
	Ends bool
	// Messages are what the event adds to the conversation. Only read when
	// the rules have instructions.
	Messages []Message
	// Usage is what the event itself adds to the bill.
	Usage []Usage
}

// Codec is one provider protocol, for one call. Its methods may be called
// from different goroutines.
type Codec interface {
	Protocol() Protocol
	// Path is the provider endpoint below its host, with the query it needs.
	Path(nativeModel string) string
	// ModelInFirstEvent reports whether the caller names the model in its
	// first event rather than in the URL.
	ModelInFirstEvent() bool
	// Update is what Janus itself sends the provider when a call opens,
	// before anything from the caller, and when the rules change during it;
	// nil for nothing.
	Update(r Rules) []byte
	// Client checks one client event.
	Client(ev map[string]any, r Rules) (ClientEvent, *Refusal)
	// Server reads one provider event.
	Server(raw []byte) Event
	// Finish asks the provider to finish so that it reports final usage;
	// nil when there is nothing to ask for.
	Finish() []byte
	// Finished reports whether the final usage has arrived.
	Finished() bool
	// Unheard is how long the oldest utterance has been waiting for its
	// transcript, 0 when none is. An utterance nobody can read was not
	// checked.
	Unheard() time.Duration
	// Unreported is how many answers the provider began without reporting
	// their usage.
	Unreported() int
	// ByDuration reports whether the provider bills session time.
	ByDuration() bool
	// Discard are events telling the caller's client to drop the speech it
	// has buffered.
	Discard() [][]byte
	// Hush stops the answer being given, but not the call. It returns what
	// the provider has to be sent; from then on Server withholds the rest
	// of the answer, with note in place of its text.
	Hush(note string) [][]byte
}

// maxValues bounds the JSON values in one event. The size of a message does
// not bound what decoding it takes: 15 MB of {"a":0} becomes 700 MB in
// memory. Recordings and pictures are single long strings, so an honest event
// stays far below it.
const maxValues = 50_000

// tooManyValues counts the marks between values, outside strings.
func tooManyValues(raw []byte) bool {
	n, quoted := 0, false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == '{' || c == '['):
			if n++; n > maxValues {
				return true
			}
		}
	}
	return false
}

// Decode reads a client event. Numbers keep their exact form, and of a
// repeated field only the last value survives (Encode then sends just that).
func Decode(raw []byte) (map[string]any, error) {
	if tooManyValues(raw) {
		return nil, fmt.Errorf("more than %d values in one event", maxValues)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var ev map[string]any
	if err := dec.Decode(&ev); err != nil {
		return nil, err
	}
	if ev == nil {
		return nil, fmt.Errorf("not a JSON object")
	}
	if dec.More() {
		return nil, fmt.Errorf("more than one JSON value")
	}
	return ev, nil
}

// Encode is the wire form of an event.
func Encode(ev map[string]any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ev); err != nil {
		return nil
	}
	return bytes.TrimRight(b.Bytes(), "\n")
}

// Str reads a string field of an event ("" when absent).
func Str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// Obj reads an object field of an event (nil when absent).
func Obj(m map[string]any, key string) map[string]any {
	o, _ := m[key].(map[string]any)
	return o
}

// object reads a field that must be an object when it is given. A value of
// another kind would pass the checks of what is inside it.
func object(m map[string]any, key, param string) (map[string]any, *Refusal) {
	v := m[key]
	if v == nil {
		return nil, nil
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, refuse(param, "%s must be an object.", param)
	}
	return o, nil
}

// checkEvent refuses a field next to an event's own. The provider would
// ignore it, but it could mislead the checks that read the event's text.
func checkEvent(ev map[string]any, fields []string) *Refusal {
	for _, key := range slices.Sorted(maps.Keys(ev)) {
		if key != "type" && key != "event_id" && !slices.Contains(fields, key) {
			return refuse(key, "%s has no field %q.", Str(ev, "type"), key)
		}
	}
	if v, ok := ev["event_id"]; ok && v != nil {
		if _, text := v.(string); !text {
			return refuse("event_id", "event_id must be a string.")
		}
	}
	return nil
}

// checkAudio makes sure an audio event carries audio: it is not read by the
// checks.
func checkAudio(ev map[string]any) *Refusal {
	if _, ok := ev["audio"].(string); !ok {
		return refuse("audio", "audio must be a base64 string.")
	}
	return nil
}

// checkFields refuses a setting Janus does not know. Providers keep adding
// settings, some of which name another model or run something at the provider,
// so what may pass is listed rather than what may not.
func checkFields(m map[string]any, param string, known ...string) *Refusal {
	for _, key := range slices.Sorted(maps.Keys(m)) {
		if key == "prompt" && m[key] != nil {
			return refuse(param+".prompt", "Prompts stored at the provider cannot be used through this gateway. Send the instructions themselves.")
		}
		if m[key] != nil && !slices.Contains(known, key) {
			return refuse(param+"."+key, "%s is not available on voice calls through this gateway.", param+"."+key)
		}
	}
	return nil
}

// checkModel allows only the call's own model and writes the provider's
// name for it.
func checkModel(session map[string]any, param string, r Rules) *Refusal {
	v, named := session["model"]
	if !named {
		return nil
	}
	name, _ := v.(string)
	for _, n := range append([]string{r.Native}, r.Names...) {
		if name == n && n != "" {
			session["model"] = r.Native
			return nil
		}
	}
	return refuse(param, "The model cannot change during a call. End this call and start another one with the model you want.")
}

// checkTools refuses tools that run at the provider unless the
// administrator allows them. Tools the caller's own program runs always pass.
func checkTools(holder map[string]any, param string, r Rules) *Refusal {
	v, ok := holder["tools"]
	if !ok || v == nil {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		return refuse(param, "tools must be a list.")
	}
	for _, t := range list {
		tool, _ := t.(map[string]any)
		switch kind := Str(tool, "type"); {
		case kind == "function", kind == "custom":
		case strings.HasPrefix(kind, "web_search") && r.WebSearch:
		case kind == "mcp" && r.MCP:
		case strings.HasPrefix(kind, "web_search"):
			return refuse(param, "Web search during voice calls is turned off. An administrator can allow it in the voice settings.")
		case kind == "mcp":
			return refuse(param, "MCP servers the provider calls directly are turned off for voice calls. An administrator can allow them in the voice settings.")
		default:
			return refuse(param, "The tool type %q runs at the provider and is not available in voice calls. Function tools, which your program runs, are.", kind)
		}
	}
	return nil
}

// audioMs is how long a base64 audio payload plays. rate is the sample rate of
// PCM, 0 for the usual 24 kHz.
func audioMs(b64len int, format string, rate int) float64 {
	n := float64(b64len) * 3 / 4
	switch format {
	case "audio/pcmu", "audio/pcma", "g711_ulaw", "g711_alaw":
		return n / 8 // 8 kHz, one byte a sample
	}
	if rate <= 0 {
		rate = 24000
	}
	return n * 500 / float64(rate) // PCM16
}
