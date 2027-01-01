package httpapi

import (
	"github.com/torvanis/janus/internal/secgw/jsontext"
	"github.com/torvanis/janus/internal/voice"
)

// While a check that blocks reads a call, the text of what is said reaches the
// caller only once it was read, so that a blocked word is not delivered as
// text. Speech never waits.
//
// The checks that read text by themselves hold back the last words, as long as
// they may still become a match (secgw.Engine.Unfinished). The checks that ask
// a model read whole sentences: text does not wait for them, except for Child
// Safety where text runs ahead of the speech anyway (judgeFirst).

// heldText is one run of text (a speaker's, or an item the model writes) and
// the events that carry it and wait.
type heldText struct {
	waiting []waitingText
	// scanned and judged are how far into the text the text checks and
	// Child Safety have come.
	scanned, judged int
	call            bool // a tool call's arguments
	over            bool // the item ended
	args            jsontext.Unescaper
}

// read is a piece of an item as the checks read it: of a tool call's
// arguments, which are JSON, with the escapes in their strings decoded.
func (h *heldText) read(t voice.Written) string {
	if !t.Call {
		return t.Text
	}
	n := len(h.args.Text)
	h.args.Write(t.Text)
	if t.Final {
		h.args.End()
	}
	return string(h.args.Text[n:])
}

type waitingText struct {
	end  int // where in the text the event ends
	gate *voice.Gate
}

func (g *voiceGuard) holding(s voice.Speaker) *heldText {
	if g.held == nil {
		g.held = map[voice.Speaker]*heldText{}
	}
	if g.held[s] == nil {
		g.held[s] = &heldText{}
	}
	return g.held[s]
}

// scanned notes that the text checks read the text up to its end.
func (g *voiceGuard) scanned(s voice.Speaker, text string, base int, all bool) {
	end := base + len(text)
	if !all && !g.eff.Empty() {
		end -= g.eng.Unfinished(g.eff, voiceDirection(s), text)
	}
	h := g.holding(s)
	h.scanned = max(h.scanned, end)
}

// judgeFirst reports whether a text also waits for Child Safety. Where the
// provider writes faster than it speaks this costs the reader nothing. GPT-Live
// writes as it speaks: its captions would trail by a sentence.
func (g *voiceGuard) judgeFirst(s voice.Speaker) bool {
	return g.child != nil && s != voice.Caller && !g.holding(s).call && (s != voice.Model || g.child.ahead)
}

// cleared is how much of a text may be delivered.
func (g *voiceGuard) cleared(s voice.Speaker) int {
	h, n := g.holding(s), g.said[s].Length()
	if g.eff.BlocksText(voiceDirection(s)) {
		n = min(n, h.scanned)
	}
	if g.judgeFirst(s) {
		n = min(n, h.judged)
	}
	return n
}

// hold makes the event that brought the latest text wait, if it has to.
func (g *voiceGuard) hold(ev *voice.Event, s voice.Speaker) {
	if end := g.said[s].Length(); ev.Raw != nil && end > g.cleared(s) {
		ev.Gate = &voice.Gate{}
		h := g.holding(s)
		h.waiting = append(h.waiting, waitingText{end: end, gate: ev.Gate})
	}
}

// settle returns the gates of everything that need not wait any longer.
func (g *voiceGuard) settle() (open []*voice.Gate) {
	for s, h := range g.held {
		if g.said[s] == nil {
			delete(g.held, s)
			continue
		}
		upTo := g.cleared(s)
		for len(h.waiting) > 0 && h.waiting[0].end <= upTo {
			open = append(open, h.waiting[0].gate)
			h.waiting = h.waiting[1:]
		}
		if h.over && len(h.waiting) == 0 && g.unread[s].Len() == 0 && !g.unfinished(s) {
			delete(g.said, s)
			delete(g.unread, s)
			delete(g.held, s)
		}
	}
	return open
}

// close reads the rest of what an ending item, or session, still holds back.
// The end of a session is told only after it.
func (g *voiceGuard) close(ev *voice.Event) *voiceVerdict {
	last := ev.Type == "session.closed"
	for s, h := range g.held {
		if len(h.waiting) == 0 || (s == voice.Caller && !last) || g.said[s] == nil {
			continue
		}
		ev.Ordered = true
		if v := g.read(s, true); v != nil {
			return v
		}
	}
	return nil
}
