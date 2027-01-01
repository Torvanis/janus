package jsontext

import (
	"encoding/json"
	"strings"
	"testing"
)

func parse(t *testing.T, body string) *Doc {
	t.Helper()
	doc, ok := Parse([]byte(body))
	if !ok {
		t.Fatalf("not parsed: %s", body)
	}
	return doc
}

// Only the bytes of a changed value change.
func TestMarshalCopiesWhatWasNotChanged(t *testing.T) {
	const body = " {\"b\" : \"x\\u0041\\/\",\n\"a\":[1.0,1e3,\"two\",{\"c\":\"<&>\"}],\"n\":12345678901234567890}\n"
	doc := parse(t, body)
	if out, err := doc.Marshal(); err != nil || string(out) != body {
		t.Errorf("unchanged document became %q (%v)", out, err)
	}
	for _, text := range doc.Texts {
		if text.Value == "two" {
			doc.Set(text, "a \"<new>\"\n")
		}
	}
	want := strings.Replace(body, `"two"`, `"a \"<new>\"\n"`, 1)
	if out, err := doc.Marshal(); err != nil || string(out) != want {
		t.Errorf("got %q, want %q (%v)", out, want, err)
	}
}

// The reader decodes strings as encoding/json does.
func TestTextsAreDecodedLikeTheStandardLibrary(t *testing.T) {
	for _, s := range []string{`"plain"`, `"\u0062lue"`, `"\ud83d\ude00"`, `"\ud83d"`, `"a\\"`, `"\\\""`, `"é\t"`, "\"\xff\""} {
		var want []string
		if err := json.Unmarshal([]byte("["+s+"]"), &want); err != nil {
			t.Fatal(err)
		}
		doc := parse(t, `{"x":[`+s+`,"end"]}`)
		if len(doc.Texts) != 2 || doc.Texts[0].Value != want[0] || doc.Texts[1].Value != "end" {
			t.Errorf("%s read as %q, want %q", s, doc.Texts[0].Value, want[0])
		}
	}
}

// Media is encoded from its first character to its last. A field that always
// holds text is never media.
func TestOnlyAWholeEncodedValueIsMedia(t *testing.T) {
	run := strings.Repeat("QUJD", 400)
	for name, tc := range map[string]struct {
		key, value string
		media      bool
	}{
		"inline sound":               {"data", run, true},
		"picture URL":                {"url", "data:image/png;base64,QUJD", true},
		"run, then words":            {"data", run + " blueberry", false},
		"data URL, then words":       {"url", "data:,;base64, blueberry", false},
		"dashes, then a new line":    {"note", strings.Repeat("-", 1100) + "\nblueberry", false},
		"text that is a long run":    {"text", run, false},
		"prompt that is a long run":  {"prompt", run, false},
		"input that is a data URL":   {"input", "data:image/png;base64,QUJD", false},
		"short word in a data field": {"data", "blueberry", false},
	} {
		b, _ := json.Marshal(map[string]string{tc.key: tc.value})
		doc := parse(t, string(b))
		if got := len(doc.Media) == 1 && len(doc.Texts) == 0; got != tc.media {
			t.Errorf("%s: media %v, want %v", name, got, tc.media)
		}
	}
}

// The positions of messages are those in the array, whatever is in it.
func TestMessagesKeepTheirPositions(t *testing.T) {
	doc := parse(t, `{"messages":["odd",{"content":"hi","role":"user"},null,{"role":"tool","content":[{"text":"out"}]}]}`)
	if len(doc.Messages) != 4 || doc.Messages[1].Role != "user" || doc.Messages[3].Role != "tool" {
		t.Fatalf("messages %+v", doc.Messages)
	}
	for _, text := range doc.Texts {
		want := map[string]int{"odd": -1, "hi": 1, "out": 3}[text.Value]
		if text.Message != want || text.Tool != (text.Value == "out") {
			t.Errorf("%q: message %d tool %v", text.Value, text.Message, text.Tool)
		}
	}
}

func TestRedactKeepsAJSONTextJSON(t *testing.T) {
	const mark = `[R:"x"]`
	for _, tc := range []struct{ text, match, want string }{
		{"card 4111 here", "4111", `card [R:"x"] here`},
		{`{"card": 4111, "n": 1}`, "4111", `{"card": "[R:\"x\"]", "n": 1}`},
		{`{"card": "a 4111 b"}`, "4111", `{"card": "a [R:\"x\"] b"}`},
		{`{"card": 941119}`, "4111", `{"card": "[R:\"x\"]"}`},
		{`["4111",4111]`, `"4111",4111`, `["[R:\"x\"]","[R:\"x\"]"]`},
		{`{not json 4111`, "4111", `{not json [R:"x"]`},
	} {
		at := strings.Index(tc.text, tc.match)
		got := Redact(tc.text, []Edit{{Start: at, End: at + len(tc.match), Marker: mark}})
		if got != tc.want {
			t.Errorf("%s became %s, want %s", tc.text, got, tc.want)
		}
	}
}

func TestFitTakesExactlyTheRoomThereIs(t *testing.T) {
	for n := 0; n < 24; n++ {
		for _, isJSON := range []bool{false, true} {
			for _, inString := range []bool{false, true} {
				got := Fit(`[Ä"pfel]`, n, isJSON, inString)
				if len(got) != n || strings.ToValidUTF8(got, "?") != got {
					t.Errorf("%d bytes, json %v, in a string %v: %q", n, isJSON, inString, got)
				}
				if doc := map[bool]string{true: `"` + got + `"`, false: got}[inString]; isJSON && n > 0 && !json.Valid([]byte(doc)) {
					t.Errorf("%d bytes, in a string %v: %q is not JSON", n, inString, doc)
				}
			}
		}
	}
}
