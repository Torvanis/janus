package voice

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Sentences turns a reply that is still being written into what a voice can
// say, a sentence at a time. Code, tables, pictures, formulas and addresses
// are left out: they are read in the chat. Markdown marks go, their text stays.
type Sentences struct {
	// Pauses adds a full stop to headings and points of a list, for whoever
	// puts several pieces together.
	Pauses bool

	rest    string // not yet said
	fence   string // the mark that ends the code block being skipped
	formula string // the mark that ends the formula being skipped
	short   string // too short to be said alone
	breaks  bool   // the piece just cut ends its line
	pause   bool   // short does
	said    int
}

const (
	// shortest is what is worth a request of its own: "Yes." waits for the
	// sentence after it.
	shortest = 8
	// clause is where the first sentence may be cut at a comma or before an
	// "and", so that a long one does not keep the person waiting, and
	// longest where any is (Length). Some speech models take 200 letters at a
	// time, and a short sentence may go before it.
	clause  = 36
	longest = 190
)

// Add takes more of the reply and returns the sentences it completes.
func (s *Sentences) Add(text string) []string {
	s.rest += text
	return s.take(false)
}

// End returns what is left once the reply is complete.
func (s *Sentences) End() []string {
	out := s.take(true)
	if s.short != "" {
		out = append(out, s.short)
		s.short = ""
	}
	return out
}

func (s *Sentences) take(over bool) (out []string) {
	for {
		piece, more := s.next(over)
		if !more {
			return out
		}
		piece = Speakable(piece)
		if !strings.ContainsFunc(piece, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			continue
		}
		if s.short != "" {
			if s.pause {
				s.short = Pausing(s.short)
			}
			piece, s.short = s.short+" "+piece, ""
		}
		if n := utf8.RuneCountInString(piece); n < shortest && !wide(piece) {
			s.short, s.pause = piece, s.breaks
			continue
		}
		if s.Pauses && s.breaks {
			piece = Pausing(piece)
		}
		s.said++
		out = append(out, piece)
	}
}

// next cuts the next piece of prose off the reply. more is false when there is
// none until more text comes.
func (s *Sentences) next(over bool) (piece string, more bool) {
	if s.fence != "" {
		return "", s.skipTo(s.fence, over)
	}
	if s.formula != "" {
		return "", s.skipFormula(over)
	}
	s.rest = strings.TrimLeft(s.rest, " \t\r\n")
	if s.rest == "" {
		return "", false
	}
	line, ended := s.rest, over
	if i := strings.IndexByte(s.rest, '\n'); i >= 0 {
		line, ended = s.rest[:i], true
	}
	switch {
	case strings.HasPrefix(line, "```"), strings.HasPrefix(line, "~~~"):
		if !ended {
			return "", false // the rest of the line names the language
		}
		// All of its marks: a longer fence can hold a shorter one.
		s.fence = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
		s.rest = s.rest[len(line):]
		return "", true
	case !ended && (strings.Trim(line, "`") == "" || strings.Trim(line, "~") == "" || line == "$"):
		return "", false // may become one
	case strings.HasPrefix(line, `\[`):
		s.formula, s.rest = `\]`, s.rest[2:]
		return "", true
	case strings.HasPrefix(line, "$$") && !ended:
		return "", false // the rest of the line says whether it is a formula
	case strings.HasPrefix(line, "$$") && opensFormula(line[2:]):
		s.formula, s.rest = "$$", s.rest[2:]
		return "", true
	case strings.HasPrefix(line, "|"), rule(line):
		if !ended {
			return "", false
		}
		s.rest = s.rest[len(line):] // a table, or a line across the page
		return "", true
	}
	first := s.said == 0 && s.short == ""
	s.breaks = false
	if end := sentenceIn(line, ended, first); end > 0 {
		piece, s.rest = line[:end], s.rest[end:]
		return piece, true
	}
	if ended {
		s.rest, s.breaks = s.rest[len(line):], true
		return line, true
	}
	return "", false
}

func (s *Sentences) skipTo(fence string, over bool) bool {
	for {
		s.rest = strings.TrimLeft(s.rest, " \t\r\n")
		i := strings.IndexByte(s.rest, '\n')
		line := s.rest
		if i >= 0 {
			line = s.rest[:i]
		}
		if strings.HasPrefix(line, fence) {
			if i < 0 && !over {
				return false
			}
			s.fence, s.rest = "", s.rest[len(line):]
			return true
		}
		if i < 0 {
			if over {
				s.rest, s.fence = "", ""
			}
			return false
		}
		s.rest = s.rest[i:]
	}
}

// opensFormula tells a formula, by what follows its $$ on the line, from a
// price range: "$$ Trattoria Roma, near the river."
func opensFormula(after string) bool {
	return !strings.Contains(after, "$$$") && !strings.HasPrefix(after, "$") &&
		(strings.TrimSpace(after) == "" || strings.Contains(after, "$$") || strings.ContainsAny(after, `\^_{}=`))
}

func (s *Sentences) skipFormula(over bool) bool {
	if i := strings.Index(s.rest, s.formula); i >= 0 {
		s.rest, s.formula = s.rest[i+2:], ""
		return true
	}
	if !over {
		return false
	}
	// It never ends. What comes after an empty line is not part of it.
	_, s.rest, _ = strings.Cut(s.rest, "\n\n")
	s.formula = ""
	return s.rest != ""
}

func rule(line string) bool {
	line = strings.TrimSpace(line)
	return len(line) >= 3 && (strings.Trim(line, "- ") == "" || strings.Trim(line, "* ") == "" || strings.Trim(line, "_ ") == "" || strings.Trim(line, "= ") == "")
}

// abbreviations end with a full stop that ends no sentence. Lower case,
// without the stop; the ones of the languages speech models know best.
var abbreviations = map[string]bool{}

func init() {
	for _, a := range strings.Fields(`mr mrs ms dr prof st vs etc e.g i.e no approx inc ltd jr sr fig vol pp ed gen col sgt capt rev hon dept est
		z.b bzw ca nr usw u.a d.h ggf evtl inkl zzgl str hr fr sog bspw vgl abs
		p.ej ej sra srta dra ud uds av pág núm aprox
		m mme mlle mm c.-à-d env tél
		sig ecc es dott ing pag
		exmo exma pg séc
		bijv enz dhr mevr
		np tzn ul dr hab`) {
		abbreviations[a] = true
	}
}

// brackets follows the round and square brackets of a line. A cut inside a
// pair would leave half a link or half a list of sources, which nothing
// recognizes any more, so that it would be read aloud.
type bracketsOpen struct {
	open []byte // '(', '[', or 'a' for the address of a link
	from int    // where the outermost one begins, with the name of a link
}

func (o *bracketsOpen) see(line string, at int, r rune) {
	if len(o.open) == 0 && (r == '[' || r == '(' && !strings.HasSuffix(line[:at], "]")) {
		o.from = at
	}
	switch n := len(o.open); {
	case r == '[':
		o.open = append(o.open, '[')
	case r == '(' && strings.HasSuffix(line[:at], "]"):
		o.open = append(o.open, 'a')
	case r == '(':
		o.open = append(o.open, '(')
	case n > 0 && (r == ']' && o.open[n-1] == '[' || r == ')' && o.open[n-1] != '['):
		o.open = o.open[:n-1]
	}
}

const (
	// longestLink is how much of a line may be in brackets that do not close.
	longestLink = 4000
	// longestList is longest inside brackets with links in them: they are
	// sources most of the time, which are left out.
	longestList = 260
)

// sentenceIn is where the first sentence of line ends, 0 when it does not yet.
// ended says that nothing more is added to the line.
func sentenceIn(line string, ended, first bool) int {
	comma, space, within := 0, 0, 0
	var in bracketsOpen
	runes, outside := 0, 0 // outside: before the outermost bracket
	for i, r := range line {
		next := i + utf8.RuneLen(r)
		was := len(in.open)
		if in.see(line, i, r); was == 0 {
			outside = runes
		} else if len(in.open) == 0 && source.MatchString(line[in.from:next]) {
			runes = outside // nobody hears a list of sources either
		}
		if slices.Contains(in.open, 'a') && next-in.from < longestLink {
			continue // nobody hears an address
		}
		runes += weight(r)
		inside := len(in.open) > 0 || r == ']' && strings.HasPrefix(line[next:], "(")
		if inside && strings.ContainsRune(".!?…。！？", r) {
			// "(It is old.)" ends with its bracket.
			after := bracketsOpen{open: slices.Clone(in.open)}
			for at, c := range line[next:closing(line, next)] {
				after.see(line, next+at, c)
			}
			inside = len(after.open) > 0
		}
		switch {
		case inside:
			if r == ' ' && !strings.Contains(line[in.from:next], "[") {
				within = next
			}
		case strings.ContainsRune("。！？｡", r):
			return closing(line, next)
		case strings.ContainsRune(".!?…؟۔।॥։", r):
			end := closing(line, next)
			if end == len(line) {
				if ended {
					return end
				}
				return 0 // what follows decides
			}
			after, _ := utf8.DecodeRuneInString(line[end:])
			if !unicode.IsSpace(after) {
				continue
			}
			rest := strings.TrimLeft(line[end:], " \t*_\"'“”«»([")
			if rest == "" && !ended && strings.Count(line, "«") > strings.Count(line[:end], "»") {
				return 0
			}
			if r == '.' {
				if rest == "" && !ended {
					return 0
				}
				if abbreviated(line[:i]) || lowerFirst(rest) {
					continue
				}
			}
			return end
		case strings.ContainsRune(",;:–—،؛", r):
			if after, _ := utf8.DecodeRuneInString(line[next:]); unicode.IsSpace(after) {
				comma = next
				if first && runes >= clause {
					return next
				}
			}
		case strings.ContainsRune("，；：、", r):
			comma = next
			if first && runes >= clause {
				return next
			}
		case r == ' ':
			if space = next; first && runes >= clause && joins(line[next:]) {
				return next
			}
		}
		if runes >= longest && (runes >= longestList || !inside || !strings.Contains(line[in.from:next], "[")) {
			switch {
			case comma > next/3:
				return comma
			case space > 0:
				return space
			case within > 0:
				return within
			case !inside, next-in.from >= longestLink:
				return next
			}
		}
	}
	return 0
}

// joins reports whether text goes on with a word that begins a new thought,
// where a speaker can take a breath.
func joins(text string) bool {
	word, _, whole := strings.Cut(text, " ")
	return whole && slices.Contains(strings.Fields("and but because while und aber weil et mais y pero porque e ma mas en maar"), word)
}

// closing moves past the marks that close what a sentence was in, and repeated
// stops.
func closing(line string, at int) int {
	for at < len(line) {
		// French puts a space before the mark.
		if rest := strings.TrimLeft(line[at:], " \u00a0\u202f"); strings.HasPrefix(rest, "»") {
			at = len(line) - len(rest) + len("»")
			continue
		}
		r, n := utf8.DecodeRuneInString(line[at:])
		if !strings.ContainsRune(".!?…\"'”’»)]*_`」』）。！？", r) {
			break
		}
		at += n
	}
	return at
}

// abbreviated reports whether the full stop after s ends no sentence: after a
// known short form, an initial, or a number that counts ("3. May", "1. Do").
func abbreviated(s string) bool {
	word := s[strings.LastIndexAny(s, " \t(\"'“«*_[")+1:]
	if word == "" {
		return true
	}
	if n := utf8.RuneCountInString(word); n == 1 {
		r, _ := utf8.DecodeRuneInString(word)
		return unicode.IsUpper(r) || unicode.IsDigit(r)
	} else if n == 2 && strings.Trim(word, "0123456789") == "" {
		return true
	}
	return abbreviations[strings.ToLower(word)]
}

func lowerFirst(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsLower(r)
}

// wide reports whether text is of a script that says a lot in few letters.
func wide(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return weight(r) > 1 })
}

// weight is how many letters of an alphabet take as long to say as r.
func weight(r rune) int {
	if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
		return 3
	}
	return 1
}

// Length is how long text is to say, in letters of an alphabet.
func Length(s string) (n int) {
	for _, r := range s {
		n += weight(r)
	}
	return n
}

// Words cuts text behind its spaces, and every few letters where a script puts
// none between words. Joined, they are the text again.
func Words(s string) (out []string) {
	const few = 3
	for _, word := range strings.SplitAfter(s, " ") {
		from, n := 0, 0
		for i, r := range word {
			switch {
			case !unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar):
				continue // marks and numbers stay with what is before them
			case unicode.IsMark(r):
				continue // it belongs to the letter before it
			case n == few:
				out = append(out, word[from:i])
				from, n = i, 0
			}
			n++
		}
		if word != "" {
			out = append(out, word[from:])
		}
	}
	return out
}

// Pausing ends a heading or a point of a list with a full stop, or it runs into
// what comes after it.
func Pausing(s string) string {
	r, _ := utf8.DecodeLastRuneInString(s)
	switch {
	case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
		return s + "。"
	case unicode.IsLetter(r), unicode.IsDigit(r), r == ')':
		return s + "."
	}
	return s
}

var (
	// An address can hold a pair of brackets itself: …/wiki/Paris_(Texas).
	target  = `\((?:[^()]|\([^()]*\))*\)`
	picture = regexp.MustCompile(`!\[[^\]]*\]` + target)
	link    = regexp.MustCompile(`\[([^\]]*)\]` + target)
	// source is where a model names the pages a fact is from: links and
	// nothing else in a pair of brackets, or in a line of their own.
	links       = `(?:\[[^\]]*\]` + target + `[\s,;|·•&+]*(?:(?:and|und|et|y|e|en)\s+)?)+`
	source      = regexp.MustCompile(`\s?[(\[]\s*(?:(?i:sources?|see|via|quellen?|fuentes?|fonti|fontes?)\s*:?\s*)?` + links + `[)\]]`)
	onlySources = regexp.MustCompile(`^\W*(?:(?i:sources?|references|quellen?|fuentes?|fonti|fontes?)\W*)?` + links + `\W*$`)
	// numbered is a source as its number: [[1]](https://…).
	numbered   = regexp.MustCompile(`\s?\[\[\d+\]\]` + target)
	brackets   = regexp.MustCompile(`\[([^\[\]]+)\](?:\[[^\[\]]*\])?`)
	footnotes  = regexp.MustCompile(`(?:\[\^?\d[\d,\s–-]*\])+|【[^】]*】`)
	address    = regexp.MustCompile(`(?i)<?\b(?:https?://|www\.)[^\s>)\]]+>?`)
	newLine    = regexp.MustCompile(`(?i)</?(?:br|p|div|li|tr|td|th|hr)\b[^<>=]*/?>`)
	tag        = regexp.MustCompile(`</?[a-zA-Z][\w:-]*(?:\s[^<>]*=[^<>]*)?\s*/?>`)
	formula    = regexp.MustCompile(`\\\(.*?\\\)`)
	power      = regexp.MustCompile(`(\d)\*\*(\d)`)
	times      = regexp.MustCompile(`([\d)])\\?\*([\d(])| \\?\* `)
	marker     = regexp.MustCompile(`^\s*(?:>\s*)*(?:#{1,6}\s+|[-*+•]\s+(?:\[[ xX]\]\s+)?)?`)
	stars      = regexp.MustCompile(`\*+|~~|(^|[^\pL\pN])_+|_+($|[^\pL\pN])`)
	emptyPair  = regexp.MustCompile(`\(\s*\)|\[\s*\]|"\s*"`)
	spaces     = regexp.MustCompile(`\s+`)
	beforeStop = regexp.MustCompile(`\s+([.,!?;:])`)
)

// Speakable is one piece of a reply as a voice should say it.
func Speakable(s string) string {
	s = marker.ReplaceAllString(s, "")
	s = picture.ReplaceAllString(s, "")
	if onlySources.MatchString(s) {
		return ""
	}
	s = numbered.ReplaceAllString(s, "")
	s = source.ReplaceAllString(s, "")
	s = link.ReplaceAllString(s, "$1")
	s = withoutFootnotes(s)
	for range 3 { // a list can hold lists
		s = brackets.ReplaceAllString(s, "$1")
	}
	s = withoutFormulas(formula.ReplaceAllString(s, ""))
	s = address.ReplaceAllStringFunc(s, func(a string) string {
		// The full stop after an address ends the sentence.
		return a[len(strings.TrimRight(a, ".,!?;:")):]
	})
	s = newLine.ReplaceAllString(s, " ")
	s = tag.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "`", "")
	// A star is a sign of its own only in a sum.
	s = power.ReplaceAllString(s, "$1^$2")
	for range 2 { // 2*3*4: the 3 has a star on both sides
		s = times.ReplaceAllString(s, "$1 × $2")
	}
	s = stars.ReplaceAllString(s, "$1$2")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '|', r == '\\':
			return ' '
		case r == '\u200d', r == '\ufe0f', r >= 0x1F000 && r <= 0x1FAFF, r >= 0x2600 && r <= 0x27BF, r >= 0x2B00 && r <= 0x2BFF:
			return -1 // emoji
		}
		return r
	}, s)
	s = emptyPair.ReplaceAllString(s, "")
	s = spaces.ReplaceAllString(s, " ")
	return strings.TrimSpace(beforeStop.ReplaceAllString(s, "$1"))
}

// linking are the words before or after a list of numbers that is said, and not
// one of sources, where the numbers alone do not tell.
var linking = strings.Fields(`is are was were be of to in by with from and or than equals contains gives returns
	ist sind war und oder von mit in zu est sont et ou de à es son y o de en con è sono e o di são é`)

// withoutFootnotes takes out the numbers of sources: "It is tall [1][2]." A
// list of numbers and a year stay: "The array is [1, 2, 3]."
func withoutFootnotes(s string) string {
	var out strings.Builder
	at := 0
	for _, m := range footnotes.FindAllStringIndex(s, -1) {
		if mark := s[m[0]:m[1]]; mark[0] == '[' && !sources(s[:m[0]], mark, s[m[1]:]) {
			continue
		}
		out.WriteString(s[at:m[0]])
		at = m[1]
	}
	return out.String() + s[at:]
}

// sources reports whether mark, some numbers in brackets, names sources of the
// text before it.
func sources(before, mark, after string) bool {
	if strings.Contains(mark, "[^") || strings.Contains(mark, "][") {
		return true
	}
	numbers := strings.FieldsFunc(mark, func(r rune) bool { return !unicode.IsDigit(r) })
	for i, n := range numbers { // they count up from 1
		if len(n) > 3 || n[0] == '0' || i > 0 && (len(n) < len(numbers[i-1]) || len(n) == len(numbers[i-1]) && n <= numbers[i-1]) {
			return false
		}
	}
	if last, _ := utf8.DecodeLastRuneInString(before); before != "" && !unicode.IsSpace(last) {
		return !strings.ContainsRune("=([{<+-−*/×,", last)
	}
	words := strings.Fields(before)
	next := strings.TrimLeft(after, " ")
	follows, _, _ := strings.Cut(next, " ")
	if len(words) == 0 {
		return !slices.Contains(linking, strings.ToLower(follows)) && !strings.HasPrefix(next, "=")
	}
	last := words[len(words)-1]
	if r, _ := utf8.DecodeLastRuneInString(last); strings.ContainsRune("=:+-−*/×<>≤≥,", r) || slices.Contains(linking, strings.ToLower(last)) {
		return false
	}
	// "Sort [3, 5, 8] first" has several and goes on.
	r, _ := utf8.DecodeRuneInString(next)
	return len(numbers) == 1 || !unicode.IsLetter(r)
}

// withoutFormulas takes out what stands between dollar signs in a formula. One
// without anything special in it is said, but not as money: "$2B$" is two B.
// The signs of prices stay.
func withoutFormulas(s string) string {
	var out strings.Builder
	for {
		i := strings.IndexByte(s, '$')
		if i < 0 {
			return out.String() + s
		}
		from := i + 1
		if strings.HasPrefix(s[from:], "$") {
			from++
		}
		mark := s[i:from]
		n := strings.IndexByte(s[from:], '$')
		if n <= 0 || !strings.HasPrefix(s[from+n:], mark) {
			out.WriteString(s[:from])
			s = s[from:]
			continue
		}
		inner, rest := s[from:from+n], s[from+n+len(mark):]
		// "$5 to $10" and "$5-$10": a formula has no space inside its signs,
		// and no number follows it.
		if r, _ := utf8.DecodeRuneInString(rest); mark == "$" && (inner[0] == ' ' || inner[n-1] == ' ' || unicode.IsDigit(r)) || !formulaic(inner) {
			out.WriteString(s[:from+n])
			s = s[from+n:]
			continue
		}
		out.WriteString(s[:i])
		if !strings.ContainsAny(inner, `\_{}`) && (!strings.Contains(inner, "^") || !strings.ContainsFunc(inner, unicode.IsLetter)) {
			out.WriteString(counted.ReplaceAllString(inner, "$1 $2"))
		}
		s = rest
	}
}

var (
	// counted is a number before a letter, which stands for something in a
	// formula: engines read "2B" as two billion.
	counted = regexp.MustCompile(`(\d)(\pL)`)
	prose   = regexp.MustCompile(`\pL{3,}`)
)

// formulaic tells a formula from text that happens to stand between two signs.
func formulaic(s string) bool {
	return strings.Contains(s, `\`) || !prose.MatchString(s)
}

// hanging are words no sentence ends with, in the languages speech models know
// best, and wanting are the last words of phrases that ask for more. A
// speech-to-text model puts a full stop wherever the speaker stopped to think:
// "I would like to know." (pause) "How many days a year has."
var hanging, wanting = map[string]bool{}, []string{
	"to know", "want to", "like to", "need to", "going to", "tell me", "wondering", "i mean", "for example", "such as", "i want", "i need", "i think", "let me think", "let's see", "you know",
	"wissen", "sag mir", "zum beispiel", "ich möchte", "ich will", "savoir", "dis-moi", "par exemple", "je voudrais", "quiero", "saber", "dime", "por ejemplo", "por exemplo", "quero", "sapere", "dimmi", "per esempio", "vorrei", "weten", "bijvoorbeeld",
}

func init() {
	for _, w := range strings.Fields(`the a and or but because if than of my your our their from with about into is are was were so um uh er erm hmm
		und oder aber weil dass wenn der die ein eine einen einem einer mit von für äh ähm
		et ou mais parce que le les un une des du de avec pour euh
		y pero porque el los las del con para por sobre
		ma perché che il gli di
		mas um uma com
		en maar omdat het een van met voor`) {
		hanging[w] = true
	}
}

// Unfinished reports whether what somebody said sounds as if it goes on: it
// ends in a comma, a dash or dots, in words that ask for more, or without any
// mark although the transcripts of this speaker have them (marks).
func Unfinished(text string, marks bool) bool {
	text = strings.TrimRight(strings.TrimSpace(text), "\"'”’»)")
	if text == "" {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(text)
	switch {
	case strings.HasSuffix(text, "..."), strings.ContainsRune(",;:-–—…،、，", r):
		return true
	case strings.ContainsRune("!?！？؟", r):
		return false
	}
	words := strings.TrimRight(text, ".")
	if last := words[strings.LastIndexAny(words, " \n")+1:]; hanging[last] { // "vitamin A" is complete
		return true
	}
	for _, w := range wanting {
		if before, ok := strings.CutSuffix(strings.ToLower(words), w); ok && (before == "" || strings.HasSuffix(before, " ")) {
			return true
		}
	}
	return marks && !EndsMarked(text)
}

// EndsMarked reports whether a transcript ends with a mark that ends a
// sentence.
func EndsMarked(text string) bool {
	r, _ := utf8.DecodeLastRuneInString(strings.TrimSpace(text))
	return strings.ContainsRune(".!?。！？؟۔।", r)
}
