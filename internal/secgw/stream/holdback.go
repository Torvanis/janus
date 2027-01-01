// Package stream implements the hold-back buffer for streaming egress.
//
// The scan unit is NOT the SSE frame: a delta carries a handful of
// characters and "AKIA" arrives as "AK" + "IA". Holdback keeps a separate
// reassembled plaintext buffer per choice index (and per tool-call index)
// and scans that, while the frames themselves queue for release. Frames are
// the transport; the text is the subject.
//
// HoldBytes is the entire protection: anything already released is
// unrecoverable. Overlap must be at least the longest match any active rule
// can produce, or a match straddling two scan passes escapes; the engine
// supplies it from the compiled rule set rather than a constant.
package stream

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/secgw/jsontext"
)

// Match is a detector hit on a channel's accumulated text.
type Match struct {
	Offset, Length int
	// Until is where the text ends that the match needed, when that is
	// behind it; 0 otherwise. Until then it could not be found.
	Until       int
	Replacement string
	Block       bool // true → cut the stream; false → redact in place
	Observe     bool // true → report only; the text is neither cut nor rewritten
	// Tag carries whatever the scanner needs to recognize this match when
	// it comes back in FeedResult.Matches (the engine keeps the violation).
	Tag any
}

// Scanner is what Holdback calls on newly accumulated text. It receives the
// channel's full accumulated text (of tool-call arguments with the escapes of
// their strings decoded) and the offset from which new content begins (minus
// overlap, unless Holdback.LooksBack), and returns matches with offsets into
// the full text. The scanner decides block vs redact per match.
type Scanner func(channel string, full string, from int) []Match

// end is how far the text has to go for the match to be found.
func (m Match) end() int { return max(m.Offset+m.Length, m.Until) }

// frame is one stream frame with the text deltas it contributed.
type frame struct {
	event
	deltas []delta
}

// delta is one text contribution of a frame to a channel.
type delta struct {
	channel string
	start   int // offset into the channel's accumulated text
	length  int
	text    *jsontext.Text // the string to rewrite, nil for the whole payload
}

// channel is the accumulated text of one stream channel.
type channel struct {
	buf []byte
	// was is the text as it came, once something in buf was redacted: a
	// longer match that begins in the same words is still found. nil before.
	was []byte
	// args reads buf when it is JSON (tool-call arguments); nil otherwise.
	// scannedTo and atEnd count in the text it gives, everything else in buf.
	args        *jsontext.Unescaper
	group       string
	json        bool
	repeats     bool
	scannedTo   int
	released    int // bytes of this channel already released to the client
	dirtyRanges ranges
	// undecided is where the earliest match starts that touches the end of
	// the text and that the next words may still undo ("blue" of
	// "blueberry"), -1 when there is none. Nothing from there on is
	// released. waiting says there is one at all, also of a check that only
	// observes.
	undecided int
	waiting   bool
	// atEnd are the matches already acted on that touch the end of the
	// scanned text: the next scan finds them again.
	atEnd []Match
	// recent are the places of the matches acted on near the end of the text.
	recent ranges
	// closedTo is the end of the text when another channel of the same
	// answer took over: all of it may be released. since is how much the
	// others have grown since this one last did.
	closedTo, since int
	// ended says the provider gave the reason why the answer ended.
	ended bool
}

// text is what the checks search.
func (ch *channel) text() string {
	if ch.args != nil {
		return string(ch.args.Text)
	}
	if ch.was != nil {
		return string(ch.was)
	}
	return string(ch.buf)
}

// source is m with its place in buf.
func (ch *channel) source(m Match) Match {
	if ch.args != nil {
		m.Offset, m.Length = ch.args.Span(m.Offset, m.Length)
	}
	return m
}

// Holdback buffers frames and releases them once their text is older than
// HoldBytes and has been scanned clean.
type Holdback struct {
	HoldBytes int
	Overlap   int
	Scan      Scanner
	// LooksBack says Scan itself looks back as far as each of its checks
	// needs, so it is told where the new text begins. Without it every check
	// reads again as much as the one with the longest match.
	LooksBack bool
	// ScanValue is Scan for a text that is complete in its frame, with what
	// stands around it there. Optional.
	ScanValue func(value, before, after string) []Match

	pending  []frame
	channels map[string]*channel
	// open are the channels with text that may still be held, oldest first.
	open []string
	cut  bool
	// reported is the matched text already reported from the deltas, so a
	// frame that repeats the whole text does not report it a second time.
	reported map[string]bool
	// clean are short complete texts already scanned without a match: the
	// same few come with every frame.
	clean map[string]bool
	// Released is the count of bytes handed back by Feed/Flush.
	Released int64
	// Unread reports that part of the stream was not text and was passed on
	// unread (sound, a picture).
	Unread bool
}

// New builds a Holdback.
func New(holdBytes, overlap int, scan Scanner) *Holdback {
	if holdBytes < 0 {
		holdBytes = 0
	}
	if overlap < 0 {
		overlap = 0
	}
	return &Holdback{HoldBytes: holdBytes, Overlap: overlap, Scan: scan, channels: map[string]*channel{},
		reported: map[string]bool{}, clean: map[string]bool{}}
}

// Result is what Feed and Finish return.
type Result struct {
	// Release are frames safe to write to the client, in order.
	Release [][]byte
	// Cut reports that a blocking match was found. The pending queue has
	// been dropped (never returned) and no further frames will be released.
	Cut bool
	// Blocked is the first blocking match, for the audit row.
	Blocked *Match
	// Redactions counts spans rewritten in this call.
	Redactions int
	// Matches lists every match found in this call (blocking or not).
	Matches []Match
}

// Feed accepts transformed stream output: a frame, one line of a frame, or
// several frames.
func (h *Holdback) Feed(raw []byte) Result {
	if h.cut {
		return Result{Cut: true}
	}
	res := Result{}
	for _, e := range readEvents(raw) {
		if h.feed(e, &res); h.cut {
			res.Release = nil
			return res
		}
	}
	res.Release = h.releaseReady(false)
	return res
}

func (h *Holdback) feed(e event, res *Result) {
	f := frame{event: e}
	h.Unread = h.Unread || e.unread
	grown, all := map[string]int{}, 0 // by group, and together
	touched := map[string]bool{}
	var names []string
	for _, p := range e.pieces {
		if p.channel == "" {
			continue
		}
		h.append(&f, p)
		grown[p.group] += len(p.value)
		all += len(p.value)
		if !touched[p.channel] {
			touched[p.channel] = true
			names = append(names, p.channel)
		}
	}
	// A frame with no text delta (keepalive, [DONE], the blank line that
	// terminates an SSE event, a usage-only chunk) has nothing to scan,
	// but it must not overtake frames queued ahead of it: releasing the
	// "\n" terminator before its "data:" line would corrupt the stream,
	// and releasing [DONE] early would end it. releaseReady handles it in
	// order: a delta-less frame is ready whenever everything before it is.
	h.pending = append(h.pending, f)
	for _, name := range names {
		if h.scan(name, false, res); h.cut {
			return
		}
	}
	// A frame that repeats finished text (the Responses API sends the whole
	// text again when a part, an item and the response end) is checked as it
	// stands: the deltas it repeats were redacted on their way out, and this
	// copy must not undo that.
	for _, p := range e.pieces {
		if p.channel == "" {
			if h.scanWhole(e.doc, p, res); h.cut {
				return
			}
		}
	}
	// Once the other channels of an answer have grown by the hold window
	// since this one last did, it is taken as finished (reasoning, when the
	// answer has begun): what it holds is decided and may leave, so it does
	// not hold back everything after it. For an answer that has ended the
	// growth of the other answers counts too. It is not closed at once: some
	// providers name a reason in every frame.
	open := h.open[:0]
	for _, name := range h.open {
		ch := h.channels[name]
		ch.ended = ch.ended || slices.Contains(e.ended, ch.group)
		more := grown[ch.group]
		if ch.ended {
			more = all
		}
		if ch.since += more; touched[name] {
			ch.since = 0
		} else if more > 0 && ch.since >= h.HoldBytes {
			if h.scan(name, true, res); h.cut {
				return
			}
			ch.closedTo = len(ch.buf)
			continue
		}
		open = append(open, name)
	}
	h.open = open
}

// Flush is Finish for a caller that only wants the frames. A match in the
// last words that the stream was still waiting on is acted on, but not
// reported: use Finish to learn of it.
func (h *Holdback) Flush() [][]byte { return h.Finish().Release }

// Finish ends the stream: the last words are decided as they stand, and
// everything pending is released unless they are blocked.
func (h *Holdback) Finish() Result {
	res := Result{Cut: h.cut}
	if h.cut {
		return res
	}
	for _, name := range h.open {
		if h.scan(name, true, &res); h.cut {
			return res
		}
	}
	res.Release = h.releaseReady(true)
	return res
}

// scan searches the new text of a channel and acts on what it finds. final
// says no more text is coming, so the end of the text is the end of a word.
func (h *Holdback) scan(name string, final bool, res *Result) {
	ch := h.channels[name]
	if final && !ch.waiting {
		return // the end of the text decides nothing
	}
	full := ch.text()
	from := ch.scannedTo
	if !h.LooksBack {
		// A little further back than the longest match, so the scan sees
		// what stands before one and does not take the cut for the start
		// of a word.
		from = max(from-h.Overlap-utf8.UTFMax, 0)
	}
	matches := h.Scan(name, full, from)
	prev, atEnd := ch.scannedTo, ch.atEnd
	ch.scannedTo, ch.undecided, ch.waiting, ch.atEnd = len(full), -1, false, nil
	for i := range matches {
		m := matches[i]
		end := m.end()
		// The overlap window is rescanned so a term split across frames is
		// caught. A match that ends inside it was already acted on by the
		// previous scan. The exception is a number that the beginning of
		// the next one hid from the previous scan.
		if end < prev && (!inNextNumber(full[end:prev]) || ch.recent.overlaps(m.Offset, m.Offset+m.Length)) {
			continue
		}
		if end == prev && contains(atEnd, m) {
			if end == len(full) {
				ch.atEnd = append(ch.atEnd, m)
			}
			continue
		}
		if end == len(full) {
			if !final && !h.decided(name, full, from, m) {
				ch.waiting = true
				if at := ch.source(m).Offset; !m.Observe && (ch.undecided < 0 || at < ch.undecided) {
					ch.undecided = at
				}
				continue
			}
			ch.atEnd = append(ch.atEnd, m)
		}
		// A redacted match that has only grown is one finding.
		grew := !m.Block && !m.Observe && slices.ContainsFunc(ch.recent, func(r span) bool { return r.a == m.Offset && r.b < m.Offset+m.Length })
		ch.recent = append(slices.DeleteFunc(ch.recent, func(r span) bool { return r.b < prev-maxNextNumber }), span{m.Offset, m.Offset + m.Length})
		found := full[max(m.Offset, 0):min(m.Offset+m.Length, len(full))]
		m = ch.source(m)
		if !grew && (!ch.repeats || !h.reported[found]) {
			res.Matches = append(res.Matches, m)
			if !m.Block && !m.Observe {
				res.Redactions++
			}
		}
		h.reported[found] = true
		switch {
		case m.Block:
			h.stop(&m, res)
			return
		case !m.Observe:
			h.redact(ch, m)
		}
	}
}

// maxNextNumber is how much of a following number can hide the one before it:
// a separator and what is left of 19 digits, or a date.
const maxNextNumber = 16

// inNextNumber reports whether what followed a match when it was scanned last
// was the beginning of another number and nothing else. A card number is not
// told from the two of them together until more of the second has arrived.
func inNextNumber(after string) bool {
	return len(after) > 1 && len(after) <= maxNextNumber && (after[0] == ' ' || after[0] == '-') && strings.Trim(after, "0123456789 -/") == ""
}

// decided reports whether a match that touches the end of the text stands
// whatever comes next. A block needs only that something is still found
// there; a rewrite also needs to know where it ends. A match longer than any
// rule is meant to produce is not waited for.
func (h *Holdback) decided(name, full string, from int, m Match) bool {
	if m.Length > max(h.Overlap, h.HoldBytes) {
		return true
	}
	for _, next := range []string{"x", "0"} {
		found := false
		for _, n := range h.Scan(name, full+next, from) {
			if n.Offset == m.Offset && n.Replacement == m.Replacement && n.Block == m.Block && n.Observe == m.Observe && (m.Block || n.Length == m.Length) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func contains(list []Match, m Match) bool {
	for _, x := range list {
		if x.Offset == m.Offset && x.Length == m.Length && x.Replacement == m.Replacement && x.Block == m.Block && x.Observe == m.Observe {
			return true
		}
	}
	return false
}

// stop cuts the stream: nothing held is ever released.
func (h *Holdback) stop(m *Match, res *Result) {
	h.cut = true
	h.pending = nil
	res.Cut = true
	res.Blocked = m
}

func (h *Holdback) releaseReady(all bool) [][]byte {
	var out [][]byte
	n := 0
	for i, f := range h.pending {
		if !all {
			// A line that names a data line leaves together with it.
			for f.lead && i < len(h.pending)-1 {
				i++
				f = h.pending[i]
			}
			if f.lead || !h.ready(f) {
				break
			}
		}
		f = h.pending[n]
		out = append(out, h.render(f))
		for _, d := range f.deltas {
			ch := h.channels[d.channel]
			ch.released = max(ch.released, d.start+d.length)
		}
		n++
	}
	h.pending = h.pending[n:]
	for _, b := range out {
		h.Released += int64(len(b))
	}
	return out
}

// ready reports that every delta of a frame ends at least HoldBytes before
// the end of its channel (or its channel is finished), and before any match
// still undecided.
func (h *Holdback) ready(f frame) bool {
	for _, d := range f.deltas {
		ch := h.channels[d.channel]
		limit := max(len(ch.buf)-h.HoldBytes, ch.closedTo)
		if ch.undecided >= 0 {
			limit = min(limit, ch.undecided)
		}
		if d.start+d.length > limit {
			return false
		}
	}
	return true
}

// render re-serialises a frame with any redactions applied to its text.
func (h *Holdback) render(f frame) []byte {
	var plain []byte
	for _, d := range f.deltas {
		ch := h.channels[d.channel]
		if !ch.dirtyRanges.overlaps(d.start, d.start+d.length) {
			continue
		}
		// A character of a marker that two frames share goes to the second.
		text := string(ch.buf[runeStart(ch.buf, d.start):runeStart(ch.buf, d.start+d.length)])
		if d.text == nil {
			plain = []byte(text)
			continue
		}
		f.doc.Set(d.text, text)
	}
	switch {
	case plain != nil:
	case f.doc != nil && f.doc.Changed():
		// Marshal fails only on a string that cannot be encoded, and there
		// is none; the frame must not leave as it came all the same.
		plain, _ = f.doc.Marshal()
	default:
		return f.raw
	}
	return append(append(append([]byte{}, f.prefix...), plain...), f.suffix...)
}

func runeStart(buf []byte, at int) int {
	for at > 0 && at < len(buf) && !utf8.RuneStart(buf[at]) {
		at--
	}
	return at
}

type span struct{ a, b int }

type ranges []span

func (r ranges) overlaps(a, b int) bool {
	for _, x := range r {
		if a < x.b && x.a < b {
			return true
		}
	}
	return false
}

// redact replaces a span in the channel buffer with its replacement. Because
// replacement length differs from span length, every later delta's start
// must shift; we keep delta starts stable by padding/truncating the
// replacement to the span length. A redaction marker like
// "[REDACTED:aws-key]" is truncated or right-padded with spaces to fit. In a
// JSON text (tool-call arguments) the text stays JSON.
func (h *Holdback) redact(ch *channel, m Match) {
	if m.Offset < 0 || m.Offset+m.Length > len(ch.buf) {
		return
	}
	spans := []jsontext.Scalar{{Start: m.Offset, End: m.Offset + m.Length}}
	isJSON := ch.json && jsontext.IsContainer(string(ch.buf[:min(len(ch.buf), 64)]))
	if isJSON {
		if parts := jsontext.Scalars(string(ch.buf), m.Offset, m.Offset+m.Length); len(parts) > 0 {
			spans = parts
		}
	}
	for _, s := range spans {
		// What has already left cannot be rewritten; this only happens when
		// Overlap or HoldBytes is less than the match length.
		if s.Start = max(s.Start, ch.released); s.Start >= s.End {
			continue
		}
		if ch.was == nil && ch.args == nil {
			ch.was = slices.Clone(ch.buf)
		}
		copy(ch.buf[s.Start:], jsontext.Fit(m.Replacement, s.End-s.Start, isJSON, s.InString))
		ch.dirtyRanges = append(ch.dirtyRanges, span{s.Start, s.End})
	}
}

// scanWhole checks a text that is complete in its frame. A blocking match
// cuts the stream; a redact match is rewritten in the frame; a match is
// reported unless the deltas already reported the same text.
func (h *Holdback) scanWhole(doc *jsontext.Doc, p piece, res *Result) {
	if h.clean[p.value] {
		return
	}
	// Finished tool-call arguments are JSON, like their pieces.
	value, args := p.value, jsontext.Unescape(p.value, false)
	if args != nil {
		value = string(args.Text)
	}
	var matches []Match
	if h.ScanValue != nil {
		before, after := doc.Around(p.text, aroundValue)
		matches = h.ScanValue(value, before, after)
	} else {
		matches = h.Scan("frame", value, 0)
	}
	if len(matches) == 0 {
		// A long number may be told by what stands around it.
		if !longNumber(p.value) && len(p.value) <= maxClean && len(h.clean) < maxClean {
			h.clean[p.value] = true
		}
		return
	}
	var edits []jsontext.Edit
	for i := range matches {
		if p.fixed && !matches[i].Observe {
			matches[i].Block = true
		}
		m := matches[i]
		if m.Offset < 0 || m.Offset+m.Length > len(value) {
			continue
		}
		found := value[m.Offset : m.Offset+m.Length]
		if args != nil {
			m.Offset, m.Length = args.Span(m.Offset, m.Length)
		}
		if m.Block || !h.reported[found] {
			res.Matches = append(res.Matches, m)
			if !m.Block && !m.Observe {
				// The deltas this repeats were counted when they were
				// redacted; a first sighting is counted here.
				res.Redactions++
			}
			h.reported[found] = true
		}
		switch {
		case m.Block:
			h.stop(&m, res)
			return
		case !m.Observe:
			edits = append(edits, jsontext.Edit{Start: m.Offset, End: m.Offset + m.Length, Marker: m.Replacement})
		}
	}
	doc.Set(p.text, jsontext.Redact(p.value, edits))
}

// aroundValue is how much of the frame on each side of a value is shown to the
// checks.
const aroundValue = 80

// longNumber reports ten digits or more in a row.
func longNumber(s string) bool {
	run := 0
	for i := 0; i < len(s) && run < 10; i++ {
		if run++; s[i] < '0' || s[i] > '9' {
			run = 0
		}
	}
	return run >= 10
}

// maxClean bounds the clean set, and the length of a text in it.
const maxClean = 256

func (h *Holdback) append(f *frame, p piece) {
	ch := h.channels[p.channel]
	if ch == nil {
		ch = &channel{group: p.group, json: p.json, repeats: p.repeats, undecided: -1}
		if p.json {
			ch.args = &jsontext.Unescaper{}
		}
		h.channels[p.channel] = ch
	}
	if len(ch.buf) == ch.closedTo {
		h.open = append(h.open, p.channel) // new, or going on after it was finished
	}
	f.deltas = append(f.deltas, delta{channel: p.channel, start: len(ch.buf), length: len(p.value), text: p.text})
	ch.buf = append(ch.buf, p.value...)
	if ch.was != nil {
		ch.was = append(ch.was, p.value...)
	}
	if ch.args != nil {
		ch.args.Write(p.value)
	}
}
