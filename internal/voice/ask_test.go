package voice

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// asking plays a conversation in which the model asks Janus, and writes down
// what Janus sends: "out <call>: text", "note: text" and "speak".
type asking struct {
	t *testing.T
	d Dialogue
	c Codec
}

func newAsking(t *testing.T, p Protocol) *asking {
	c := New(p)
	d := c.(Dialogue)
	d.Open(Setup{Instructions: "Be kind.", Transcriber: "gpt-transcribe"})
	return &asking{t: t, d: d, c: c}
}

func (a *asking) gets(format string, args ...any) {
	a.t.Helper()
	raw := fmt.Sprintf(format, args...)
	if !json.Valid([]byte(raw)) {
		a.t.Fatalf("no event: %s", raw)
	}
	a.c.Server([]byte(raw))
}

func (a *asking) begins(id string) {
	a.gets(`{"type":"response.created","response":{"id":%q,"status":"in_progress"}}`, id)
}

func (a *asking) says(id string) {
	a.gets(`{"type":"response.output_audio.delta","response_id":%q,"item_id":"item_%s","delta":"AAAA"}`, id, id)
}

func (a *asking) calls(id, call string) {
	a.gets(`{"type":"response.function_call_arguments.done","response_id":%q,"call_id":%q,"arguments":"{}"}`, id, call)
}

func (a *asking) ends(id, status string) {
	a.gets(`{"type":"response.done","response":{"id":%q,"status":%q}}`, id, status)
}

func (a *asking) speech(what string) {
	a.gets(`{"type":"input_audio_buffer.speech_%s","item_id":"q"}`, what)
}

func (a *asking) wants(what string, sent []map[string]any, want ...string) {
	a.t.Helper()
	var got []string
	for _, ev := range sent {
		item := Obj(ev, "item")
		switch {
		case ev["type"] == "response.create":
			got = append(got, "speak")
		case Str(item, "type") == "function_call_output":
			got = append(got, "out "+Str(item, "call_id")+": "+Str(item, "output"))
		default:
			raw, _ := json.Marshal(item["content"])
			got = append(got, "note: "+string(raw))
		}
	}
	if len(got) != len(want) {
		a.t.Fatalf("%s: sent %q, want %q", what, got, want)
	}
	for i := range got {
		if !strings.Contains(got[i], want[i]) {
			a.t.Errorf("%s: sent %q, want %q", what, got[i], want[i])
		}
	}
}

func TestAnswersWaitForTheirMoment(t *testing.T) {
	for _, p := range []Protocol{XAIRealtime, OpenAIRealtime} {
		t.Run(string(p), func(t *testing.T) {
			a := newAsking(t, p)
			a.begins("r1")
			a.says("r1")
			a.calls("r1", "c1")
			a.wants("while the model speaks", a.d.Answer("c1", "Paris.", true))
			a.ends("r1", "completed")
			a.wants("when it is done", a.d.Due(), "out c1: Paris.", "speak")
			a.wants("once", a.d.Due())
			a.begins("r2")

			// The person speaks before a word was said: still owed. The
			// provider's own response then only asks the next question.
			a.speech("started")
			a.ends("r2", "cancelled")
			a.wants("while the person speaks", a.d.Due())
			a.speech("stopped")
			a.wants("the provider begins by itself", a.d.Due())
			a.begins("r3")
			a.says("r3")
			a.calls("r3", "c2")
			a.ends("r3", "completed")
			a.wants("the next answer brings the first", a.d.Answer("c2", "Rome.", true), "out c2: The person has not heard", "speak")
			a.begins("r4")
			a.says("r4")
			a.speech("started")
			a.ends("r4", "cancelled")
			a.speech("stopped")
			a.begins("r5")
			a.says("r5")
			a.calls("r5", "c3")
			a.ends("r5", "completed")
			a.wants("an answer that was cut short was heard", a.d.Answer("c3", "Oslo.", true), "out c3: Oslo.", "speak")
			a.begins("r6")
			a.says("r6")
			a.ends("r6", "completed")
			a.wants("a second word about the same call", a.d.Answer("c3", "It failed.", true), "note: ", "speak")
		})
	}
}

func TestAnswerToAPersonWhoOnlyCoughed(t *testing.T) {
	a := newAsking(t, XAIRealtime)
	a.speech("started")
	a.wants("while there is a sound", a.d.Answer("c1", "Paris.", true), "out c1: Paris.")
	a.speech("stopped")
	a.c.(*grok).heard = time.Now().Add(-beginWait - time.Second)
	a.wants("nothing came of it", a.d.Due(), "speak")
}

func TestAnswerIsTakenBack(t *testing.T) {
	a := newAsking(t, XAIRealtime)
	a.begins("r1")
	a.calls("r1", "c1")
	a.wants("queued", a.d.Answer("c1", "Paris.", true))
	a.wants("dropped", a.d.Drop("c1", "They went on speaking."))
	a.ends("r1", "completed")
	a.wants("only why", a.d.Due(), "out c1: They went on")
	a.wants("a call that has its output needs no more", a.d.Drop("c1", "Again."))
}

// OpenAI refuses a request to speak while it is writing an answer; it is made
// again when that is over, and the client never hears of it.
func TestRefusedRequestToSpeakIsRepeated(t *testing.T) {
	a := newAsking(t, OpenAIRealtime)
	a.wants("asked", a.d.Answer("c1", "Paris.", true), "out c1: Paris.", "speak")
	if ev := a.c.Server([]byte(`{"type":"error","error":{"code":"conversation_already_has_active_response","message":"busy"}}`)); ev.Raw != nil {
		t.Error("the refusal was passed on")
	}
	a.wants("again", a.d.Due(), "speak")
}

// Now and then xAI never takes an utterance for complete.
func TestGrokUtteranceThatNeverEnds(t *testing.T) {
	a := newAsking(t, XAIRealtime)
	g := a.c.(*grok)
	settings := func(kind string) []Usage {
		return a.c.Server([]byte(`{"type":"session.updated","session":{"instructions":"","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":{"type":"` + kind + `"}}}}}`)).Usage
	}
	a.speech("started")
	a.speech("stopped")
	a.wants("a pause", a.d.Due())
	g.paused = time.Now().Add(-stuckAfter - time.Second)
	sent := a.d.Due()
	if len(sent) != 2 || Obj(sent[0], "session")["turn_detection"] != nil || Str(Obj(Obj(sent[1], "session"), "turn_detection"), "type") != "server_vad" {
		t.Fatalf("sent %v", sent)
	}
	for _, ev := range sent {
		if _, ref := a.c.Client(ev, Rules{}); ref != nil {
			t.Fatal(ref)
		}
	}
	if settings("client_controlled") != nil || settings("server_vad") != nil || settings("server_vad") == nil {
		t.Error("the bill follows a pause of the detection that lasts no time")
	}
	a.wants("once", a.d.Due())
	a.speech("started")
	a.speech("stopped")
	g.paused = time.Now().Add(-stuckAfter - time.Second)
	a.gets(`{"type":"input_audio_buffer.committed","item_id":"q"}`)
	a.wants("a complete one", a.d.Due())
}

// xAI's errors name no event. The one about Janus's own request to stop is
// Janus's business, the one about the caller's is the caller's.
func TestGrokNothingToStop(t *testing.T) {
	a := newAsking(t, XAIRealtime)
	failed := func() []byte {
		return a.c.Server([]byte(`{"type":"error","error":{"message":"Cancellation failed: no active response found"}}`)).Raw
	}
	a.begins("r1")
	if len(a.c.Finish()) == 0 {
		t.Fatal("the answer was not stopped")
	}
	if failed() != nil {
		t.Error("the caller sees an error about Janus's request")
	}
	if failed() == nil {
		t.Error("the caller does not see its own")
	}
}

// A call that no Janus conversation conducts has nothing to do with this: its
// tools are its own.
func TestOtherCallsKeepTheirTools(t *testing.T) {
	c := New(XAIRealtime)
	if ev := c.Server([]byte(`{"type":"response.function_call_arguments.done","response_id":"r","call_id":"c","arguments":"{}"}`)); ev.Delegation != nil || ev.Raw == nil {
		t.Errorf("%+v", ev)
	}
}
