package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/torvanis/janus/internal/voice"
)

// pipeSpeaker reads sentences aloud, in order. While one plays the next is
// made, so there is no gap between them; more would only be thrown away when
// the person interrupts.
type pipeSpeaker struct {
	p *chatPipe

	mu     sync.Mutex
	pieces []*pipePiece
	at     int            // the piece being said
	work   *chatVoiceWork // the answer the pieces are of
	held   bool           // the person is talking
	failed bool           // the speech model does not answer; the rest is skipped
	mute   int            // pieces in a row it made no sound for
	stop   context.CancelFunc
	epoch  context.Context // ends when speech is stopped
	more   chan struct{}
	// until is when everything handed out so far has been played.
	until time.Time
	// notBefore is when the person's pause is over: an answer that is ready
	// sooner waits.
	notBefore time.Time
	times     pipeTimes
	// waits is set until something of the answer is ready. lines is how many
	// lines were said meanwhile, and lineEnds when the last one is over
	// (chat_voice_wait.go).
	waits    bool
	lines    int
	lineEnds time.Time
}

// pipeTimes are the moments on the way from the person's last word to the
// first word of the answer. They say in the log what a slow answer waited for.
type pipeTimes struct {
	quiet, words, asked, first, sentence time.Time
	told                                 bool
}

type pipePiece struct {
	text   string
	speech chan []byte // nil until it is asked for; closed at its end
	asked  time.Time
	sounds *atomic.Bool // its first sound is there
	err    *APIError    // read after speech is closed
	silent bool         // err says that the model answered, without any sound
	// from is where it begins in the stream of speech, and words where its
	// words are in the turn.
	from  int64
	words int
	begun bool
}

const (
	// speechAhead is how many sentences are made at once, the one being said
	// included, and speechWaiting how much speech may wait to be played
	// before another one is asked for.
	speechAhead   = 2
	speechWaiting = 10 * time.Second
	// speechApart is how long the second one waits for the first sound of
	// the first: engines without a big card share it among requests, and the
	// person is waiting for the first.
	speechApart = 700 * time.Millisecond
	// speechSlow is how long a speech model may take to make its first sound.
	speechSlow = 20 * time.Second
	// speechStall is how long the sound may then stop coming. Engines that
	// send it in pieces need a few seconds for one on a slow card.
	speechStall = 10 * time.Second
)

func newPipeSpeaker(p *chatPipe) *pipeSpeaker {
	return &pipeSpeaker{p: p, more: make(chan struct{}, 1)}
}

func (k *pipeSpeaker) wake() {
	select {
	case k.more <- struct{}{}:
	default:
	}
}

// expect makes way for the answer w to a question that ended at quiet. It is
// not heard before notBefore.
func (k *pipeSpeaker) expect(w *chatVoiceWork, quiet, notBefore time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.halt()
	k.work, k.pieces, k.at, k.failed, k.mute, k.notBefore = w, nil, 0, false, 0, notBefore
	k.times = pipeTimes{quiet: quiet, words: time.Now()}
	k.waits, k.lines = true, 0
}

// mark notes when a step of the answer was reached first.
func (k *pipeSpeaker) mark(w *chatVoiceWork, step string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	at := map[string]*time.Time{"asked": &k.times.asked, "words": &k.times.first, "sentence": &k.times.sentence}[step]
	if k.work == w && at.IsZero() {
		*at = time.Now()
	}
}

// tell logs what the first sound waited for, in ms since the person's last
// word. k.mu is held.
func (k *pipeSpeaker) tell(ctx context.Context) {
	t := k.times
	if t.told || t.quiet.IsZero() {
		return
	}
	k.times.told = true
	ms := func(at time.Time) int64 { return max(0, at.Sub(t.quiet).Milliseconds()) }
	k.p.s.Logger.InfoContext(ctx, "voice: first sound of an answer", "transcript_ms", ms(t.words), "asked_ms", ms(t.asked), "first_words_ms", ms(t.first),
		"first_sentence_ms", ms(t.sentence), "first_sound_ms", ms(time.Now()), "request_id", k.p.c.event.RequestID)
}

// begun reports whether something of an answer was said.
func (k *pipeSpeaker) begun(w *chatVoiceWork) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.work == w && (k.at > 0 || len(k.pieces) > 0 && k.pieces[0].begun)
}

// add puts a sentence of an answer in line.
func (k *pipeSpeaker) add(w *chatVoiceWork, text string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.p.v.isDropped(w) {
		return
	}
	if k.work != w {
		// A new answer: what is left of the one before is not wanted.
		k.halt()
		k.work, k.pieces, k.at, k.failed, k.mute = w, nil, 0, false, 0
	}
	k.waits = false
	k.pieces = append(k.pieces, &pipePiece{text: text})
	k.wake()
}

// halt stops the sound and every request for it. k.mu is held.
func (k *pipeSpeaker) halt() {
	if k.at < len(k.pieces) && k.pieces[k.at].begun {
		k.p.v.cutShort(k.pieces[k.at])
	}
	if k.stop != nil {
		k.stop()
		k.stop = nil
	}
	k.until, k.lineEnds = time.Time{}, time.Time{}
}

// hold falls silent at once because somebody talks. What was not heard is kept
// until it is clear whether they said something.
func (k *pipeSpeaker) hold(ctx context.Context) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held {
		return
	}
	sounding := time.Now().Before(k.until) || (k.at < len(k.pieces) && k.pieces[k.at].begun)
	k.held = true
	k.halt()
	if sounding {
		k.p.c.outbox.DropSpeech()
		k.p.v.push(ctx, map[string]any{"type": "discard"}, false)
	}
}

// forget drops everything: the person said something else.
func (k *pipeSpeaker) forget() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.halt()
	k.pieces, k.at, k.held, k.waits = nil, 0, false, false
	k.p.c.outbox.DropSpeech()
}

// goOn says the rest after all, from the sentence that was cut off: it was
// only a cough.
func (k *pipeSpeaker) goOn(context.Context) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.held {
		return
	}
	k.held = false
	v := k.p.v
	v.mu.Lock()
	for i, piece := range k.pieces {
		t := v.log.lastOf(false)
		if !piece.begun || t == nil || piece.words >= len(t.words) {
			continue // not said yet, or skipped because it has no sound
		}
		end := len(t.words)
		if next := slices.IndexFunc(k.pieces[i+1:], func(p *pipePiece) bool { return p.begun }); next >= 0 {
			end = min(end, k.pieces[i+1+next].words)
		}
		if v.log.wasHeard(t.words[end-1]) {
			continue
		}
		// Its words are said again, and so are the ones after it.
		t.words = t.words[:piece.words]
		t.talkedOver = 0
		k.at = i
		for j := i; j < len(k.pieces); j++ {
			k.pieces[j] = &pipePiece{text: k.pieces[j].text}
		}
		break
	}
	v.mu.Unlock()
	for j := min(k.at, len(k.pieces)); j < len(k.pieces); j++ {
		if !k.pieces[j].begun {
			k.pieces[j] = &pipePiece{text: k.pieces[j].text} // its request was stopped
		}
	}
	k.wake()
}

// awaited reports whether an answer has something to say and nothing of it
// was heard yet.
func (k *pipeSpeaker) awaited(w *chatVoiceWork) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.work == w && !k.held && !k.failed && len(k.pieces) > 0 && k.at == 0 && !k.pieces[0].begun
}

// play says the pieces, one after another, until the call ends.
func (k *pipeSpeaker) play(ctx context.Context) {
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		piece, epoch := k.next(ctx)
		if piece == nil {
			k.bridge(ctx)
			select {
			case <-ctx.Done():
				return
			case <-k.more:
			case <-poll.C:
			}
			continue
		}
		k.say(ctx, epoch, piece)
	}
}

// next is the piece to say now, nil for none. It asks for its speech, and for
// the speech of the one after it.
func (k *pipeSpeaker) next(ctx context.Context) (*pipePiece, context.Context) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held || k.failed || k.at >= len(k.pieces) || time.Until(k.until) > speechWaiting || ctx.Err() != nil {
		return nil, nil
	}
	if k.stop == nil {
		k.epoch, k.stop = context.WithCancel(ctx)
	}
	k.ask()
	return k.pieces[k.at], k.epoch
}

// ask requests the speech of the pieces that are due. k.mu is held.
func (k *pipeSpeaker) ask() {
	due := k.pieces[k.at:min(len(k.pieces), k.at+speechAhead)]
	for i, piece := range due {
		if piece.speech == nil {
			if i > 0 && !due[i-1].sounds.Load() && time.Since(due[i-1].asked) < speechApart {
				return
			}
			piece.speech, piece.asked, piece.sounds = make(chan []byte, 1024), time.Now(), &atomic.Bool{}
			epoch, speech := k.epoch, piece.speech
			k.p.busy.Add(1)
			k.p.c.spawn(epoch, "speech request", func() {
				defer k.p.busy.Add(-1)
				defer close(speech)
				silent, err := k.p.synthesize(epoch, piece.text, func(pcm []byte) {
					piece.sounds.Store(true)
					select {
					case speech <- pcm:
					case <-epoch.Done():
					}
				})
				if err != nil && epoch.Err() == nil {
					piece.err, piece.silent = err, silent
				}
			})
		}
	}
}

// say plays one piece.
func (k *pipeSpeaker) say(ctx, epoch context.Context, piece *pipePiece) {
	speech := piece.speech
	k.mu.Lock()
	wait := time.Until(k.notBefore)
	k.mu.Unlock()
	if wait > 0 {
		select {
		case <-epoch.Done():
			return
		case <-time.After(wait):
		}
	}
	look := time.NewTicker(50 * time.Millisecond)
	defer look.Stop()
	var rest []byte
	for {
		select {
		case <-epoch.Done():
			return
		case <-look.C:
			// More of the answer may have been written meanwhile.
			k.mu.Lock()
			if k.current(piece, epoch) {
				k.ask()
			}
			k.mu.Unlock()
			continue
		case pcm, ok := <-speech:
			if ok {
				rest = append(rest, pcm...)
				const frame = 80 * 48 // ms
				for len(rest) >= frame {
					if !k.sound(ctx, epoch, piece, rest[:frame]) {
						return
					}
					rest = rest[frame:]
				}
				continue
			}
			if len(rest) > 1 && !k.sound(ctx, epoch, piece, rest[:len(rest)/2*2]) {
				return
			}
			k.over(ctx, epoch, piece)
			return
		}
	}
}

// current reports whether piece is still the one to say. k.mu is held.
func (k *pipeSpeaker) current(piece *pipePiece, epoch context.Context) bool {
	return epoch.Err() == nil && k.at < len(k.pieces) && k.pieces[k.at] == piece
}

// sound sends a little speech to the page. The lock keeps it out of the way of
// somebody who begins to talk: nothing is sent after hold.
func (k *pipeSpeaker) sound(ctx, epoch context.Context, piece *pipePiece, pcm []byte) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.current(piece, epoch) {
		return false
	}
	v := k.p.v
	if !piece.begun {
		k.makeWay(ctx)
		piece.begun = true
		piece.from, piece.words = v.saying(ctx, k.work, piece.text)
		k.tell(ctx)
	}
	length := pcmLength(pcm)
	if now := time.Now(); k.until.Before(now) {
		k.until = now
	}
	k.until = k.until.Add(length)
	k.p.c.touch()
	v.speech(ctx, pcm)
	return true
}

// over is called when all of a piece was sent.
func (k *pipeSpeaker) over(ctx, epoch context.Context, piece *pipePiece) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.current(piece, epoch) {
		return
	}
	k.at++
	if piece.begun {
		k.p.v.saidAll(piece)
	}
	k.mute++
	if !piece.silent {
		k.mute = 0
	}
	switch {
	case piece.err == nil:
	case piece.begun, piece.silent && k.mute < 2:
		// The caption shows all of what was begun. Saying it again would
		// repeat what was heard. A voice may have no sound for a few words of
		// another language. Either way the next sentence is asked for.
		k.p.notice(ctx, "Part of this answer could not be read aloud, but it is in the chat. "+piece.err.Message)
	default:
		// The next sentence would fare no better. The answer is in the
		// chat, and the next question tries again.
		k.failed = true
		k.p.notice(ctx, "This answer cannot be read aloud right now, but it is in the chat. "+piece.err.Message)
	}
}

// --- the chat's side ---------------------------------------------------------------

// speech sends a piece of an answer's speech to the page.
func (v *chatVoice) speech(ctx context.Context, pcm []byte) {
	v.mu.Lock()
	if t := v.log.lastOf(false); t != nil {
		t.last = time.Now()
	}
	v.mu.Unlock()
	v.stream(ctx, pcm)
}

// stream sends speech to the page, in its place in the stream.
func (v *chatVoice) stream(ctx context.Context, pcm []byte) {
	v.mu.Lock()
	at := v.log.streamed
	v.log.streamed += int64(len(pcm) / 48)
	v.mu.Unlock()
	v.c.outbox.Push(ctx, voice.Event{Raw: speechFrame(at, pcm), Ordered: true, AudioMs: float64(pcmLength(pcm)) / float64(time.Millisecond)})
}

// spokenPace is how long a letter takes to say, in ms, until the speech itself
// shows it (voice.Length says what counts as more than one).
const spokenPace = 65

// neverSaid is the place of words that were shown and then not said.
const neverSaid = -1000

// saying notes that a sentence begins, and shows it. The words get their
// places in the stream when its length is known (saidAll).
func (v *chatVoice) saying(ctx context.Context, w *chatVoiceWork, text string) (from int64, words int) {
	v.mu.Lock()
	from = v.log.streamed
	item := "answer " + w.delegation.ID
	t := v.log.add(voice.Transcript{Speaker: voice.Model, Item: item, StartMs: from, EndMs: from}, time.Now())
	if t == nil || t.item != item || t != v.log.lastOf(false) || v.log.turns[len(v.log.turns)-1].caller {
		t = v.log.open(false, time.Now())
		t.item, t.itemAt = item, from
	}
	words = len(t.words)
	if words > 0 {
		text = " " + text
	}
	at := from
	for _, word := range voice.Words(text) {
		end := at + int64(voice.Length(word))*spokenPace
		t.words = append(t.words, spokenWords{text: word, start: at, end: end})
		at = end
	}
	t.last = time.Now()
	n, all := t.n, t.text()
	v.mu.Unlock()
	v.push(ctx, map[string]any{"type": "caption", "turn": n, "who": "voice", "text": all, "whole": true}, true)
	return from, words
}

// saidAll spreads the words of a sentence over the speech it took.
func (v *chatVoice) saidAll(piece *pipePiece) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t := v.log.lastOf(false)
	if t == nil || piece.words >= len(t.words) {
		return
	}
	mine := t.words[piece.words:]
	guess, took := mine[len(mine)-1].end-piece.from, v.log.streamed-piece.from
	if guess <= 0 {
		return
	}
	for i := range mine {
		mine[i].start = piece.from + (mine[i].start-piece.from)*took/guess
		mine[i].end = piece.from + (mine[i].end-piece.from)*took/guess
	}
}

// cutShort takes the words of a sentence that was stopped out of the stream,
// from where the speech ended: the next answer's speech takes their place, and
// playing it would mark them as heard.
func (v *chatVoice) cutShort(piece *pipePiece) {
	v.mu.Lock()
	defer v.mu.Unlock()
	t := v.log.lastOf(false)
	if t == nil || piece.words >= len(t.words) {
		return
	}
	mine := t.words[piece.words:]
	for i := range mine {
		if (mine[i].start+mine[i].end)/2 > v.log.streamed {
			mine[i].start, mine[i].end = neverSaid, neverSaid
		}
	}
}

// --- the speech model -----------------------------------------------------------------

// speechFormats are what Janus asks a speech model for, best first. A WAV says
// its own rate and can stream; stream_format is what vLLM-Omni needs to
// stream, and some servers refuse a field they do not know. What a model takes
// is remembered.
var speechFormats = []map[string]string{
	{"response_format": "wav", "stream_format": "audio"},
	{"response_format": "wav"},
	{"response_format": "pcm"},
	{"response_format": "mp3"},
}

// synthesize asks for the speech of a sentence and passes it on as it comes,
// 24 kHz mono PCM16. silent comes with an error and says that the model did
// answer properly, only without any sound: it has none for this text.
func (p *chatPipe) synthesize(ctx context.Context, text string, tell func([]byte)) (silent bool, _ *APIError) {
	// The format that worked last, then all of them: the engine behind the
	// name may be another one by now.
	formats := make([]int, 0, len(speechFormats))
	known, proven := p.s.voice.formats.Load(p.steps.Speak)
	if proven {
		formats = append(formats, known.(int))
	}
	for i := range speechFormats {
		if !slices.Contains(formats, i) {
			formats = append(formats, i)
		}
	}
	again := true
	for {
		heard, apiErr, status := p.speakAs(ctx, speechFormats[formats[0]], proven && formats[0] == known, text, tell)
		if apiErr == nil {
			p.s.voice.formats.Store(p.steps.Speak, formats[0])
			return false, nil
		}
		switch {
		case heard || ctx.Err() != nil:
			return false, apiErr
		case status == http.StatusNoContent:
			return true, apiErr
		case (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity || status == http.StatusUnsupportedMediaType || status == http.StatusOK) && len(formats) > 1:
			formats = formats[1:]
		case status >= http.StatusInternalServerError && again:
			again = false // once: engines restart
		default:
			return false, apiErr
		}
	}
}

// speakAs makes one request. status is that of the answer; 200 with an error
// is an answer Janus cannot play, and 204 one that can be played and holds no
// sound. In a format that is proven to work, that goes for an empty one too.
func (p *chatPipe) speakAs(ctx context.Context, format map[string]string, proven bool, text string, tell func([]byte)) (heard bool, _ *APIError, status int) {
	caller := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	slow := time.AfterFunc(p.slow.speak, cancel)
	defer slow.Stop()
	body := map[string]string{"model": p.steps.Speak, "input": text}
	if p.v.start.Voice != "" {
		body["voice"] = p.v.start.Voice
	}
	for k, v := range format {
		body[k] = v
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return false, ErrInternal(), 0
	}
	late := func() *APIError {
		return newError(http.StatusGatewayTimeout, CodeUpstreamDown, "server_error", "The text-to-speech model took too long.")
	}
	answer, apiErr := p.request(ctx, p.steps.Speak, "/v1/audio/speech", "application/json", payload, p.app)
	if apiErr != nil {
		if !slow.Stop() {
			return false, late(), 0
		}
		return false, apiErr, apiErr.Status()
	}
	defer answer.Close()
	sound, err := voice.SpeechReader(answer.body, answer.header)
	playable := err == nil || proven && errors.Is(err, voice.ErrNoSound)
	buf := make([]byte, 3840)
	var lead voice.Lead
	for err == nil {
		if heard { // from here on it may not stop for long
			slow.Reset(cmp.Or(p.slow.stall, p.slow.speak))
		}
		var n int
		n, err = sound.Read(buf)
		if heard {
			slow.Stop() // the page may be slow to take it
		}
		if n > 0 {
			if pcm := lead.Cut(buf[:n]); len(pcm) > 0 {
				heard = true
				slow.Stop()
				tell(append([]byte(nil), pcm...))
			}
		}
	}
	noSound := newError(http.StatusBadGateway, CodeUpstreamDown, "server_error", "The text-to-speech model sent no sound that can be played.")
	// A request that was given up can end like one that is complete.
	expired := ctx.Err() != nil && caller.Err() == nil
	switch {
	case expired && !heard:
		return false, late(), 0
	case expired:
	case errors.Is(err, io.EOF) && heard:
		return true, nil, http.StatusOK
	case (errors.Is(err, io.EOF) || errors.Is(err, voice.ErrNoSound)) && playable:
		return false, noSound, http.StatusNoContent
	}
	if ctx.Err() == nil || expired {
		p.s.Logger.WarnContext(ctx, "voice: speech could not be played", "model", p.steps.Speak, "format", format["response_format"], "stalled", expired, "error", err.Error(), "request_id", p.c.event.RequestID)
	}
	if errors.Is(err, errStepCut) || expired {
		return heard, newError(http.StatusBadGateway, CodeUpstreamInterrupted, "server_error", "The text-to-speech model stopped in the middle."), http.StatusBadGateway
	}
	return heard, noSound, http.StatusOK
}
