package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// wholeWords puts a list of whole-word terms in force. The longest term
// decides how far back a scan begins.
func (g *voiceRig) wholeWords(t *testing.T, mode string, terms ...string) {
	t.Helper()
	g.policy(t, func(p *store.SecgwPolicy) {
		list := &store.SecgwTermList{Name: "Fruit", Terms: terms, MatchMode: store.SecgwTermExact, Severity: "high"}
		if err := g.h.store.CreateSecgwTermList(context.Background(), list, g.h.server.Cipher); err != nil {
			t.Fatal(err)
		}
		p.Checks[0].Mode = mode
		p.Checks[0].Options = json.RawMessage(`{"term_list_ids":["` + list.ID + `"]}`)
	})
}

// berrySentence puts word at a different distance from the end each time.
func berrySentence(i int, word string) string {
	return strings.Repeat("a", i%23+1) + " we had some " + word + " tea with milk and a small biscuit in the garden after lunch, it was sunny and everyone liked the cake. "
}

// A whole-word term is not found at the end of a longer word, wherever the
// scan of the newest words begins, and is found as a word of its own, however
// it is split into pieces.
func TestVoiceWholeWordTerm(t *testing.T) {
	for _, longest := range []string{"elderflowers", "a phrase of 20 chars", "a phrase of 27 letters here"} {
		g := newVoiceRig(t)
		g.wholeWords(t, store.SecgwModeObserve, "berry", longest)
		eng, err := g.a.secgwEngine(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		eff := eng.Resolve(secgw.Subject{UserID: g.h.user.ID})
		found := func(text string, size int) (offsets []int) {
			guard := &voiceGuard{eng: eng, eff: eff}
			for at := 0; at < len(text); at += size {
				_, _ = guard.heard(&voice.Event{Transcripts: []voice.Transcript{{Speaker: voice.Model, Text: text[at:min(at+size, len(text))]}}})
			}
			for _, v := range guard.found() {
				offsets = append(offsets, v.Offset)
			}
			return offsets
		}
		for i := range 23 {
			for size := 1; size <= 12; size++ {
				if at := found(berrySentence(i, "strawberry"), size); len(at) > 0 {
					t.Fatalf("longest term %q, sentence %d in pieces of %d: \"berry\" found at %v, it was not said", longest, i, size, at)
				}
				text := berrySentence(i, "berry")
				if at := found(text, size); len(at) != 1 || at[0] != strings.Index(text, "berry") {
					t.Fatalf("longest term %q, sentence %d in pieces of %d: found at %v, said once at %d", longest, i, size, at, strings.Index(text, "berry"))
				}
			}
		}
	}
}

// The same through a call: it goes on, and ends when the word is really said.
func TestVoiceCallGoesOnWhenATermIsInsideALongerWord(t *testing.T) {
	g := newVoiceRig(t)
	g.wholeWords(t, store.SecgwModeBlock, "berry", "a phrase of 20 chars")
	c, p := g.startLive(t, g.urlA)
	say := func(words string) {
		p.send(map[string]any{"type": "session.output_transcript.delta", "delta": words})
	}
	for i := range 12 {
		for _, w := range strings.SplitAfter(berrySentence(i, "strawberry"), " ") {
			say(w)
		}
	}
	say("That was all. ")
	voiceWait(t, "the last words", func() bool {
		raw, _ := json.Marshal(c.events("session.output_transcript.delta"))
		return strings.Contains(string(raw), "That was all.") || len(c.events("error")) > 0
	})
	if e := c.events("error"); len(e) > 0 {
		t.Fatalf("the call was ended, though \"berry\" was not said: %v", e)
	}
	say("One ber")
	say("ry. ")
	if _, last := c.ends(); last["code"] != CodeSecurityBlocked {
		t.Fatalf("ended with %v", last)
	}
	if e := g.row(t); e.SecgwViolations != 1 {
		t.Errorf("%d findings, want the one word", e.SecgwViolations)
	}
}

// A word at the start of a line in a tool call's arguments is a word.
func TestVoiceToolCallArgumentsAreReadDecoded(t *testing.T) {
	g := newVoiceRig(t)
	g.wholeWords(t, store.SecgwModeBlock, "berry")
	c, p := g.startRealtime(t, g.urlA)
	p.respond()
	args := `{"content":"Shopping list\nberry jam"}`
	for at := 0; at < len(args); at += 4 {
		p.send(map[string]any{"type": "response.function_call_arguments.delta", "item_id": "f1", "delta": args[at:min(at+4, len(args))]})
	}
	p.send(map[string]any{"type": "response.function_call_arguments.done", "item_id": "f1", "arguments": args})
	p.send(map[string]any{"type": "response.output_text.delta", "item_id": "m1", "delta": "That was all. "})
	voiceWait(t, "the end of the call", func() bool {
		return len(c.events("error")) > 0 || len(c.events("response.output_text.delta")) > 0
	})
	if len(c.events("error")) == 0 {
		t.Fatal("the term was not found")
	}
	if raw := fmt.Sprint(c.events("response.function_call_arguments.delta")); strings.Contains(raw, "jam") {
		t.Errorf("delivered: %s", raw)
	}
}
