package adapter

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// Text to speech on Gemini.
//
// Google's OpenAI-compatible endpoint has no /audio/speech (HTML 404), so an
// OpenAI speech request is translated to the native :generateContent call
// (:streamGenerateContent for stream_format "sse") and the inlineData audio
// in the answer becomes the raw audio body OpenAI returns, or its
// speech.audio.delta / speech.audio.done events. Measured on every Gemini
// TTS model (3.8 Flash and Flash-Lite, 3.1 Flash preview, 2.5 Flash and Pro
// preview):
//
//   - 3.8 answers a whole request with a WAV file (its data chunk is followed
//     by a C2PA provenance chunk), the older models with bare 16-bit
//     little-endian PCM ("audio/L16;codec=pcm;rate=24000"); streams are PCM
//     on all of them. Janus reads what came and wraps or unwraps the WAV
//     header itself.
//   - From 3.8 on, responseFormat.audio.mimeType AUDIO_MP3 gives a real MP3
//     (44.1 kHz mono, 128 kbit/s), whole or streamed, with usage reported as
//     usual. Google's speech guide does not list it. A stream is one MP3 cut
//     anywhere, not at frames. The older models refuse the field, and no
//     model makes Opus, AAC or FLAC.
//   - speechMetadata.style, the field for how to speak, exists from 3.8 on;
//     the older models refuse it, and a system instruction too. Their only
//     way to take a style is inside the spoken text, where it can be read
//     aloud, so instructions are not sent to them.
//   - There is no speaking-rate field.
//   - A prompt they cannot speak is a 200 with finishReason OTHER and no
//     content.

// Speech audio is 24 kHz mono 16-bit PCM, which is also what OpenAI's "pcm"
// format is.
const geminiSpeechRate = 24000

// SpeechPCMBytesPerSecond is how much of that PCM is one second of sound.
const SpeechPCMBytesPerSecond = geminiSpeechRate * 2

// geminiAudioTokensPerSecond is what Google counts for a second of sound.
const geminiAudioTokensPerSecond = 25

// The speech formats Janus returns from Gemini.
const (
	speechMP3 = "mp3"
	speechWAV = "wav"
	speechPCM = "pcm"
)

// geminiDefaultVoice speaks a request that names no voice.
const geminiDefaultVoice = "Kore"

// geminiVoices maps OpenAI's voice names to the Gemini prebuilt voice Janus
// uses for each, so a client that only knows OpenAI's names keeps working.
// The table is documented for users (docs, Pricing by modality → Voice):
// changing an entry changes how existing callers sound.
var geminiVoices = map[string]string{
	"alloy":   "Kore",
	"ash":     "Achird",
	"ballad":  "Algieba",
	"cedar":   "Schedar",
	"coral":   "Sulafat",
	"echo":    "Iapetus",
	"fable":   "Puck",
	"marin":   "Despina",
	"nova":    "Zephyr",
	"onyx":    "Charon",
	"sage":    "Vindemiatrix",
	"shimmer": "Aoede",
	"verse":   "Umbriel",
}

// GeminiSpeechVoices are the prebuilt voices in that table, by name.
func GeminiSpeechVoices() []string {
	return slices.Sorted(maps.Values(geminiVoices))
}

// RequestError is a caller's mistake an adapter finds while translating a
// request: the gateway answers 400 with this message, not "upstream
// unavailable".
type RequestError struct {
	Param   string
	Message string
}

func (e *RequestError) Error() string { return e.Message }

// callerError turns an error found while translating a caller's request into
// a RequestError naming the field at fault. An error that already is one
// keeps its own field.
func callerError(param string, err error) error {
	var known *RequestError
	if err == nil || errors.As(err, &known) {
		return err
	}
	return &RequestError{Param: param, Message: strings.TrimSuffix(err.Error(), ".") + "."}
}

// ReplyError is a provider answer that arrived with a success status but
// holds nothing to return. Refused is true when the provider's content
// filter stopped it (400: sending it again will not help), false when the
// provider simply produced nothing (502).
type ReplyError struct {
	Refused bool
	Message string
}

func (e *ReplyError) Error() string { return e.Message }

// ResponseTyper is implemented by adapters whose TransformResponse can turn
// the provider's JSON into another kind of body. ResponseContentType is the
// Content-Type of that body, "" when the provider's own type stands.
type ResponseTyper interface {
	ResponseContentType(req *Request) string
}

// StreamOutcome is implemented by stream transformers that know more about
// how a stream ended than its usage shows.
type StreamOutcome interface {
	// Interrupted reports a stream the provider closed before it was
	// finished although it had reported usage. The client has been told in
	// the stream; the gateway records the failure.
	Interrupted() bool
	// SoundSeconds is the length of the sound sent, 0 when unknown.
	SoundSeconds() float64
}

// isSpeech reports an OpenAI text-to-speech request.
func isSpeech(req *Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(strings.TrimRight(req.Path, "/"), "/audio/speech")
}

// geminiSpeech is an OpenAI speech request, checked for what Gemini can do.
type geminiSpeech struct {
	input        string
	voice        string
	instructions string
	// format is the audio to answer with: speechMP3, speechWAV or speechPCM.
	format string
	// sse: answer OpenAI's speech events as the audio is made.
	sse bool
}

// parseGeminiSpeech reads and checks a speech request. Anything Gemini
// cannot do is a RequestError rather than audio that is not what was asked.
func parseGeminiSpeech(req *Request) (*geminiSpeech, error) {
	var in struct {
		Input          json.RawMessage `json:"input"`
		Voice          json.RawMessage `json:"voice"`
		Instructions   string          `json:"instructions"`
		ResponseFormat string          `json:"response_format"`
		Speed          json.RawMessage `json:"speed"`
		StreamFormat   string          `json:"stream_format"`
	}
	if err := json.Unmarshal(req.Body, &in); err != nil {
		return nil, &RequestError{Message: "The request body is not a valid speech request: " + err.Error() + "."}
	}
	s := &geminiSpeech{instructions: strings.TrimSpace(in.Instructions)}
	if json.Unmarshal(in.Input, &s.input) != nil || strings.TrimSpace(s.input) == "" {
		return nil, &RequestError{Param: "input", Message: "input must be the text to speak."}
	}
	voice, ok := speechVoice(in.Voice)
	if !ok {
		return nil, &RequestError{Param: "voice", Message: "voice must be a voice name, or an object with the voice's id."}
	}
	s.voice = voice
	// Without a format the answer is mp3, OpenAI's own default, on the
	// models that make it.
	standard, formats := speechWAV, "wav or pcm"
	if geminiMakesMP3(req.Model) {
		standard, formats = speechMP3, "mp3, wav or pcm"
	}
	switch f := strings.ToLower(in.ResponseFormat); {
	case f == "":
		s.format = standard
	case f == speechWAV, f == speechPCM, f == standard:
		s.format = f
	default:
		return nil, &RequestError{Param: "response_format", Message: fmt.Sprintf(
			"Janus returns speech from this model as %s, not %s. Set response_format to %s, or leave it out for %s.", formats, clipWord(in.ResponseFormat), formats, standard)}
	}
	if len(in.Speed) > 0 && string(in.Speed) != "null" {
		var speed float64
		if json.Unmarshal(in.Speed, &speed) != nil || speed != 1 {
			return nil, &RequestError{Param: "speed", Message: "This model has no speed setting. Leave speed out or set it to 1; " +
				"to change the pace, describe it in instructions (for example \"speak slowly\") on a model that takes them."}
		}
	}
	switch strings.ToLower(in.StreamFormat) {
	case "", "audio":
	case "sse":
		s.sse = true
	default:
		return nil, &RequestError{Param: "stream_format", Message: "stream_format must be audio or sse."}
	}
	return s, nil
}

// speechVoice reads OpenAI's voice field, a name or {"id": …}, as a Gemini
// voice: OpenAI's names through geminiVoices, any other as given.
func speechVoice(raw json.RawMessage) (string, bool) {
	var name string
	if len(raw) > 0 && json.Unmarshal(raw, &name) != nil {
		var obj struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &obj) != nil || obj.ID == "" {
			return "", false
		}
		name = obj.ID
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return geminiDefaultVoice, true
	}
	if v, ok := geminiVoices[strings.ToLower(name)]; ok {
		return v, true
	}
	return name, true
}

// clipWord keeps a caller's value short enough to quote back.
func clipWord(s string) string {
	if len(s) > 32 {
		return "that format"
	}
	return s
}

// geminiTakesStyle reports whether a model has speechMetadata. The families
// before 3.8 refuse it (400 "Speech metadata is not supported for this
// model."); later ones are expected to keep it.
func geminiTakesStyle(model string) bool {
	n := strings.ToLower(model)
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	return !strings.HasPrefix(n, "gemini-2.") && !strings.HasPrefix(n, "gemini-3.1-")
}

// geminiMakesMP3 reports whether a model can answer in MP3: Gemini 3.8 and
// later. The older ones refuse it (400 "Audio MIME type AUDIO_MP3 is not
// supported for models/…"). A name without a version counts as one that
// cannot, because WAV works everywhere.
func geminiMakesMP3(model string) bool {
	n := strings.ToLower(model)
	v, ok := strings.CutPrefix(n[strings.LastIndex(n, "/")+1:], "gemini-")
	if !ok {
		return false
	}
	v, _, _ = strings.Cut(v, "-")
	majorText, minorText, _ := strings.Cut(v, ".")
	major, err := strconv.Atoi(majorText)
	minor, _ := strconv.Atoi(minorText)
	return err == nil && (major > 3 || major == 3 && minor >= 8)
}

// native is the generateContent body for model.
func (s *geminiSpeech) native(model string) ([]byte, error) {
	part := map[string]any{"text": s.input}
	if s.instructions != "" && geminiTakesStyle(model) {
		part["speechMetadata"] = map[string]any{"style": s.instructions}
	}
	// Names go in prebuiltVoiceConfig, whose refusal names the bad voice;
	// the IDs of an account's own voices are taken only by voice.
	voice := map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": s.voice}}
	if strings.HasPrefix(s.voice, "voice_") || strings.HasPrefix(s.voice, "voicekey_") {
		voice = map[string]any{"voice": s.voice}
	}
	config := map[string]any{
		"responseModalities": []string{"AUDIO"},
		"speechConfig":       map[string]any{"voiceConfig": voice},
	}
	if s.format == speechMP3 {
		config["responseFormat"] = map[string]any{"audio": map[string]any{"mimeType": "AUDIO_MP3"}}
	}
	return json.Marshal(map[string]any{
		"contents":         []any{map[string]any{"role": "user", "parts": []any{part}}},
		"generationConfig": config,
	})
}

// contentType is the type of the audio body.
func (s *geminiSpeech) contentType() string {
	switch s.format {
	case speechMP3:
		return "audio/mpeg"
	case speechWAV:
		return "audio/wav"
	}
	return "audio/pcm"
}

// prepareSpeech translates a speech request into the native call.
func (a *Gemini) prepareSpeech(up Upstream, req *Request) (*Prepared, error) {
	s, err := parseGeminiSpeech(req)
	if err != nil {
		return nil, err
	}
	body, err := s.native(req.Model)
	if err != nil {
		return nil, err
	}
	target := geminiNativeURL(up.BaseURL, req.Model, s.sse)
	if target == "" {
		return nil, fmt.Errorf("gemini: no native endpoint for base URL %q", up.BaseURL)
	}
	return &Prepared{URL: target, Header: geminiNativeHeaders(req.Header, up.APIKey), Body: body}, nil
}

// BuffersEventStream keeps a speech request that did not ask for events on
// the buffered path even when it carries a stray "stream": true: Janus
// called the whole-answer method for it.
func (a *Gemini) BuffersEventStream(req *Request) bool {
	if !isSpeech(req) {
		return false
	}
	s, err := parseGeminiSpeech(req)
	return err == nil && !s.sse
}

// ResponseContentType is the audio type of a translated speech answer.
func (a *Gemini) ResponseContentType(req *Request) string {
	if !isSpeech(req) {
		return ""
	}
	s, err := parseGeminiSpeech(req)
	if err != nil {
		return ""
	}
	return s.contentType()
}

// geminiSpeechAudio turns a whole native answer into the audio body.
// Google's error bodies are returned unchanged.
func geminiSpeechAudio(req *Request, body []byte) ([]byte, error) {
	s, err := parseGeminiSpeech(req)
	if err != nil {
		return nil, err
	}
	var r geminiNativeResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("parse Gemini speech: %w", err)
	}
	if len(r.Error) > 0 {
		return body, nil
	}
	parts, err := geminiSpeechParts(&r)
	if err != nil {
		return nil, err
	}
	if refusal := geminiRefusal(&r); refusal != "" {
		return nil, &ReplyError{Refused: true, Message: refusal + ". No audio was returned."}
	}
	if s.format == speechWAV && len(parts) == 1 && parts[0].file != nil {
		return parts[0].file, nil // already the WAV file asked for
	}
	var sound []byte
	rate := geminiSpeechRate
	for i, p := range parts {
		if err := p.fits(s.format, i == 0); err != nil {
			return nil, err
		}
		sound, rate = append(sound, p.sound...), p.rate
	}
	if len(sound) == 0 {
		return nil, geminiNoAudio(&r)
	}
	if s.format != speechWAV {
		return sound, nil
	}
	return append(wavHeader(rate, uint32(min(len(sound), math.MaxUint32-36))), sound...), nil // #nosec G115 -- bounded by min
}

// speechPart is one piece of audio in a native answer.
type speechPart struct {
	// sound is bare PCM, or MP3 data when mp3 is set.
	sound []byte
	mp3   bool
	rate  int
	// file is the WAV file the PCM came from, nil when it came bare.
	file []byte
}

// fits refuses a part that is not in the format asked for, so nothing is
// sent under a type it does not have. first marks the start of the sound,
// the only place where MP3 data can be told from anything else: a stream's
// later pieces begin in the middle of a frame.
func (p speechPart) fits(format string, first bool) error {
	switch {
	case p.mp3 != (format == speechMP3):
		return fmt.Errorf("the provider returned sound in another format than the %s Janus asked for", format)
	case p.mp3 && first && !startsMP3(p.sound):
		return fmt.Errorf("the provider returned sound marked as mp3 that is not")
	}
	return nil
}

// startsMP3 reports whether data starts like an MP3 file: an ID3 tag, or an
// MPEG Layer III frame header.
func startsMP3(b []byte) bool {
	if len(b) >= 10 && string(b[:3]) == "ID3" {
		return true
	}
	return len(b) >= 4 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 && b[1]&0x18 != 0x08 && b[1]&0x06 == 0x02 &&
		b[2]&0xF0 != 0xF0 && b[2]&0x0C != 0x0C
}

// geminiSpeechParts decodes the audio of an answer or a stream chunk.
func geminiSpeechParts(r *geminiNativeResponse) ([]speechPart, error) {
	var out []speechPart
	for _, c := range r.Candidates {
		for _, p := range c.Content.Parts {
			if p.InlineData == nil || p.InlineData.Data == "" {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(p.InlineData.Data)
			if err != nil {
				return nil, fmt.Errorf("decode Gemini audio: %w", err)
			}
			mime := strings.ToLower(p.InlineData.MIMEType)
			switch {
			case strings.HasPrefix(mime, "audio/l16"), strings.HasPrefix(mime, "audio/pcm"):
				out = append(out, speechPart{sound: data, rate: mimeRate(mime)})
			case strings.HasPrefix(mime, "audio/mp3"), strings.HasPrefix(mime, "audio/mpeg"):
				out = append(out, speechPart{sound: data, mp3: true})
			case strings.HasPrefix(mime, "audio/wav"), strings.HasPrefix(mime, "audio/x-wav"):
				pcm, rate, ok := wavPCM(data)
				if !ok {
					return nil, fmt.Errorf("the provider returned a WAV file Janus cannot read")
				}
				out = append(out, speechPart{sound: pcm, rate: rate, file: data})
			default:
				return nil, fmt.Errorf("the provider returned an unexpected audio format (%s)", clipWord(mime))
			}
		}
	}
	return out, nil
}

// geminiNoAudio explains an answer without audio.
func geminiNoAudio(r *geminiNativeResponse) error {
	reason, text := "none given", false
	for _, c := range r.Candidates {
		if c.FinishReason != "" {
			reason = c.FinishReason
		}
		for _, p := range c.Content.Parts {
			text = text || p.Text != ""
		}
	}
	if text {
		return &ReplyError{Message: "Google answered with text instead of audio. Use a Gemini text-to-speech model for speech."}
	}
	return &ReplyError{Message: "Google returned no audio for this text (finish reason: " + reason + "). Try again, or change the text."}
}

// mimeRate is the rate parameter of an audio MIME type.
func mimeRate(mime string) int {
	for _, p := range strings.Split(mime, ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(p), "rate="); ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				return n
			}
		}
	}
	return geminiSpeechRate
}

// wavPCM is the sound of a 16-bit mono WAV file without its header or any
// chunk after the data (Google appends a provenance chunk that would be
// heard as noise). A data size left open by a streaming writer runs to the
// end.
func wavPCM(b []byte) (pcm []byte, rate int, ok bool) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, 0, false
	}
	for off := 12; off+8 <= len(b); {
		size := int64(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		chunk := b[off+8:]
		if size < int64(len(chunk)) {
			chunk = chunk[:size]
		}
		switch string(b[off : off+4]) {
		case "fmt ":
			if len(chunk) < 16 || binary.LittleEndian.Uint16(chunk[2:4]) != 1 || binary.LittleEndian.Uint16(chunk[14:16]) != 16 {
				return nil, 0, false
			}
			rate = int(binary.LittleEndian.Uint32(chunk[4:8]))
		case "data":
			return chunk, rate, rate > 0
		}
		off += 8 + len(chunk) + len(chunk)&1
	}
	return nil, 0, false
}

// wavHeader is the 44-byte header of a 16-bit mono WAV file holding size
// bytes of sound. math.MaxUint32 leaves the length open, as streaming
// writers (OpenAI's included) do.
func wavHeader(rate int, size uint32) []byte {
	h := make([]byte, 44)
	riff := size
	if size != math.MaxUint32 {
		riff = size + 36
	}
	byteRate := uint32(rate) * 2 // #nosec G115 -- an audio sample rate
	copy(h[0:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], riff)
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1) // PCM
	binary.LittleEndian.PutUint16(h[22:], 1) // mono
	binary.LittleEndian.PutUint32(h[24:], byteRate/2)
	binary.LittleEndian.PutUint32(h[28:], byteRate)
	binary.LittleEndian.PutUint16(h[32:], 2)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], size)
	return h
}

// geminiSpeechStream turns native stream chunks into OpenAI's speech events.
type geminiSpeechStream struct {
	format   string
	started  bool
	finished bool
	// pcmSeconds is the length of the PCM sent.
	pcmSeconds float64
	usage      *Usage
	done       atomic.Bool
	// raw: the upstream answered with an error body, not events.
	raw bool
}

func newGeminiSpeechStream(req *Request) StreamTransformer {
	t := &geminiSpeechStream{format: speechPCM}
	if s, err := parseGeminiSpeech(req); err == nil {
		t.format = s.format
	}
	return t
}

func speechEvent(v any) []byte {
	b, _ := json.Marshal(v)
	return append(append([]byte("data: "), b...), '\n', '\n')
}

// sseField reports a line of event-stream framing other than data (a
// comment used as a keep-alive, an event name), which carries nothing here.
func sseField(line string) bool {
	for _, f := range []string{":", "data:", "event:", "id:", "retry:"} {
		if strings.HasPrefix(line, f) {
			return true
		}
	}
	return false
}

// TransformStreamLine implements StreamTransformer.
func (t *geminiSpeechStream) TransformStreamLine(line []byte) ([]byte, error) {
	payload, ok := sseData(line)
	if !ok {
		text := strings.TrimSpace(string(line))
		if !t.raw && (text == "" || sseField(text)) {
			return nil, nil
		}
		// Google pretty-prints an error over many lines: relay it.
		t.raw = true
		return line, nil
	}
	var r geminiNativeResponse
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, fmt.Errorf("parse Gemini speech chunk: %w", err)
	}
	if len(r.Error) > 0 {
		t.raw = true
		return speechEvent(map[string]any{"error": r.Error}), nil
	}
	if u, ok := geminiNativeUsage(&r); ok {
		t.usage = &u
	}
	parts, err := geminiSpeechParts(&r)
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, p := range parts {
		if err := p.fits(t.format, !t.started); err != nil {
			return nil, err
		}
		audio := p.sound
		if !p.mp3 {
			t.pcmSeconds += float64(len(audio)) / 2 / float64(p.rate)
		}
		if !t.started && t.format == speechWAV {
			audio = append(wavHeader(p.rate, math.MaxUint32), audio...)
		}
		t.started = true
		out = append(out, speechEvent(map[string]any{"type": "speech.audio.delta", "audio": base64.StdEncoding.EncodeToString(audio)})...)
	}
	if refusal := geminiRefusal(&r); refusal != "" {
		return nil, &ReplyError{Refused: true, Message: refusal + ". The audio is missing or incomplete."}
	}
	for _, c := range r.Candidates {
		if c.FinishReason != "" {
			t.finished = true
			if !t.started {
				return nil, geminiNoAudio(&r)
			}
		}
	}
	return out, nil
}

// FinishStream sends the closing event with the token counts. Google's
// stream has no end marker of its own; one that stopped without a finish
// reason was cut off, and says so instead of passing for complete audio.
func (t *geminiSpeechStream) FinishStream() []byte {
	if t.done.Swap(true) || t.raw {
		return nil
	}
	if !t.finished && t.usage == nil {
		return nil // nothing usable came: the gateway reports it itself
	}
	if !t.finished {
		return speechEvent(map[string]any{"error": map[string]any{"type": "server_error", "code": "upstream.stream_interrupted",
			"message": "This stream is incomplete: Google closed it before the speech was finished."}})
	}
	usage := map[string]any{}
	if t.usage != nil {
		usage = map[string]any{"input_tokens": t.usage.TokensIn, "output_tokens": t.usage.TokensOut, "total_tokens": t.usage.TokensIn + t.usage.TokensOut}
	}
	return speechEvent(map[string]any{"type": "speech.audio.done", "usage": usage})
}

// Interrupted implements StreamOutcome. Google reports running token counts
// in every chunk, so a stream that was cut off has usage all the same.
func (t *geminiSpeechStream) Interrupted() bool { return !t.finished && t.usage != nil }

// SoundSeconds implements StreamOutcome. PCM is measured; MP3, whose frames
// do not line up with the chunks, is counted from Google's audio tokens.
func (t *geminiSpeechStream) SoundSeconds() float64 {
	if t.format == speechMP3 && t.usage != nil {
		return float64(t.usage.TokensOut) / geminiAudioTokensPerSecond
	}
	return t.pcmSeconds
}
