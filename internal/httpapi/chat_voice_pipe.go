package httpapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// A voice made of steps: one model writes down what the person says, their
// chat model answers as it does everywhere in Chat, and another model reads the
// answer aloud, a sentence at a time (store.ChatVoiceSteps).
//
// chatPipe stands where the provider of a live voice stands. The rest of the
// call is the same: limits, checks of access, the chat's messages, what was
// heard, the record (voice_call.go, chat_voice_call.go). Janus has the text of
// everything, so everything is checked before it is spoken: the question where
// any question to a chat model is, and each sentence before it goes to the
// speech model.
//
// One goroutine (run) owns the microphone and the person's turns; what other
// goroutines find out is handed to it with post. Speech has its own
// (chat_voice_speak.go).
type chatPipe struct {
	v     *chatVoice
	c     *voiceCall
	s     *Server
	steps store.ChatVoiceSteps
	pause time.Duration

	mic   chan []byte
	news  chan func()
	speak *pipeSpeaker

	// Only run touches these.
	turns voice.Turns
	turn  *pipeTurn
	last  *pipeTurn // the one being answered, while more can still be added to it
	said  int       // turns so far
	pre   []byte    // the last moment of the microphone, before a turn
	marks bool      // the speech-to-text model writes full stops

	// noLive is set once the model turned out not to take live speech.
	noLive atomic.Bool
	cost   atomic.Int64 // of the call's own requests, in nano-dollars
	busy   atomic.Int64 // requests under way
	origin *chatOrigin  // whose they are
	app    string       // what its speech is called in the request log
	// granted: its speech model needs the person's own grant.
	granted bool
	slow    pipePatience
	lines   waitingLines
}

// pipePatience is how long the models may take, and how long after a question
// the person may go on with it.
type pipePatience struct {
	listen, dictate, speak, rejoin time.Duration
	// think and still are when Janus says that the answer takes a while
	// (chat_voice_wait.go), 0 for never.
	think, still time.Duration
	// stall is how long speech that has begun may stop coming, 0 for as
	// long as speak.
	stall time.Duration
}

const (
	// pipeSplit is the pause after which a clip is sent although the turn
	// may go on: most often it does not, and the words are there sooner.
	pipeSplit = 400 * time.Millisecond
	// pipeFlush is the pause after which a model that listens live is asked
	// for its last words. The utterance goes on if the person does.
	pipeFlush = 200 * time.Millisecond
	// pipeRejoin is how long after a question the person may go on with it,
	// as long as nothing of the answer was heard: a pause to think.
	pipeRejoin = 3 * time.Second
	// pipeClip is the shortest clip worth that. Models hear little in a
	// shorter one.
	pipeClip = time.Second
	// pipeLongest is when an utterance is ended although nobody paused, and
	// pipeLong when the next pause ends it. Models take a limited length:
	// Voxtral stops listening after 117 s.
	pipeLongest = 60 * time.Second
	pipeLong    = 40 * time.Second
	// pipeMore is how much longer Janus waits when the words sound as if the
	// sentence goes on.
	pipeMore = time.Second
	// pipeMicWaits is how many pieces of the microphone (20 to 40 ms each)
	// may wait while the call is held up by a slow database.
	pipeMicWaits = 1500
	// pipeSilent is how long the page may send no sound (a slow network)
	// before that counts as silence.
	pipeSilent = time.Second
	// pipeMeant is how much voice a turn has that deserves an answer even if
	// no words were found in it.
	pipeMeant = 600 * time.Millisecond
)

// pipePauses are how long a person may be quiet before Janus answers, by their
// setting (store.ChatVoicePauses).
var pipePauses = map[string]time.Duration{"": 750 * time.Millisecond, "short": 500 * time.Millisecond, "long": 1500 * time.Millisecond}

// pipeTurn is what the person says until they are answered.
type pipeTurn struct {
	item   string
	parts  []*pipePart
	open   *pipePart // still being said
	voiced time.Duration
	shown  string
	quiet  time.Time // when they were last heard
	// work is the answer to it, and asked the text it was asked with.
	work  *chatVoiceWork
	asked string
	// again is how often the person went on after the question seemed over.
	again int
}

// pipePart is a stretch of speech that is written down as one.
type pipePart struct {
	pcm  []byte
	feed chan []byte // to a model that listens live, nil for a clip; nil in it asks for the text so far
	text string
	// rests is set while the person pauses: the model has been asked for its
	// last words, and gets no silence. settled is set once they are there.
	rests, settled bool
	// behind is set when it seemed settled, or was closed, without a word of
	// what was said. Words that come after that are the first of them, not the
	// last: only the final text counts.
	behind bool
	// lost is set when live transcription broke off: a clip follows.
	lost bool
	sent bool
	done bool
	err  *APIError
}

func newChatPipe(v *chatVoice) *chatPipe {
	p := &chatPipe{v: v, c: v.c, s: v.s, steps: *v.start.Steps, pause: pipePauses[v.start.Pause],
		mic: make(chan []byte, pipeMicWaits), news: make(chan func(), 256), slow: pipePatience{listenSlow, dictateSlow, speechSlow, pipeRejoin, waitThink, waitStill, speechStall},
		origin: v.s.chatOriginFor(v.page, v.start.ConversationID, "", ""), app: voiceSpeakClientApp}
	if t := v.s.voice.patience; t != nil {
		p.slow = *t
	}
	if user := UserFrom(v.page.Context()); user != nil {
		p.lines = waitingLinesFor(user.Locale, v.page.Header.Get("Accept-Language"))
	}
	p.speak = newPipeSpeaker(p)
	return p
}

// hear takes microphone sound. It never waits: the page's other messages come
// behind it.
func (p *chatPipe) hear(pcm []byte) {
	select {
	case p.mic <- pcm:
	default: // far behind; a hole in the sound is all there is to lose
	}
}

// post hands f to run.
func (p *chatPipe) post(f func()) {
	select {
	case p.news <- f:
	case <-p.c.done:
	}
}

// notice shows the person what happened. The call goes on.
func (p *chatPipe) notice(ctx context.Context, text string) {
	p.v.push(ctx, map[string]any{"type": "notice", "text": text}, false)
}

func (p *chatPipe) run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-p.c.done:
			cancel() // nobody listens any more: what is under way stops
		case <-ctx.Done():
		}
	}()
	p.v.event(ctx, voice.Event{Started: true})
	p.c.spawn(ctx, "speech", func() { p.speak.play(ctx) })
	if p.slow.think > 0 {
		p.c.spawn(ctx, "waiting lines", func() { p.makeLines(ctx) })
	}
	const step = 50 * time.Millisecond
	tick := time.NewTicker(step)
	defer tick.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			p.settle()
			return
		case pcm := <-p.mic:
			last = time.Now()
			p.listen(ctx, pcm)
		case f := <-p.news:
			f()
		case <-tick.C:
			if time.Since(last) > pipeSilent && len(p.mic) == 0 {
				// The page sends nothing: a phone took the microphone.
				// Whoever was talking has stopped.
				p.listen(ctx, make([]byte, voice.Rate*2*int(step/time.Millisecond)/1000))
			}
		}
		p.consider(ctx)
	}
}

// settle waits a moment for the requests that were stopped, so that what they
// cost is known when the call is summed up.
func (p *chatPipe) settle() {
	for _, t := range []*pipeTurn{p.turn, p.last} {
		if t != nil && t.open != nil && t.open.feed != nil {
			close(t.open.feed)
			t.open = nil
		}
	}
	for wait := time.Now().Add(2 * time.Second); p.busy.Load() > 0 && time.Now().Before(wait); {
		time.Sleep(10 * time.Millisecond)
	}
}

// listen takes a piece of the microphone.
func (p *chatPipe) listen(ctx context.Context, pcm []byte) {
	began := false
	p.turns.Hear(pcm, func(m voice.Moment) { began = began || m == voice.Began })
	if began {
		p.c.touch()
		if p.turn == nil {
			if p.canRejoin() {
				p.turn, p.last = p.last, nil
			} else {
				p.letGo(ctx)
				p.said++
				p.turn = &pipeTurn{item: fmt.Sprintf("said-%d", p.said)}
			}
		}
		p.speak.hold(ctx)
	}
	t := p.turn
	switch {
	case t != nil && (began || p.turns.Talking()) && (t.open == nil || t.open.rests):
		// A short first word may have gone unnoticed until now.
		before := slices.Concat(p.pre, pcm)
		before = before[max(0, len(before)-pcmBytes(p.turns.Lead())):]
		p.pre = nil
		if t.open == nil {
			t.open = p.begin(ctx, before)
			break
		}
		t.open.rests, t.open.settled = false, false
		t.open.add(before)
	case t != nil && t.open != nil && !t.open.rests:
		t.open.add(pcm)
	default:
		p.pre = append(p.pre, pcm...)
		if over := len(p.pre) - pcmBytes(voice.LongestLead); over > 0 {
			p.pre = slices.Clone(p.pre[over:])
		}
		return
	}
	if p.turns.Talking() {
		p.c.touch()
		t.voiced = max(t.voiced, p.turns.Voiced())
	}
	t.quiet = time.Now().Add(-p.turns.Quiet())
	length, quiet := pcmLength(t.open.pcm), p.turns.Quiet()
	switch live := t.open.feed != nil; {
	case length >= pipeLongest,
		!live && quiet >= pipeSplit && length >= pipeClip+voice.PreRoll+pipeSplit,
		live && quiet >= pipeFlush && length >= pipeLong:
		p.close(ctx, t)
	case live && quiet >= pipeFlush && !p.turns.Talking():
		t.open.rest()
	}
}

// canRejoin reports whether what the person says now goes on with the question
// that is being answered. Once they heard some of the answer, or it did
// something, what they say is a new one.
func (p *chatPipe) canRejoin() bool {
	t := p.last
	return t != nil && time.Since(t.quiet) < p.slow.rejoin && !p.speak.begun(t.work) && p.v.canTakeBack(t.work)
}

// letGo ends the utterance of a question nothing can be added to any more.
func (p *chatPipe) letGo(ctx context.Context) {
	if t := p.last; t != nil {
		p.last = nil
		if t.open != nil {
			p.close(ctx, t)
		}
	}
}

func pcmBytes(d time.Duration) int       { return int(d*voice.Rate/time.Second) * 2 }
func pcmLength(pcm []byte) time.Duration { return time.Duration(len(pcm)/2) * time.Second / voice.Rate }
func (a *pipePart) finish(text string)   { a.text, a.done = strings.TrimSpace(text), true; a.letGo() }
func (a *pipePart) fail(err *APIError)   { a.err, a.done = err, true; a.letGo() }

// letGo drops the sound of a part nothing is asked about any more. A turn next
// to a television can go on for as long as the call does.
func (a *pipePart) letGo() {
	if a.done && a.sent {
		a.pcm = nil
	}
}

func (a *pipePart) add(pcm []byte) {
	a.pcm = append(a.pcm, pcm...)
	if a.feed != nil {
		select {
		case a.feed <- pcm:
		default: // the model is a minute behind; what it has is all it gets
		}
	}
}

// rest asks a model that listens live for its last words.
func (a *pipePart) rest() {
	select {
	case a.feed <- nil:
		a.rests = true
	default:
	}
}

// begin starts writing down what is being said.
func (p *chatPipe) begin(ctx context.Context, pcm []byte) *pipePart {
	part := &pipePart{}
	p.turn.parts = append(p.turn.parts, part)
	if p.listensLive() {
		part.feed = make(chan []byte, 2000)
		p.dictate(ctx, p.turn, part)
	}
	part.add(pcm)
	return part
}

// close ends the part being said; its text follows.
func (p *chatPipe) close(ctx context.Context, t *pipeTurn) {
	part := t.open
	t.open = nil
	part.sent = true
	part.letGo()
	if part.feed != nil {
		close(part.feed)
		return
	}
	p.transcribe(ctx, t, part)
}

func (t *pipeTurn) text() string {
	var out []string
	for _, a := range t.parts {
		if a.text != "" {
			out = append(out, a.text)
		}
	}
	return strings.Join(out, " ")
}

// written is called when the text of a part changed, or is complete.
func (p *chatPipe) written(ctx context.Context, t *pipeTurn) {
	text := t.text()
	if t == p.last && !sameWords(text, t.shown) && p.canRejoin() {
		p.turn, p.last = t, nil // the model was late with some words
	}
	if p.turn != t || text == t.shown || !hasWords(text) {
		return
	}
	switch {
	case t.work != nil:
		if sameWords(text, t.asked) {
			return
		}
		// They were not done: the answer to half a question is not wanted.
		p.speak.forget()
		p.v.takeBack(t.work)
		t.work = nil
		t.again++
	case t.shown == "":
		// They said something, so what was being said to them, or prepared,
		// is over.
		p.speak.forget()
		p.v.speaksAgain()
	}
	t.shown = text
	p.v.dictated(ctx, t.item, text)
}

// sameWords compares two transcripts of the same speech: models correct their
// marks and capitals.
func sameWords(a, b string) bool {
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) })
	}
	return slices.Equal(words(a), words(b))
}

// enough is how long a person who said text must be quiet to be done. again is
// how often they went on after they seemed to be.
func (p *chatPipe) enough(text string, again int) time.Duration {
	switch {
	case !hasWords(text):
		return p.pause
	case voice.Unfinished(text, p.marks), again > 1:
		return p.pause + pipeMore
	case again > 0:
		return p.pause
	}
	return p.pause * 3 / 5
}

// consider answers the person once they are done. They are when they have been
// quiet for the pause they like, and a moment longer when their words sound
// unfinished: people stop to think in the middle of a sentence.
//
// The answer is prepared a little before that, once the words are there and
// sound finished. It is not heard before the pause is over, and it is taken
// back if the person goes on (canRejoin). Whoever does that speaks in several
// sentences: Janus then waits longer, instead of asking again at each of them.
func (p *chatPipe) consider(ctx context.Context) {
	if p.last != nil && !p.canRejoin() {
		p.letGo(ctx)
	}
	t := p.turn
	if t == nil || p.turns.Talking() {
		return
	}
	quiet := p.turns.Quiet()
	// Somebody spoke and there is no word of it yet: a model that listens live
	// can be behind. Only its final text, or the clip sent instead, says that
	// nothing was said.
	missing := t.voiced >= pipeMeant && !hasWords(t.text())
	if t.open != nil && (!t.open.settled || missing || t.open.behind) {
		// A model that was asked for its last words is given time for them.
		if quiet < p.pause || t.open.rests && !t.open.settled && !t.open.lost && quiet < p.pause+pipeMore {
			return
		}
		t.open.behind = t.open.behind || missing
		p.close(ctx, t)
	}
	if slices.ContainsFunc(t.parts, func(a *pipePart) bool { return !a.done && (!a.settled || missing || a.behind) }) {
		return
	}
	text := t.text()
	enough := p.enough(text, t.again)
	if quiet < enough {
		return
	}
	p.turn = nil
	if t.work != nil {
		// Nothing was added to the question after all.
		p.last = t
		p.speak.goOn(ctx)
		return
	}
	if hasWords(text) {
		p.marks = p.marks || voice.EndsMarked(text)
		p.speak.forget()
		t.asked = text
		if t.work = p.v.asked(ctx, voice.Delegation{ID: t.item}); t.work != nil {
			p.speak.expect(t.work, t.quiet, t.quiet.Add(max(p.pause, enough)))
			p.last = t
		} else if t.open != nil {
			p.close(ctx, t)
		}
		return
	}
	if t.open != nil {
		p.close(ctx, t)
	}
	// Nothing was said after all. The voice goes on where it was stopped.
	if i := slices.IndexFunc(t.parts, func(a *pipePart) bool { return a.err != nil }); i >= 0 {
		p.notice(ctx, "Janus could not write down what you said. "+t.parts[i].err.Message)
	} else if t.voiced >= pipeMeant {
		p.notice(ctx, "Janus did not catch that. Please say it again.")
	}
	p.speak.goOn(ctx)
}

// --- the chat's side ---------------------------------------------------------------

// dictated is all that the person said in a turn so far.
func (v *chatVoice) dictated(ctx context.Context, item, text string) {
	now := time.Now()
	v.mu.Lock()
	i := slices.IndexFunc(v.log.turns, func(t *spokenTurn) bool { return t.caller && t.item == item })
	if i < 0 {
		v.log.open(true, now).item = item
		i = len(v.log.turns) - 1
	}
	t := v.log.turns[i]
	t.words, t.last = []spokenWords{{text: text}}, now
	n := t.n
	v.mu.Unlock()
	v.spoke(text)
	v.push(ctx, map[string]any{"type": "caption", "turn": n, "who": "you", "text": text, "whole": true}, false)
}

// speaksAgain stops the answer being prepared, because the person said more.
func (v *chatVoice) speaksAgain() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if w := v.work; w != nil && !w.dropped {
		w.dropped = true
		v.queue(func(ctx context.Context) { v.drop(ctx, w) })
	}
}

// canTakeBack reports whether an answer can be made as if it was never asked
// for. One that used a tool has done something, and one that a check refused
// stays to be seen.
func (v *chatVoice) canTakeBack(w *chatVoiceWork) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if w == nil || w.dropped {
		return false
	}
	if w.live == nil {
		return v.work == w // it has not begun
	}
	_, _, status := w.live.snapshot()
	tools, _, _ := w.live.toolsUsed()
	return (status == store.ChatStatusStreaming || status == store.ChatStatusComplete) && tools == 0
}

// takeBack stops an answer nobody heard, because the person goes on with the
// question. The question gets a new answer when they are done.
func (v *chatVoice) takeBack(w *chatVoiceWork) {
	v.mu.Lock()
	defer v.mu.Unlock()
	w.dropped, w.turn.asked = true, 0
	v.queue(func(ctx context.Context) { v.withdraw(ctx, w) })
}

// withdraw removes a reply that was taken back from the chat.
func (v *chatVoice) withdraw(ctx context.Context, w *chatVoiceWork) {
	v.mu.Lock()
	live, reply, question := w.live, w.messageID, w.turn.id
	v.mu.Unlock()
	if live != nil {
		live.withdraw()
		v.mu.Lock()
		w.turn.reply = ""
		if v.leaf == reply {
			v.leaf = question
		}
		if v.last == reply {
			v.last, v.lastSpoken = question, chatSpoken{}
		}
		v.mu.Unlock()
		if err := v.s.Store.DeleteChatReply(ctx, v.start.ConversationID, reply); err != nil {
			v.s.Logger.WarnContext(ctx, "voice: remove an answer that was taken back", "error", err.Error(), "message_id", reply)
		}
		v.push(ctx, map[string]any{"type": "withdrawn", "message_id": reply, "leaf": question}, false)
		v.showTyped(ctx, question, "")
	}
	v.done(ctx, w)
}

// chatAloudNote is chatSpokenNote for a voice that reads the answer as it is.
const chatAloudNote = `This question was asked in a voice call. Your answer is read aloud while you write it, all of it except code blocks, tables, formulas, pictures and web addresses, which are only shown in the chat.
- The question is a transcript. It can contain mistakes, unfinished phrases and later corrections: go by the latest meaning.
- Answer in the person's language, the way one speaks: short, complete sentences, no headings, no lists, no symbols.
- Begin with a short sentence that answers the question: the person waits until it is written. Never begin with a sentence that only says what you will do.
- Be brief, usually one to three sentences. Say more only when the person asks for it or the answer needs it.
- When code or a table helps, add it, and say in a sentence that it is in the chat.`

// Said when an answer has nothing to read aloud, or went wrong.
const (
	pipeOnlyShown = "The answer is in the chat."
	pipeWentWrong = "Something went wrong with this answer. The chat shows the details."
	pipeRefused   = "Your organization's security policy does not allow this question or its answer."
	pipeUnsaid    = "The rest is not read aloud because of your organization's security policy."
)

// excuse says and shows why there is no answer.
func (p *chatPipe) excuse(ctx context.Context, w *chatVoiceWork, text string) {
	p.notice(ctx, text)
	p.speak.add(w, text)
}

// follow reads an answer aloud while it is written.
func (p *chatPipe) follow(ctx context.Context, w *chatVoiceWork) {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var prose voice.Sentences
	check := p.newSpokenCheck(ctx)
	p.speak.mark(w, "asked")
	at, said, silenced := 0, 0, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.v.leave:
			return // the reply goes on by itself and is read in the chat
		case <-tick.C:
		}
		if p.v.isDropped(w) {
			return
		}
		p.c.touch() // a long answer is not an idle call
		text, _, status := w.live.snapshot()
		if text != "" {
			p.speak.mark(w, "words")
		}
		at = min(at, len(text))
		pieces := prose.Add(text[at:])
		at = len(text)
		if status == store.ChatStatusComplete {
			pieces = append(pieces, prose.End()...)
		}
		for _, piece := range pieces {
			if silenced = silenced || !check.passes(ctx, piece); silenced {
				break
			}
			p.speak.mark(w, "sentence")
			p.speak.add(w, piece)
			said++
		}
		if status == store.ChatStatusStreaming {
			if silenced {
				p.excuse(ctx, w, pipeUnsaid)
				break
			}
			continue
		}
		switch {
		case silenced:
			p.excuse(ctx, w, pipeUnsaid)
		case status == store.ChatStatusBlocked && p.c.guard.covers() != nil:
			p.excuse(ctx, w, familyBlockedNotice)
		case status == store.ChatStatusBlocked:
			p.excuse(ctx, w, pipeRefused)
		case status == store.ChatStatusStopped:
			p.speak.forget()
		case status != store.ChatStatusComplete:
			p.excuse(ctx, w, pipeWentWrong)
		case said == 0:
			p.speak.add(w, pipeOnlyShown)
		}
		break
	}
	// Until the voice is heard, the page shows that an answer is coming.
	for p.speak.awaited(w) && !p.v.isDropped(w) && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	p.v.queue(func(ctx context.Context) { p.v.done(ctx, w) })
}

// spokenCheck holds the sentences of one answer against the organization's
// checks for replies, before they are said. The chat model's request ran the
// same checks on the text as it was written; here they read it as it is
// spoken, without the marks that can hide a word, and a content check that
// blocks, which can only report on a reply that streams, is asked in time.
type spokenCheck struct {
	p     *chatPipe
	effs  []*secgw.Effective
	eng   *secgw.Engine
	text  string
	asked string
}

func (p *chatPipe) newSpokenCheck(ctx context.Context) *spokenCheck {
	eng, eff := p.c.guard.inUse()
	out := &spokenCheck{p: p, eng: eng, effs: []*secgw.Effective{eff}}
	// The policies of the chat model apply to what it says, too.
	if resolved, err := p.s.cachedResolveModel(ctx, p.v.start.Model); err == nil && resolved.Model != nil {
		sub := *p.c.event
		sub.ModelID, sub.UpstreamID, sub.ManagedModelID = resolved.Model.ID, resolved.Model.UpstreamID, managedID(resolved)
		if own := eng.Resolve(secgwSubject(&sub, p.c.who.Load().groupIDs, resolved)); effectiveDiffers(eff, own) {
			out.effs = append(out.effs, own)
		}
	}
	p.v.mu.Lock()
	if t := p.v.log.lastOf(true); t != nil {
		out.asked = t.text()
	}
	p.v.mu.Unlock()
	return out
}

func (k *spokenCheck) passes(ctx context.Context, piece string) bool {
	from := len(k.text)
	k.text += piece + " "
	passes := true
	for _, eff := range k.effs {
		if eff.Empty() {
			continue
		}
		var found []secgw.Violation
		for _, v := range k.eng.ScanTextFrom(eff, store.SecgwDirectionEgress, k.text, from) {
			// What is only watched for was recorded with the reply.
			if v.Mode != store.SecgwModeObserve && v.End() > from {
				v.Action = store.SecgwActionBlocked
				found = append(found, v)
			}
		}
		if c, ok := eff.Has(store.SecgwCheckContentSafety, store.SecgwDirectionEgress); ok && c.Mode == store.SecgwModeBlock && len(found) == 0 {
			for _, v := range k.eng.EgressContentSafety(ctx, eff, spokenBody("user", k.asked), replyBody(piece)) {
				if v.Mode == store.SecgwModeBlock {
					v.Action = store.SecgwActionBlocked
					found = append(found, v)
				}
			}
		}
		k.p.c.guard.keep(found)
		passes = passes && len(found) == 0
	}
	return passes
}
