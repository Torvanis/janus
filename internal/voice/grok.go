package voice

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// grok is xAI's Grok Voice (/v1/realtime?model=grok-voice-…): the Realtime
// API's events, with these differences, measured on 2026-12-29:
//
//   - it is billed by session second while xAI listens for the end of the
//     caller's speech, by the speech sent either way when the caller does that
//     itself (turn_detection null), and by the text message on top;
//   - usage stands at the top of response.done: billable_audio_seconds counts
//     from the start of the session. Token counts are always 0, and what
//     passes after the last answer is never reported;
//   - it writes the whole answer within seconds, over a minute ahead of its
//     voice, and knows by itself how much of it was heard when the caller
//     interrupts;
//   - what the caller says is always transcribed, before the answer begins;
//   - errors do not name the event they answer;
//   - searches it runs are not reported at all.
type grok struct {
	*realtime
	own grokState
}

type grokState struct {
	sync.Mutex
	// manual is set while the caller says when its speech ends, and input
	// the form of that speech.
	manual bool
	input  string
	rate   int
	// checked is set while a check reads what is said.
	checked bool
	// cancels is how many answers Janus itself asked to stop, and flips how
	// many confirmations of nudge are to come.
	cancels, flips int
}

// grokLongest is the longest session xAI allows.
const grokLongest = 120 * time.Minute

// grokTranscriber writes down what the caller says, unasked.
const grokTranscriber = "grok-transcribe"

func newGrok() *grok {
	g := &grok{realtime: newRealtime()}
	g.transcribing, g.events, g.settings = grokTranscriber, grokClient, g.session
	return g
}

func (g *grok) Protocol() Protocol { return XAIRealtime }
func (g *grok) ByDuration() bool   { return true }
func (g *grok) Path(model string) string {
	return "/v1/realtime?model=" + url.QueryEscape(model)
}

// Unreported is 0: the length of the session is what xAI bills.
func (g *grok) Unreported() int { return 0 }

// grokClient are the client events Janus passes on, and their fields. xAI has
// neither conversation.item.retrieve nor output_audio_buffer.clear.
var grokClient = map[string][]string{
	"session.update":            {"session"},
	"input_audio_buffer.append": {"audio"}, "input_audio_buffer.commit": {}, "input_audio_buffer.clear": {},
	"conversation.item.create": {"item", "previous_item_id"}, "conversation.item.truncate": {"item_id", "content_index", "audio_end_ms"},
	"conversation.item.delete": {"item_id"}, "response.create": {"response"}, "response.cancel": {"response_id"},
}

// Update puts the gateway's instructions in place. Transcription is always on;
// words the caller told it to expect are taken back when a check begins to
// read what is said.
func (g *grok) Update(r Rules) []byte {
	g.own.Lock()
	g.own.checked = r.Transcription != ""
	g.own.Unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rules = r.Instructions
	session := map[string]any{}
	if r.Instructions != "" && !g.briefed {
		g.briefed = true
		session["instructions"] = r.Instructions
	}
	if r.Transcription != "" && g.steered {
		g.steered = false
		session["audio"] = map[string]any{"input": map[string]any{"transcription": map[string]any{"keyterms": []any{}}}}
	}
	if len(session) == 0 {
		return nil
	}
	g.realtime.own++
	return Encode(map[string]any{"type": "session.update", "event_id": openingID, "session": session})
}

func (g *grok) Client(ev map[string]any, r Rules) (ClientEvent, *Refusal) {
	out, ref := g.realtime.Client(ev, r)
	if ref != nil {
		return out, ref
	}
	switch out.Type {
	case "input_audio_buffer.append":
		g.own.Lock()
		if g.own.manual {
			out.Usage = []Usage{{Kind: UsageSpeech, Seconds: audioMs(len(Str(ev, "audio")), g.own.input, g.own.rate) / 1000}}
		}
		g.own.Unlock()
	case "conversation.item.create":
		if billedMessage(Obj(ev, "item")) {
			out.Usage = []Usage{{Kind: UsageMessage}}
		}
	case "session.update":
		out.Usage = unseen(Obj(ev, "session"))
	case "response.create":
		out.Usage = unseen(Obj(ev, "response"))
	}
	return out, nil
}

// billedMessage reports whether xAI bills an item by itself: all but a
// function's output, and speech, which counts as time.
func billedMessage(item map[string]any) bool {
	if Str(item, "type") == "function_call_output" {
		return false
	}
	parts, _ := item["content"].([]any)
	for _, p := range parts {
		part, _ := p.(map[string]any)
		if strings.HasSuffix(Str(part, "type"), "audio") {
			return false
		}
	}
	return true
}

// unseen notes tools that run at xAI.
func unseen(settings map[string]any) []Usage {
	tools, _ := settings["tools"].([]any)
	for _, t := range tools {
		tool, _ := t.(map[string]any)
		if Str(tool, "type") != "function" {
			return []Usage{{Kind: UsageUnseen}}
		}
	}
	return nil
}

func (g *grok) session(s map[string]any, r Rules) *Refusal {
	if ref := checkModel(s, "session.model", r); ref != nil {
		return ref
	}
	if ref := checkTools(s, "session.tools", r); ref != nil {
		return ref
	}
	if s["resumption"] != nil {
		return refuse("session.resumption", "Calls through this gateway are never recorded, so they cannot be resumed. Remove resumption.")
	}
	if s["replace"] != nil {
		return refuse("session.replace", "Replacing words in the speech is not available through this gateway: the transcript would not say what was heard.")
	}
	if ref := checkFields(s, "session", "type", "model", "audio", "instructions", "max_output_tokens", "modalities", "output_modalities", "parallel_tool_calls",
		"reasoning", "tool_choice", "tools", "turn_detection", "voice"); ref != nil {
		return ref
	}
	audio, ref := object(s, "audio", "session.audio")
	if ref != nil {
		return ref
	}
	if ref := checkFields(audio, "session.audio", "input", "output"); ref != nil {
		return ref
	}
	for _, side := range []struct {
		name   string
		fields []string
	}{{"input", []string{"format", "transcription", "transport", "turn_detection"}}, {"output", []string{"format", "speed", "transport", "voice"}}} {
		param := "session.audio." + side.name
		m, ref := object(audio, side.name, param)
		if ref != nil {
			return ref
		}
		if ref := checkFields(m, param, side.fields...); ref != nil {
			return ref
		}
		if t := m["transport"]; t != nil && t != "json" {
			return refuse(param+".transport", "This gateway carries speech as base64 inside JSON events. Remove transport.")
		}
		format, ref := object(m, "format", param+".format")
		if ref != nil {
			return ref
		}
		if kind := Str(format, "type"); format != nil && kind != "audio/pcm" && kind != "audio/pcmu" && kind != "audio/pcma" {
			return refuse(param+".format.type", "The speech format must be audio/pcm, audio/pcmu or audio/pcma.")
		}
		if side.name == "input" {
			if ref := g.transcript(m, r); ref != nil {
				return ref
			}
		}
	}
	return nil
}

// transcript checks how the caller wants its speech written down.
func (g *grok) transcript(in map[string]any, r Rules) *Refusal {
	const param = "session.audio.input.transcription"
	t, ref := object(in, "transcription", param)
	if t == nil {
		return ref
	}
	if ref := checkFields(t, param, "model", "language_hint", "keyterms"); ref != nil {
		return ref
	}
	if m := t["model"]; m != nil && m != grokTranscriber {
		return refuse(param+".model", "%s is the only transcription model of this provider's calls.", grokTranscriber)
	}
	if t["keyterms"] == nil {
		return nil
	}
	if r.Transcription != "" {
		// What the checks read must be what was said, not what the caller
		// told the transcriber to expect.
		return refuse(param, "Your organization checks what is said in calls, so the transcription takes no key terms.")
	}
	g.steered = true
	return nil
}

func (g *grok) Server(raw []byte) Event {
	out := g.realtime.Server(raw)
	switch out.Type {
	case "session.created":
		out.ExpiresAt = time.Now().Add(grokLongest).Unix()
		out.Usage = g.configured(raw)
	case "session.updated":
		out.Usage = g.configured(raw)
		if !g.inForce(raw) {
			out.Unchecked = "the call's instructions are not in force"
		}
	case "response.done":
		g.own.Lock()
		g.own.cancels = 0
		g.own.Unlock()
		var ev struct {
			Usage *struct {
				Seconds *float64 `json:"billable_audio_seconds"`
			} `json:"usage"`
		}
		if json.Unmarshal(raw, &ev) == nil && ev.Usage != nil && ev.Usage.Seconds != nil {
			out.Usage = []Usage{{Kind: UsageSeconds, Seconds: *ev.Usage.Seconds}}
		} else {
			out.Usage = nil // the tokens beside it are always 0
		}
	case "conversation.item.input_audio_transcription.updated":
		// What is heard so far, said again in full each time. The checks
		// read the words when they are complete, and not before that does
		// anybody else.
		out.Ordered, out.Activity = false, true
		g.own.Lock()
		if g.own.checked {
			out.Raw = nil
		}
		g.own.Unlock()
	case "error":
		g.failed(raw, &out)
	}
	return out
}

// configured reads the settings xAI confirms that matter to the bill.
func (g *grok) configured(raw []byte) []Usage {
	var ev struct {
		Session struct {
			Audio struct {
				Input struct {
					Format struct {
						Type string `json:"type"`
						Rate int    `json:"rate"`
					} `json:"format"`
					TurnDetection *struct {
						Type string `json:"type"`
					} `json:"turn_detection"`
				} `json:"input"`
			} `json:"audio"`
		} `json:"session"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return nil
	}
	in := ev.Session.Audio.Input
	g.own.Lock()
	defer g.own.Unlock()
	if g.own.flips > 0 {
		g.own.flips--
		return nil // the clock never stopped
	}
	g.own.input, g.own.rate = in.Format.Type, in.Format.Rate
	g.own.manual = in.TurnDetection == nil || in.TurnDetection.Type != "server_vad"
	return []Usage{{Kind: UsageClock, Running: !g.own.manual}}
}

// inForce reports whether the settings xAI confirms begin with the gateway's
// instructions, when there are any: an error would not say which event it is
// about.
func (g *grok) inForce(raw []byte) bool {
	g.mu.Lock()
	rules := g.rules
	g.mu.Unlock()
	if rules == "" {
		return true
	}
	var ev struct {
		Session struct {
			Instructions string `json:"instructions"`
		} `json:"session"`
	}
	return json.Unmarshal(raw, &ev) == nil && strings.HasPrefix(ev.Session.Instructions, rules)
}

// failed reads an error, which does not name the event it is about.
func (g *grok) failed(raw []byte, out *Event) {
	var ev struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &ev)
	g.mu.Lock()
	defer g.mu.Unlock()
	if strings.HasPrefix(ev.Error.Message, "Cancellation failed") {
		g.own.Lock()
		defer g.own.Unlock()
		if g.own.cancels > 0 { // nothing was left to stop
			g.own.cancels--
			clear(g.active)
			out.Raw = nil
		}
		return
	}
	if g.realtime.own > 0 && g.rules != "" {
		out.Raw, out.Unchecked = nil, "the call's instructions may have been refused"
	}
}

// Finish stops the answer being given: its end brings the time so far. What
// comes after the last answer is never reported.
func (g *grok) Finish() []byte {
	out := g.realtime.Finish()
	if out != nil {
		g.stops(1)
	}
	return out
}

func (g *grok) Hush(note string) [][]byte {
	out := g.realtime.Hush(note)
	g.stops(len(out))
	return out
}

func (g *grok) stops(n int) {
	g.own.Lock()
	defer g.own.Unlock()
	g.own.cancels += n
}

// stuckAfter is how long the person may be silent before Janus says that they
// are done. xAI decides that by what was said, mostly within half a second and
// at most two, but now and then not at all: once in 25 questions it waited for
// more until the person spoke again, 15 seconds later.
const stuckAfter = 4 * time.Second

// Due adds the end of an utterance that xAI does not see. It ignores a commit
// while it listens for that itself; turning that off for a moment makes it
// take what it has and answer.
func (g *grok) Due() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.on && !g.paused.IsZero() && time.Since(g.paused) > stuckAfter {
		g.paused, g.heard = time.Time{}, time.Now()
		g.own.Lock()
		g.own.flips += 2
		g.own.Unlock()
		return []map[string]any{{"type": "session.update", "event_id": noteID, "session": map[string]any{"turn_detection": nil}},
			{"type": "session.update", "event_id": noteID, "session": map[string]any{"turn_detection": map[string]any{"type": "server_vad"}}}}
	}
	return g.due()
}

// Heard is nil: xAI keeps count of what was played.
func (g *grok) Heard(string, int64) map[string]any { return nil }

// Open: what was said before stands in the instructions, because every text
// message is billed.
func (g *grok) Open(s Setup) []map[string]any {
	g.mu.Lock()
	g.enable()
	g.mu.Unlock()
	pcm := map[string]any{"type": "audio/pcm", "rate": 24000}
	instructions := s.Instructions
	if len(s.History) > 0 {
		instructions += "\n\n" + soFar(s.History)
	}
	session := map[string]any{"instructions": instructions, "tools": []any{askTool()}, "turn_detection": map[string]any{"type": "server_vad"},
		"audio": map[string]any{"input": map[string]any{"format": pcm}, "output": map[string]any{"format": pcm}}}
	if s.Voice != "" {
		session["voice"] = s.Voice
	}
	return []map[string]any{{"type": "session.update", "event_id": "janus_start", "session": session}}
}

// Recite asks for an answer to nothing, as with OpenAI's Realtime models.
// Nobody will speak, so xAI bills only the sentence.
func (g *grok) Recite(s Setup, text string) []map[string]any {
	pcm := map[string]any{"type": "audio/pcm", "rate": 24000}
	return []map[string]any{{"type": "session.update", "event_id": "janus_start", "session": map[string]any{
		"instructions": reciting + strconv.Quote(text), "voice": s.Voice, "turn_detection": nil, "reasoning": map[string]any{"effort": "none"},
		"audio": map[string]any{"input": map[string]any{"format": pcm}, "output": map[string]any{"format": pcm}}}},
		{"type": "response.create", "event_id": "janus_recite"}}
}

// grokVoices are the voices of xAI's list (GET /v1/tts/voices, 2026-12-29); a
// call takes each of them. All speak every language xAI supports.
var grokVoices = []Voice{
	{"eve", "Eve"}, {"ara", "Ara"}, {"altair", "Altair"}, {"atlas", "Atlas"}, {"aurora", "Aurora"}, {"carina", "Carina"}, {"castor", "Castor"},
	{"celeste", "Celeste"}, {"cosmo", "Cosmo"}, {"helios", "Helios"}, {"helix", "Helix"}, {"iris", "Iris"}, {"kepler", "Kepler"}, {"leo", "Leo"},
	{"liora", "Liora"}, {"lumen", "Lumen"}, {"luna", "Luna"}, {"lux", "Lux"}, {"naksh", "Naksh"}, {"orion", "Orion"}, {"perseus", "Perseus"},
	{"rex", "Rex"}, {"rigel", "Rigel"}, {"sal", "Sal"}, {"sirius", "Sirius"}, {"ursa", "Ursa"}, {"zagan", "Zagan"}, {"zenith", "Zenith"},
}
