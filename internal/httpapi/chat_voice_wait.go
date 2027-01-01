package httpapi

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/store"
)

// What a voice made of steps says while its answer takes long. Whoever hears
// nothing after a question does not know whether they were understood.
//
// The lines are no part of the answer: they are not in the chat, the chat
// model never learns of them, and the answer does not wait for them.

// waitingLines are what is said when nothing of the answer is ready: once soon,
// and once more after a long while.
type waitingLines struct{ think, look, still string }

// spokenWaiting has the lines in the languages of the app's own text
// (web/src/lib/i18n.ts). A language added there needs its lines here.
var spokenWaiting = map[string]waitingLines{
	"en": {think: "Let me think about that.", look: "I'll look that up.", still: "Still working on it."},
}

// waitingLinesFor picks the language: the person's own setting, then what their
// browser asks for, then English.
func waitingLinesFor(locale, accepted string) waitingLines {
	for _, tag := range append([]string{locale}, strings.Split(accepted, ",")...) {
		tag, _, _ = strings.Cut(tag, ";")
		tag, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
		if lines, ok := spokenWaiting[tag]; ok {
			return lines
		}
	}
	return spokenWaiting["en"]
}

const (
	// waitThink and waitStill are how long after the person's last word the
	// lines come.
	waitThink = 1500 * time.Millisecond
	waitStill = 15 * time.Second

	// linesKept is how many lines a replica keeps, and lineLongest the most
	// one may take: 20 MB in all.
	linesKept   = 100
	lineLongest = 4 * time.Second
	// lineAge is when a line is made again: the model behind a name can
	// change. After a failure the voice is left alone for lineRest.
	lineAge  = 24 * time.Hour
	lineRest = 10 * time.Minute
)

// lineKey is one line in one voice. The text stands for its language.
type lineKey struct{ model, voice, text string }

type keptLine struct {
	pcm []byte // nil while it is being made, and when that failed
	due time.Time
}

// keptLines are the lines already spoken once, so that a voice that costs money
// is paid for them once, and they are there when they are needed.
type keptLines struct {
	mu  sync.Mutex
	all map[lineKey]keptLine
}

// claim reports whether the caller is to make the line.
func (k *keptLines) claim(key lineKey) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if have, ok := k.all[key]; ok && time.Now().Before(have.due) {
		return false
	}
	if k.all == nil {
		k.all = map[lineKey]keptLine{}
	}
	for len(k.all) >= linesKept {
		var oldest lineKey
		for other, line := range k.all {
			if oldest == (lineKey{}) || line.due.Before(k.all[oldest].due) {
				oldest = other
			}
		}
		delete(k.all, oldest)
	}
	k.all[key] = keptLine{due: time.Now().Add(lineRest)}
	return true
}

func (k *keptLines) keep(key lineKey, pcm []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.all[key] = keptLine{pcm: pcm, due: time.Now().Add(lineAge)}
}

func (k *keptLines) drop(key lineKey) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.all, key)
}

func (k *keptLines) sound(key lineKey) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.all[key].pcm
}

func (p *chatPipe) lineKey(ctx context.Context, text string) lineKey {
	model := p.steps.Speak
	if resolved, err := p.s.cachedResolveModel(ctx, model); err == nil && resolved.Model != nil {
		model = resolved.Model.ID
	}
	return lineKey{model: model, voice: p.v.start.Voice, text: text}
}

// makeLines prepares the lines at the start of a call, unless the replica has
// them. They are requests of the call like its other speech: checked, metered
// and recorded. When the voice cannot make one, there is none.
func (p *chatPipe) makeLines(ctx context.Context) {
	for _, text := range []string{p.lines.think, p.lines.look, p.lines.still} {
		for p.speak.hasMore() { // an answer goes first
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		key := p.lineKey(ctx, text)
		if !p.s.voice.lines.claim(key) {
			continue
		}
		var pcm []byte
		once, cancel := context.WithCancel(ctx)
		_, apiErr := p.synthesize(once, text, func(more []byte) {
			if pcm = append(pcm, more...); pcmLength(pcm) > lineLongest {
				cancel() // an engine that does not stop
			}
		})
		cancel()
		switch {
		case ctx.Err() != nil:
			p.s.voice.lines.drop(key) // the call ended; the next one makes it
			return
		case apiErr != nil:
			p.s.Logger.WarnContext(ctx, "voice: no line to say while an answer is awaited", "model", p.steps.Speak, "error", apiErr.Message, "request_id", p.c.event.RequestID)
			return
		}
		p.s.voice.lines.keep(key, pcm)
	}
}

// hasMore reports whether something of an answer is still to be said.
func (k *pipeSpeaker) hasMore() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.at < len(k.pieces) && !k.failed
}

// bridge says a line when it is time for one and nothing of the answer is
// ready.
func (k *pipeSpeaker) bridge(ctx context.Context) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	if !k.waits || k.held || now.Before(k.notBefore) || k.p.slow.think == 0 || ctx.Err() != nil {
		return
	}
	waited, line, text := now.Sub(k.times.quiet), 0, ""
	switch {
	case waited >= k.p.slow.still && k.lines < 2:
		line, text = 2, k.p.lines.still
	case waited >= k.p.slow.think && k.lines < 1:
		line, text = 1, k.p.lines.think
		if k.p.v.looksUp(k.work) {
			text = k.p.lines.look
		}
	default:
		return
	}
	pcm := k.p.s.voice.lines.sound(k.p.lineKey(ctx, text))
	if len(pcm) == 0 || k.p.v.isDropped(k.work) {
		return
	}
	k.lines = line
	k.lineEnds = now.Add(pcmLength(pcm))
	k.until = k.lineEnds
	for piece := range slices.Chunk(pcm, pcmBytes(80*time.Millisecond)) {
		k.p.v.stream(ctx, piece)
	}
	k.p.s.Logger.InfoContext(ctx, "voice: said that the answer takes a while", "line", line, "waited_ms", waited.Milliseconds(), "request_id", k.p.c.event.RequestID)
}

// makeWay stops a line that still sounds, because the answer is there. The page
// plays a moment behind. k.mu is held.
func (k *pipeSpeaker) makeWay(ctx context.Context) {
	if time.Now().Before(k.lineEnds.Add(200 * time.Millisecond)) {
		k.p.c.outbox.DropSpeech()
		k.p.v.push(ctx, map[string]any{"type": "discard"}, false)
		k.until = time.Time{}
	}
	k.lineEnds = time.Time{}
}

// lookups are the tools that look something up.
var lookups = []string{store.ChatToolWebSearch, store.ChatToolWebFetch, chatReadFileTool, chatSearchChatsTool, chatReadChatTool, chatReadChatFileTool}

// looksUp reports whether something is being looked up for the answer.
func (v *chatVoice) looksUp(w *chatVoiceWork) bool {
	v.mu.Lock()
	live := w.live
	v.mu.Unlock()
	if live == nil {
		return false
	}
	live.extras.mu.Lock()
	defer live.extras.mu.Unlock()
	return slices.ContainsFunc(live.extras.Activity, func(a chatActivity) bool {
		return !chatActivityFinished(a.Status) && slices.Contains(lookups, a.Type)
	})
}
