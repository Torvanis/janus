package jsontext

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

// Edit replaces the bytes from Start to End of a text with Marker.
type Edit struct {
	Start, End int
	Marker     string
}

// Redact applies edits to a text. A text that is itself a JSON object or
// array (tool-call arguments, a tool's answer) stays one: the marker goes
// into the string a match was found in, and takes the place of a whole
// number as a quoted string. Overlapping edits become one, with the marker of
// the first.
func Redact(text string, edits []Edit) string {
	if len(edits) == 0 {
		return text
	}
	if !IsContainer(text) || !json.Valid([]byte(text)) {
		return replace(text, edits)
	}
	var inside []Edit
	for _, e := range edits {
		parts := Scalars(text, e.Start, e.End)
		if len(parts) == 0 {
			// Only punctuation matched: nothing of it can be replaced in
			// place, so the whole text goes.
			return quoted(e.Marker)
		}
		for _, p := range parts {
			marker := quoted(e.Marker)
			if p.InString {
				marker = marker[1 : len(marker)-1]
			}
			inside = append(inside, Edit{Start: p.Start, End: p.End, Marker: marker})
		}
	}
	return replace(text, inside)
}

// IsContainer reports a text that begins like a JSON object or array.
func IsContainer(text string) bool {
	text = strings.TrimLeft(text, " \t\r\n")
	return text != "" && (text[0] == '{' || text[0] == '[')
}

func quoted(s string) string {
	enc, _ := Quote(s)
	return string(enc)
}

func replace(text string, edits []Edit) string {
	sorted := append([]Edit(nil), edits...)
	sort.SliceStable(sorted, func(a, b int) bool { return sorted[a].Start < sorted[b].Start })
	var out strings.Builder
	at := 0
	for i := 0; i < len(sorted); {
		e := sorted[i]
		for i++; i < len(sorted) && sorted[i].Start < e.End; i++ {
			e.End = max(e.End, sorted[i].End)
		}
		if e.Start < at || e.End > len(text) || e.Start > e.End {
			continue
		}
		out.WriteString(text[at:e.Start])
		out.WriteString(e.Marker)
		at = e.End
	}
	out.WriteString(text[at:])
	return out.String()
}

// Scalar is the part of one JSON string, number or literal that a match
// covers.
type Scalar struct {
	Start, End int
	InString   bool
}

// Scalars returns what the bytes from start to end of raw, a JSON text that
// may be cut off at its end, cover of its strings, numbers and literals. A
// part of a string is widened to whole characters and escapes; a number or
// literal is always whole.
func Scalars(raw string, start, end int) []Scalar {
	var out []Scalar
	for i := 0; i < len(raw) && i < end; {
		switch c := raw[i]; c {
		case '"':
			from, to := -1, -1
			for i++; i < len(raw) && raw[i] != '"'; {
				next := min(i+charLen(raw[i:]), len(raw))
				if i < end && next > start {
					if from < 0 {
						from = i
					}
					to = next
				}
				i = next
			}
			i++
			if from >= 0 {
				out = append(out, Scalar{Start: from, End: to, InString: true})
			}
		case '{', '}', '[', ']', ',', ':', ' ', '\t', '\r', '\n':
			i++
		default:
			from := i
			for i < len(raw) && !strings.ContainsRune("{}[],:\" \t\r\n", rune(raw[i])) {
				i++
			}
			if from < end && i > start {
				out = append(out, Scalar{Start: from, End: i})
			}
		}
	}
	return out
}

// charLen is the length of the character or escape s begins with.
func charLen(s string) int {
	if s[0] == '\\' {
		if len(s) > 1 && s[1] == 'u' {
			return 6
		}
		return 2
	}
	_, n := utf8.DecodeRuneInString(s)
	return n
}

// Fit makes a marker that takes exactly n bytes: cut at a character, never
// inside one, and filled up with spaces. For part of a JSON text (json) it is
// written so that the text stays JSON: escaped inside a string (inString),
// quoted in place of a number.
func Fit(marker string, n int, isJSON, inString bool) string {
	room := n
	if isJSON && !inString {
		if n < 2 {
			return strings.Repeat("0", n)
		}
		room -= 2
	}
	var out strings.Builder
	for _, r := range marker {
		unit := string(r)
		if isJSON {
			enc := quoted(unit)
			unit = enc[1 : len(enc)-1]
		}
		if out.Len()+len(unit) > room {
			break
		}
		out.WriteString(unit)
	}
	text := out.String()
	if isJSON && !inString {
		text = `"` + text + `"`
	}
	return text + strings.Repeat(" ", n-len(text))
}
