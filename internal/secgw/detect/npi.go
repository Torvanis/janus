package detect

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A US provider number (NPI) is ten digits with a check digit, and so is one
// ordinary ten-digit number in ten: a time in seconds, an order number. It is
// reported only where something says that it is one: the word NPI or provider
// near it, as a word, a JSON key or the heading of its column.

// LabelReach is how many bytes may stand between a number and its label.
const LabelReach = 60

// AroundReach is how much of what stands around a text is worth passing on.
const AroundReach = 80

// maxNPILabel is the longest label.
const maxNPILabel = len("providers")

// headingReach is how far above a number the heading of its column, or of the
// list it is in, is looked for.
const headingReach = 32 << 10

// Around is what stands before and after a text where it came from.
type Around struct{ Before, After string }

var reNPILabel = regexp.MustCompile(`(?i)npis?|providers?|n\.p\.i\.?|\bn p i\b`)

// NeedsLabel reports whether text has a number that only a label can explain.
func NeedsLabel(text string) bool {
	for _, loc := range reNPI.FindAllStringIndex(text, -1) {
		if npiNumber(text, loc[0], loc[1]) {
			return true
		}
	}
	return false
}

// Unlabeled is how much of the end of a growing text begins with a number
// whose label may still follow.
func Unlabeled(text string) int {
	from := max(0, len(text)-10-LabelReach-maxNPILabel)
	for _, loc := range reNPI.FindAllStringIndex(text[from:], -1) {
		if start, end := from+loc[0], from+loc[1]; npiNumber(text, start, end) && len(text)-end <= LabelReach+maxNPILabel {
			return len(text) - start
		}
	}
	return 0
}

// npiLabels are the places of the labels in s. A label is a word, or a word of
// a name such as provider_npi, npiNumber or us-npi.
func npiLabels(s string) (out [][]int) {
	for _, loc := range reNPILabel.FindAllStringIndex(s, -1) {
		first, _ := utf8.DecodeRuneInString(s[loc[0]:])
		last, _ := utf8.DecodeLastRuneInString(s[:loc[1]])
		if prev, _ := utf8.DecodeLastRuneInString(s[:loc[0]]); loc[0] > 0 && unicode.IsLetter(prev) && !(unicode.IsLower(prev) && unicode.IsUpper(first)) {
			continue
		}
		if next, n := utf8.DecodeRuneInString(s[loc[1]:]); loc[1] < len(s) && unicode.IsLetter(next) {
			after, _ := utf8.DecodeRuneInString(s[loc[1]+n:])
			if !unicode.IsUpper(next) || (unicode.IsUpper(last) && !unicode.IsLower(after)) {
				continue
			}
		}
		out = append(out, loc)
	}
	return out
}

// npiLabeled reports whether a label belongs to the number text[start:end],
// and where the label ends when it stands behind the number in text.
//
// The number's own name decides first: its key ("npi": ..., created=...), the
// heading of its column, or the word before it. A name of a time is an answer
// too, so a time beside a provider number is not taken for one. Otherwise a
// label near the number counts, or one near the list of numbers it is in.
func npiLabeled(text string, start, end int, around Around) (until int, ok bool) {
	before := tail(around.Before, headingReach-min(headingReach, start)) + text[max(0, start-headingReach):start]
	after := text[end:min(len(text), end+headingReach)]
	if len(after) < LabelReach {
		after += around.After
	}
	name := ownKey(before)
	if name == "" {
		name = heading(before, after)
	}
	// Up to the last word: what follows it is the list, if there is one.
	words := strings.TrimRightFunc(before, func(r rune) bool { return !unicode.IsLetter(r) })
	switch {
	case len(npiLabels(name)) > 0:
		return 0, true
	case timeWord(name) != 0, timeWord(words) == inText:
		return 0, false
	}
	for _, s := range []string{before, words} {
		near := tail(s, LabelReach+2*maxNPILabel)
		for _, loc := range npiLabels(near) {
			if len(near)-loc[1] <= LabelReach {
				return 0, true
			}
		}
	}
	if locs := npiLabels(after[:min(len(after), LabelReach+2*maxNPILabel)]); len(locs) > 0 && locs[0][0] <= LabelReach {
		if until = end + locs[0][1]; until > len(text) {
			until = 0 // around the text, not in it
		}
		return until, true
	}
	return 0, false
}

// tail is the last n bytes of s.
func tail(s string, n int) string { return s[max(0, len(s)-n):] }

var reOwnKey = regexp.MustCompile(`([\pL\pN_.-]+)\\?["']?\s*[:=]\s*\\?["']?$`)

// ownKey is the key a value is written under: "since": 17..., since=17...
func ownKey(before string) string {
	if m := reOwnKey.FindStringSubmatch(tail(before, 80)); m != nil {
		return m[1]
	}
	return ""
}

// Words for a time: inName at the end of a name, inText also before a number
// in a sentence, where "at" and "end" say nothing.
const (
	inName = 1
	inText = 2
)

var timeWords = map[string]int{"time": inText, "times": inText, "timestamp": inText, "timestamps": inText, "epoch": inText, "since": inText, "until": inText,
	"created": inText, "updated": inText, "modified": inText, "expires": inText,
	"at": inName, "ts": inName, "date": inName, "changed": inName, "expiry": inName, "expiration": inName, "exp": inName, "iat": inName, "nbf": inName,
	"start": inName, "end": inName, "started": inName, "ended": inName, "finished": inName, "completed": inName, "seen": inName}

// timeWord is what the last word of s says: created_at, startTime, last_seen.
func timeWord(s string) int {
	s = strings.TrimRightFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
	at := len(s)
	for at > 0 {
		r, n := utf8.DecodeLastRuneInString(s[:at])
		if !unicode.IsLetter(r) {
			break
		}
		at -= n
		if prev, _ := utf8.DecodeLastRuneInString(s[:at]); unicode.IsUpper(r) && unicode.IsLower(prev) {
			break
		}
	}
	return timeWords[strings.ToLower(s[at:])]
}

// heading is the cell that heads the column a number stands in: that of the
// first of the rows without a gap above it (CSV, tab-separated or a Markdown
// table). "" when the number is in no table or its column has no heading. The
// number's own row may still be growing.
func heading(before, after string) string {
	i := strings.LastIndexByte(before, '\n')
	if i < 0 {
		return ""
	}
	row, lines := before[i+1:], before[:i]
	rest, _, _ := strings.Cut(after, "\n")
	above := lines[strings.LastIndexByte(lines, '\n')+1:]
	sep := byte(0)
	for _, c := range []byte("\t|;,") {
		if strings.IndexByte(above, c) >= 0 {
			sep = c
			break
		}
	}
	if sep == 0 {
		return ""
	}
	column, _ := cell(row, sep, -1)
	columns, _ := cell(above, sep, -1)
	if n, _ := cell(row+"0"+rest, sep, -1); n > columns {
		return ""
	}
	top := above
	for lines != "" {
		i = strings.LastIndexByte(lines, '\n')
		if n, _ := cell(lines[i+1:], sep, -1); n != columns {
			break
		}
		top, lines = lines[i+1:], lines[:max(i, 0)]
	}
	_, head := cell(top, sep, column)
	if len(head) > LabelReach || reNPI.MatchString(head) {
		return ""
	}
	return head
}

// cell counts the separators of a row outside quotes and returns the cell at
// the given place.
func cell(row string, sep byte, at int) (n int, text string) {
	quoted, from := false, 0
	for i := 0; i < len(row); i++ {
		switch {
		case row[i] == '"':
			quoted = !quoted
		case row[i] == sep && !quoted:
			if n == at {
				text = row[from:i]
			}
			n, from = n+1, i+1
		}
	}
	if n == at {
		text = row[from:]
	}
	return n, strings.Trim(text, "\"' \t\r")
}
