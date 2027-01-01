package voice

import (
	"encoding/base64"
	"testing"
)

// The sentence is cut out of the stream without the silence around it, does
// not end in a pause within it, and ends soon after its last word.
func TestRecital(t *testing.T) {
	const text = "Hi there, this is me."
	sound := func(ms int, loud byte) Event {
		b := make([]byte, 48*ms)
		for i := 1; i < len(b); i += 4 {
			b[i] = loud
		}
		return Event{Speech: base64.StdEncoding.EncodeToString(b)}
	}
	words := func(s string) Event { return Event{Transcripts: []Transcript{{Speaker: Model, Text: s}}} }
	end := Event{Type: "response.done"}
	for name, tc := range map[string]struct {
		events  []Event
		ms      int
		over    bool
		silence bool
	}{
		"a sentence":              {events: []Event{sound(1000, 0), words("Hi there, this is me."), sound(500, 9), sound(410, 0)}, ms: 700, over: true},
		"a pause within it":       {events: []Event{words("Hi there,"), sound(500, 9), sound(900, 0), words(" this is me."), sound(500, 9), sound(100, 0)}, ms: 1900},
		"words that never came":   {events: []Event{words("Hi"), sound(500, 9), sound(1210, 0)}, ms: 600, over: true},
		"odd pieces":              {events: []Event{words(text), sound(33, 9), sound(33, 9), sound(34, 9), sound(410, 0)}, ms: 200, over: true},
		"an answer with an end":   {events: []Event{{Begins: true}, words(text), sound(400, 9), sound(900, 0)}, ms: 400},
		"the end of the answer":   {events: []Event{{Begins: true}, words(text), sound(400, 9), sound(900, 0), end}, ms: 500, over: true},
		"an answer without sound": {events: []Event{{Begins: true}, sound(400, 0), end}, over: true, silence: true},
	} {
		r, n, over := NewRecital(text), 0, false
		for _, ev := range tc.events {
			pcm, o := r.Add(ev)
			n, over = n+len(pcm), o
		}
		if n/48 != tc.ms || over != tc.over || r.Heard() == tc.silence {
			t.Errorf("%s: %d ms, over %v, heard %v", name, n/48, over, r.Heard())
		}
	}
}
