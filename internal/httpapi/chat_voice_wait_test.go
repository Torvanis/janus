package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// waitRig is a stepsRig whose voice says that an answer takes a while.
func waitRig(t *testing.T, think, still time.Duration) *stepsRig {
	t.Helper()
	g := newStepsRig(t, false)
	for _, s := range []*Server{g.a, g.b} {
		p := *s.voice.patience
		p.think, p.still = think, still
		s.voice.patience = &p
	}
	return g
}

var allLines = []string{"Let me think about that.", "I'll look that up.", "Still working on it."}

// linesReady waits until the voice has made its lines.
func (g *stepsRig) linesReady(t *testing.T) {
	t.Helper()
	pipeWait(t, "the lines to be made", func() bool {
		g.a.voice.lines.mu.Lock()
		defer g.a.voice.lines.mu.Unlock()
		n := 0
		for _, l := range g.a.voice.lines.all {
			if l.pcm != nil {
				n++
			}
		}
		return n == len(allLines)
	})
}

// withoutLine takes a finished line away until giveBack.
func (g *stepsRig) withoutLine(t *testing.T, text string) (giveBack func()) {
	t.Helper()
	k := &g.a.voice.lines
	k.mu.Lock()
	defer k.mu.Unlock()
	for key, line := range k.all {
		if key.text == text {
			k.all[key] = keptLine{due: line.due}
			return func() { k.keep(key, line.pcm) }
		}
	}
	t.Fatalf("there is no line %q", text)
	return nil
}

// saidAfter is how long after the person's last word each line came.
func saidAfter(t *testing.T, log string) (out []time.Duration) {
	t.Helper()
	for row := range strings.Lines(log) {
		var entry struct {
			Msg    string `json:"msg"`
			Waited int64  `json:"waited_ms"`
		}
		if err := json.Unmarshal([]byte(row), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Msg == "voice: said that the answer takes a while" {
			out = append(out, time.Duration(entry.Waited)*time.Millisecond)
		}
	}
	return out
}

// slowModel answers when it is released.
func (g *stepsRig) slowModel(answer string) (release func()) {
	g.h.streamFrames = answerFrames(answer)
	hold, model := make(chan struct{}), g.h.upstream.Config.Handler
	g.h.upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			select {
			case <-hold:
			case <-time.After(time.Minute):
			}
		}
		model.ServeHTTP(w, r)
	})
	return func() { close(hold) }
}

// lasts answers with speech of that length.
func lasts(w http.ResponseWriter, d time.Duration) bool {
	w.Header().Set("Content-Type", "audio/wav")
	_, _ = w.Write(voice.WAV(bytes.Repeat([]byte{8}, pcmBytes(d))))
	return true
}

// received is how much speech the page got, in ms.
func (p *stepsPage) received() (ms int64) {
	p.speechMu.Lock()
	defer p.speechMu.Unlock()
	for _, piece := range p.speech {
		ms += piece[1]
	}
	return ms
}

// Two lines while the answer takes long, and never a third. They are paid for
// once, and neither the chat nor the model has them.
func TestVoiceStepsSaysThatItTakesAWhile(t *testing.T) {
	const think, still = 100 * time.Millisecond, 1500 * time.Millisecond
	g := waitRig(t, think, still)
	var log syncBuffer
	g.a.Logger = slog.New(slog.NewJSONHandler(&log, nil))
	release := g.slowModel("Rome is nice in May.")
	g.e.texts = []string{"Where can I go?"}
	p := g.call(t, g.urlA, g.sess)
	g.linesReady(t)
	// On a slow machine the second line can be due while the first one is on
	// its way. It is missing until the page has the first, so that what was
	// heard is one line and then two, however long it takes.
	giveBack := g.withoutLine(t, allLines[2])
	p.talk(1500 * time.Millisecond)
	p.replying()
	first := int64(20 * len(allLines[0])) // the fake takes 20 ms a letter
	pipeWait(t, "the first line", func() bool { return p.heard() >= first })
	if got := p.heard(); got > first {
		t.Fatalf("%d ms of speech, want the first line only (%d)", got, first)
	}
	giveBack()
	both := first + int64(20*len(allLines[2]))
	pipeWait(t, "the second line", func() bool { return p.heard() >= both })
	// Each came when it was due, by Janus's own clock.
	if waited := saidAfter(t, log.String()); len(waited) != 2 || waited[0] < think || waited[1] < still {
		t.Errorf("the lines came after %v, want %v and %v at the earliest", waited, think, still)
	}
	time.Sleep(1700 * time.Millisecond)
	if got := p.heard(); got != both {
		t.Fatalf("%d ms of speech, want two lines (%d)", got, both)
	}
	if c := p.caption("voice"); c != "" {
		t.Errorf("a caption shows %q", c)
	}
	release()
	pipeWait(t, "the answer", func() bool { return p.caption("voice") == "Rome is nice in May." })
	p.hangUp()
	var msgs []map[string]any
	pipeWait(t, "the reply to be saved", func() bool {
		_, msgs = g.thread(t, g.sess, p.conv)
		return len(msgs) > 0 && msgs[len(msgs)-1]["status"] == store.ChatStatusComplete
	})
	if len(msgs) != 2 || msgs[1]["content"] != "Rome is nice in May." || msgs[1]["spoken"].(map[string]any)["heard"] != nil {
		t.Errorf("messages = %v", msgs)
	}
	for _, line := range allLines {
		if g.h.upstreamSaw(line) {
			t.Errorf("the chat model was sent %q", line)
		}
	}
	// What the voice cost is with the call: each line once, and the answer.
	rows := g.rows(t, 6)[voiceSpeakClientApp]
	if len(rows) != 4 || costOf(rows) <= 0 {
		t.Errorf("%d rows for speech, cost %d, want 4", len(rows), costOf(rows))
	}
	for _, r := range rows {
		if r.CostNano <= 0 {
			t.Errorf("speech without a cost: %+v", r)
		}
	}

	// The next call finds the lines made.
	g.h.streamFrames = answerFrames("Paris is nice, too.")
	g.e.set(func() { g.e.said, g.e.texts = nil, []string{"And else?"} })
	p = g.call(t, g.urlA, g.sess)
	p.talk(1500 * time.Millisecond)
	pipeWait(t, "the second answer", func() bool { return p.caption("voice") == "Paris is nice, too." })
	p.hangUp()
	if said := g.e.spoken(); !slices.Equal(said, []string{"Paris is nice, too."}) {
		t.Errorf("the second call asked for %q", said)
	}
}

// The line names what happens when something is looked up.
func TestVoiceStepsSaysThatItLooksSomethingUp(t *testing.T) {
	v := &chatVoice{}
	w := &chatVoiceWork{live: &chatLiveRun{}}
	is := func(want bool, a ...chatActivity) {
		t.Helper()
		w.live.extras.Activity = a
		if got := v.looksUp(w); got != want {
			t.Errorf("%v: %v", a, got)
		}
	}
	is(false)
	is(true, chatActivity{Type: store.ChatToolWebSearch, Status: "searching"})
	is(false, chatActivity{Type: store.ChatToolWebSearch, Status: chatActivityDone})
	is(true, chatActivity{Type: store.ChatToolWebSearch, Status: chatActivityDone}, chatActivity{Type: store.ChatToolWebFetch, Status: "searching"})
	is(false, chatActivity{Type: store.ChatToolImage, Status: "searching"})
	if v.looksUp(&chatVoiceWork{}) {
		t.Error("nothing was asked yet")
	}
}

// Nothing is said when the first sentence is there in time, even if its sound
// is not.
func TestVoiceStepsSaysNothingWhenTheAnswerIsThere(t *testing.T) {
	g := waitRig(t, 2*time.Second, 15*time.Second)
	g.h.streamFrames = answerFrames("Rome is nice in May.")
	g.e.texts = []string{"Where can I go?"}
	slow := make(chan struct{})
	g.e.speak = func(_ http.ResponseWriter, r *http.Request, text string) bool {
		if strings.HasPrefix(text, "Rome") {
			select {
			case <-slow:
			case <-r.Context().Done():
			}
		}
		return false
	}
	p := g.call(t, g.urlA, g.sess)
	g.linesReady(t)
	p.talk(1500 * time.Millisecond)
	pipeWait(t, "the sentence to be asked for", func() bool { return slices.Contains(g.e.spoken(), "Rome is nice in May.") })
	time.Sleep(2500 * time.Millisecond)
	if got := p.heard(); got != 0 {
		t.Errorf("%d ms of speech while the answer was being made", got)
	}
	close(slow)
	const answer = 20 * 20 // letters, and ms for each
	pipeWait(t, "the answer", func() bool { return p.heard() >= answer })
	time.Sleep(400 * time.Millisecond)
	if got := p.received(); got != answer {
		t.Errorf("%d ms of speech, want the answer (%d) and nothing after it", got, answer)
	}
	p.hangUp()
}

// The answer does not wait until a line is over.
func TestVoiceStepsAnswerDoesNotWaitForALine(t *testing.T) {
	g := waitRig(t, 100*time.Millisecond, 15*time.Second)
	g.e.speak = func(w http.ResponseWriter, r *http.Request, text string) bool {
		if !slices.Contains(allLines, text) {
			return false
		}
		return lasts(w, 3*time.Second) // a voice that takes its time
	}
	release := g.slowModel("Rome is nice in May.")
	g.e.texts = []string{"Where can I go?"}
	p := g.call(t, g.urlA, g.sess)
	g.linesReady(t)
	p.talk(1500 * time.Millisecond)
	pipeWait(t, "the line to sound", func() bool { return p.heard() > 0 })
	release()
	pipeWait(t, "the answer", func() bool { return p.caption("voice") != "" })
	if len(p.events("discard")) != 1 {
		t.Error("the page was not told to drop the line")
	}
	pipeWait(t, "the answer's sound", func() bool { return p.heard() > 3000 })
	if got := p.received(); got > 2500 {
		t.Errorf("%d ms of speech arrived before the answer: the line was played to its end", got)
	}
	p.hangUp()
}

// Whoever speaks is not talked over, and a question goes on after a line.
func TestVoiceStepsLineStopsForThePerson(t *testing.T) {
	g := waitRig(t, 100*time.Millisecond, 15*time.Second)
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, text string) bool {
		return slices.Contains(allLines, text) && lasts(w, 3*time.Second)
	}
	release := g.slowModel("Rome is nice in May.")
	g.e.texts = []string{"Where can I go?", "In May, I mean."}
	p := g.call(t, g.urlA, g.sess)
	g.linesReady(t)
	p.talk(1500 * time.Millisecond)
	pipeWait(t, "the line to sound", func() bool { return p.heard() > 0 })
	p.talk(1200 * time.Millisecond)
	p.wait("discard")
	p.wait("withdrawn")
	release()
	pipeWait(t, "the answer", func() bool { return p.caption("voice") == "Rome is nice in May." })
	p.hangUp()
	if _, msgs := g.thread(t, g.sess, p.conv); len(msgs) != 2 || msgs[0]["content"] != "Where can I go? In May, I mean." {
		t.Errorf("messages = %q", contents(msgs))
	}
}

// A voice that cannot say the lines is not asked again and again, and the
// person hears the answer all the same.
func TestVoiceStepsWithoutLines(t *testing.T) {
	g := waitRig(t, 100*time.Millisecond, 300*time.Millisecond)
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, text string) bool {
		if slices.Contains(allLines, text) {
			http.Error(w, "no", http.StatusForbidden)
			return true
		}
		return false
	}
	release := g.slowModel("Rome is nice in May.")
	for range 2 {
		g.e.set(func() { g.e.texts = []string{"Where can I go?"} })
		p := g.call(t, g.urlA, g.sess)
		pipeWait(t, "the line to be refused", func() bool { return slices.Contains(g.e.spoken(), allLines[0]) })
		p.talk(1500 * time.Millisecond)
		p.replying()
		if release != nil {
			time.Sleep(600 * time.Millisecond)
			if p.heard() != 0 || len(p.events("notice")) != 0 {
				t.Errorf("%d ms of speech, notices %v", p.heard(), p.events("notice"))
			}
			release()
			release = nil
		}
		pipeWait(t, "the answer", func() bool { return p.caption("voice") == "Rome is nice in May." })
		p.hangUp()
	}
	n := 0
	for _, text := range g.e.spoken() {
		if text == allLines[0] {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the first line was asked for %d times", n)
	}
}

func TestWaitingLinesFor(t *testing.T) {
	spokenWaiting["xx"] = waitingLines{think: "xx"}
	defer delete(spokenWaiting, "xx")
	for _, c := range []struct{ locale, accepted, want string }{
		{"", "", "en"}, {"xx-YY", "en", "xx"}, {"", "fr-FR, xx;q=0.8, en;q=0.5", "xx"}, {"", "fr,de", "en"}, {"en-US", "xx", "en"},
	} {
		if got := waitingLinesFor(c.locale, c.accepted); got != spokenWaiting[c.want] {
			t.Errorf("%q %q: %v", c.locale, c.accepted, got)
		}
	}
}

func TestKeptLinesStayWithinTheirLimit(t *testing.T) {
	var k keptLines
	key := func(i int) lineKey { return lineKey{model: "m", voice: string(rune('a' + i)), text: "t"} }
	for i := range linesKept + 5 {
		if !k.claim(key(i)) {
			t.Fatalf("line %d was there already", i)
		}
		k.keep(key(i), []byte{1, 0})
	}
	if len(k.all) != linesKept || k.sound(key(0)) != nil || k.sound(key(linesKept+4)) == nil {
		t.Errorf("%d lines kept", len(k.all))
	}
	if k.claim(key(linesKept + 4)) {
		t.Error("a line that is there was to be made again")
	}
}
