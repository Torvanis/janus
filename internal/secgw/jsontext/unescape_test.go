package jsontext

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// Whatever the pieces, the escapes in the strings are decoded, the rest stays,
// and every part of the text leads back to the bytes it was written with.
func TestUnescaperInPieces(t *testing.T) {
	for raw, want := range map[string]string{
		`{"a":"one\ntwo\tthree"}`:           "{\"a\":\"one\ntwo\tthree\"}",
		` [ "\"q\" \\ \/" , 1 ]`:            ` [ ""q" \ /" , 1 ]`,
		`{"a":"caf\u00e9 \ud83d\ude42 ok"}`: `{"a":"café 🙂 ok"}`,
		`{"a":"\ud83d alone \ud83d\u0041"}`: "{\"a\":\"\ufffd alone \ufffdA\"}",
		`{"a":"no \x escape \u12g4"}`:       `{"a":"no \x escape \u12g4"}`,
		`{"a":"cut off \u00`:                `{"a":"cut off \u00`,
		`plain "text\nwith" a backslash`:    `plain "text\nwith" a backslash`,
		`{"a":"naïve\n東京","b":"\\n\nx"}`:    "{\"a\":\"naïve\n東京\",\"b\":\"\\n\nx\"}",
	} {
		for size := 1; size <= len(raw); size++ {
			u := &Unescaper{}
			for at := 0; at < len(raw); at += size {
				u.Write(raw[at:min(at+size, len(raw))])
			}
			u.End()
			if string(u.Text) != want {
				t.Fatalf("%s in pieces of %d: %q, want %q", raw, size, u.Text, want)
			}
			end := 0
			for i, r := range want {
				start, n := u.Span(i, utf8.RuneLen(r))
				if start != end || n < 1 {
					t.Fatalf("%s: %q at %d leads to %d+%d, want it to begin at %d", raw, r, i, start, n, end)
				}
				if end = start + n; n == utf8.RuneLen(r) && raw[start] != '\\' && raw[start:end] != string(r) {
					t.Fatalf("%s: %q leads to %q", raw, r, raw[start:end])
				}
			}
			if end != len(raw) {
				t.Fatalf("%s: the text ends at %d of %d", raw, end, len(raw))
			}
		}
	}
}

func TestUnescapeOnlyWhereThereIsJSON(t *testing.T) {
	for text, partial := range map[string]bool{`{"a":"b"}`: false, `[note] C:\new "C:\new"`: false, `{"a":"b\nc`: false, `say "a\nb"`: true} {
		if u := Unescape(text, partial); u != nil {
			t.Errorf("%s was decoded: %s", text, u.Text)
		}
	}
	if u := Unescape(`{"a":"b\nc`, true); u == nil || string(u.Text) != "{\"a\":\"b\nc" {
		t.Error("arguments that were cut off are not decoded")
	}
}

func FuzzUnescape(f *testing.F) {
	f.Add("a\n\"b\\ é 🙂\x00")
	f.Fuzz(func(t *testing.T, s string) {
		raw, err := json.Marshal([]string{s})
		if err != nil {
			t.Skip()
		}
		u := &Unescaper{}
		u.Write(string(raw))
		u.End()
		if want := `["` + strings.ToValidUTF8(s, "\ufffd") + `"]`; string(u.Text) != want && utf8.ValidString(s) {
			t.Fatalf("%q: %q", want, u.Text)
		}
	})
}
