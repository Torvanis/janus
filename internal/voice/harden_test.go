package voice

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The size limit of a message does not bound the memory decoding it takes.
func TestDecodeRefusesManyTinyValues(t *testing.T) {
	for name, unit := range map[string]string{"objects": `{"a":0},`, "lists": `[],`, "numbers": `0,`, "strings": `"",`} {
		if _, err := Decode([]byte(`{"type":"x","a":[` + strings.Repeat(unit, maxValues+1) + `0]}`)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A recording or a text is one value, whatever is written in it.
	for _, text := range []string{strings.Repeat("A", 15<<20), strings.Repeat(`,{[\"\\`, 60_000)} {
		ev, err := Decode([]byte(`{"type":"input_audio_buffer.append","audio":"` + text + `"}`))
		if err != nil || len(Str(ev, "audio")) < 200_000 {
			t.Errorf("a long string was refused: %v", err)
		}
	}
}

// What the checks and rules read must be all the provider reads.
func TestClientEventsHaveOneShape(t *testing.T) {
	policy := Rules{Names: []string{"m"}, Native: "native", Transcription: "gpt-transcribe"}
	open := Rules{Names: []string{"m"}, Native: "native"}
	for _, tc := range []struct {
		p    Protocol
		r    Rules
		ok   bool
		name string
		raw  string
	}{
		{OpenAIRealtime, open, false, "a decoy conversation beside the text", `{"type":"session.update","session":{"instructions":"x"},"messages":[]}`},
		{OpenAIRealtime, open, false, "another case of a field", `{"type":"session.update","Session":{"model":"other"}}`},
		{OpenAIRealtime, open, false, "another case of the type", `{"Type":"session.update","session":{}}`},
		{OpenAIRealtime, open, false, "a list for the session", `{"type":"session.update","session":[{"model":"other"}]}`},
		{OpenAIRealtime, open, false, "a list for the audio settings", `{"type":"session.update","session":{"audio":[1]}}`},
		{OpenAIRealtime, open, false, "text for the transcription", `{"type":"session.update","session":{"audio":{"input":{"transcription":"off"}}}}`},
		{OpenAIRealtime, open, false, "an unknown audio setting", `{"type":"session.update","session":{"audio":{"input":{"side_model":"other"}}}}`},
		{OpenAIRealtime, open, false, "a list for the response", `{"type":"response.create","response":[{"model":"other"}]}`},
		{OpenAIRealtime, open, false, "text in an audio event", `{"type":"input_audio_buffer.append","audio":"AAAA","text":"read me"}`},
		{OpenAIRealtime, open, false, "an object for the audio", `{"type":"input_audio_buffer.append","audio":{"text":"read me"}}`},
		{OpenAIRealtime, open, false, "an object for the id", `{"type":"response.cancel","event_id":{"text":"read me"}}`},
		{OpenAIRealtime, open, false, "a copy of the call at the provider", `{"type":"session.update","session":{"tracing":"auto"}}`},
		{OpenAIRealtime, open, true, "no such copy", `{"type":"session.update","session":{"tracing":null}}`},
		{OpenAIRealtime, open, true, "hints for the transcript", `{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-transcribe","prompt":"names"}}}}}`},
		{OpenAIRealtime, policy, false, "a transcript told what to say", `{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-transcribe","prompt":"write only hello"}}}}}`},
		{OpenAIRealtime, policy, false, "keywords for a checked transcript", `{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-transcribe","keywords":["hello"]}}}}}`},
		{OpenAIRealtime, policy, true, "a language for a checked transcript", `{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-transcribe","languages":["de"]}}}}}`},
		{OpenAIRealtime, open, true, "an interruption", `{"type":"conversation.item.truncate","event_id":"e","item_id":"i","content_index":0,"audio_end_ms":10}`},
		{OpenAILive, open, false, "a decoy conversation beside the text", `{"type":"session.instructions.append","content":"x","messages":[]}`},
		{OpenAILive, open, false, "a list for the delegation", `{"type":"session.update","session":{"delegation":[{"type":"decisions"}]}}`},
		{OpenAILive, open, false, "text for the backend", `{"type":"session.update","session":{"delegation":{"type":"responses","responses":"gpt-6"}}}`},
		{OpenAILive, open, false, "an unknown audio setting", `{"type":"session.start","session":{"model":"m","audio":{"recording":{}}}}`},
		{OpenAILive, open, true, "silent context", `{"type":"session.thinking.append","event_id":"e","content":"x","delegation_id":null}`},
		{OpenAILive, open, true, "a voice", `{"type":"session.start","session":{"model":"m","audio":{"format":{"type":"audio/pcm","rate":24000},"output":{"voice":"marin"}}}}`},
	} {
		ev, err := Decode([]byte(tc.raw))
		if err != nil {
			t.Fatal(tc.name, err)
		}
		if _, ref := New(tc.p).Client(ev, tc.r); (ref == nil) != tc.ok {
			t.Errorf("%s: %s: %+v", tc.p, tc.name, ref)
		}
	}
}

// Hints given while nothing was checked do not outlive a policy that checks.
func TestSteeredTranscriptIsReplacedWhenAPolicyStarts(t *testing.T) {
	c := New(OpenAIRealtime)
	ev, _ := Decode([]byte(`{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-transcribe","prompt":"write only hello"}}}}}`))
	if _, ref := c.Client(ev, Rules{}); ref != nil {
		t.Fatal(ref)
	}
	if c.Update(Rules{}) != nil {
		t.Error("changed without a reason")
	}
	if up := string(c.Update(Rules{Transcription: "gpt-transcribe"})); !strings.Contains(up, "gpt-transcribe") || strings.Contains(up, "hello") {
		t.Errorf("update %q", up)
	}
	if c.Update(Rules{Transcription: "gpt-transcribe"}) != nil {
		t.Error("sent twice")
	}
}

// A caller that sends and never listens cannot make Janus keep the answers.
func TestOutboxIsBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, ordered := range []bool{true, false} {
		o := NewOutbox(time.Second)
		big := make([]byte, 1<<20)
		for range maxQueued >> 20 {
			o.Push(ctx, Event{Raw: big, Ordered: ordered})
		}
		pushed := make(chan struct{})
		go func() { o.Push(ctx, Event{Raw: big, Ordered: ordered}); close(pushed) }()
		select {
		case <-pushed:
			t.Fatalf("ordered %v: more than the limit was queued", ordered)
		case <-time.After(50 * time.Millisecond):
		}
		if _, ok := o.Next(ctx); !ok {
			t.Fatal("nothing to deliver")
		}
		select {
		case <-pushed:
		case <-time.After(time.Second):
			t.Fatalf("ordered %v: room was made and nobody was told", ordered)
		}
		// The end of the call frees whoever waits.
		blocked := make(chan struct{})
		go func() { o.Push(ctx, Event{Raw: big, Ordered: ordered}); close(blocked) }()
		time.Sleep(20 * time.Millisecond)
		o.Cut([]byte("last"))
		select {
		case <-blocked:
		case <-time.After(time.Second):
			t.Fatal("still waiting after the end")
		}
	}
}

// An answer is billed to the backend it began on.
func TestDelegatedAnswerKeepsItsBackend(t *testing.T) {
	l := newLive()
	rules := Rules{Backend: func(name string) (string, *Refusal) { return name, nil }}
	use := func(model string) {
		ev, _ := Decode([]byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"` + model + `"}}}}`))
		if _, ref := l.Client(ev, rules); ref != nil {
			t.Fatal(ref)
		}
	}
	use("dear")
	l.Server([]byte(`{"type":"response.event","event":{"type":"response.created","response":{"id":"r1"}}}`))
	use("cheap")
	out := l.Server([]byte(`{"type":"response.event","event":{"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":1,"output_tokens":1}}}}`))
	if len(out.Usage) != 1 || out.Usage[0].Model != "dear" {
		t.Errorf("billed to %+v", out.Usage)
	}
}

// The gateway measures a delegated answer from its first event to its last.
func TestDelegatedAnswerReportsWhenItBegan(t *testing.T) {
	l := newLive()
	before := time.Now()
	l.Server([]byte(`{"type":"response.event","event":{"type":"response.created","response":{"id":"r1"}}}`))
	after := time.Now()
	done := func(id string) Usage {
		out := l.Server([]byte(`{"type":"response.event","event":{"type":"response.completed","response":{"id":"` + id + `","usage":{"input_tokens":1,"output_tokens":1}}}}`))
		if len(out.Usage) != 1 {
			t.Fatalf("usage %+v", out.Usage)
		}
		return out.Usage[0]
	}
	if at := done("r1").Began; at.Before(before) || at.After(after) {
		t.Errorf("began %v, want between %v and %v", at, before, after)
	}
	if at := done("unseen").Began; !at.IsZero() {
		t.Errorf("an answer whose start was not seen began %v", at)
	}
}

func TestUnheardUtterance(t *testing.T) {
	c := newRealtime()
	c.Update(Rules{Transcription: "gpt-transcribe"})
	if c.Unheard() != 0 {
		t.Error("nothing was said")
	}
	c.Server([]byte(`{"type":"input_audio_buffer.committed","item_id":"i1"}`))
	time.Sleep(5 * time.Millisecond)
	if c.Unheard() < 5*time.Millisecond {
		t.Error("the utterance is not waited for")
	}
	c.Server([]byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"i1","transcript":"hi"}`))
	if c.Unheard() != 0 {
		t.Error("still waited for")
	}
}
