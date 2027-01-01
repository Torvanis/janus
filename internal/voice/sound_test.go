package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// spoken is something like a voice: a pitch with its overtones that swells
// and fades three times a second.
func spoken(d time.Duration, level float64) []float64 {
	x := make([]float64, int(d.Seconds()*Rate))
	for i := range x {
		at := float64(i) / Rate
		f := 130 + 15*math.Sin(2*math.Pi*0.7*at)
		v := 0.0
		for h := 1.0; h <= 12; h++ {
			v += math.Sin(2*math.Pi*f*h*at) / h
		}
		x[i] = v * level * (0.35 + 0.65*math.Abs(math.Sin(math.Pi*3*at)))
	}
	return x
}

func hiss(d time.Duration, level float64) []float64 {
	r := rand.New(rand.NewSource(7)) //nolint:gosec // a test
	x := make([]float64, int(d.Seconds()*Rate))
	for i := range x {
		x[i] = r.NormFloat64() * level
	}
	return x
}

func mixed(a []float64, b ...[]float64) []byte {
	out := append([]float64(nil), a...)
	at := 0
	for _, part := range b {
		for i, v := range part {
			if at+i < len(out) {
				out[at+i] += v
			}
		}
		at += len(part)
	}
	return toPCM(out)
}

type heardMoment struct {
	m  Moment
	at time.Duration
}

func moments(pcm []byte) (out []heardMoment) {
	var v Turns
	for len(pcm) > 0 {
		n := min(1920, len(pcm))
		v.Hear(pcm[:n], func(m Moment) { out = append(out, heardMoment{m, v.Heard()}) })
		pcm = pcm[n:]
	}
	return out
}

func TestTurns(t *testing.T) {
	quiet := make([]float64, 2*Rate)
	for _, c := range []struct {
		name  string
		noise float64
	}{{"a silent room", 0}, {"a quiet room", 0.0005}, {"a loud fan", 0.02}} {
		got := moments(mixed(hiss(8*time.Second, c.noise), quiet, spoken(2*time.Second, 0.12)))
		if len(got) != 2 || got[0].m != Began || got[1].m != Paused {
			t.Fatalf("%s: %v", c.name, got)
		}
		if late := got[0].at - 2*time.Second; late < 0 || late > 350*time.Millisecond {
			t.Errorf("%s: noticed after %v", c.name, late)
		}
		if late := got[1].at - 4*time.Second; late < 0 || late > 350*time.Millisecond {
			t.Errorf("%s: the end was noticed after %v", c.name, late)
		}
	}
	// Two people at the next table, before and while somebody asks something.
	others := spoken(12*time.Second, 0.12*0.02)
	if got := moments(mixed(hiss(12*time.Second, 0.002), others)); len(got) != 0 {
		t.Errorf("people further away were taken for the caller: %v", got)
	}
	got := moments(mixed(append(hiss(6*time.Second, 0.002), spoken(6*time.Second, 0.12*0.06)...), quiet, spoken(2*time.Second, 0.12)))
	if len(got) != 2 || got[1].at > 4500*time.Millisecond {
		t.Errorf("the caller stopped at 4 s, and people further away talk from 6 s on: %v", got)
	}
	// Somebody who talks softly from the start is heard.
	if got := moments(mixed(make([]float64, 6*Rate), quiet, spoken(2*time.Second, 0.02))); len(got) != 2 {
		t.Errorf("a soft voice: %v", got)
	}
	// "Stop!" is 100 ms of voice, and noticed before the next word.
	stop := moments(mixed(hiss(5*time.Second, 0.0005), quiet, spoken(110*time.Millisecond, 0.12)))
	if len(stop) == 0 || stop[0].at > 2300*time.Millisecond {
		t.Errorf("a short word at 2 s: %v", stop)
	}
	// A short word on its own is not sure to be speech; what follows shows
	// that it was, and then it belongs to it.
	var v Turns
	began := false
	for pcm := mixed(hiss(4*time.Second, 0.0005), quiet, spoken(80*time.Millisecond, 0.12), make([]float64, Rate*3/10), spoken(time.Second, 0.12)); len(pcm) >= 960 && !began; pcm = pcm[960:] {
		v.Hear(pcm[:960], func(m Moment) { began = began || m == Began })
	}
	if from := v.Heard() - v.Lead(); !began || from > 2*time.Second || from < 1700*time.Millisecond {
		t.Errorf("began %v; speech that starts at 2 s is kept from %v on", began, from)
	}
	// What is loud and no voice: a fan that starts, keys, a door.
	fan := mixed(make([]float64, 8*Rate), quiet, hiss(5*time.Second, 0.05))
	if got := moments(fan); len(got) != 0 {
		t.Errorf("a fan was taken for speech: %v", got)
	}
	keys := make([]float64, 8*Rate)
	for i := range 20 {
		copy(keys[Rate+i*Rate/4:], hiss(15*time.Millisecond, 0.3))
	}
	if got := moments(toPCM(keys)); len(got) != 0 {
		t.Errorf("a keyboard was taken for speech: %v", got)
	}
}

func readAll(t *testing.T, body []byte, h http.Header) []float64 {
	t.Helper()
	// A reader that gives one byte at a time cuts every sample in two.
	r, err := SpeechReader(iotest.OneByteReader(bytes.NewReader(body)), h)
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return fromPCM(out)
}

func tone(rate int, d time.Duration) []float64 {
	x := make([]float64, int(d.Seconds()*float64(rate)))
	for i := range x {
		x[i] = 0.5 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))
	}
	return x
}

// isTone checks that x is 440 Hz for about d.
func isTone(t *testing.T, name string, x []float64, d time.Duration, slack time.Duration) {
	t.Helper()
	got := time.Duration(float64(len(x)) / Rate * float64(time.Second))
	if got < d-10*time.Millisecond || got > d+slack {
		t.Errorf("%s: %v of sound, want %v", name, got, d)
	}
	crossings := 0
	mid := x[len(x)/4 : len(x)*3/4]
	for i := 1; i < len(mid); i++ {
		if mid[i-1] < 0 && mid[i] >= 0 {
			crossings++
		}
	}
	if f := float64(crossings) / (float64(len(mid)) / Rate); f < 425 || f > 455 {
		t.Errorf("%s: %.0f Hz, want 440", name, f)
	}
}

func wavOf(rate, channels, bits, kind int, dataLen uint32, body []byte) []byte {
	le := binary.LittleEndian
	b := append([]byte("RIFF\xff\xff\xff\xffWAVE"), "LIST\x05\x00\x00\x00abcde\x00fmt \x10\x00\x00\x00"...)
	b = le.AppendUint16(b, uint16(kind))
	b = le.AppendUint16(b, uint16(channels))
	b = le.AppendUint32(b, uint32(rate))
	b = le.AppendUint32(b, uint32(rate*channels*bits/8))
	b = le.AppendUint16(b, uint16(channels*bits/8))
	b = le.AppendUint16(b, uint16(bits))
	b = append(b, "data"...)
	return append(le.AppendUint32(b, dataLen), body...)
}

func TestSpeechReader(t *testing.T) {
	const d = 500 * time.Millisecond
	stereo := func(x []float64) []byte {
		var two []float64
		for _, v := range x {
			two = append(two, v, v)
		}
		return toPCM(two)
	}
	var floats []byte
	for _, v := range tone(48000, d) {
		floats = binary.LittleEndian.AppendUint32(floats, math.Float32bits(float32(v)))
	}
	plain := toPCM(tone(24000, d))
	for _, c := range []struct {
		name string
		body []byte
		h    http.Header
	}{
		{"wav 24k", WAV(plain), nil},
		{"wav of unknown length", wavOf(24000, 1, 16, 1, 0xFFFFFFFF, plain), nil},
		{"wav that says it is empty", wavOf(24000, 1, 16, 1, 0, plain), nil},
		{"wav 44.1k stereo", wavOf(44100, 2, 16, 1, 0, stereo(tone(44100, d))), nil},
		{"wav 48k float", wavOf(48000, 1, 32, 3, 0, floats), nil},
		{"wav 16k", wavOf(16000, 1, 16, 1, 0, toPCM(tone(16000, d))), nil},
		{"pcm", plain, http.Header{"Content-Type": {"audio/pcm"}}},
		{"pcm 44.1k by header", toPCM(tone(44100, d)), http.Header{"X-Audio-Sample-Rate": {"44100"}}},
		{"pcm 16k by type", toPCM(tone(16000, d)), http.Header{"Content-Type": {"audio/L16;codec=pcm;rate=16000"}}},
	} {
		isTone(t, c.name, readAll(t, c.body, c.h), d, 10*time.Millisecond)
	}
	for _, f := range []string{"tone24k.mp3", "tone44k.mp3"} {
		b, err := os.ReadFile("testdata/" + f)
		if err != nil {
			t.Fatal(err)
		}
		isTone(t, f, readAll(t, b, http.Header{"Content-Type": {"audio/mpeg"}}), d, 150*time.Millisecond)
	}
	for name, body := range map[string]string{"nothing": "", "an error": `{"error":"no such voice"}`, "ogg": "OggS\x00\x02aaaaaaaaaa", "an mp4": "\x00\x00\x00\x18ftypmp42", "a page": "<!DOCTYPE html>"} {
		if _, err := SpeechReader(strings.NewReader(body), nil); err == nil {
			t.Errorf("%s was taken for sound", name)
		}
	}
	if _, err := SpeechReader(strings.NewReader(""), nil); !errors.Is(err, ErrNoSound) {
		t.Errorf("an empty answer: %v", err)
	}
}

// sockets is a transcription provider that answers with f.
func dictation(t *testing.T, kind DictationKind, f func(ev map[string]any, send func(string))) (*Dictation, chan Dictated, *string) {
	t.Helper()
	asked := new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked = r.URL.String()
		ws, err := Accept(w, r)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		for {
			_, raw, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			var ev map[string]any
			_ = json.Unmarshal(raw, &ev)
			f(ev, func(s string) { _ = ws.Write(context.Background(), 1, []byte(s)) })
		}
	}))
	t.Cleanup(srv.Close)
	got := make(chan Dictated, 16)
	d, err := Dictate(context.Background(), kind, http.DefaultClient, func(p string) string { return srv.URL + "/v1" + p }, http.Header{}, "listener", func(x Dictated) { got <- x })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d, got, asked
}

func TestLead(t *testing.T) {
	sound := append(make([]byte, 48*400), toPCM(tone(Rate, 200*time.Millisecond))...)
	var l Lead
	got := 0
	for i := 0; i < len(sound); i += 3840 {
		got += len(l.Cut(sound[i:min(len(sound), i+3840)]))
	}
	if ms := got / 48; ms < 200 || ms > 260 {
		t.Errorf("%d ms are left of 200 ms of sound after 400 ms of silence", ms)
	}
}

func TestDictation(t *testing.T) {
	for _, kind := range []DictationKind{DictationVLLM, DictationOpenAI} {
		var order []string
		bytesIn := 0
		d, got, asked := dictation(t, kind, func(ev map[string]any, send func(string)) {
			order = append(order, Str(ev, "type"))
			final, _ := ev["final"].(bool)
			switch {
			case Str(ev, "type") == "input_audio_buffer.append":
				b, _ := base64.StdEncoding.DecodeString(Str(ev, "audio"))
				if bytesIn += len(b); kind == DictationVLLM {
					send(`{"type":"transcription.delta","delta":"Hel"}`)
				} else {
					send(`{"type":"conversation.item.input_audio_transcription.delta","delta":"Hel"}`)
				}
			case kind == DictationVLLM && final:
				send(`{"type":"transcription.done","text":"Hello.","usage":{"prompt_tokens":12,"completion_tokens":3}}`)
			case kind == DictationOpenAI && Str(ev, "type") == "input_audio_buffer.commit":
				send(`{"type":"input_audio_buffer.committed","item_id":"i"}`)
				send(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"Hello.","usage":{"type":"duration","seconds":2}}`)
			}
		})
		if err := d.Hear(toPCM(tone(Rate, time.Second))); err != nil {
			t.Fatal(err)
		}
		if first := <-got; first.Text != "Hel" || first.Done {
			t.Errorf("%s: first words %+v", kind, first)
		}
		if d.Sent() != time.Second {
			t.Errorf("%s: counted %v", kind, d.Sent())
		}
		_ = d.Finish()
		last := <-got
		if last.Text != "Hello." || !last.Done {
			t.Errorf("%s: %+v", kind, last)
		}
		if kind == DictationVLLM {
			if last.TokensIn != 12 || last.TokensOut != 3 || bytesIn < 31_000 || bytesIn > 32_100 {
				t.Errorf("vllm: %+v, %d bytes of a second at 16 kHz", last, bytesIn)
			}
			if strings.Join(order, " ") != "session.update input_audio_buffer.commit input_audio_buffer.append input_audio_buffer.commit" {
				t.Errorf("vllm was sent %v", order)
			}
		} else if last.Seconds != 2 || !strings.Contains(*asked, "intent=transcription") || bytesIn != 48_000 {
			t.Errorf("openai: %+v at %s, %d bytes", last, *asked, bytesIn)
		}
	}
}

// A speaker who pauses: the text so far is asked for, and the utterance goes
// on. vLLM is made to write by silence and does not say when it has.
func TestDictationFlush(t *testing.T) {
	for _, kind := range []DictationKind{DictationVLLM, DictationOpenAI} {
		commits, late := 0, 0
		d, got, _ := dictation(t, kind, func(ev map[string]any, send func(string)) {
			b, _ := base64.StdEncoding.DecodeString(Str(ev, "audio"))
			final, _ := ev["final"].(bool)
			switch {
			case kind == DictationVLLM && final:
				send(`{"type":"transcription.done","text":"Hello there. You."}`)
			case kind == DictationVLLM && len(b) > 25_000: // the silence
				late++
				if late > 1 {
					return
				}
				for _, delta := range []string{" there", "", "."} {
					time.Sleep(20 * time.Millisecond)
					send(`{"type":"transcription.delta","delta":"` + delta + `"}`)
				}
			case kind == DictationVLLM && len(b) > 0 && late == 0:
				send(`{"type":"transcription.delta","delta":"Hello"}`)
			case kind == DictationVLLM && len(b) > 0:
				send(`{"type":"transcription.delta","delta":" You."}`)
			case kind == DictationOpenAI && Str(ev, "type") == "input_audio_buffer.commit":
				switch commits++; commits {
				case 1:
					send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"a","delta":"Hello"}`)
					send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","transcript":"Hello there.","usage":{"seconds":1}}`)
				case 2:
					send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"b","transcript":"You.","usage":{"seconds":1}}`)
				default:
					t.Error("openai was asked to transcribe nothing; it answers that seconds later")
				}
			}
		})
		until := func(what string, ok func(Dictated) bool) Dictated {
			for {
				select {
				case x := <-got:
					if ok(x) {
						return x
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s: timed out waiting for %s", kind, what)
				}
			}
		}
		say := toPCM(tone(Rate, 500*time.Millisecond))
		_ = d.Hear(say)
		_ = d.Flush()
		if x := until("the text so far", func(x Dictated) bool { return x.Settled }); x.Text != "Hello there." || x.Done {
			t.Errorf("%s: at the pause %+v", kind, x)
		}
		_ = d.Hear(say)
		_ = d.Flush()
		if x := until("the rest", func(x Dictated) bool { return x.Settled }); x.Text != "Hello there. You." || x.Done {
			t.Errorf("%s: at the second pause %+v", kind, x)
		}
		if d.Sent() != time.Second {
			t.Errorf("%s: %v of speech counted; the added silence is none", kind, d.Sent())
		}
		_ = d.Finish()
		if x := until("the end", func(x Dictated) bool { return x.Done }); x.Text != "Hello there. You." || (kind == DictationOpenAI && x.Seconds != 2) {
			t.Errorf("%s: at the end %+v", kind, x)
		}
	}
}

func TestDictationErrors(t *testing.T) {
	_, got, _ := dictation(t, DictationVLLM, func(ev map[string]any, send func(string)) {
		send(`{"type":"error","error":"model secret-sk not found","code":"model_not_found"}`)
	})
	if d := <-got; d.Err == nil || strings.Contains(d.Err.Error(), "secret") || !strings.Contains(d.Err.Error(), "model_not_found") {
		t.Errorf("got %v", d.Err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, err := Dictate(context.Background(), DictationVLLM, http.DefaultClient, func(p string) string { return srv.URL + p }, nil, "m", func(Dictated) {})
	var refused *DictationRefused
	if !errors.As(err, &refused) || refused.Status != 404 {
		t.Errorf("a provider without the endpoint: %v", err)
	}
}

func TestDictationFor(t *testing.T) {
	for _, c := range []struct {
		url, model string
		kind       DictationKind
		live       bool
	}{
		{"https://api.openai.com/v1", "gpt-live-transcribe", DictationOpenAI, true},
		{"https://api.openai.com/v1", "gpt-4o-transcribe", DictationOpenAI, false},
		{"http://proxy.example/v1", "gpt-live-transcribe", DictationOpenAI, true},
		{"http://stt.speech.svc:8000/v1", "mistralai/Voxtral-Mini-4B-Realtime-2602", DictationVLLM, true},
		{"http://stt.speech.svc:8000/v1", "Qwen/Qwen3-ASR-0.6B", DictationVLLM, false},
	} {
		if kind, live := DictationFor(c.url, c.model); kind != c.kind || live != c.live {
			t.Errorf("%s: %s %v", c.model, kind, live)
		}
	}
}

// Whoever talks already when the call opens is heard to the end: their own
// voice is not taken for the noise of the room.
func TestTurnsSpeechFromTheFirstMoment(t *testing.T) {
	pcm := make([]byte, 0, 120_000)
	for i := range 36_000 { // 1.5 s, and one second of silence
		at, v := float64(i)/Rate, 0.0
		for h := 1.0; h <= 12; h++ {
			v += math.Sin(2*math.Pi*130*h*at) / h
		}
		s := int16(v * 4000 * (0.35 + 0.65*math.Abs(math.Sin(9.4*at))))
		pcm = append(pcm, byte(s), byte(s>>8))
	}
	pcm = append(pcm, make([]byte, 48_000)...)
	var turns Turns
	var paused []time.Duration
	for ; len(pcm) > 0; pcm = pcm[frameBytes:] {
		turns.Hear(pcm[:frameBytes], func(m Moment) {
			if m == Paused {
				paused = append(paused, turns.Heard())
			}
		})
	}
	if len(paused) != 1 || paused[0] < 1500*time.Millisecond {
		t.Errorf("paused at %v, want once, after 1.5 s", paused)
	}
}
