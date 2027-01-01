package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// voiceGuard reads a call's transcripts with the Security Gateway's checks as
// they arrive. The checks that only read text (secrets, personal data, term
// lists) run on every fragment, before the fragment or the speech after it
// reaches the caller. The checks that ask a model run on finished sentences,
// beside the call. What a check finds in block mode ends the call.
type voiceGuard struct {
	mu     sync.Mutex
	eng    *secgw.Engine
	eff    *secgw.Effective
	said   map[voice.Speaker]*voice.Window
	unread map[voice.Speaker]*strings.Builder // not yet judged by a model
	seen   map[string]bool
	hits   []secgw.Violation
	stored int    // how many of hits are in the database
	asked  string // the caller's last words, context for judging the reply
	work   chan voiceSentence
	closed bool
	// held is what waits for its text to be checked (voice_hold.go), and
	// child judges the call for Child Safety; nil when nobody is covered
	// (voice_child.go).
	held  map[voice.Speaker]*heldText
	child *voiceChild
}

type voiceSentence struct {
	speaker voice.Speaker
	text    string
	asked   string
}

// voiceVerdict is a finding that ends the call.
type voiceVerdict struct {
	kind   store.SecgwCheckKind
	failed bool // a check that must run could not
	// child is what Child Safety decided ("" for the other checks), and
	// reply is set when it is about what the model said.
	child string
	reply bool
}

// use sets the checks in force from now on.
func (g *voiceGuard) use(eng *secgw.Engine, eff *secgw.Effective) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.eng, g.eff = eng, eff
}

// idle reports that no check applies.
func (g *voiceGuard) idle() bool { return g.eff.Empty() && g.child == nil && len(g.held) == 0 }

func (g *voiceGuard) inUse() (*secgw.Engine, *secgw.Effective) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.eng, g.eff
}

func voiceDirection(s voice.Speaker) string {
	if s == voice.Caller {
		return store.SecgwDirectionIngress
	}
	return store.SecgwDirectionEgress
}

// start begins judging sentences; the returned channel closes when the last
// one was judged.
func (g *voiceGuard) start(ctx context.Context, c *voiceCall) <-chan struct{} {
	g.mu.Lock()
	g.work = make(chan voiceSentence, 64)
	work := g.work
	g.mu.Unlock()
	idle := make(chan struct{})
	var judging sync.WaitGroup
	judging.Add(1)
	if g.child != nil {
		judging.Add(2)
		for _, reply := range []bool{false, true} {
			c.spawn(ctx, "child safety", func() {
				defer judging.Done()
				g.watchChild(ctx, c, reply)
			})
		}
	}
	c.spawn(ctx, "checks done", func() {
		judging.Wait()
		close(idle)
	})
	c.spawn(ctx, "checks", func() {
		defer judging.Done()
		for s := range work {
			if v := g.judge(ctx, s); v != nil {
				c.block(v)
			}
		}
	})
	return idle
}

// heard reads what one provider event says. It shuts the event's gate when its
// text has to wait, and returns the gates of those before it that may go.
func (g *voiceGuard) heard(ev *voice.Event) (open []*voice.Gate, _ *voiceVerdict) {
	if len(ev.Transcripts) == 0 && len(ev.Written) == 0 && !ev.Closes {
		return nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.idle() {
		return nil, nil
	}
	now := time.Now()
	for i, t := range ev.Transcripts {
		w := g.window(t.Speaker)
		w.Add(t.Text, now)
		if t.Final {
			w.End()
		}
		ev.Transcripts[i].Place = w.Length()
		if v := g.read(t.Speaker, t.Final); v != nil {
			return nil, v
		}
		g.hold(ev, t.Speaker)
	}
	for _, t := range ev.Written {
		// Text the model wrote (a tool call's arguments, a text reply) is
		// no part of what was said: each item is read on its own.
		item := voice.Speaker("text " + t.Item)
		w := g.window(item)
		g.holding(item).call = t.Call
		w.Add(g.holding(item).read(t), now)
		if v := g.read(item, t.Final); v != nil {
			return nil, v
		}
		g.hold(ev, item)
		g.holding(item).over = t.Final
	}
	if ev.Closes {
		if v := g.close(ev); v != nil {
			return nil, v
		}
	}
	return g.settle(), nil
}

func (g *voiceGuard) window(s voice.Speaker) *voice.Window {
	if g.said == nil {
		g.said, g.unread, g.seen = map[voice.Speaker]*voice.Window{}, map[voice.Speaker]*strings.Builder{}, map[string]bool{}
	}
	if g.said[s] == nil {
		g.said[s], g.unread[s] = &voice.Window{}, &strings.Builder{}
	}
	return g.said[s]
}

// read checks what is new in one speaker's words.
func (g *voiceGuard) read(s voice.Speaker, all bool) *voiceVerdict {
	text, from, base, ok := g.said[s].Next(all)
	if ok {
		if !g.eff.Empty() {
			g.unread[s].WriteString(text[from:])
			if v := g.scan(voiceDirection(s), text, from, base, string(s)+":"); v != nil {
				return v
			}
		}
		g.scanned(s, text, base, all)
	}
	g.toChild(s, text[min(from, len(text)):], base+len(text), all)
	if all || g.unread[s].Len() > maxSentence {
		g.hand(s)
	}
	return nil
}

// maxSentence is how much unbroken speech is collected before it is judged.
const maxSentence = 600

// scan runs the text checks over the new part of text. They reach back far
// enough to find a match that began before it; one that ended before it was
// found then, or is the end of a longer word.
func (g *voiceGuard) scan(direction, text string, from, base int, where string) *voiceVerdict {
	var verdict *voiceVerdict
	for _, v := range g.eng.ScanTextFrom(g.eff, direction, text, from) {
		if v.End() <= from {
			continue
		}
		key := fmt.Sprintf("%s%s/%s/%d", where, v.Kind, v.RuleID, base+v.Offset)
		if g.seen == nil {
			g.seen = map[string]bool{}
		}
		if g.seen[key] {
			continue
		}
		g.seen[key] = true
		v.Offset += base
		v.Action = store.SecgwActionObserved
		if v.Mode == store.SecgwModeBlock {
			v.Action = store.SecgwActionStreamCut
			if verdict == nil {
				verdict = &voiceVerdict{kind: v.Kind}
			}
		}
		g.hits = append(g.hits, v)
	}
	return verdict
}

// hand gives a speaker's finished words to the model-backed checks.
func (g *voiceGuard) hand(s voice.Speaker) {
	text := strings.TrimSpace(g.unread[s].String())
	g.unread[s].Reset()
	if text == "" || g.work == nil || g.closed {
		return
	}
	if s == voice.Caller {
		g.asked = text
		if g.eff.JudgesCaller().Empty() {
			return
		}
	} else if _, ok := g.eff.Has(store.SecgwCheckContentSafety, store.SecgwDirectionEgress); !ok {
		return
	}
	select {
	case g.work <- voiceSentence{speaker: s, text: text, asked: g.asked}:
	default:
		// The classifier is far behind. Put the words back: they are
		// judged with the next sentence.
		g.unread[s].WriteString(text + "\n")
	}
}

// pause checks unfinished words once a speaker has gone quiet, and returns the
// gates that may open then.
func (g *voiceGuard) pause(quiet time.Duration) ([]*voice.Gate, *voiceVerdict) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for s, w := range g.said {
		if w.Quiet(now, quiet) || (w.Paused(now, quiet) && (g.unread[s].Len() > 0 || g.unfinished(s))) {
			if v := g.read(s, true); v != nil {
				return nil, v
			}
		}
	}
	return g.settle(), nil
}

func spokenBody(role, text string) []byte {
	b, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": role, "content": text}}})
	return b
}

func replyBody(text string) []byte {
	b, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"index": 0, "message": map[string]string{"role": "assistant", "content": text}}}})
	return b
}

// judge asks the model-backed checks about one sentence.
func (g *voiceGuard) judge(ctx context.Context, s voiceSentence) *voiceVerdict {
	eng, eff := g.inUse()
	if s.speaker != voice.Caller {
		found := eng.EgressContentSafety(ctx, eff, spokenBody("user", s.asked), replyBody(s.text))
		// Other replies are only reported on, because they were already
		// released when the verdict comes. So was this sentence, but a call
		// goes on: what blocks ends it. A classifier that fails found
		// nothing, here as there.
		blocks := false
		for i := range found {
			if found[i].Mode == store.SecgwModeBlock {
				found[i].Action, blocks = store.SecgwActionStreamCut, true
			}
		}
		g.keep(found)
		if blocks {
			return &voiceVerdict{kind: store.SecgwCheckContentSafety}
		}
		return nil
	}
	return g.ingress(ctx, eng, eff.JudgesCaller(), spokenBody("user", s.text))
}

// written checks text the caller's program sends (instructions, messages,
// tool results), before it reaches the provider.
func (g *voiceGuard) written(ctx context.Context, event []byte) *voiceVerdict {
	eng, eff := g.inUse()
	if eff.Empty() {
		return nil
	}
	return g.ingress(ctx, eng, eff, event)
}

// fromChat checks text Janus Chat gives the voice: its messages, and answers
// of the chat model. What asks a model judged those in the chat; asked again
// it would only hold the answer up.
func (g *voiceGuard) fromChat(ctx context.Context, event []byte) *voiceVerdict {
	eng, eff := g.inUse()
	return g.ingress(ctx, eng, eff.ReadsText(), event)
}

func (g *voiceGuard) ingress(ctx context.Context, eng *secgw.Engine, eff *secgw.Effective, body []byte) *voiceVerdict {
	if eff.Empty() {
		return nil
	}
	dec, err := eng.Ingress(ctx, eff, secgw.Request{Body: body})
	if err != nil {
		return &voiceVerdict{failed: true}
	}
	for i := range dec.Violations {
		dec.Violations[i].Record = true
	}
	g.keep(dec.Violations)
	if dec.Action != store.SecgwActionBlocked {
		return nil
	}
	return &voiceVerdict{kind: dec.BlockKind, failed: dec.ClassifierFailed}
}

func (g *voiceGuard) keep(vs []secgw.Violation) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hits = append(g.hits, vs...)
}

// finish reads the last words of the call and waits a little for the
// sentences still being judged, so what they show is recorded.
func (g *voiceGuard) finish(judged <-chan struct{}) {
	g.mu.Lock()
	for s := range g.said {
		if !g.idle() {
			_ = g.read(s, true)
		}
	}
	g.closed = true
	close(g.work)
	wait := 3 * time.Second
	if g.child != nil {
		// A child's last words may be a call for help: the check gets the
		// time it is allowed.
		g.child.ready.Broadcast()
		wait = 10 * time.Second
	}
	g.mu.Unlock()
	select {
	case <-judged:
	case <-time.After(wait):
	}
}

func (g *voiceGuard) found() []secgw.Violation {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]secgw.Violation(nil), g.hits...)
}

// unrecorded are the findings since it was last called.
func (g *voiceGuard) unrecorded() []secgw.Violation {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := append([]secgw.Violation(nil), g.hits[g.stored:]...)
	g.stored = len(g.hits)
	return out
}

// covered notes that a policy read a call and found nothing, so the log can
// tell that from a call nobody read.
func (g *voiceGuard) covered(e *store.UsageEvent) {
	if _, eff := g.inUse(); e.SecgwAction == "" && (!eff.Empty() || g.child != nil) {
		e.SecgwAction = store.SecgwActionChecked
	}
}

// stamp records on the usage event what the checks did.
func (g *voiceGuard) stamp(e *store.UsageEvent, blocked bool) {
	hits := g.found()
	e.SecgwViolations = secgw.Recorded(hits)
	outcome := g.childOutcome(e)
	switch {
	case blocked && outcome == store.SecgwActionSupported:
		e.SecgwAction = outcome
	case blocked:
		e.SecgwAction = store.SecgwActionBlocked
	case outcome == store.SecgwActionWithheld:
		e.SecgwAction = outcome
	case len(hits) > 0:
		e.SecgwAction = store.SecgwActionObserved
	}
}
