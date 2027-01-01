package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// TestVoiceStepsCombinations asks a question with every combination of models
// that stream and models that do not.
func TestVoiceStepsCombinations(t *testing.T) {
	for _, c := range []struct {
		name         string
		live, stream bool
	}{{"clip, whole", false, false}, {"clip, streaming", false, true}, {"live, whole", true, false}, {"live, streaming", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			g := newStepsRig(t, c.live)
			g.h.streamFrames = answerFrames("The tower is 330 meters ", "tall. ", "It has three floors.\n\n```\nsecret code\n```\n", "See [here](https://a.example/x).")
			g.e.texts = []string{"How tall is the Eiffel tower?"}
			if c.stream {
				g.e.hold = make(chan struct{})
			}
			p := g.call(t, g.urlA, g.sess)
			p.talk(1500 * time.Millisecond)
			if c.live {
				// The first words are there while the person still talks.
				pipeWait(t, "the first word", func() bool { return p.caption("you") == "How" })
			}
			if c.stream {
				pipeWait(t, "speech before its end was made", func() bool { return p.heard() > 0 })
				if said := g.e.spoken(); len(said) > 2 {
					t.Errorf("asked for %d sentences ahead: %q", len(said), said)
				}
				close(g.e.hold)
			}
			want := []string{"The tower is 330 meters tall.", "It has three floors.", "See here."}
			letters := len(strings.Join(want, ""))
			pipeWait(t, "all of the answer", func() bool { return len(g.e.spoken()) == 3 && p.heard() >= int64(20*letters-80) })
			// Two are asked for at once, so they can come in either order.
			if said := g.e.spoken(); !slices.Equal(slices.Sorted(slices.Values(said)), slices.Sorted(slices.Values(want))) {
				t.Errorf("said %q", said)
			}
			pipeWait(t, "the caption", func() bool { return p.caption("voice") == strings.Join(want, " ") })
			p.heardUntil(p.heard())
			end := p.hangUp()
			if end["reason"] != voiceCompleted || end["cost_usd"].(float64) <= 0 {
				t.Errorf("ended = %v", end)
			}
			_, msgs := g.thread(t, g.sess, p.conv)
			if len(msgs) != 2 || msgs[0]["content"] != "How tall is the Eiffel tower?" || msgs[1]["model"] != "test-model" || !strings.Contains(msgs[1]["content"].(string), "secret code") {
				t.Fatalf("messages = %v", msgs)
			}
			if spoken := msgs[1]["spoken"].(map[string]any); spoken["interrupted"] != nil || spoken["call"] == nil || !strings.HasPrefix(spoken["heard"].(string), "The tower is 330") {
				t.Errorf("spoken = %v", spoken)
			}
			rows := g.rows(t, 6)
			call := rows[chatVoiceClientApp]
			if len(call) != 1 || call[0].CostNano != 0 || call[0].AccountingMode != usage.AccountingNone || call[0].UserID != g.h.user.ID {
				t.Errorf("the call's own row = %+v", *call[0])
			}
			listen, speak, chat := rows[voiceListenClientApp], rows[voiceSpeakClientApp], rows[chatClientApp]
			if len(listen) != 1 || len(speak) != 3 || len(chat) != 1 {
				t.Fatalf("rows: %d listen, %d speak, %d chat", len(listen), len(speak), len(chat))
			}
			if l := listen[0]; l.UserID != g.h.user.ID || l.CostNano <= 0 || l.MediaKind != store.MediaKindTranscription || l.MediaSeconds < 1.5 || l.MediaSeconds > 4 {
				t.Errorf("transcription row = %+v", l)
			}
			if l := listen[0]; c.live && l.LatencyMs != 0 {
				t.Errorf("the %.1f s the person talked are recorded as an answer time of %d ms", l.MediaSeconds, l.LatencyMs)
			}
			if costOf(speak) != int64(15_000*letters) || speak[0].MediaKind != store.MediaKindSound {
				t.Errorf("speech cost %d, kind %q", costOf(speak), speak[0].MediaKind)
			}
			if got := usage.NanoFromUSD(end["cost_usd"].(float64)); got != costOf(listen)+costOf(speak) {
				t.Errorf("the page was told %d, the rows say %d", got, costOf(listen)+costOf(speak))
			}
			g.e.mu.Lock()
			defer g.e.mu.Unlock()
			if (len(g.e.lives) == 1) != c.live || (len(g.e.clips) == 1) == c.live {
				t.Errorf("%d live, %d clips", len(g.e.lives), len(g.e.clips))
			}
		})
	}
}

// Talking over the voice stops it, and what was still being made.
func TestVoiceStepsInterrupted(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("This is a first sentence of some length. And here comes a second one. Then a third one follows. The fourth one ends it.")
	g.e.texts = []string{"Tell me a story.", "What time is it?"}
	g.e.hold = make(chan struct{})
	// Only the interruption may end the requests, not Janus's patience.
	g.a.voice.patience = &pipePatience{listen: time.Minute, dictate: time.Minute, speak: 2 * time.Minute, rejoin: time.Second}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "speech", func() bool { return p.heard() > 200 })
	p.send(map[string]any{"type": "played", "spans": [][2]int64{{0, 300}}})
	pipeWait(t, "the whole reply", func() bool {
		_, msgs := g.thread(t, g.sess, p.conv)
		return len(msgs) == 2 && msgs[1]["status"] == store.ChatStatusComplete
	})
	pipeWait(t, "the second sentence to be asked for", func() bool { return len(g.e.spoken()) == 2 })
	g.h.streamFrames = answerFrames("It is noon now.")
	g.e.set(func() { g.e.hold = nil })
	p.talk(1500 * time.Millisecond)
	p.wait("discard")
	cut := time.Now()
	pipeWait(t, "the unfinished requests to be given up", func() bool {
		g.e.mu.Lock()
		defer g.e.mu.Unlock()
		return g.e.stopped == 2
	})
	if took := time.Since(cut); took > 5*time.Second { // idle ones end after 10 s in any case
		t.Errorf("the requests went on for %v", took)
	}
	pipeWait(t, "the second answer", func() bool { return strings.HasSuffix(p.caption("voice"), "It is noon now.") })
	if said := g.e.spoken(); len(said) != 3 {
		t.Errorf("the speech model was asked for %q", said)
	}
	p.hangUp()
	_, msgs := g.thread(t, g.sess, p.conv)
	if len(msgs) != 4 || msgs[2]["content"] != "What time is it?" {
		t.Fatalf("messages = %v", contents(msgs))
	}
	first := msgs[1]["spoken"].(map[string]any)
	if heard, _ := first["heard"].(string); first["interrupted"] != true || strings.Contains(heard, "second one") || !strings.HasSuffix(msgs[1]["content"].(string), "ends it.") {
		t.Errorf("the first answer: %v", first)
	}
}

// A cough stops the voice for a moment only.
func TestVoiceStepsGoesOnAfterACough(t *testing.T) {
	g := newStepsRig(t, false)
	const answer = "This is the first sentence of a long answer. And here comes the second one of it. The third one ends it."
	g.h.streamFrames = answerFrames(answer)
	g.e.texts = []string{"Tell me a story.", ""}
	ready := g.e.waits("second") // so that something is left to be said
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "speech", func() bool { return p.heard() > 200 })
	p.talk(200 * time.Millisecond)
	p.wait("discard")
	close(ready)
	pipeWait(t, "the end of the answer", func() bool { return p.caption("voice") == answer })
	if n := p.events("notice"); len(n) > 0 {
		t.Errorf("a cough led to %v", n)
	}
	p.hangUp()
	if _, msgs := g.thread(t, g.sess, p.conv); len(msgs) != 2 {
		t.Errorf("messages = %v", contents(msgs))
	}
}

// Somebody who stops to think in the middle of a sentence is not answered yet.
func TestVoiceStepsWaitsForTheRest(t *testing.T) {
	for _, live := range []bool{false, true} {
		g := newStepsRig(t, live)
		g.h.streamFrames = answerFrames("Rome is nice in May.")
		g.e.texts = []string{"I would like to go to,", "Rome in May."}
		p := g.call(t, g.urlA, g.sess)
		p.talk(1500 * time.Millisecond)
		pipeWait(t, "the first half", func() bool { return p.caption("you") == "I would like to go to," })
		if live { // it is written before the pause is over
			time.Sleep(50 * time.Millisecond)
		}
		p.talk(1200 * time.Millisecond)
		pipeWait(t, "the answer", func() bool { return p.caption("voice") != "" })
		p.hangUp()
		_, msgs := g.thread(t, g.sess, p.conv)
		if len(msgs) != 2 || msgs[0]["content"] != "I would like to go to, Rome in May." {
			t.Errorf("live %v: messages = %q", live, contents(msgs))
		}
	}
}

// Speech-to-text models end a sentence wherever the person stops to think. What
// follows still belongs to the question, as long as the answer was not heard.
func TestVoiceStepsGoesOnWithTheQuestion(t *testing.T) {
	for _, live := range []bool{false, true} {
		g := newStepsRig(t, live)
		g.h.streamFrames = answerFrames("Rome is nice in May.")
		g.e.texts = []string{"Where can I go?", "In Rome in May."}
		ready := g.e.waits("")
		p := g.call(t, g.urlA, g.sess)
		p.talk(1500 * time.Millisecond)
		p.replying()
		p.talk(1200 * time.Millisecond)
		gone := p.wait("withdrawn")["message_id"]
		close(ready)
		pipeWait(t, "the answer", func() bool { return p.caption("voice") != "" })
		p.heardUntil(200)
		p.hangUp()
		var msgs []map[string]any
		pipeWait(t, "the reply to be saved", func() bool {
			_, msgs = g.thread(t, g.sess, p.conv)
			return len(msgs) > 0 && msgs[len(msgs)-1]["status"] == store.ChatStatusComplete
		})
		if len(msgs) != 2 || msgs[0]["content"] != "Where can I go? In Rome in May." || msgs[1]["id"] == gone {
			t.Errorf("live %v: messages = %q", live, contents(msgs))
		}
		if n := len(p.events("discard")); n != 0 {
			t.Errorf("live %v: something was heard before the question was complete", live)
		}
		if !g.h.upstreamSaw("Where can I go? In Rome in May.") {
			t.Errorf("live %v: the chat model did not get the whole question", live)
		}
	}
}

// Whoever speaks in several sentences is not asked for an answer at each stop.
func TestVoiceStepsLetsALongQuestionBeSaid(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is nice in May.")
	g.e.texts = []string{"One is here.", "Two is here.", "Three is here.", "Four is here.", "Five is here."}
	p := g.call(t, g.urlA, g.sess)
	var all []byte
	for range 5 {
		all = slices.Concat(all, voiceSound(1300*time.Millisecond), make([]byte, pcmBytes(1200*time.Millisecond)))
	}
	p.sound(all)
	pipeWait(t, "the answer", func() bool { return p.caption("voice") != "" && strings.Count(p.caption("you"), "is here.") == 5 })
	p.hangUp()
	if n := len(p.events("withdrawn")); n > 2 {
		t.Errorf("%d answers were taken back during one question", n)
	}
	if _, msgs := g.thread(t, g.sess, p.conv); len(msgs) != 2 {
		t.Errorf("messages = %q", contents(msgs))
	}
}

// A noise while the answer is prepared changes nothing.
func TestVoiceStepsNoiseBeforeTheAnswer(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is nice in May.")
	g.e.texts = []string{"Where can I go?", ""}
	ready := g.e.waits("")
	p := g.call(t, g.urlA, g.sess)
	p.talk(1500 * time.Millisecond)
	p.replying()
	p.talk(300 * time.Millisecond)
	pipeWait(t, "the noise to be looked at", func() bool { g.e.mu.Lock(); defer g.e.mu.Unlock(); return len(g.e.clips) == 2 })
	close(ready)
	pipeWait(t, "the answer", func() bool { return p.caption("voice") == "Rome is nice in May." })
	p.hangUp()
	if _, msgs := g.thread(t, g.sess, p.conv); len(msgs) != 2 || len(p.events("withdrawn")) != 0 {
		t.Errorf("messages = %q, %d withdrawn", contents(msgs), len(p.events("withdrawn")))
	}
}

// The answer is prepared while the person may still go on, but it is not heard
// before they had the pause they like.
func TestVoiceStepsKeepsThePause(t *testing.T) {
	g := newStepsRig(t, true)
	g.h.streamFrames = answerFrames("Rome is nice in May.")
	g.e.texts = []string{"Where can I go?"}
	if rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"voice_pause": "long"}); rec.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
	}
	p := g.call(t, g.urlA, g.sess)
	var due time.Time
	g.a.voice.mu.Lock()
	for c := range g.a.voice.calls {
		k := c.pipe.speak
		defer func() {
			if now := time.Now(); now.Before(due) {
				t.Errorf("heard %v before the pause was over", due.Sub(now))
			}
		}()
		pipeWait(t, "the call", func() bool { return true })
		g.a.voice.mu.Unlock()
		p.talk(1500 * time.Millisecond)
		pipeWait(t, "the question", func() bool { k.mu.Lock(); defer k.mu.Unlock(); due = k.notBefore; return !due.IsZero() })
		g.a.voice.mu.Lock()
	}
	g.a.voice.mu.Unlock()
	pipeWait(t, "the answer", func() bool { return p.heard() > 0 })
}

// Hanging up makes room for the next call at once, although requests of this
// one are still being stopped.
func TestVoiceStepsEndedCallLeavesRoom(t *testing.T) {
	g := newStepsRig(t, false)
	g.a.voice.timing.finish = 20 * time.Second
	g.set(t, func(v *store.VoiceSetting) { v.PerCaller = 1 })
	p := g.call(t, g.urlA, g.sess)
	held := make(chan struct{})
	g.a.voice.mu.Lock()
	for c := range g.a.voice.calls {
		c.pipe.post(func() { <-held })
	}
	g.a.voice.mu.Unlock()
	p.send(map[string]any{"type": "end"})
	conv := g.chat(t, g.sess, "test-model")
	pipeWait(t, "room for the next call", func() bool {
		code, tk := g.ticket(t, g.sess, conv, testOrigin)
		if code != http.StatusCreated {
			return false
		}
		next, _, err := g.dialPage(t, g.urlB, g.sess, tk["ticket"].(string), testOrigin)
		if err != nil {
			return false
		}
		pipeWait(t, "an answer to the call", func() bool { return len(next.events("ready"))+len(next.events("ending")) > 0 })
		return len(next.events("ready")) > 0
	})
	select {
	case <-p.over:
		t.Error("the first call was closed by now: nothing is proven")
	default:
	}
	close(held)
	p.ends()
}

func refusesLiveVoice(p *store.SecgwPolicy) { p.RefuseVoice = true }

// A question that a check refuses never reaches the chat model, and the call
// goes on.
func TestVoiceStepsChecksTheQuestionFirst(t *testing.T) {
	g := newStepsRig(t, false)
	g.policy(t, refusesLiveVoice)
	g.e.texts = []string{"Tell me about project falcon."}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	if n := p.wait("notice"); n["text"] != pipeRefused {
		t.Errorf("told %v", n)
	}
	pipeWait(t, "the explanation", func() bool { return slices.Contains(g.e.spoken(), pipeRefused) })
	if g.h.upstreamSaw("project falcon") {
		t.Error("the chat model got the question")
	}
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.set(func() { g.e.texts = []string{"Where is Rome?"} })
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the next answer", func() bool { return slices.Contains(g.e.spoken(), "Rome is in Italy.") })
	p.hangUp()
}

// A blocked term in an answer never reaches the speech model.
func TestVoiceStepsChecksTheAnswerFirst(t *testing.T) {
	for name, answer := range map[string][]string{
		"plain":            {"Here is what I know. ", "It is called project ", "falcon by some. ", "That is all."},
		"hidden by a mark": {"Here is what I know. ", "It is called project **falcon** by some. ", "That is all."},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStepsRig(t, false)
			g.policy(t, refusesLiveVoice)
			g.h.streamFrames = answerFrames(answer...)
			g.e.texts = []string{"What is it called?"}
			p := g.call(t, g.urlA, g.sess)
			p.talk(1200 * time.Millisecond)
			p.wait("notice")
			pipeWait(t, "the explanation", func() bool {
				return slices.ContainsFunc(g.e.spoken(), func(s string) bool { return s == pipeUnsaid || s == pipeRefused })
			})
			p.hangUp()
			for _, s := range g.e.spoken() {
				if strings.Contains(strings.ToLower(s), "falcon") || strings.Contains(s, "That is all") {
					t.Errorf("the speech model was sent %q", s)
				}
			}
		})
	}
}

// Where a policy refuses live voices, the refusal names this one.
func TestVoiceStepsIsNamedWhereLiveVoicesAreRefused(t *testing.T) {
	g := newStepsRig(t, false)
	g.policy(t, refusesLiveVoice)
	g.admin(t, func(doc map[string]any) { doc["voice_model"] = "gpt-live-1.2" })
	_, tk := g.ticket(t, g.sess, g.chat(t, g.sess, "test-model"), testOrigin)
	p, _, err := g.dialPage(t, g.urlA, g.sess, tk["ticket"].(string), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if why, _ := p.wait("ending")["message"].(string); !strings.Contains(why, "does not allow live voice calls") || !strings.Contains(why, `"Our own voice" is allowed`) {
		t.Errorf("refused with %q", why)
	}
}

func failsWith(status int) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, `{"error":{"message":"key sk-123 is bad"}}`, status)
		return true
	}
}

func hangs(_ http.ResponseWriter, r *http.Request) bool {
	<-r.Context().Done()
	return true
}

func speaks(f func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request, string) bool {
	return func(w http.ResponseWriter, r *http.Request, _ string) bool { return f(w, r) }
}

// waits holds back the speech of texts with word in them until the channel is
// closed, or nobody wants it any more.
func (f *fakeSpeech) waits(word string) chan struct{} {
	ready := make(chan struct{})
	f.speak = func(_ http.ResponseWriter, r *http.Request, text string) bool {
		if strings.Contains(text, word) {
			select {
			case <-ready:
			case <-r.Context().Done():
			}
		}
		return false
	}
	return ready
}

func emptySound(w http.ResponseWriter, _ *http.Request) bool {
	w.Header().Set("Content-Type", "audio/wav")
	_, _ = w.Write(voice.WAV(nil))
	return true
}

// Whatever fails, the call goes on and says so.
func TestVoiceStepsFailures(t *testing.T) {
	for _, c := range []struct {
		name   string
		live   bool
		breaks func(*fakeSpeech)
		notice string // "" for none
		reply  bool   // the question is answered all the same
	}{
		{"speech to text is down", false, func(f *fakeSpeech) { f.hear = failsWith(500) }, "could not write down what you said", false},
		{"speech to text is slow", false, func(f *fakeSpeech) { f.hear = hangs }, "took too long", false},
		{"no words", false, func(f *fakeSpeech) { f.texts = []string{""} }, "did not catch that", false},
		{"only a mark", false, func(f *fakeSpeech) { f.texts = []string{" . "} }, "did not catch that", false},
		{"no live transcription", true, func(f *fakeSpeech) { f.live = "refuse" }, "", true},
		{"live transcription breaks off", true, func(f *fakeSpeech) { f.live = "drop" }, "", true},
		{"text to speech is down", false, func(f *fakeSpeech) { f.speak = speaks(failsWith(503)) }, "cannot be read aloud", true},
		{"text to speech is slow", false, func(f *fakeSpeech) { f.speak = speaks(hangs) }, "took too long", true},
		{"no sound", false, func(f *fakeSpeech) { f.speak = speaks(emptySound) }, "no sound that can be played", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newStepsRig(t, c.live)
			g.h.streamFrames = answerFrames("Rome is in Italy.")
			g.e.texts = []string{"Where is Rome?"}
			c.breaks(g.e)
			// Only the slow one is given up soon. The answer after it has the same
			// time, and the machine may be busy.
			switch c.name {
			case "speech to text is slow":
				g.a.voice.patience = &pipePatience{listen: 4 * time.Second, dictate: 20 * time.Second, speak: 20 * time.Second, rejoin: time.Second}
			case "text to speech is slow":
				g.a.voice.patience = &pipePatience{listen: 20 * time.Second, dictate: 20 * time.Second, speak: 4 * time.Second, rejoin: time.Second}
			}
			p := g.call(t, g.urlA, g.sess)
			p.talk(1500 * time.Millisecond)
			if c.notice != "" {
				if text, _ := p.wait("notice")["text"].(string); !strings.Contains(text, c.notice) || strings.Contains(text, "sk-123") {
					t.Errorf("told %q", text)
				}
			}
			if c.reply {
				pipeWait(t, "the answer in the chat", func() bool {
					_, msgs := g.thread(t, g.sess, p.conv)
					return len(msgs) == 2 && msgs[1]["content"] == "Rome is in Italy."
				})
			}
			// It works again as soon as the models do.
			g.e.set(func() { g.e.hear, g.e.speak, g.e.live, g.e.texts = nil, nil, "", []string{"And where is Paris?"} })
			g.h.streamFrames = answerFrames("Paris is in France.")
			p.talk(1500 * time.Millisecond)
			pipeWait(t, "the next answer", func() bool { return slices.Contains(g.e.spoken(), "Paris is in France.") && p.heard() > 0 })
			if end := p.hangUp(); end["reason"] != voiceCompleted {
				t.Errorf("ended %v", end)
			}
		})
	}
}

// Models that take other formats than the first one asked for are found out
// once.
func TestVoiceStepsSpeechFormats(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("This is the first sentence. This is the second sentence.")
	g.e.texts = []string{"Say two things."}
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
		g.e.mu.Lock()
		format := g.e.formats[len(g.e.formats)-1]
		g.e.mu.Unlock()
		if format != "pcm" {
			http.Error(w, `{"error":"only pcm"}`, http.StatusBadRequest)
			return true
		}
		w.Header().Set("Content-Type", "audio/pcm")
		w.Header().Set("X-Sample-Rate", "16000")
		_, _ = w.Write(bytes.Repeat([]byte{8}, 32*400))
		return true
	}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "both sentences", func() bool { return p.heard() >= 790 })
	p.hangUp()
	if known, _ := g.a.voice.formats.Load("speaker"); known != 2 {
		t.Errorf("remembered format %v, want pcm (2)", known)
	}
}

// Both replicas carry such calls, and one ends when the voice is removed on
// the other.
func TestVoiceStepsOnTwoReplicas(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"Where is Rome?"}
	p := g.call(t, g.urlB, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the answer", func() bool { return p.heard() > 0 })
	g.admin(t, func(doc map[string]any) { doc["voice_steps"] = []any{} })
	p.ends()
	if why, _ := p.wait("ending")["message"].(string); !strings.Contains(why, "changed or removed this voice") {
		t.Errorf("ended with %q", why)
	}
	if rows := g.rows(t, 4); len(rows[voiceSpeakClientApp]) != 1 || len(rows[voiceListenClientApp]) != 1 {
		t.Errorf("rows = %v", rows)
	}
}

// Whoever hangs up can call again at once, on any replica, while the call before
// is still being saved: no provider has to close it, so nothing else says so.
func TestVoiceStepsCallBeingSavedLeavesRoom(t *testing.T) {
	g := newStepsRig(t, false)
	g.set(t, func(v *store.VoiceSetting) { v.PerCaller = 1 })
	p := g.call(t, g.urlA, g.sess)
	g.a.voice.mu.Lock()
	var first *voiceCall
	for c := range g.a.voice.calls {
		first = c
	}
	g.a.voice.mu.Unlock()
	free := make(chan struct{})
	defer close(free)
	first.chat.queue(func(context.Context) { <-free }) // as a database that hangs
	p.send(map[string]any{"type": "end"})
	voiceWait(t, "the call to be over", first.ended)
	next := g.call(t, g.urlB, g.sess)
	select {
	case <-p.over:
		t.Error("the first call was saved by now: nothing is proven")
	default:
	}
	next.hangUp()
}

// The administrator's choice is for calls only: it grants nobody the models.
func TestVoiceStepsGrantNothingElse(t *testing.T) {
	g := newStepsRig(t, false)
	if rec := g.h.do(http.MethodPost, "/v1/audio/speech", map[string]any{"model": "speaker", "input": "Hi"}); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Errorf("speech by the API: %d %s", rec.Code, rec.Body.String())
	}
	if len(g.e.spoken()) != 0 {
		t.Error("the model was reached")
	}
}

func TestVoiceStepsFollowTheChildVoiceSwitch(t *testing.T) {
	g := newStepsRig(t, false)
	kid, _ := g.h.otherUser(t, "kid", "kid@example.com")
	theirs, err := g.h.server.Sessions.Create(context.Background(), kid.ID)
	if err != nil {
		t.Fatal(err)
	}
	judge := g.h.familyModel(t, newFamilyDecider(t))
	g.h.putFamily(t, g.sess, map[string]any{"enabled": true, "classifier_model_id": judge.ID,
		"assignments": []map[string]string{{"scope_type": "user", "scope_id": kid.ID, "profile_id": store.ChildProfileTeens}}})
	time.Sleep(30 * time.Millisecond)
	if code, _ := g.ticket(t, theirs, g.chat(t, theirs, "test-model"), testOrigin); code != http.StatusForbidden {
		t.Errorf("voice is off for the child, but a call started: %d", code)
	}
}

func TestVoiceStepsAdmin(t *testing.T) {
	g := newStepsRig(t, false)
	var doc map[string]any
	decodeInto(t, g.h.doAsSession(g.sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
	v := doc["voice_steps"].([]any)[0].(map[string]any)
	if voices, _ := json.Marshal(v["voices"]); string(voices) != `["anna","ben"]` {
		t.Errorf("voices = %s", voices)
	}
	choices, _ := json.Marshal(doc["voice_choices"])
	for _, want := range []string{`"listen":[{"live":false,"name":"listener"}]`, `"speak":[{"live":false,"name":"speaker"}]`} {
		if !strings.Contains(string(choices), want) {
			t.Errorf("choices = %s, want %s", choices, want)
		}
	}
	for what, change := range map[string]map[string]any{
		"a chat model to listen": {"name": "X", "listen": "test-model", "speak": "speaker"},
		"a listener to speak":    {"name": "X", "listen": "listener", "speak": "listener"},
		"no name":                {"name": " ", "listen": "listener", "speak": "speaker"},
		"a name twice":           {"name": "our own VOICE", "listen": "listener", "speak": "speaker"},
	} {
		next := map[string]any{}
		for k, val := range doc {
			next[k] = val
		}
		next["voice_steps"] = []any{v, change}
		if rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/admin/chat", next); rec.Code != http.StatusBadRequest {
			t.Errorf("%s was saved: %d", what, rec.Code)
		}
	}
	// A document of an older client keeps them.
	delete(doc, "voice_steps")
	rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/admin/chat", doc)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Our own voice") {
		t.Errorf("saved without the list: %d %s", rec.Code, rec.Body.String())
	}
}

// People see it as one more voice, and can pick another way it sounds.
func TestVoiceStepsPersonalChoice(t *testing.T) {
	g := newStepsRig(t, false)
	var cat struct {
		Voice chatVoiceView `json:"voice"`
	}
	decodeInto(t, g.h.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/catalog", nil), &cat)
	if m := cat.Voice.has(g.ref); m == nil || m.Label != "Our own voice" || len(m.Voices) != 2 || cat.Voice.DefaultModel != g.ref {
		t.Errorf("catalog = %+v", cat.Voice)
	}
	if rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"voice_name": "ben", "voice_pause": "long"}); rec.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.WithValue(context.Background(), ctxUser, g.h.user)
	start, err := g.a.chatVoiceStart(ctx, g.h.user, g.chat(t, g.sess, "test-model"), "test-model")
	if err != nil || start.Voice != "ben" || start.Pause != "long" || pipePauses[start.Pause] != 1500*time.Millisecond {
		t.Errorf("start = %+v (%v)", start, err)
	}
	if rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"voice_pause": "forever"}); rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown pause: %d", rec.Code)
	}
}

func TestReadVoices(t *testing.T) {
	for raw, want := range map[string]string{
		`{"voices":["a","b","a"]}`:                         "a b",
		`{"voices":[{"id":"x","name":"Xaver"}]}`:           "x",
		`{"data":[{"name":"n"}]}`:                          "n",
		`["p","q"]`:                                        "p q",
		`{"voices":[{"voice_id":"v1"}],"uploaded":["no"]}`: "v1",
		`<html>`: "",
	} {
		if got := strings.Join(readVoices([]byte(raw)), " "); got != want {
			t.Errorf("%s: %q", raw, got)
		}
	}
}

// The sample button works for these voices, and for an administrator before one
// is saved.
func TestVoiceStepsSample(t *testing.T) {
	g := newStepsRig(t, false)
	ask := func(body map[string]any) (int, string) {
		rec := g.h.doAsSession(g.sess, http.MethodPost, "/api/v1/chat/voice/sample", body)
		return rec.Code, rec.Body.String()
	}
	for _, body := range []map[string]any{{"voice_model": g.ref, "voice": "ben"}, {"speak": "speaker", "voice": "anna"}} {
		if code, out := ask(body); code != http.StatusOK || !strings.Contains(out, `"pcm":`) || !strings.HasSuffix(strings.TrimSpace(out), `{"done":true}`) {
			t.Errorf("%v: %d %.200s", body, code, out)
		}
	}
	if said := g.e.spoken(); len(said) != 2 || said[0] != voiceSampleText {
		t.Errorf("said %q", said)
	}
	for _, e := range g.h.waitForUsageEvents(2) {
		if e.ClientApp != voiceSampleClientApp || e.UserID != g.h.user.ID || e.CostNano <= 0 {
			t.Errorf("row = %+v", e)
		}
	}
	if code, _ := ask(map[string]any{"voice_model": "steps:gone"}); code != http.StatusBadRequest {
		t.Errorf("a voice that is gone: %d", code)
	}
	g.e.set(func() { g.e.speak = speaks(failsWith(400)) })
	if code, out := ask(map[string]any{"voice_model": g.ref}); code < 400 || strings.Contains(out, "sk-123") {
		t.Errorf("a broken engine: %d %s", code, out)
	}
}

// Whatever holds the call up for a while, nothing the person says is lost.
func TestVoiceStepsKeepsSpeechWhileHeldUp(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"Where is Rome?"}
	p := g.call(t, g.urlA, g.sess)
	g.a.voice.mu.Lock()
	for c := range g.a.voice.calls {
		c.pipe.post(func() { time.Sleep(3500 * time.Millisecond) })
	}
	g.a.voice.mu.Unlock()
	p.talk(13 * time.Second)
	pipeWait(t, "the answer", func() bool { return slices.Contains(g.e.spoken(), "Rome is in Italy.") })
	p.hangUp()
	g.e.mu.Lock()
	defer g.e.mu.Unlock()
	if len(g.e.clips) != 1 || g.e.clips[0] < 13*time.Second || g.e.clips[0] > 15*time.Second {
		t.Errorf("13 s of speech became clips of %v", g.e.clips)
	}
}
