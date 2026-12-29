package adapter

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
)

// The wire shapes below are the ones Google returned on 2026-12-28, with
// shorter audio.

func speechReq(model, body string) *Request {
	return &Request{Method: http.MethodPost, Path: "/v1/audio/speech", Model: model, Header: http.Header{"Authorization": {"Bearer caller"}}, Body: []byte(body)}
}

// googleWAV is a Gemini 3.8 WAV file: sound, then a C2PA provenance chunk.
func googleWAV(pcm []byte) []byte {
	c2pa := append([]byte("C2PA\x08\x00\x00\x00"), "jumbjumb"...)
	w := append(wavHeader(24000, uint32(len(pcm))), pcm...)
	w = append(w, c2pa...)
	binary.LittleEndian.PutUint32(w[4:], uint32(len(w)-8))
	return w
}

func nativeSpeech(mime string, data []byte) string {
	return `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"` + mime + `","data":"` + base64.StdEncoding.EncodeToString(data) + `"}}],"role":"model"},"finishReason":"STOP","index":0}],` +
		`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":70,"totalTokenCount":80,"promptTokensDetails":[{"modality":"TEXT","tokenCount":10}],"candidatesTokensDetails":[{"modality":"AUDIO","tokenCount":70}],"serviceTier":"standard"},"modelVersion":"gemini-3.8-flash-tts"}`
}

type nativeSpeechBody struct {
	Contents []struct {
		Parts []struct {
			Text           string `json:"text"`
			SpeechMetadata *struct {
				Style string `json:"style"`
			} `json:"speechMetadata"`
		} `json:"parts"`
	} `json:"contents"`
	GenerationConfig struct {
		ResponseModalities []string `json:"responseModalities"`
		SpeechConfig       struct {
			VoiceConfig struct {
				Voice               string `json:"voice"`
				PrebuiltVoiceConfig struct {
					VoiceName string `json:"voiceName"`
				} `json:"prebuiltVoiceConfig"`
			} `json:"voiceConfig"`
		} `json:"speechConfig"`
	} `json:"generationConfig"`
}

func prepareSpeech(t *testing.T, model, body string) (*Prepared, nativeSpeechBody) {
	t.Helper()
	p, err := (&Gemini{openai: &OpenAICompatible{}}).Prepare(Upstream{BaseURL: "https://generativelanguage.googleapis.com", APIKey: "k"}, speechReq(model, body))
	if err != nil {
		t.Fatal(err)
	}
	var n nativeSpeechBody
	if err := json.Unmarshal(p.Body, &n); err != nil || len(n.Contents) != 1 || len(n.Contents[0].Parts) != 1 {
		t.Fatalf("native body %s (%v)", p.Body, err)
	}
	return p, n
}

func TestGeminiSpeechRequestGoesNative(t *testing.T) {
	const body = `{"model":"x","input":" Say \"hi\" to <Bob>. ","voice":"nova","instructions":"Whisper, slowly.","response_format":"wav","speed":1.0}`
	p, n := prepareSpeech(t, "gemini-3.8-flash-tts", body)
	if p.URL != "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.8-flash-tts:generateContent" {
		t.Fatalf("url %s", p.URL)
	}
	if p.Header.Get("x-goog-api-key") != "k" || p.Header.Get("Authorization") != "" {
		t.Fatalf("headers %v", p.Header)
	}
	part := n.Contents[0].Parts[0]
	if part.Text != ` Say "hi" to <Bob>. ` {
		t.Fatalf("input changed: %q", part.Text)
	}
	if part.SpeechMetadata == nil || part.SpeechMetadata.Style != "Whisper, slowly." {
		t.Fatalf("instructions not the style: %s", p.Body)
	}
	if v := n.GenerationConfig.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName; v != "Zephyr" {
		t.Fatalf("voice %q", v)
	}
	if m := n.GenerationConfig.ResponseModalities; len(m) != 1 || m[0] != "AUDIO" {
		t.Fatalf("modalities %v", m)
	}

	// Models without a style field: the instructions are left out, never
	// put into the text that is read aloud.
	for _, model := range []string{"gemini-3.1-flash-tts-preview", "gemini-2.5-flash-preview-tts", "gemini-2.5-pro-preview-tts"} {
		p, n := prepareSpeech(t, model, body)
		if n.Contents[0].Parts[0].SpeechMetadata != nil || strings.Contains(string(p.Body), "Whisper") {
			t.Fatalf("%s: %s", model, p.Body)
		}
	}

	// stream_format sse uses the streaming method; "stream" alone does not.
	if p, _ := prepareSpeech(t, "gemini-3.8-flash-tts", `{"input":"hi","stream_format":"sse"}`); !strings.HasSuffix(p.URL, ":streamGenerateContent?alt=sse") {
		t.Fatalf("sse url %s", p.URL)
	}
	if p, _ := prepareSpeech(t, "gemini-3.8-flash-tts", `{"input":"hi","stream":true}`); !strings.HasSuffix(p.URL, ":generateContent") {
		t.Fatalf("stream:true url %s", p.URL)
	}
}

func TestGeminiSpeechVoices(t *testing.T) {
	googles := map[string]bool{}
	for _, v := range strings.Split("achernar, achird, algenib, algieba, alnilam, aoede, autonoe, callirrhoe, charon, despina, enceladus, erinome, fenrir, gacrux, iapetus, kore, laomedeia, leda, orus, puck, pulcherrima, rasalgethi, sadachbia, sadaltager, schedar, sulafat, umbriel, vindemiatrix, zephyr, zubenelgenubi", ", ") {
		googles[v] = true // from Google's own refusal of an unknown voice
	}
	used := map[string]string{}
	for _, name := range []string{"alloy", "ash", "ballad", "coral", "echo", "fable", "nova", "onyx", "sage", "shimmer", "verse", "marin", "cedar"} {
		v := geminiVoices[name]
		if !googles[strings.ToLower(v)] {
			t.Errorf("%s maps to %q, not a Gemini voice", name, v)
		}
		if other := used[v]; other != "" {
			t.Errorf("%s and %s both map to %s", name, other, v)
		}
		used[v] = name
	}
	for in, want := range map[string]string{
		`{"input":"hi"}`:                          "Kore",
		`{"input":"hi","voice":""}`:               "Kore",
		`{"input":"hi","voice":null}`:             "Kore",
		`{"input":"hi","voice":"Alloy"}`:          "Kore",
		`{"input":"hi","voice":"onyx"}`:           "Charon",
		`{"input":"hi","voice":"Fenrir"}`:         "Fenrir",
		`{"input":"hi","voice":"SomethingNew"}`:   "SomethingNew",
		`{"input":"hi","voice":{"id":"shimmer"}}`: "Aoede",
	} {
		if _, n := prepareSpeech(t, "gemini-3.8-flash-tts", in); n.GenerationConfig.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName != want {
			t.Errorf("%s: voice %+v, want %s", in, n.GenerationConfig.SpeechConfig.VoiceConfig, want)
		}
	}
	// An account's own voice is addressed by ID, in its own field.
	if _, n := prepareSpeech(t, "gemini-3.8-flash-tts", `{"input":"hi","voice":{"id":"voice_abc"}}`); n.GenerationConfig.SpeechConfig.VoiceConfig.Voice != "voice_abc" {
		t.Errorf("custom voice: %+v", n.GenerationConfig.SpeechConfig.VoiceConfig)
	}
}

func TestGeminiSpeechRefusesWhatGoogleCannotDo(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	for body, param := range map[string]string{
		`{"input":"hi","response_format":"opus"}`: "response_format",
		`{"input":"hi","response_format":"aac"}`:  "response_format",
		`{"input":"hi","response_format":"flac"}`: "response_format",
		`{"input":"hi","speed":1.5}`:              "speed",
		`{"input":"hi","speed":"fast"}`:           "speed",
		`{"input":"hi","stream_format":"ndjson"}`: "stream_format",
		`{"input":"hi","voice":7}`:                "voice",
		`{"input":"  "}`:                          "input",
		`{"voice":"alloy"}`:                       "input",
		`{"input":["a","b"]}`:                     "input",
	} {
		_, err := g.Prepare(Upstream{BaseURL: "https://generativelanguage.googleapis.com", APIKey: "k"}, speechReq("gemini-3.8-flash-tts", body))
		var re *RequestError
		if !errors.As(err, &re) || re.Param != param {
			t.Errorf("%s: %v, want a RequestError on %s", body, err, param)
			continue
		}
		if param == "response_format" && !strings.Contains(re.Message, "wav or pcm") {
			t.Errorf("%s: message %q does not name the formats", body, re.Message)
		}
	}
}

// Each model family's own format becomes the format asked for.
func TestGeminiSpeechAudioFormats(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	pcm := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	file := googleWAV(pcm)
	for _, c := range []struct {
		name, mime  string
		data        []byte
		body        string
		want        []byte
		contentType string
	}{
		{"3.8 wav", "audio/wav", file, `{"input":"hi"}`, file, "audio/wav"},
		{"3.8 pcm drops header and provenance chunk", "audio/wav", file, `{"input":"hi","response_format":"pcm"}`, pcm, "audio/pcm"},
		{"3.1 wav", "audio/l16; rate=24000; channels=1", pcm, `{"input":"hi","response_format":"wav"}`, append(wavHeader(24000, 8), pcm...), "audio/wav"},
		{"2.5 wav", "audio/L16;codec=pcm;rate=24000", pcm, `{"input":"hi"}`, append(wavHeader(24000, 8), pcm...), "audio/wav"},
		{"2.5 pcm", "audio/L16;codec=pcm;rate=24000", pcm, `{"input":"hi","response_format":"pcm"}`, pcm, "audio/pcm"},
	} {
		req := speechReq("m", c.body)
		out, err := g.TransformResponse(req, []byte(nativeSpeech(c.mime, c.data)))
		if err != nil || !bytes.Equal(out, c.want) {
			t.Errorf("%s: %x (%v), want %x", c.name, out, err, c.want)
		}
		if ct := g.ResponseContentType(req); ct != c.contentType {
			t.Errorf("%s: content type %q", c.name, ct)
		}
	}
	h := wavHeader(24000, 8)
	if string(h[0:4]) != "RIFF" || binary.LittleEndian.Uint32(h[4:]) != 44 || binary.LittleEndian.Uint32(h[24:]) != 24000 || binary.LittleEndian.Uint32(h[28:]) != 48000 {
		t.Errorf("header %x", h)
	}
	if ct := g.ResponseContentType(&Request{Method: "POST", Path: "/v1/chat/completions"}); ct != "" {
		t.Errorf("chat content type %q", ct)
	}

	u, ok := g.ExtractUsage([]byte(nativeSpeech("audio/wav", file)))
	if !ok || u.TokensIn != 10 || u.TokensOut != 70 || u.Modalities["audio"].Out != 70 {
		t.Errorf("usage %+v", u)
	}

	// Google's own error body is passed on.
	refusal := `{"error":{"code":400,"message":"No matching speaker voice found for name: NoSuchVoice and language:","status":"INVALID_ARGUMENT"}}`
	if out, err := g.TransformResponse(speechReq("m", `{"input":"hi","voice":"NoSuchVoice"}`), []byte(refusal)); err != nil || string(out) != refusal {
		t.Errorf("error body: %s %v", out, err)
	}
}

func TestGeminiSpeechWithoutAudioIsAnError(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	for _, c := range []struct {
		name, native, reason string
		refused              bool
	}{
		{"no content", `{"candidates":[{"finishReason":"OTHER","index":0}],"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`, "OTHER", false},
		{"prompt blocked", `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":27}}`, "PROHIBITED_CONTENT", true},
		{"reply blocked", `{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}],"usageMetadata":{"promptTokenCount":5}}`, "SAFETY", true},
		{"text instead of audio", `{"candidates":[{"content":{"parts":[{"text":"What happens next?"}]},"finishReason":"STOP"}]}`, "text instead of audio", false},
	} {
		var re *ReplyError
		if out, err := g.TransformResponse(speechReq("m", `{"input":"hi"}`), []byte(c.native)); !errors.As(err, &re) || re.Refused != c.refused || !strings.Contains(re.Message, c.reason) {
			t.Errorf("%s: %q %v", c.name, out, err)
		}
		st := g.NewStreamTransformer(speechReq("m", `{"input":"hi","stream_format":"sse"}`), nil)
		if out, err := st.TransformStreamLine([]byte("data: " + c.native + "\r\n")); !errors.As(err, &re) || re.Refused != c.refused || !strings.Contains(re.Message, c.reason) {
			t.Errorf("%s, streamed: %q %v", c.name, out, err)
		}
	}
}

// streamSpeech feeds Google's stream lines and returns the events.
func streamSpeech(t *testing.T, body string, lines ...string) []map[string]any {
	t.Helper()
	g := &Gemini{openai: &OpenAICompatible{}}
	st := g.NewStreamTransformer(speechReq("gemini-3.8-flash-tts", body), nil)
	var out []byte
	for _, l := range lines {
		b, err := st.TransformStreamLine([]byte(l + "\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	out = append(out, st.(StreamFinisher).FinishStream()...)
	out = append(out, st.(StreamFinisher).FinishStream()...) // once only
	var events []map[string]any
	for _, f := range strings.Split(strings.TrimSpace(string(out)), "\n\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(f, "data: ")), &e); err != nil {
			t.Fatalf("frame %q: %v", f, err)
		}
		events = append(events, e)
	}
	return events
}

func speechChunk(pcm []byte) string {
	return `data: {"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/l16; rate=24000; channels=1","data":"` + base64.StdEncoding.EncodeToString(pcm) + `"}}],"role":"model"},"index":0}],` +
		`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}}`
}

func TestGeminiSpeechStreamEvents(t *testing.T) {
	const end = `data: {"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":80}}`
	a, b := []byte{1, 0, 2, 0}, []byte{3, 0, 4, 0}
	for body, want := range map[string][]byte{
		`{"input":"hi","stream_format":"sse","response_format":"pcm"}`: append(append([]byte{}, a...), b...),
		`{"input":"hi","stream_format":"sse","response_format":"wav"}`: append(append(wavHeader(24000, math.MaxUint32), a...), b...),
	} {
		ev := streamSpeech(t, body, ": keep-alive", "", speechChunk(a), "", speechChunk(b), "", end, "")
		if len(ev) != 3 {
			t.Fatalf("%s: events %v", body, ev)
		}
		var got []byte
		for _, e := range ev[:2] {
			if e["type"] != "speech.audio.delta" {
				t.Fatalf("event %v", e)
			}
			d, err := base64.StdEncoding.DecodeString(e["audio"].(string))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, d...)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: audio %x, want %x", body, got, want)
		}
		u, _ := ev[2]["usage"].(map[string]any)
		if ev[2]["type"] != "speech.audio.done" || u["input_tokens"] != 10.0 || u["output_tokens"] != 80.0 || u["total_tokens"] != 90.0 {
			t.Errorf("done %v", ev[2])
		}
	}

	// Closed before the finish reason: an error, not "done".
	ev := streamSpeech(t, `{"input":"hi","stream_format":"sse","response_format":"pcm"}`, speechChunk(a))
	if len(ev) != 2 || ev[1]["error"] == nil {
		t.Errorf("cut stream: %v", ev)
	}

	// Google answers a bad request to the stream method with plain JSON
	// over several lines, typed text/event-stream.
	g := &Gemini{openai: &OpenAICompatible{}}
	st := g.NewStreamTransformer(speechReq("m", `{"input":"hi","stream_format":"sse"}`), nil)
	var raw []byte
	for _, l := range []string{"{\n", "  \"error\": {\n", "    \"code\": 400\n", "  }\n", "}\n"} {
		o, err := st.TransformStreamLine([]byte(l))
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, o...)
	}
	if !json.Valid(raw) || len(st.(StreamFinisher).FinishStream()) != 0 {
		t.Errorf("error body %q", raw)
	}
}

func TestGeminiSpeechBuffersUnlessEventsAsked(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	if !g.BuffersEventStream(speechReq("m", `{"input":"hi","stream":true}`)) {
		t.Error("stream:true without stream_format is not buffered")
	}
	if g.BuffersEventStream(speechReq("m", `{"input":"hi","stream_format":"sse"}`)) {
		t.Error("sse is buffered")
	}
	if g.BuffersEventStream(&Request{Method: http.MethodPost, Path: "/v1/chat/completions", Body: []byte(`{"stream":true}`)}) {
		t.Error("chat is buffered")
	}
}

// googleMP3 is a Gemini 3.8 MP3 file: an ID3v2.3 tag holding the
// provenance record, then 128 kbit/s 44.1 kHz mono frames.
func googleMP3(frames int) []byte {
	const geob = "GEOB\x00\x00\x00\x08\x00\x00jumbjumb"
	b := append([]byte("ID3\x03\x00\x00\x00\x00\x00"), byte(len(geob)))
	return append(append(b, geob...), mp3Frames(frames)...)
}

// mp3Frames is what Google streams: the same frames without a tag.
func mp3Frames(n int) []byte {
	frame := append([]byte{0xFF, 0xFB, 0x90, 0xC4}, make([]byte, 413)...)
	return bytes.Repeat(frame, n)
}

const mp3Mime = "audio/mp3; rate=44100; channels=1"

func TestGeminiSpeechFormatPerModel(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	up := Upstream{BaseURL: "https://generativelanguage.googleapis.com", APIKey: "k"}
	for _, c := range []struct {
		model, format string
		contentType   string // "": refused
		asksMP3       bool
	}{
		{"gemini-3.8-flash-tts", "", "audio/mpeg", true},
		{"gemini-3.8-flash-tts", "mp3", "audio/mpeg", true},
		{"gemini-3.8-flash-tts", "MP3", "audio/mpeg", true},
		{"gemini-3.8-flash-tts", "wav", "audio/wav", false},
		{"gemini-3.8-flash-tts", "pcm", "audio/pcm", false},
		{"gemini-3.8-flash-tts", "opus", "", false},
		{"gemini-3.8-flash-lite-tts", "", "audio/mpeg", true},
		{"models/gemini-3.8-flash-lite-tts", "", "audio/mpeg", true},
		{"gemini-3.10-flash-tts", "", "audio/mpeg", true},
		{"gemini-4-flash-tts", "", "audio/mpeg", true},
		{"gemini-3.1-flash-tts-preview", "", "audio/wav", false},
		{"gemini-3.1-flash-tts-preview", "mp3", "", false},
		{"gemini-2.5-flash-preview-tts", "", "audio/wav", false},
		{"gemini-2.5-flash-preview-tts", "mp3", "", false},
		{"gemini-2.5-pro-preview-tts", "", "audio/wav", false},
		{"gemini-2.5-pro-preview-tts", "mp3", "", false},
		{"gemini-2.5-pro-preview-tts", "flac", "", false},
		{"some-voice", "", "audio/wav", false},
	} {
		req := speechReq(c.model, `{"input":"hi","response_format":"`+c.format+`"}`)
		p, err := g.Prepare(up, req)
		if c.contentType == "" {
			formats := "as wav or pcm, not " + c.format
			if strings.Contains(c.model, "3.8") {
				formats = "as mp3, wav or pcm, not " + c.format
			}
			var re *RequestError
			if !errors.As(err, &re) || re.Param != "response_format" || !strings.Contains(re.Message, formats) {
				t.Errorf("%s %q: %v, want a refusal with %q", c.model, c.format, err, formats)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s %q: %v", c.model, c.format, err)
			continue
		}
		if ct := g.ResponseContentType(req); ct != c.contentType {
			t.Errorf("%s %q: content type %q, want %q", c.model, c.format, ct, c.contentType)
		}
		// The older models refuse responseFormat altogether.
		if asks := strings.Contains(string(p.Body), `"responseFormat":{"audio":{"mimeType":"AUDIO_MP3"}}`); asks != c.asksMP3 || !asks && strings.Contains(string(p.Body), "responseFormat") {
			t.Errorf("%s %q: sent %s", c.model, c.format, p.Body)
		}
	}
}

func TestGeminiSpeechMP3(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	req := speechReq("gemini-3.8-flash-tts", `{"input":"hi"}`)
	for name, file := range map[string][]byte{"tagged": googleMP3(3), "bare frames": mp3Frames(3)} {
		if out, err := g.TransformResponse(req, []byte(nativeSpeech(mp3Mime, file))); err != nil || !bytes.Equal(out, file) {
			t.Errorf("%s: %d bytes (%v), want Google's own %d", name, len(out), err, len(file))
		}
	}
	// Nothing that is not MP3 leaves under its name, and MP3 is not passed
	// off as WAV or PCM.
	pcm := bytes.Repeat([]byte{1, 0}, 40)
	for _, c := range []struct {
		name, format, mime string
		data               []byte
	}{
		{"wav for mp3", "mp3", "audio/wav", googleWAV(pcm)},
		{"pcm for mp3", "mp3", "audio/l16; rate=24000; channels=1", pcm},
		{"mislabeled wav", "mp3", mp3Mime, googleWAV(pcm)},
		{"mislabeled aac", "mp3", mp3Mime, append([]byte{0xFF, 0xF1, 0x50, 0x80}, pcm...)},
		{"mp3 for wav", "wav", mp3Mime, googleMP3(2)},
		{"mp3 for pcm", "pcm", mp3Mime, googleMP3(2)},
	} {
		body := `{"input":"hi","stream_format":"sse","response_format":"` + c.format + `"}`
		if out, err := g.TransformResponse(speechReq("gemini-3.8-flash-tts", body), []byte(nativeSpeech(c.mime, c.data))); err == nil {
			t.Errorf("%s: %d bytes and no error", c.name, len(out))
		}
		st := g.NewStreamTransformer(speechReq("gemini-3.8-flash-tts", body), nil)
		if out, err := st.TransformStreamLine([]byte("data: " + nativeSpeech(c.mime, c.data) + "\r\n")); err == nil {
			t.Errorf("%s, streamed: %.80s and no error", c.name, out)
		}
	}
}

// Google's MP3 stream is one file cut anywhere: only the first piece begins
// with a frame, and the pieces joined are the file.
func TestGeminiSpeechMP3Stream(t *testing.T) {
	file := mp3Frames(4)
	chunk := func(b []byte) string {
		return strings.Replace(speechChunk(b), "audio/l16; rate=24000; channels=1", mp3Mime, 1)
	}
	const end = `data: {"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":80}}`
	ev := streamSpeech(t, `{"input":"hi","stream_format":"sse"}`, chunk(file[:812]), "", chunk(file[812:1000]), "", chunk(file[1000:]), "", end, "")
	if len(ev) != 4 || ev[3]["type"] != "speech.audio.done" {
		t.Fatalf("%d events, last %v", len(ev), ev[len(ev)-1])
	}
	var got []byte
	for _, e := range ev[:3] {
		d, _ := base64.StdEncoding.DecodeString(e["audio"].(string))
		got = append(got, d...)
	}
	if !bytes.Equal(got, file) {
		t.Errorf("%d bytes, want Google's own %d", len(got), len(file))
	}
}

func TestGeminiSpeechStreamOutcome(t *testing.T) {
	g := &Gemini{openai: &OpenAICompatible{}}
	const end = `data: {"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":50}}`
	half := speechChunk(make([]byte, 24000))
	mp3 := strings.Replace(speechChunk(mp3Frames(20)), "audio/l16; rate=24000; channels=1", mp3Mime, 1)
	for _, c := range []struct {
		name, format string
		lines        []string
		interrupted  bool
		seconds      float64
	}{
		{"pcm", "pcm", []string{half, half, end}, false, 1},
		{"wav does not count the header", "wav", []string{half, end}, false, 0.5},
		{"mp3 from the reported tokens", "mp3", []string{mp3, end}, false, 2},
		{"cut off", "pcm", []string{half}, true, 0.5},
		{"error from Google after some audio", "pcm", []string{half, `data: {"error":{"code":503,"message":"overloaded","status":"UNAVAILABLE"}}`}, true, 0.5},
		{"nothing came", "pcm", nil, false, 0}, // the gateway sees that itself
	} {
		st := g.NewStreamTransformer(speechReq("gemini-3.8-flash-tts", `{"input":"hi","stream_format":"sse","response_format":"`+c.format+`"}`), nil)
		for _, l := range c.lines {
			if _, err := st.TransformStreamLine([]byte(l + "\r\n")); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
		st.(StreamFinisher).FinishStream()
		if o := st.(StreamOutcome); o.Interrupted() != c.interrupted || o.SoundSeconds() != c.seconds {
			t.Errorf("%s: interrupted %v, %v s; want %v, %v s", c.name, o.Interrupted(), o.SoundSeconds(), c.interrupted, c.seconds)
		}
	}
}
