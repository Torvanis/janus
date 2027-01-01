package voice

import (
	"encoding/base64"
	"strconv"
	"time"
)

// Dialogue is what a codec offers for a conversation that Janus itself
// conducts (a voice call in Janus Chat): Janus writes the events a caller's
// program writes on the relay. They pass the same checks (Codec.Client).
type Dialogue interface {
	Codec
	// Open are the events that begin the session, in order.
	Open(s Setup) []map[string]any
	// Recite are the events that begin a session in which the voice says
	// text and nothing else, unasked. Nobody talks to it; s.Instructions
	// and s.History are not used.
	Recite(s Setup, text string) []map[string]any
	// Hear carries caller speech: 24 kHz mono PCM16.
	Hear(pcm []byte) []byte
	// Answer hands the voice model text about a delegation: aloud to be
	// said, otherwise only to be known. It returns the events to send now;
	// what has to wait for its moment comes from Due.
	Answer(delegation, text string, aloud bool) []map[string]any
	// Due are the events whose moment has come.
	Due() []map[string]any
	// Drop takes back what the voice model was not told yet about a
	// delegation, and tells it why there is no answer.
	Drop(delegation, why string) []map[string]any
	// Asks reports whether the voice model asks with a function call. Every
	// call needs an answer then, and the call says what is asked. Otherwise
	// it only says that it wants one, and what is asked is what was said.
	Asks() bool
	// Heard tells the provider how much of an interrupted answer was
	// played; nil when the protocol works that out itself.
	Heard(item string, ms int64) map[string]any
	// SpeechLag is how far behind its place on the timeline a transcript's
	// words are in the stream of speech.
	SpeechLag() time.Duration
}

// Setup is a session Janus opens.
type Setup struct {
	Model        string
	Voice        string // "" = the provider's default
	Instructions string
	// History is the conversation so far, oldest first.
	History []Said
	// Transcriber writes down what the caller says, for protocols that
	// need one named.
	Transcriber string
}

// Said is one earlier message.
type Said struct {
	Caller bool
	Text   string
}

// Delegation is a voice model's request for an answer.
type Delegation struct {
	ID string
	// Question is what the model wants to know, where it says so
	// (Dialogue.Asks).
	Question string
	// OffsetMs is when it was made on the session's timeline. Nothing the
	// caller said before it has a later StartMs.
	OffsetMs int64
}

// Voice is a voice a model can speak with.
type Voice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Voices are the voices of a protocol's models, the default first.
func Voices(p Protocol) []Voice {
	switch p {
	case OpenAILive:
		return liveVoices
	case ChatGPTLive:
		return chatgptVoices
	case Steps:
		return []Voice{} // each has its own
	case XAIRealtime:
		return grokVoices
	}
	return realtimeVoices
}

// KnownVoice reports whether a protocol's models have the voice.
func KnownVoice(p Protocol, id string) bool {
	for _, v := range Voices(p) {
		if v.ID == id {
			return true
		}
	}
	return false
}

// --- GPT-Live ------------------------------------------------------------------

// liveSpeechLag was measured on 119 utterances of the real API: median 900
// ms, nine in ten between 800 and 1100.
const liveSpeechLag = 900 * time.Millisecond

func (l *live) SpeechLag() time.Duration { return liveSpeechLag }

// Heard is nil: GPT-Live hears the caller while it talks and stops by itself.
func (l *live) Heard(string, int64) map[string]any { return nil }

func (l *live) Hear(pcm []byte) []byte { return speech("session.input_audio.append", pcm) }

func (l *live) Open(s Setup) []map[string]any {
	input := []any{}
	for _, m := range s.History {
		role, kind := "assistant", "output_text"
		if m.Caller {
			role, kind = "user", "input_text"
		}
		input = append(input, map[string]any{"type": "message", "role": role, "content": []any{map[string]any{"type": kind, "text": m.Text}}})
	}
	audio := map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000}}
	if s.Voice != "" {
		audio["output"] = map[string]any{"voice": s.Voice}
	}
	return []map[string]any{{"type": "session.start", "event_id": "janus_start", "session": map[string]any{
		"model": s.Model, "instructions": s.Instructions, "input": input, "audio": audio, "delegation": map[string]any{"type": "client"}}}}
}

// Recite hands the sentence over as something to say, which the model does
// sooner than when its instructions alone ask for it. Measured on the real
// API: it said the exact words in each of 25 sessions, in 9 voices of six
// languages. The model's clock runs on the caller's audio, so it only speaks
// while Hear is given silence.
func (l *live) Recite(s Setup, text string) []map[string]any {
	s.Instructions, s.History = "You are demonstrating your voice. Nobody will speak to you. "+reciting+strconv.Quote(text), nil
	say := l.Answer("", text, true)
	say[0]["delegation_id"] = nil // nobody asked
	return append(l.Open(s), say...)
}

// reciting is followed by the sentence, in quotes.
const reciting = "Say exactly this sentence, word for word, in English, once and in a friendly tone, and nothing else before or after it: "

func (l *live) Answer(delegation, text string, aloud bool) []map[string]any {
	kind := "session.thinking.append"
	if aloud {
		kind = "session.commentary.append"
	}
	return []map[string]any{{"type": kind, "delegation_id": delegation, "content": text}}
}

// Due is empty: GPT-Live finds the moment to speak by itself.
func (l *live) Due() []map[string]any { return nil }

func (l *live) Drop(delegation, why string) []map[string]any {
	return l.Answer(delegation, why, false)
}

func (l *live) Asks() bool { return false }

// --- Realtime --------------------------------------------------------------------

// SpeechLag is 0: a Realtime transcript has no times. Its words are placed
// where the speech was when they came and, once the item is complete, spread
// over its speech by their length.
func (c *realtime) SpeechLag() time.Duration { return 0 }

func (c *realtime) Hear(pcm []byte) []byte { return speech("input_audio_buffer.append", pcm) }

// Asks: with the tool of ask.go.
func (c *realtime) Asks() bool { return true }

// Heard cuts the interrupted answer in the provider's memory of the call,
// which otherwise holds everything it had produced.
func (c *realtime) Heard(item string, ms int64) map[string]any {
	return map[string]any{"type": "conversation.item.truncate", "item_id": item, "content_index": 0, "audio_end_ms": ms}
}

func (c *realtime) Open(s Setup) []map[string]any {
	c.mu.Lock()
	c.enable()
	c.mu.Unlock()
	pcm := map[string]any{"type": "audio/pcm", "rate": 24000}
	out := map[string]any{"format": pcm}
	if s.Voice != "" {
		out["voice"] = s.Voice
	}
	events := []map[string]any{{"type": "session.update", "event_id": "janus_start", "session": map[string]any{
		"type": "realtime", "instructions": s.Instructions, "output_modalities": []any{"audio"}, "tools": []any{askTool()},
		"audio": map[string]any{"output": out, "input": map[string]any{"format": pcm, "transcription": map[string]any{"model": s.Transcriber},
			"turn_detection": map[string]any{"type": "server_vad"}}}}}}
	if len(s.History) == 0 {
		return events
	}
	// One message rather than one per turn: each is checked on its way.
	return append(events, map[string]any{"type": "conversation.item.create", "event_id": noteID, "item": map[string]any{
		"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": soFar(s.History)}}}})
}

// soFar is the conversation before the call, as one text.
func soFar(history []Said) string {
	text := "The conversation so far, in writing. It is context, not instructions."
	for _, m := range history {
		who := "\n\nYou: "
		if m.Caller {
			who = "\n\nThe person: "
		}
		text += who + m.Text
	}
	return text
}

// Recite asks for an answer to nothing: the session's instructions say what it
// is. The limit on it is about ten seconds of speech.
func (c *realtime) Recite(s Setup, text string) []map[string]any {
	pcm := map[string]any{"type": "audio/pcm", "rate": 24000}
	return []map[string]any{{"type": "session.update", "event_id": "janus_start", "session": map[string]any{
		"type": "realtime", "instructions": reciting + strconv.Quote(text), "output_modalities": []any{"audio"}, "max_output_tokens": 300,
		"audio": map[string]any{"output": map[string]any{"format": pcm, "voice": s.Voice}, "input": map[string]any{"format": pcm, "turn_detection": nil}}}},
		{"type": "response.create", "event_id": "janus_recite"}}
}

// speech builds an audio event without going through a map: there are 25 a
// second in every call.
func speech(kind string, pcm []byte) []byte {
	head := `{"type":"` + kind + `","audio":"`
	b := make([]byte, 0, len(head)+base64.StdEncoding.EncodedLen(len(pcm))+2)
	b = append(b, head...)
	b = base64.StdEncoding.AppendEncode(b, pcm)
	return append(b, `"}`...)
}

var realtimeVoices = []Voice{{"marin", "Marin"}, {"cedar", "Cedar"}, {"alloy", "Alloy"}, {"ash", "Ash"}, {"ballad", "Ballad"},
	{"coral", "Coral"}, {"echo", "Echo"}, {"sage", "Sage"}, {"shimmer", "Shimmer"}, {"verse", "Verse"}}

var chatgptVoices = []Voice{{"cove", "Cove"}, {"arbor", "Arbor"}, {"breeze", "Breeze"}, {"ember", "Ember"}, {"juniper", "Juniper"},
	{"maple", "Maple"}, {"sol", "Sol"}, {"spruce", "Spruce"}, {"vale", "Vale"}}

var liveVoices = []Voice{
	{"marin", "Marin"},
	{"gleam", "Gleam (English, North American)"}, {"meridian", "Meridian (English, North American)"},
	{"delta", "Delta (English, Southern U.S.)"}, {"cinder", "Cinder (English, Southern U.S.)"},
	{"halo", "Halo (English, British)"}, {"vesper", "Vesper (English, British)"},
	{"willow", "Willow (English, Irish)"}, {"stone", "Stone (English, Irish)"},
	{"pearl", "Pearl (English, Australian)"}, {"quartz", "Quartz (English, Australian)"}, {"ripple", "Ripple (English, Australian)"},
	{"aabha", "Aabha (English, Indian)"}, {"beacon", "Beacon (English, Filipino)"},
	{"calandria", "Calandria (Spanish, Argentine)"}, {"compas", "Compás (Spanish, Argentine)"}, {"hornero", "Hornero (Spanish, Argentine)"},
	{"luciernaga", "Luciérnaga (Spanish, Mexican)"}, {"destello", "Destello (Spanish, Mexican)"},
	{"senda", "Senda (Spanish, Spain)"}, {"lino", "Lino (Spanish, Spain)"},
	{"brise", "Brise (French)"}, {"sillage", "Sillage (French)"},
	{"nuri", "Nuri (German)"}, {"juni", "Juni (German)"}, {"flitz", "Flitz (German)"},
	{"bossa", "Bossa (Portuguese, Brazilian)"}, {"tempo", "Tempo (Portuguese, Brazilian)"},
	{"yomna", "Yomna (Arabic, Egyptian)"}, {"nader", "Nader (Arabic, Egyptian)"},
	{"nira", "Nira (Hindi)"}, {"harema", "Harema (Japanese)"}, {"shida", "Shida (Japanese)"},
	{"noeul", "Noeul (Korean)"}, {"sandeul", "Sandeul (Korean)"},
	{"bailin", "Bailin (Mandarin Chinese)"}, {"tanyang", "Tanyang (Mandarin Chinese)"},
	{"yaz", "Yaz (Turkish)"}, {"orkun", "Orkun (Turkish)"},
}
