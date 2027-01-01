package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/voice"
)

// What speech engines do that they should not, or that nobody expects: late,
// mute, replaced by another one, stuck, or without a sound for a text.

func sendWAV(w http.ResponseWriter, length time.Duration) {
	w.Header().Set("Content-Type", "audio/wav")
	_, _ = w.Write(voice.WAV(bytes.Repeat([]byte{8}, 48*int(length.Milliseconds()))))
}

// sendsAndHangs sends the beginning of some speech, and then nothing.
func sendsAndHangs(w http.ResponseWriter, r *http.Request, length time.Duration) bool {
	w.Header().Set("Content-Type", "audio/wav")
	_, _ = w.Write(voice.WAV(bytes.Repeat([]byte{8}, 48*5000))[:44+48*int(length.Milliseconds())])
	w.(http.Flusher).Flush()
	<-r.Context().Done()
	return true
}

// A voice whose administrator left the choice at "First one": the engine is
// asked for the one the pages show and play, in calls, samples and Read aloud.
func TestVoiceStepsAskForTheFirstVoice(t *testing.T) {
	g := newStepsRig(t, false)
	g.e.needsVoice = true
	g.admin(t, func(doc map[string]any) { doc["voice_steps"].([]any)[0].(map[string]any)["voice"] = "" })
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	if view := g.reader(t, g.sess); view.Voice != "Anna" {
		t.Errorf("the page is told %+v", view)
	}
	if got := g.read(t, g.sess, conv, id, 0); !got.done || len(got.pcm) == 0 {
		t.Errorf("Read aloud: %d %v", got.status, got.err)
	}
	if got := g.sample(t, g.sess, g.ref, ""); !got.done || len(got.pcm) == 0 {
		t.Errorf("a sample: %d %v", got.status, got.err)
	}
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.set(func() { g.e.texts = []string{"Where is Rome?"} })
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "speech or a notice", func() bool { return p.heard() > 0 || len(p.events("notice")) > 0 })
	p.hangUp()
	g.e.mu.Lock()
	defer g.e.mu.Unlock()
	if !slices.Equal(g.e.voices, []string{"anna", "anna", "anna"}) || p.heard() == 0 {
		t.Errorf("asked for the voices %q; the call heard %d ms, told %v", g.e.voices, p.heard(), p.events("notice"))
	}
}

// A listening model that is behind gets the time it needs: the question is
// answered, not thrown away as if nobody had spoken.
func TestVoiceStepsWaitForLateWords(t *testing.T) {
	g := newStepsRig(t, true)
	g.pace = 40 * time.Millisecond     // how late the words are is real time
	g.e.late = 2500 * time.Millisecond // the words come one by one, long after the pause
	g.e.texts = []string{"Where is Rome?"}
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the answer or a notice", func() bool { return p.heard() > 0 || len(p.events("notice")) > 0 })
	if n := p.events("notice"); len(n) > 0 || p.caption("you") != "Where is Rome?" {
		t.Errorf("understood %q, told %v", p.caption("you"), n)
	}
	p.hangUp()
}

// One that takes the speech and never writes is replaced by clips, for this
// question and for the rest of the call.
func TestVoiceStepsSendAClipWhenNothingIsWritten(t *testing.T) {
	g := newStepsRig(t, true)
	g.pace = 40 * time.Millisecond
	g.a.voice.patience = &pipePatience{listen: 20 * time.Second, dictate: time.Second, speak: 20 * time.Second, rejoin: time.Second}
	g.e.live = "mute"
	g.e.texts = []string{"Where is Rome?", "And where is Paris?"}
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the first answer or a notice", func() bool { return p.heard() > 0 || len(p.events("notice")) > 0 })
	g.h.streamFrames = answerFrames("Paris is in France.")
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the second answer or a notice", func() bool {
		return strings.Contains(p.caption("voice"), "France") || len(p.events("notice")) > 0
	})
	p.hangUp()
	g.e.mu.Lock()
	defer g.e.mu.Unlock()
	if len(p.events("notice")) > 0 || len(g.e.clips) != 2 || g.e.sockets != 1 {
		t.Errorf("told %v; %d clips and %d sockets", p.events("notice"), len(g.e.clips), g.e.sockets)
	}
}

// The engine behind a name is replaced by one that takes an earlier format of
// the list than the one that was remembered.
func TestVoiceStepsForgetAFormatThatStoppedWorking(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	takes := ""
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
		g.e.mu.Lock()
		defer g.e.mu.Unlock()
		if g.e.formats[len(g.e.formats)-1] != takes {
			http.Error(w, `{"error":"format"}`, http.StatusBadRequest)
		} else {
			sendWAV(w, 400*time.Millisecond)
		}
		return true
	}
	for _, c := range []struct {
		takes string
		asked []string
	}{
		{"mp3", []string{"wav", "wav", "pcm", "mp3"}},
		{"mp3", []string{"mp3"}},
		{"wav", []string{"mp3", "wav"}},
		{"wav", []string{"wav"}},
		{"pcm", []string{"wav", "wav", "pcm"}},
		{"none", []string{"pcm", "wav", "wav", "mp3"}}, // each once, then it gives up
	} {
		g.e.set(func() { takes, g.e.formats = c.takes, nil })
		got := g.read(t, g.sess, conv, id, 0)
		g.e.mu.Lock()
		if got.done != (c.takes != "none") || !slices.Equal(g.e.formats, c.asked) {
			t.Errorf("an engine that takes %s: asked for %q, want %q; %v", c.takes, g.e.formats, c.asked, got.err)
		}
		g.e.mu.Unlock()
	}
}

// An engine that gets stuck in the middle of a sentence is given up after a
// moment: the person is told, and hears the next sentence.
func TestVoiceStepsGoOnAfterAStall(t *testing.T) {
	g := newStepsRig(t, false)
	g.a.voice.patience = &pipePatience{listen: time.Minute, dictate: time.Minute, speak: time.Minute, rejoin: time.Second, stall: time.Second}
	g.a.Config.UpstreamTotalTimeout = 600 * time.Second // the default: no help here
	g.e.speak = func(w http.ResponseWriter, r *http.Request, text string) bool {
		return text == "Rome is in Italy." && sendsAndHangs(w, r, 400*time.Millisecond)
	}
	g.h.streamFrames = answerFrames("Rome is in Italy. It is an old city.")
	g.e.texts = []string{"Where is Rome?"}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the next sentence", func() bool { return strings.HasSuffix(p.caption("voice"), "It is an old city.") })
	if text, _ := p.wait("notice")["text"].(string); !strings.Contains(text, "Part of this answer could not be read aloud") || !strings.Contains(text, "stopped in the middle") {
		t.Errorf("told %q", text)
	}
	p.hangUp()
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	got := g.read(t, g.sess, conv, id, 0)
	if why, _ := got.err["message"].(string); got.done || len(got.pcm) == 0 || !strings.Contains(why, "stopped in the middle") {
		t.Errorf("Read aloud: done %v, %d bytes, %v", got.done, len(got.pcm), got.err)
	}
}

// Speech that comes slowly but steadily is no stall, and neither is a page that
// takes it slowly.
func TestSpeechThatComesSlowlyIsNotCutOff(t *testing.T) {
	g := newStepsRig(t, false)
	g.a.voice.patience = &pipePatience{listen: time.Minute, dictate: time.Minute, speak: time.Minute, rejoin: time.Second, stall: 900 * time.Millisecond}
	sound := voice.WAV(bytes.Repeat([]byte{8}, 48*400))
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
		w.Header().Set("Content-Type", "audio/wav")
		for piece := range slices.Chunk(sound, len(sound)/6+1) {
			_, _ = w.Write(piece)
			w.(http.Flusher).Flush()
			time.Sleep(200 * time.Millisecond) // longer than the limit in all
		}
		return true
	}
	conv, _ := g.reply(t, g.sess, "Rome is in Italy.", nil)
	p := g.call(t, g.urlA, g.sess)
	var pipe *chatPipe
	g.a.voice.mu.Lock()
	for c := range g.a.voice.calls {
		pipe = c.pipe
	}
	g.a.voice.mu.Unlock()
	got := 0
	_, apiErr := pipe.synthesize(context.Background(), "Rome is in Italy.", func(pcm []byte) {
		if got == 0 {
			time.Sleep(1200 * time.Millisecond) // the page
		}
		got += len(pcm)
	})
	if apiErr != nil || got != 48*400 {
		t.Errorf("got %d of %d bytes in %s: %v", got, 48*400, conv, apiErr)
	}
	p.hangUp()
}

// A sentence the voice has no sound for is skipped, and asked for once. After
// two in a row the rest is left out.
func TestVoiceStepsSkipASentenceWithoutSound(t *testing.T) {
	const before, silent, after = "The Chinese word for it is this one.", "你好你好你好。", "People say it every day."
	for _, c := range []struct {
		name, answer, said, told string
	}{
		{"one", before + " " + silent + " " + after, before + " " + after, "Part of this answer could not be read aloud"},
		{"two", before + " " + silent + silent + " " + after, before, "This answer cannot be read aloud right now"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newStepsRig(t, false)
			g.h.streamFrames = answerFrames(c.answer)
			g.e.texts = []string{"What is hello in Chinese?"}
			g.e.speak = func(w http.ResponseWriter, r *http.Request, text string) bool {
				return strings.Contains(text, "你") && emptySound(w, r)
			}
			p := g.call(t, g.urlA, g.sess)
			p.talk(1200 * time.Millisecond)
			pipeWait(t, "the end of the answer", func() bool {
				told := p.events("notice")
				if len(told) == 0 || p.caption("voice") != c.said {
					return false
				}
				text, _ := told[len(told)-1]["text"].(string)
				return strings.HasPrefix(text, c.told)
			})
			p.hangUp()
			asked := 0
			for _, text := range g.e.spoken() {
				if text == silent {
					asked++
				}
			}
			if want := strings.Count(c.answer, silent); asked != want || p.caption("voice") != c.said {
				t.Errorf("asked for %q, said %q", g.e.spoken(), p.caption("voice"))
			}
		})
	}
}

// A cough after a sentence that was skipped: the voice goes on where it was.
func TestVoiceStepsGoOnBehindASkippedSentence(t *testing.T) {
	g := newStepsRig(t, false)
	const last = "People say it to each other every day, all over the country."
	g.h.streamFrames = answerFrames("The Chinese word for it is this one. 你好你好你好。 " + last)
	g.e.texts = []string{"What is hello in Chinese?", ""}
	var held atomic.Bool
	g.e.speak = func(w http.ResponseWriter, r *http.Request, text string) bool {
		if text == last && held.CompareAndSwap(false, true) {
			return sendsAndHangs(w, r, 400*time.Millisecond)
		}
		return strings.Contains(text, "你") && emptySound(w, r)
	}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the last sentence to begin", func() bool { return strings.HasSuffix(p.caption("voice"), last) })
	began := p.heard()
	p.send(map[string]any{"type": "played", "spans": [][2]int64{{0, began}}})
	p.talk(200 * time.Millisecond)
	p.wait("discard")
	pipeWait(t, "all of the last sentence", func() bool { return p.heard() >= began+1000 })
	p.hangUp()
	if said := g.e.spoken(); len(said) != 4 || said[2] != last || said[3] != last {
		t.Errorf("asked for %q", said)
	}
}

// Words that were shown, but whose speech was never sent, do not count as heard
// once the next answer is played in their place.
func TestVoiceStepsKeepUnsaidWordsUnheard(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome lies in Italy. The city has almost three million people and a very long history behind it.")
	g.e.texts = []string{"Tell me about Rome.", "What time is it?"}
	// The engine is as fast as speech: a quarter is there when the person
	// interrupts.
	g.e.speak = func(w http.ResponseWriter, r *http.Request, text string) bool {
		return strings.HasPrefix(text, "The city") && sendsAndHangs(w, r, 1200*time.Millisecond)
	}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "a quarter of the second sentence", func() bool { return p.heard() >= 1500 })
	p.heardUntil(1500)
	g.h.streamFrames = answerFrames("It is noon now, and the sun is shining brightly over the whole city as it does on most days here.")
	p.talk(1300 * time.Millisecond)
	pipeWait(t, "the second answer", func() bool { return strings.HasPrefix(p.caption("voice"), "It is noon") && p.heard() > 3300 })
	p.send(map[string]any{"type": "played", "spans": [][2]int64{{0, p.heard()}}})
	p.hangUp()
	_, msgs := g.thread(t, g.sess, p.conv)
	first, _ := msgs[1]["spoken"].(map[string]any)
	heard, _ := first["heard"].(string)
	if first["interrupted"] != true || !strings.HasPrefix(heard, "Rome lies in Italy. The city") || strings.Contains(heard, "people") {
		t.Errorf("a quarter of the sentence was sent; saved is %v", first)
	}
}

// How much of an answer was heard is known in scripts without spaces, too.
func TestVoiceStepsHeardPartOfAnAnswer(t *testing.T) {
	for name, answer := range map[string]string{
		"English": "The city of Rome lies in the middle of Italy on the river Tiber and is very old indeed.",
		"Chinese": "罗马位于意大利中部的台伯河畔它是一座非常古老的城市每年都有很多很多的游客前来参观。",
		"Thai":    "กรุงโรมเป็นเมืองหลวงของประเทศอิตาลีและเป็นเมืองที่ใหญ่ที่สุดในประเทศ",
	} {
		t.Run(name, func(t *testing.T) {
			g := newStepsRig(t, false)
			g.h.streamFrames = answerFrames(answer)
			g.e.texts = []string{"Tell me about Rome."}
			var sent atomic.Int64
			g.e.speak = func(w http.ResponseWriter, _ *http.Request, text string) bool {
				ms := int64(60 * voice.Length(text))
				sent.Add(ms)
				sendWAV(w, time.Duration(ms)*time.Millisecond)
				return true
			}
			p := g.call(t, g.urlA, g.sess)
			p.talk(1200 * time.Millisecond)
			pipeWait(t, "all of the speech", func() bool {
				return strings.HasSuffix(p.caption("voice"), answer[len(answer)-6:]) && p.heard() >= sent.Load()
			})
			p.send(map[string]any{"type": "played", "spans": [][2]int64{{0, p.heard() / 2}}})
			p.hangUp()
			_, msgs := g.thread(t, g.sess, p.conv)
			spoken, _ := msgs[1]["spoken"].(map[string]any)
			heard, _ := spoken["heard"].(string)
			if part := float64(len(heard)) / float64(len(answer)); spoken["interrupted"] != true || part < 0.3 || part > 0.7 {
				t.Errorf("half of it was played; saved is %v", spoken)
			}
		})
	}
}

// What was written down is no longer kept as sound: next to a television a turn
// can last as long as the call.
func TestVoiceStepsLetGoOfSoundThatIsWritten(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"This is a long story", "and it goes on", "and on."}
	p := g.call(t, g.urlA, g.sess)
	var pipe *chatPipe
	g.a.voice.mu.Lock()
	for c := range g.a.voice.calls {
		pipe = c.pipe
	}
	g.a.voice.mu.Unlock()
	for range 3 { // a pause that sends a clip, and does not end the turn
		p.sound(slices.Concat(voiceSound(1600*time.Millisecond), make([]byte, pcmBytes(520*time.Millisecond))))
	}
	var turn *pipeTurn
	written, kept := 0, 0
	pipeWait(t, "three clips to be written", func() bool {
		looked := make(chan struct{})
		pipe.post(func() { // only the call's own goroutine may look
			defer close(looked)
			if turn == nil {
				turn = pipe.turn
			}
			if turn == nil {
				return
			}
			written, kept = 0, 0
			for _, part := range turn.parts {
				if part.done {
					written++
					kept += len(part.pcm)
				}
			}
		})
		<-looked
		return written == 3
	})
	if kept > 0 {
		t.Errorf("%d bytes of sound are kept behind the words", kept)
	}
	p.hangUp()
}
