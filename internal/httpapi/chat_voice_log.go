package httpapi

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/voice"
)

// spokenLog is a voice call as a conversation: who said what, in turns, and
// how much of what the voice said was heard. Providers send words, not turns,
// and both sides can talk at once; the rules below sort the words by when
// they were said, not by when they came.
type spokenLog struct {
	turns []*spokenTurn
	n     int
	// lag is how far behind its transcript the voice is (Dialogue.SpeechLag).
	lag int64
	// streamed is how much speech was sent to the browser, in ms.
	streamed int64
	played   playedSpans
}

const (
	// callerPause and voicePause are how long a speaker may be silent, in
	// ms, and still be saying the same thing after the other one began.
	callerPause = 1500
	voicePause  = 1000
)

type spokenWords struct {
	text       string
	start, end int64
	item       string
}

// spokenTurn is what one side said until the other one's turn.
type spokenTurn struct {
	n      int
	caller bool
	// item is the provider's id of the utterance, where it has one, and
	// waiting is set while its transcript is still to come.
	item    string
	itemAt  int64
	waiting bool
	words   []spokenWords
	// place is where the turn begins and ends in all that was transcribed
	// of its speaker (voice.Transcript.Place).
	place [2]int
	began time.Time
	last  time.Time
	// asked is how many of the caller's words an answer was asked for.
	asked int
	// reply is the chat message that answers the turn (a caller's turn
	// the voice model delegated).
	reply string
	// dropped is set when the person spoke on before that was finished.
	dropped bool
	// speaksFor is set on the voice's words that answer a question asked
	// before the caller's last turn.
	speaksFor *spokenTurn
	// guessed is set while a caller's turn holds the question as the voice
	// model put it, because its transcript did not come.
	guessed bool
	// delegation is what the voice model asked with, about this turn, and
	// again how often it asked the same once more.
	delegation string
	again      int
	// talkedOver is where the voice was, in ms, when the person began to
	// talk over it; 0 when nobody did.
	talkedOver int64

	// What is stored (only the call's worker touches these).
	id      string
	content string
	spoken  string
	indexed bool
}

// hasWords reports whether a fragment says anything: providers also send
// spaces and punctuation on their own.
func hasWords(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}

// startsUtterance tells a new utterance from the rest of a word that was said
// slowly: it begins with a capital or, in scripts without them, follows a
// punctuation mark.
func startsUtterance(before, next string) bool {
	last, _ := utf8.DecodeLastRuneInString(before)
	r, _ := utf8.DecodeRuneInString(next)
	if unicode.IsSpace(last) || !unicode.IsLetter(r) || unicode.IsLower(r) {
		return false
	}
	return unicode.IsUpper(r) || unicode.IsPunct(last)
}

func (t *spokenTurn) end() int64 {
	for i := len(t.words) - 1; i >= 0; i-- {
		if hasWords(t.words[i].text) {
			return t.words[i].end
		}
	}
	return 0
}

// said counts the fragments that say something.
func (t *spokenTurn) said() int {
	n := 0
	for _, w := range t.words {
		if hasWords(w.text) {
			n++
		}
	}
	return n
}

func (t *spokenTurn) text() string { return joinWords(t.words) }

func joinWords(words []spokenWords) string {
	var b strings.Builder
	for i, w := range words {
		if w.text == " " && i+1 < len(words) && strings.IndexAny(words[i+1].text, ".,?!;:") == 0 {
			continue // GPT-Live sends "called", " ", "?"
		}
		b.WriteString(w.text)
	}
	return strings.TrimSpace(b.String())
}

func (l *spokenLog) lastOf(caller bool) *spokenTurn {
	for i := len(l.turns) - 1; i >= 0; i-- {
		if l.turns[i].caller == caller {
			return l.turns[i]
		}
	}
	return nil
}

func (l *spokenLog) open(caller bool, now time.Time) *spokenTurn {
	l.n++
	t := &spokenTurn{n: l.n, caller: caller, began: now, last: now}
	l.turns = append(l.turns, t)
	return t
}

// utterance keeps the place of something the caller said whose transcript
// comes later than the answer to it.
func (l *spokenLog) utterance(item string, now time.Time) {
	t := l.open(true, now)
	t.item, t.waiting = item, true
}

// add puts words where they belong and returns the turn, nil when they say
// nothing and belong to nothing.
func (l *spokenLog) add(w voice.Transcript, now time.Time) *spokenTurn {
	t := l.turnFor(w, now)
	if t == nil {
		return nil
	}
	if size := len(w.Text); size > 0 {
		// Fragments carry their own spaces, except where GPT-Live begins
		// a new utterance.
		if n := len(t.words); n > 0 && l.lag > 0 && w.StartMs-t.words[n-1].end > 300 && startsUtterance(t.words[n-1].text, w.Text) {
			w.Text = " " + w.Text
		}
		if n := len(t.words); n > 0 && w.Item != t.words[n-1].item && !strings.HasPrefix(w.Text, " ") && !strings.HasSuffix(t.words[n-1].text, " ") {
			w.Text = " " + w.Text // the model said something else in the same turn
		}
		if len(t.words) == 0 {
			t.place[0] = w.Place - size
		}
		t.place[1] = w.Place
		if t.guessed {
			t.guessed, t.words = false, nil
		}
		t.words = append(t.words, spokenWords{text: w.Text, start: w.StartMs, end: w.EndMs, item: w.Item})
		t.last = now
	}
	if w.Final {
		t.waiting = false
	}
	if !t.caller && w.Item != t.item {
		t.item, t.itemAt = w.Item, w.StartMs
	}
	return t
}

// spread places the words of one item over the speech they were said in, by
// their length. Providers that give words no times send them seconds before or
// after the speech; placed like this they are off by a few tenths of a second.
func (t *spokenTurn) spread(item string, from, to int64) {
	var before, mine, after []spokenWords
	size := 0
	for _, w := range t.words {
		switch {
		case w.item == item:
			mine = append(mine, w)
			size += len(w.text)
		case len(mine) == 0:
			before = append(before, w)
		default:
			after = append(after, w)
		}
	}
	if size == 0 || to <= from {
		return
	}
	out, at := before, 0
	for _, w := range mine {
		for _, word := range voice.Words(w.text) {
			start := from + (to-from)*int64(at)/int64(size)
			at += len(word)
			out = append(out, spokenWords{text: word, start: start, end: from + (to-from)*int64(at)/int64(size), item: item})
		}
	}
	t.words = append(out, after...)
}

// callerTurns are the numbers of the caller's turns between two places. Words
// that are in no turn (they came after the end of the call) count as turn 0.
func (l *spokenLog) callerTurns(from, to int) (turns []int) {
	end := 0
	for _, t := range l.turns {
		if !t.caller || len(t.words) == 0 {
			continue
		}
		end = max(end, t.place[1])
		if t.place[0] < to && t.place[1] > from {
			turns = append(turns, t.n)
		}
	}
	if to > end || len(turns) == 0 {
		turns = append(turns, 0)
	}
	return turns
}

func (l *spokenLog) turnFor(w voice.Transcript, now time.Time) *spokenTurn {
	caller := w.Speaker == voice.Caller
	mine := l.lastOf(caller)
	if caller && w.Item != "" {
		for _, t := range l.turns {
			if t.caller && t.item == w.Item {
				return t
			}
		}
		t := l.open(true, now)
		t.item = w.Item
		return t
	}
	if !hasWords(w.Text) {
		return mine
	}
	if about := l.askedWith(w.Answers); !caller && about != nil && about != l.lastOf(true) {
		// The answer to something said before the last turn: it is not
		// what the voice says to that one.
		if mine == nil || mine.speaksFor != about {
			mine = l.open(false, now)
			mine.speaksFor = about
		}
		return mine
	}
	if mine == nil {
		return l.open(caller, now)
	}
	same := mine == l.turns[len(l.turns)-1] && mine.reply == "" && mine.speaksFor == nil
	if !same {
		if w.Item != "" {
			same = mine.item == w.Item
		} else {
			pause := int64(voicePause)
			if caller {
				pause = callerPause
			}
			same = w.StartMs-mine.end() < pause
		}
	}
	if same {
		return mine
	}
	return l.open(caller, now)
}

// question is the caller's turn a delegation is about, or nil when its words
// were already asked about: the voice model sometimes asks twice.
func (l *spokenLog) question() *spokenTurn {
	t := l.lastOf(true)
	if t == nil || t.said() == 0 || t.asked == t.said() {
		return nil
	}
	t.asked = t.said()
	return t
}

// askedBy is the caller's turn a function call of the voice model is about. first
// is false when an answer to it was asked for already: the model may split a
// question, or not like the answer, but the chat model gets all that was said.
func (l *spokenLog) askedBy(d voice.Delegation, now time.Time) (t *spokenTurn, first bool) {
	if t = l.lastOf(true); t == nil {
		t = l.open(true, now) // nobody spoke: the model asks of its own accord
	}
	if t.asked > 0 {
		return t, false
	}
	t.asked, t.delegation = 1, d.ID
	if last := l.lastOf(false); last != nil && last == l.turns[len(l.turns)-1] {
		last.speaksFor = nil // "let me check" belongs to this question
	}
	return t, true
}

func (l *spokenLog) askedWith(delegation string) *spokenTurn {
	if delegation == "" {
		return nil
	}
	for _, t := range l.turns {
		if t.delegation == delegation {
			return t
		}
	}
	return nil
}

// guess puts the question in place of a transcript that did not come.
func (t *spokenTurn) guess(question string) {
	if t.said() == 0 && hasWords(question) {
		t.words, t.guessed = []spokenWords{{text: question}}, true
	}
	t.waiting = false
}

// answers is the message a voice turn speaks for: the reply to the caller's
// turn before it, "" when the voice answered by itself.
func (l *spokenLog) answers(i int) (reply string, dropped bool) {
	if about := l.turns[i].speaksFor; about != nil {
		return about.reply, about.dropped
	}
	for ; i >= 0; i-- {
		if l.turns[i].caller {
			return l.turns[i].reply, l.turns[i].dropped
		}
	}
	return "", false
}

func (l *spokenLog) wasHeard(w spokenWords) bool {
	at := (w.start+w.end)/2 + l.lag
	if l.lag == 0 {
		// A Realtime transcript has no times of its own: a word stands
		// for the speech that came before it.
		at -= 40
	}
	return l.played.covers(at)
}

// heard is what a voice turn said until playback stopped, and whether the
// person cut it short. A remark ("mm-hm") mutes the voice for a moment: words
// it hid stay, as the voice went on after them.
func (l *spokenLog) heard(t *spokenTurn, over bool) (text string, interrupted bool) {
	last := -1
	for i, w := range t.words {
		if hasWords(w.text) && l.wasHeard(w) {
			last = i
		}
	}
	for i := last + 1; i < len(t.words); i++ {
		if hasWords(t.words[i].text) {
			interrupted = over
			break
		}
		last = i // closing punctuation
	}
	// The voice may just finish its word after it was talked over.
	if left := t.end() + l.lag - t.talkedOver; t.talkedOver > 0 && left > 0 && left < 2000 {
		interrupted = true
	}
	return joinWords(t.words[:last+1]), interrupted
}

// forgetUnheard drops the voice's last words that were not played.
func (l *spokenLog) forgetUnheard() {
	t := l.lastOf(false)
	if t == nil {
		return
	}
	n := len(t.words)
	for n > 0 && !l.wasHeard(t.words[n-1]) {
		n--
	}
	t.words = t.words[:n]
}

// playedSpans are the parts of the stream of speech the browser played, in
// ms. It plays forward, so they come in order.
type playedSpans [][2]int64

// add notes that [from, to) was played.
func (p *playedSpans) add(from, to int64) {
	if from < 0 || to <= from {
		return
	}
	if n := len(*p); n > 0 {
		last := &(*p)[n-1]
		if from < last[0] {
			return
		}
		if from <= last[1]+5 {
			last[1] = max(last[1], to)
			return
		}
	}
	if len(*p) < 20_000 {
		*p = append(*p, [2]int64{from, to})
	}
}

func (p playedSpans) covers(at int64) bool {
	for i := len(p) - 1; i >= 0; i-- {
		if at >= p[i][0] {
			return at < p[i][1]
		}
	}
	return false
}

// --- text for the voice ------------------------------------------------------

// speechTokens estimates tokens on the safe side: letters outside ASCII can
// take one each.
func speechTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	return ascii/3 + other + 1
}

// maxSpokenTokens is the most one update to the voice may hold. GPT-Live
// takes 500.
const maxSpokenTokens = 420

// speechPieces cuts text into updates, at paragraphs, sentences or words.
func speechPieces(text string) []string {
	var out []string
	for text = strings.TrimSpace(text); text != ""; {
		if speechTokens(text) <= maxSpokenTokens {
			return append(out, text)
		}
		end := 0
		for i := range text {
			if speechTokens(text[:i]) > maxSpokenTokens {
				break
			}
			end = i
		}
		cut := end
		for _, sep := range []string{"\n\n", ". ", "\n", " "} {
			if i := strings.LastIndex(text[:end], sep); i > end/3 {
				cut = i + len(sep)
				break
			}
		}
		out = append(out, strings.TrimSpace(text[:cut]))
		text = strings.TrimSpace(text[cut:])
	}
	return out
}

// firstParagraph is the text up to the first blank line, once there is one.
func firstParagraph(s string) (string, bool) {
	body := strings.TrimLeft(s, " \n\r\t")
	i := strings.Index(body, "\n\n")
	if i <= 0 {
		return "", false
	}
	return body[:i], true
}
