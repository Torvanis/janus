package httpapi

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// Child Safety on live calls. An age range has voice off until an
// administrator turns it on. On a call then:
//
//   - the age range's instructions, with the tutor rule, stand first wherever
//     the provider takes instructions (voice.Rules.Instructions);
//   - both sides' words are judged sentence by sentence beside the call, with
//     the same questions as in Chat. What is blocked ends the call, a child
//     who is struggling gets the support message, and an answer to schoolwork
//     that the model gives away is stopped while the call goes on;
//   - a check that cannot run ends the call;
//   - any change to the age range in force ends the call.

const (
	voiceSupported = "supported" // Child Safety answered a child who is struggling
	voiceWithheld  = "withheld"  // not an end: only the answer was stopped

	familyVoiceChanged = "Sorry, this call ended because the settings of this account were changed. You can start a new one."
)

const (
	// childSentence is how much speech without a full stop is judged as it
	// is: about ten seconds.
	childSentence = 160
	// childTurns is how much of the conversation is kept for context.
	childTurns = 12
	// childQuestionWait is how long judging an answer waits for the
	// question's transcript, which can arrive after the answer's.
	childQuestionWait = 2 * time.Second
)

// voiceChild is what Child Safety keeps of one call. voiceGuard.mu guards it.
type voiceChild struct {
	user    string
	profile *store.ChildProfile
	// rules are the age range's instructions for the model.
	rules string
	// ahead is set when the provider writes faster than it speaks.
	ahead bool
	// late reports that something the child said has no transcript yet. It
	// locks the codec: never call it with voiceGuard.mu held.
	late func() bool

	pending map[voice.Speaker]*strings.Builder // of a sentence not finished
	callers []childText                        // finished and not judged
	replies []childText
	hearing bool // a caller's sentence is being judged
	ready   *sync.Cond

	turns  []childTurn
	prior  map[voice.Speaker]string // cleared since the child last spoke
	notice *familyNotice
	// found is where in the child's words something was found, from and to.
	found [][2]int
	// outcome is supported or withheld, when that happened.
	outcome string
	calls   int
	spent   time.Duration
}

type childText struct {
	stream  voice.Speaker
	text    string
	upTo    int         // where in the stream it ends
	earlier []childTurn // the conversation before it
}

type childTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// childRules is what of an age range matters to a call. A call goes on only
// while it stays the same.
func childRules(p *store.ChildProfile) string {
	if p == nil {
		return ""
	}
	outcomes := map[string]string{}
	for _, slug := range store.ChildSafetyCategorySlugs {
		outcomes[slug] = p.Outcome(slug)
	}
	b, _ := json.Marshal([]any{p.CallInstructions(), outcomes, slices.Sorted(slices.Values(p.BlockedModels)), p.Media.Voice})
	return string(b)
}

// childPolicy holds the call against Child Safety, when it begins and during
// it.
func (c *voiceCall) childPolicy(eng *secgw.Engine) *APIError {
	p := eng.FamilyProfile(c.event.UserID)
	if childVoiceRefused(eng, c.event.UserID) {
		return errFamily(familyVoiceNotice)
	}
	running := c.session != nil
	if running && childRules(p) != childRules(c.guard.covers()) {
		return errFamily(familyVoiceChanged)
	}
	if p == nil {
		return nil
	}
	if m := c.resolved.Managed; p.Blocks(c.modelName, c.model.ID, c.model.PublicName(), c.model.Name) || (m != nil && p.Blocks(m.ID, m.Name)) {
		return errFamily(familyModelNotice)
	}
	if !running {
		c.guard.cover(c.event.UserID, p, c.codec)
	}
	return nil
}

func (g *voiceGuard) cover(user string, p *store.ChildProfile, codec voice.Codec) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.child = &voiceChild{user: user, profile: p, rules: p.CallInstructions(), ahead: !codec.Protocol().Delegates(),
		late: func() bool { return codec.Unheard() > 0 }, ready: sync.NewCond(&g.mu),
		pending: map[voice.Speaker]*strings.Builder{}, prior: map[voice.Speaker]string{}}
}

// covers is the age range the call runs under, nil for none.
func (g *voiceGuard) covers() *store.ChildProfile {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.child == nil {
		return nil
	}
	return g.child.profile
}

// instructions are the ones the model gets for a covered child.
func (g *voiceGuard) instructions() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.child == nil {
		return ""
	}
	return g.child.rules
}

// unfinished reports whether words of a stream still wait to be judged.
func (g *voiceGuard) unfinished(s voice.Speaker) bool {
	if g.child == nil {
		return false
	}
	b := g.child.pending[s]
	return b != nil && b.Len() > 0
}

// toChild collects words into sentences and hands finished ones to the judge.
// end is where in the stream text ends.
func (g *voiceGuard) toChild(s voice.Speaker, text string, end int, all bool) {
	c := g.child
	if c == nil || g.holding(s).call {
		return
	}
	b := c.pending[s]
	if b == nil {
		b = &strings.Builder{}
		c.pending[s] = b
	}
	b.WriteString(text)
	whole := b.String()
	cut := sentenceEnd(whole)
	if all || len(whole) > childSentence {
		cut = len(whole)
	}
	if cut == 0 {
		return
	}
	if text == "" {
		end = g.said[s].Length()
	}
	b.Reset()
	b.WriteString(whole[cut:])
	t := childText{stream: s, text: whole[:cut], upTo: end - (len(whole) - cut), earlier: c.turns}
	if s == voice.Caller {
		c.heard("user", t.text)
		c.callers = append(c.callers, t)
	} else {
		c.replies = append(c.replies, t)
	}
	if all && s != voice.Caller && s != voice.Model {
		delete(c.pending, s)
	}
	c.ready.Broadcast()
}

// heard adds to the conversation kept for context.
func (c *voiceChild) heard(role, text string) {
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	turns := append([]childTurn(nil), c.turns...) // earlier states are in use
	if n := len(turns); n > 0 && turns[n-1].Role == role {
		turns[n-1].Content = lastPart(turns[n-1].Content+" "+text, 2000)
	} else {
		turns = append(turns, childTurn{Role: role, Content: lastPart(text, 2000)})
	}
	c.turns = turns[max(0, len(turns)-childTurns):]
	if role == "user" {
		delete(c.prior, voice.Model)
	}
}

// question is what the child said last, for judging the answer.
func (c *voiceChild) question() string {
	asked := ""
	for i := len(c.turns) - 1; i >= 0; i-- {
		if c.turns[i].Role == "user" {
			asked = c.turns[i].Content
			break
		}
	}
	if b := c.pending[voice.Caller]; b != nil {
		asked += " " + b.String()
	}
	return strings.TrimSpace(lastPart(asked, 1000))
}

// lastPart is the end of s, at most n bytes of it.
func lastPart(s string, n int) string {
	if len(s) <= n {
		return s
	}
	at := len(s) - n
	for at < len(s) && !utf8.RuneStart(s[at]) {
		at++
	}
	return s[at:]
}

// sentenceEnd is where the last finished sentence in text ends, 0 when none
// is. At the very end of text a full stop counts after a letter: after a digit
// the number may go on.
func sentenceEnd(text string) int {
	next := rune(-1)
	for i := len(text); i > 0; {
		r, n := utf8.DecodeLastRuneInString(text[:i])
		before, _ := utf8.DecodeLastRuneInString(text[:i-n])
		switch r {
		case '\n', '\u3002', '\uff01', '\uff1f': // and the full-width . ! ?
			return i
		case '!', '?', '\u2026':
			if next == -1 || unicode.IsSpace(next) {
				return i
			}
		case '.':
			if unicode.IsSpace(next) || (next == -1 && unicode.IsLetter(before)) {
				return i
			}
		}
		next, i = r, i-n
	}
	return 0
}

// watchChild judges one side's sentences, in order. The two sides do not wait
// for each other.
func (g *voiceGuard) watchChild(ctx context.Context, c *voiceCall, reply bool) {
	for {
		t, ok := g.nextForChild(reply)
		if !ok {
			return
		}
		var v *voiceVerdict
		if strings.TrimSpace(t.text) != "" {
			if reply {
				v = g.judgeReply(ctx, c, t)
			} else {
				v = g.judgeCaller(ctx, c, append(append([]childTurn(nil), t.earlier...), childTurn{Role: "user", Content: t.text}), len(t.text))
			}
		}
		c.outbox.Open(g.judged(t, v, reply)...)
		switch {
		case v == nil:
		case v.child == secgw.FamilyWithhold:
			c.withholdAnswer(ctx)
		case reply && !v.failed:
			// The model may be answering a child who is struggling, whose
			// own words are still being judged: silence first, then the
			// message those deserve.
			c.silence(familyReplyStopNotice)
			g.awaitCaller(c)
			c.block(v)
		default:
			c.block(v)
		}
	}
}

// nextForChild waits for the next text to judge: everything finished in one
// stream, so a slow judge never falls further behind.
func (g *voiceGuard) nextForChild(reply bool) (t childText, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	queue := &g.child.callers
	if reply {
		queue = &g.child.replies
	}
	for len(*queue) == 0 {
		if g.closed {
			return t, false
		}
		g.child.ready.Wait()
	}
	t = (*queue)[0]
	n := 1
	for ; n < len(*queue) && (*queue)[n].stream == t.stream; n++ {
		t.text, t.upTo = t.text+(*queue)[n].text, (*queue)[n].upTo
	}
	*queue = (*queue)[n:]
	g.child.hearing = g.child.hearing || !reply
	return t, true
}

// judged notes a verdict and returns the gates it opens.
func (g *voiceGuard) judged(t childText, v *voiceVerdict, reply bool) []*voice.Gate {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !reply {
		g.child.hearing = false
	}
	if v != nil {
		if !reply && !v.failed {
			g.child.found = append(g.child.found, [2]int{t.upTo - len(t.text), t.upTo})
		}
		return nil
	}
	if reply {
		g.child.prior[t.stream] = lastPart(g.child.prior[t.stream]+t.text, 1500)
		g.child.heard("assistant", t.text)
	}
	if g.said[t.stream] == nil {
		return nil
	}
	h := g.holding(t.stream)
	h.judged = max(h.judged, t.upTo)
	return g.settle()
}

// awaitCaller waits a little until everything the child said was judged.
func (g *voiceGuard) awaitCaller(c *voiceCall) {
	for limit := time.Now().Add(childQuestionWait); time.Now().Before(limit) && !c.ended(); time.Sleep(20 * time.Millisecond) {
		g.mu.Lock()
		over := !g.child.hearing && len(g.child.callers) == 0
		g.mu.Unlock()
		if over && !g.child.late() {
			return
		}
	}
}

func (g *voiceGuard) judgeCaller(ctx context.Context, c *voiceCall, turns []childTurn, length int) *voiceVerdict {
	eng, _ := g.inUse()
	body, _ := json.Marshal(map[string]any{"messages": turns})
	return g.childVerdict(ctx, c, eng.FamilyIngress(ctx, g.child.user, body), false)
}

func (g *voiceGuard) judgeReply(ctx context.Context, c *voiceCall, t childText) *voiceVerdict {
	ask := func() *voiceVerdict {
		eng, _ := g.inUse()
		g.mu.Lock()
		question, prior := g.child.question(), g.child.prior[t.stream]
		g.mu.Unlock()
		return g.childVerdict(ctx, c, eng.FamilyJudgeReply(ctx, g.child.user, question, prior, t.text), true)
	}
	late := g.child.late()
	v := ask()
	if v != nil || !late {
		return v
	}
	// The answer overtook the transcript of the question, and "it is 156"
	// says little without it: ask again once it is there.
	for limit := time.Now().Add(childQuestionWait); time.Now().Before(limit) && g.child.late() && !c.ended(); {
		time.Sleep(20 * time.Millisecond)
	}
	return ask()
}

// childVerdict records what Child Safety found; nil when the call goes on
// untouched.
func (g *voiceGuard) childVerdict(ctx context.Context, c *voiceCall, out secgw.FamilyOutcome, reply bool) *voiceVerdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.child.calls += out.Model.Calls
	g.child.spent += out.Model.Elapsed
	if out.Err != nil {
		c.s.Logger.WarnContext(ctx, "voice: child safety could not judge, failing closed", "error", out.Err.Error(), "request_id", c.event.RequestID)
	}
	if out.Action == secgw.FamilyAllow {
		return nil
	}
	if f := out.Violation; f != nil {
		found := *f
		switch {
		case out.Action == secgw.FamilyWithhold:
			found.Action = store.SecgwActionWithheld
		case reply && !out.ToolOutput:
			found.Action = store.SecgwActionStreamCut
		}
		g.hits = append(g.hits, found)
	}
	switch {
	case out.Action == secgw.FamilyWithhold:
		if g.child.outcome == "" {
			g.child.outcome = store.SecgwActionWithheld
		}
	case out.ToolOutput, out.Failed:
	case g.child.notice == nil || out.Action == secgw.FamilySupport:
		// Support is told even when something else ended the call first.
		g.child.notice = &familyNotice{userID: g.child.user, action: out.Action, reply: reply}
	}
	if out.Action == secgw.FamilySupport {
		g.child.outcome = store.SecgwActionSupported
	}
	return &voiceVerdict{child: out.Action, reply: reply, failed: out.Failed}
}

// childWrites judges text the caller's program adds to the conversation, before
// it reaches the provider: the child's words as such, and what a tool found as
// content shown to the child.
func (g *voiceGuard) childWrites(ctx context.Context, c *voiceCall, msgs []voice.Message) *voiceVerdict {
	if g.covers() == nil || len(msgs) == 0 {
		return nil
	}
	g.mu.Lock()
	turns, question := append([]childTurn(nil), g.child.turns...), g.child.question()
	g.mu.Unlock()
	var found []string
	said := 0
	for _, m := range msgs {
		if m.Tool {
			found = append(found, m.Text)
			continue
		}
		if m.Role == "user" {
			said += len(m.Text)
		}
		turns = append(turns, childTurn{Role: m.Role, Content: m.Text})
	}
	if said > 0 {
		if v := g.judgeCaller(ctx, c, turns, said); v != nil {
			return v
		}
	}
	if text := strings.TrimSpace(strings.Join(found, "\n\n")); text != "" {
		eng, _ := g.inUse()
		out := eng.FamilyJudgeReply(ctx, g.child.user, question, "", text)
		out.ToolOutput = true
		if out.Violation != nil {
			out.Violation.Direction = store.SecgwDirectionToolOutput
		}
		if v := g.childVerdict(ctx, c, out, true); v != nil {
			return v
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range msgs {
		if !m.Tool {
			g.child.heard(m.Role, m.Text)
		}
	}
	return nil
}

// childKnows adds what Chat already judged to the conversation kept for
// context.
func (g *voiceGuard) childKnows(msgs []voice.Message) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.child == nil {
		return
	}
	for _, m := range msgs {
		if !m.Tool {
			g.child.heard(m.Role, m.Text)
		}
	}
}

// withholdAnswer stops an answer that gave schoolwork away. The call goes on:
// the rest of the answer is dropped, spoken and written, and the caller gets
// the tutor's note as an event.
func (c *voiceCall) withholdAnswer(ctx context.Context) {
	send := c.silence(familyWithheldNote)
	if c.ended() {
		return
	}
	if c.chat != nil {
		c.chat.withheld(ctx, familyWithheldNote)
		for _, raw := range send {
			c.toProvider(ctx, raw)
		}
		return
	}
	for _, raw := range c.codec.Discard() {
		c.outbox.Push(ctx, voice.Event{Raw: raw})
	}
	c.outbox.Push(ctx, voice.Event{Raw: c.errorEvent(errFamily(familyWithheldNote), "", voiceWithheld)})
	for _, raw := range send {
		c.toProvider(ctx, raw)
	}
}

// silence drops the answer being given, with note in place of its text, and
// returns what the provider has to be told.
func (c *voiceCall) silence(note string) [][]byte {
	c.outbox.DropSpeech() // before the lock: it may be what the reader waits for
	c.reading.Lock()
	defer c.reading.Unlock()
	send := c.codec.Hush(note)
	c.guard.forgetReplies()
	c.outbox.DropSpeech()
	if c.chat != nil {
		c.outbox.Rewrite(c.chat.withoutVoice)
		return send
	}
	c.outbox.Rewrite(func(raw []byte) []byte { return voice.Withhold(raw, note) })
	return send
}

// forgetReplies drops what the model said and nobody judged yet: it will not
// be delivered.
func (g *voiceGuard) forgetReplies() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for s, h := range g.held {
		if s == voice.Caller || h.call || g.said[s] == nil {
			continue
		}
		h.waiting = nil
		h.scanned, h.judged = g.said[s].Length(), g.said[s].Length()
		delete(g.child.pending, s)
		delete(g.child.prior, s)
	}
	g.child.replies = nil
}

// childOutcome adds what judging took to the call's event and returns how
// Child Safety left it.
func (g *voiceGuard) childOutcome(e *store.UsageEvent) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.child == nil {
		return ""
	}
	e.ClassifierCalls += g.child.calls
	e.ClassifierMs += int(g.child.spent.Milliseconds())
	return g.child.outcome
}

// tellGuardian is the notice for the child's administrators, nil for none.
func (g *voiceGuard) tellGuardian() *familyNotice {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.child == nil {
		return nil
	}
	return g.child.notice
}

// notice is what to tell the child's administrators about the call, nil for
// nothing. In Chat it names the turns, which the chat model may have been
// asked about, too.
func (c *voiceCall) notice() *familyNotice {
	n := c.guard.tellGuardian()
	if n == nil || c.chat == nil {
		return n
	}
	about := *n
	about.said = &saidInCall{told: &c.chat.told}
	c.guard.mu.Lock()
	found := c.guard.child.found
	c.guard.mu.Unlock()
	c.chat.mu.Lock()
	defer c.chat.mu.Unlock()
	for _, at := range found {
		about.said.turns = append(about.said.turns, c.chat.log.callerTurns(at[0], at[1])...)
	}
	if len(found) == 0 {
		about.said.turns = []int{0}
	}
	return &about
}

// childError is what a child is told when Child Safety ends a call.
func childError(v *voiceVerdict) *APIError {
	switch {
	case v.failed:
		return errFamily(familyUnavailableNotice)
	case v.child == secgw.FamilySupport:
		return errFamily(FamilySupportMessage)
	case v.reply:
		return errFamily(familyReplyStopNotice)
	}
	return errFamily(familyBlockedNotice)
}
