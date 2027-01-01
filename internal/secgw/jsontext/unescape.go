package jsontext

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Unescaper reads a JSON text that is itself a string value (tool-call
// arguments, a tool's answer) as the words it stands for. In such a text a
// line break is a backslash and an "n", and a search for whole words would
// take that "n" for a letter in front of the next word. The escapes in its
// strings are decoded and everything else stays as written, so what is found
// can be traced back to the bytes it came from (Span).
//
// The text may arrive in pieces, cut anywhere. One that does not begin like
// a JSON object or array is taken as it is.
type Unescaper struct {
	// Text is the text so far. An escape cut off at the end is not in it.
	Text []byte

	escapes  []escape
	raw      int    // how much of the raw text Text stands for
	tail     string // the beginning of an escape
	begun    bool   // the first character that is not a space was seen
	isJSON   bool
	inString bool
}

// escape is one decoded escape: size bytes at raw became n bytes at text.
type escape struct{ text, n, raw, size int }

// Unescape reads a complete text. It returns nil when there is nothing to
// decode: no backslash, or not a JSON object or array. partial also takes one
// that is cut off or malformed.
func Unescape(text string, partial bool) *Unescaper {
	if !Escaped(text, partial) {
		return nil
	}
	u := &Unescaper{}
	u.Write(text)
	u.End()
	return u
}

// Escaped reports whether Unescape has something to decode.
func Escaped(text string, partial bool) bool {
	return strings.IndexByte(text, '\\') >= 0 && IsContainer(text) && (partial || json.Valid([]byte(text)))
}

// Write adds the next piece of the text.
func (u *Unescaper) Write(piece string) {
	s := u.tail + piece
	u.tail = ""
	if !u.begun {
		first := strings.TrimLeft(s, " \t\r\n")
		u.begun, u.isJSON = first != "", IsContainer(first)
	}
	if !u.isJSON {
		u.copy(s)
		return
	}
	for s != "" {
		i := strings.IndexAny(s, "\"\\")
		if i < 0 {
			u.copy(s)
			return
		}
		if s[i] == '"' || !u.inString {
			u.inString = u.inString != (s[i] == '"')
			u.copy(s[:i+1])
			s = s[i+1:]
			continue
		}
		u.copy(s[:i])
		s = s[i:]
		decoded, size := unescape(s)
		switch size {
		case 0:
			u.tail = s
			return
		case 1: // no escape JSON knows
			u.copy(s[:1])
		default:
			u.escapes = append(u.escapes, escape{text: len(u.Text), n: len(decoded), raw: u.raw, size: size})
			u.Text = append(u.Text, decoded...)
			u.raw += size
		}
		s = s[size:]
	}
}

// End ends the text. What is written after it is a text of its own.
func (u *Unescaper) End() {
	u.Copy("")
}

// Copy ends the text and adds a piece as it is.
func (u *Unescaper) Copy(piece string) {
	u.copy(u.tail + piece)
	u.tail, u.begun, u.isJSON, u.inString = "", false, false, false
}

func (u *Unescaper) copy(s string) {
	u.Text = append(u.Text, s...)
	u.raw += len(s)
}

// Span is the part of the raw text that n bytes at off of Text stand for.
func (u *Unescaper) Span(off, n int) (start, size int) {
	if n <= 0 {
		return u.source(off, false), 0
	}
	start = u.source(off, false)
	return start, u.source(off+n-1, true) - start
}

// source is where the raw bytes of the byte at off begin or, for end, end.
func (u *Unescaper) source(off int, end bool) int {
	at := off
	if i := sort.Search(len(u.escapes), func(i int) bool { return u.escapes[i].text > off }) - 1; i >= 0 {
		e := u.escapes[i]
		if off < e.text+e.n {
			if end {
				return e.raw + e.size
			}
			return e.raw
		}
		at = e.raw + e.size + off - e.text - e.n
	}
	if end {
		at++
	}
	return at
}

// unescape decodes the escape s begins with. size is its length: 0 when s
// ends inside it, 1 when it is none (the backslash stands for itself).
func unescape(s string) (decoded string, size int) {
	if len(s) < 2 {
		return "", 0
	}
	switch s[1] {
	case '"', '\\', '/':
		return s[1:2], 2
	case 'n':
		return "\n", 2
	case 't':
		return "\t", 2
	case 'r':
		return "\r", 2
	case 'b':
		return "\b", 2
	case 'f':
		return "\f", 2
	case 'u':
	default:
		return "", 1
	}
	if len(s) < 6 {
		return "", 0
	}
	r, ok := hex4(s[2:6])
	if !ok {
		return "", 1
	}
	if !utf16.IsSurrogate(r) {
		return string(r), 6
	}
	// A character outside the first 65,536 is written as two escapes.
	if rest := s[6:]; r < 0xDC00 && strings.HasPrefix(`\u`, rest[:min(len(rest), 2)]) {
		if len(rest) < 6 {
			return "", 0
		}
		if low, ok := hex4(rest[2:6]); ok {
			if full := utf16.DecodeRune(r, low); full != utf8.RuneError {
				return string(full), 12
			}
		}
	}
	return string(utf8.RuneError), 6
}

func hex4(s string) (rune, bool) {
	n, err := strconv.ParseUint(s, 16, 16)
	return rune(n), err == nil
}
