package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// useVoice picks the person's voice model for Chat.
func (g *voiceRig) useVoice(t *testing.T, sess *auth.Session, model, name string) {
	t.Helper()
	if rec := g.h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"voice_model": model, "voice_name": name}); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
}

// calls has the voice model use its function, as both providers report it.
func (c *fakeVoiceConn) callsJanus(resp, call, question string) {
	args, _ := json.Marshal(map[string]string{"question": question})
	c.send(map[string]any{"type": "response.function_call_arguments.done", "response_id": resp, "item_id": "fc_" + call, "call_id": call, "name": voice.AskTool, "arguments": string(args)})
}

// outputs are the answers to function calls that reached the provider.
func (c *fakeVoiceConn) outputs() map[string]string {
	out := map[string]string{}
	for _, ev := range c.heard("conversation.item.create") {
		if item := ev["item"].(map[string]any); item["type"] == "function_call_output" {
			out[item["call_id"].(string)] = item["output"].(string)
		}
	}
	return out
}

// TestChatVoiceGrokAsksTheChatModel follows one question through Grok: its
// function call becomes a normal chat reply of the person's own model, whose
// first paragraph it says.
func TestChatVoiceGrokAsksTheChatModel(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	conv := g.chat(t, sess, "test-model")
	sent := chatSend(t, g.h, sess, conv, map[string]any{"content": "We talked about Paris.", "model": "test-model"})
	chatEvents(t, g.h, sess, sent["run_id"].(string), "")
	g.useVoice(t, sess, "grok-voice-3.0", "eve")
	g.h.streamFrames = answerFrames("The tower is ", "330 metres tall.", "\n\n", "| Part | Height |\n|---|---|\n| Antenna | 30 m |")
	p, prov := g.startPage(t, g.urlA, sess, conv)

	voiceWait(t, "the session to be set up", func() bool { return len(prov.heard("session.update")) == 1 })
	session := prov.heard("session.update")[0]["session"].(map[string]any)
	tools := session["tools"].([]any)
	if session["voice"] != "eve" || len(tools) != 1 || tools[0].(map[string]any)["name"] != voice.AskTool || !strings.Contains(session["instructions"].(string), "The person: We talked about Paris.") {
		t.Fatalf("session = %v", session)
	}

	prov.grokHears("q1", "How tall is the Eiffel tower?")
	prov.grokBegins("r1")
	prov.grokSays("r1", 480, "Let me check.")
	prov.callsJanus("r1", "call_1", "How tall is the Eiffel tower?")
	voiceWait(t, "the chat model's answer", func() bool {
		msgs, err := g.h.store.ListChatMessages(context.Background(), conv)
		return err == nil && len(msgs) == 4 && msgs[3].Status == store.ChatStatusComplete
	})
	time.Sleep(200 * time.Millisecond)
	if n := len(prov.heard("response.create")); n != 0 || len(prov.outputs()) != 0 {
		t.Fatalf("Grok was told while it was still answering, which drops that answer (%d)", n)
	}
	prov.grokDone("r1", "completed", 2)
	voiceWait(t, "Grok to be asked to speak", func() bool { return len(prov.heard("response.create")) == 1 })
	if out := prov.outputs(); out["call_1"] != "The tower is 330 metres tall." {
		t.Errorf("Grok was told %q", out)
	}
	prov.grokBegins("r2")
	prov.grokSays("r2", 960, "It is 330 metres tall.")
	prov.grokDone("r2", "completed", 4)
	p.heardUntil(1440)
	end := p.hangUp()
	if end["reason"] != voiceCompleted || end["cost_usd"].(float64) <= 0 {
		t.Errorf("ended = %v", end)
	}
	_, msgs := g.thread(t, sess, conv)
	if len(msgs) != 4 {
		t.Fatalf("messages = %v", msgs)
	}
	q, a := msgs[2], msgs[3]
	if q["content"] != "How tall is the Eiffel tower?" || a["model"] != "test-model" || a["parent_id"] != q["id"] || !strings.Contains(a["content"].(string), "| Antenna") {
		t.Errorf("messages = %v", msgs)
	}
	if spoken := a["spoken"].(map[string]any); spoken["heard"] != "Let me check. It is 330 metres tall." {
		t.Errorf("spoken = %v", spoken)
	}
	g.h.upstreamMu.Lock()
	body := string(g.h.upstreamRequests[len(g.h.upstreamRequests)-1].Body)
	g.h.upstreamMu.Unlock()
	if !strings.Contains(body, "asked in a voice call") || !strings.Contains(body, "We talked about Paris") {
		t.Errorf("chat request = %s", body)
	}
	row := g.row(t)
	if v := row.BillingDetail.Voice; row.ModelName != "grok-voice-3.0" || row.CostNano <= 0 || v.Messages != 0 {
		t.Errorf("call row = %+v %+v: nothing Janus says should be a text message xAI bills", row, v)
	}
}

// OpenAI's Realtime models ask the same way. There the question's transcript
// can come after the function call, and what the person asked is what they
// said, not what the voice model made of it.
func TestChatVoiceRealtimeAsksTheChatModel(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "gpt-realtime-2.1", "cedar")
	g.h.streamFrames = answerFrames("Paris.")
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.send(map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "q1", "audio_start_ms": 100})
	prov.send(map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "q1", "audio_end_ms": 900})
	prov.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": "q1"})
	prov.respond()
	prov.callsJanus("resp_1", "call_1", "Capital city of France")
	prov.done("completed", 26, 38, 0, 0, 20, 40)
	time.Sleep(100 * time.Millisecond)
	if n := g.h.upstreamCount(); n != 0 {
		t.Fatalf("the chat model was asked before the question was written down")
	}
	prov.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "q1", "transcript": "What's the capital of France?"})
	voiceWait(t, "the answer", func() bool { return prov.outputs()["call_1"] == "Paris." && len(prov.heard("response.create")) == 1 })
	p.hangUp()
	if _, msgs := g.thread(t, sess, p.conv); len(msgs) != 2 || msgs[0]["content"] != "What's the capital of France?" || msgs[1]["model"] != "test-model" {
		t.Errorf("messages = %v", msgs)
	}
}

// Without a transcript the voice model's own words are the question.
func TestChatVoiceQuestionWithoutATranscript(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "gpt-realtime-2.1", "")
	g.h.streamFrames = answerFrames("Paris.")
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.send(map[string]any{"type": "input_audio_buffer.committed", "item_id": "q1"})
	prov.respond()
	prov.callsJanus("resp_1", "call_1", "Capital city of France")
	prov.done("completed", 26, 38, 0, 0, 20, 40)
	prov.send(map[string]any{"type": "conversation.item.input_audio_transcription.failed", "item_id": "q1", "error": map[string]any{"code": "x"}})
	voiceWait(t, "the answer", func() bool { return prov.outputs()["call_1"] == "Paris." })
	p.hangUp()
	if _, msgs := g.thread(t, sess, p.conv); len(msgs) != 2 || msgs[0]["content"] != "Capital city of France" {
		t.Errorf("messages = %v", msgs)
	}
}

// Speaking on while an answer is prepared: the first work stops, both calls get
// an output, and one answer covers everything.
func TestChatVoiceGrokSpeakingAgain(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "grok-voice-3.0", "")
	g.h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"Let me think"}}]}`}
	hold := make(chan struct{})
	g.h.streamHold, g.h.streamSent = hold, make(chan struct{}, 4)
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.grokHears("q1", "Plan a trip to Paris")
	prov.grokBegins("r1")
	prov.callsJanus("r1", "call_1", "Plan a trip to Paris")
	prov.grokDone("r1", "completed", 2)
	<-g.h.streamSent
	g.written(t, "Let me think")
	n := g.h.upstreamCount()
	prov.grokHears("q2", "For three people")
	prov.grokBegins("r2")
	prov.callsJanus("r2", "call_2", "Plan a trip to Paris for three people")
	prov.grokDone("r2", "completed", 4)
	<-g.h.streamSent
	g.h.upstreamMu.Lock()
	body := string(g.h.upstreamRequests[n].Body)
	g.h.upstreamMu.Unlock()
	if !strings.Contains(body, "Plan a trip to Paris") || !strings.Contains(body, "For three people") || !strings.Contains(body, "went on speaking") {
		t.Errorf("asked again with %s", body)
	}
	if out := prov.outputs(); !strings.Contains(out["call_1"], "went on speaking") || len(prov.heard("response.create")) != 0 {
		t.Errorf("Grok was told %v and asked to speak %d times", out, len(prov.heard("response.create")))
	}
	close(hold)
	voiceWait(t, "the one answer", func() bool { return prov.outputs()["call_2"] != "" && len(prov.heard("response.create")) == 1 })
	p.hangUp()
	_, msgs := g.thread(t, sess, p.conv)
	if len(msgs) != 4 || msgs[1]["status"] != store.ChatStatusStopped || msgs[2]["content"] != "For three people" {
		t.Errorf("messages = %v", msgs)
	}
}

// A model that is not content with an answer can go on asking for ever. Every
// call gets an output, the chat model is asked once, and Grok speaks about the
// repeats once.
func TestChatVoiceGrokAsksTwice(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "grok-voice-3.0", "")
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.grokHears("q1", "What time is it?")
	for i, call := range []string{"call_1", "call_2", "call_3"} {
		resp := "r" + call
		prov.grokBegins(resp)
		prov.callsJanus(resp, call, "What time is it?")
		prov.grokDone(resp, "completed", float64(i+1))
		voiceWait(t, "an output for "+call, func() bool { return prov.outputs()[call] != "" })
	}
	time.Sleep(150 * time.Millisecond)
	if n := g.h.upstreamCount(); n != 1 {
		t.Errorf("the chat model was asked %d times", n)
	}
	if n := len(prov.heard("response.create")); n != 2 {
		t.Errorf("Grok was asked to speak %d times, want once for the answer and once more", n)
	}
	p.hangUp()
}

// An answer that is ready while the person talks waits for its moment, and is
// said with what comes next.
func TestChatVoiceGrokAnswerWaitsForThePerson(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "grok-voice-3.0", "")
	g.h.streamFrames = answerFrames("Paris.")
	hold := make(chan struct{})
	g.h.streamHold, g.h.streamSent = hold, make(chan struct{}, 4)
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.grokHears("q1", "What is the capital of France?")
	prov.grokBegins("r1")
	prov.callsJanus("r1", "call_1", "What is the capital of France?")
	prov.grokDone("r1", "completed", 2)
	<-g.h.streamSent
	prov.send(map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "q2", "audio_start_ms": 5000})
	time.Sleep(50 * time.Millisecond)
	close(hold)
	voiceWait(t, "the output", func() bool { return prov.outputs()["call_1"] == "Paris." })
	time.Sleep(200 * time.Millisecond)
	if len(prov.heard("response.create")) != 0 {
		t.Fatal("Grok was asked to talk into the person's words")
	}
	prov.send(map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "q2", "audio_end_ms": 5400})
	prov.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "q2", "transcript": "Mm-hm."})
	prov.grokBegins("r2")
	prov.grokSays("r2", 960, "It is Paris.")
	prov.grokDone("r2", "completed", 5)
	p.heardUntil(960)
	p.hangUp()
	if len(prov.heard("response.create")) != 0 {
		t.Error("Grok was asked to say again what it had just said")
	}
	_, msgs := g.thread(t, sess, p.conv)
	if len(msgs) != 3 || msgs[1]["spoken"].(map[string]any)["heard"] != "It is Paris." {
		t.Errorf("what was said for the first question is not with its answer: %v", msgs)
	}
}

// An answer that comes while the person asks the next question is not said by
// the response to that question, which only asks Janus again. It is said with
// the next answer.
func TestChatVoiceGrokSaysBothAnswers(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "grok-voice-3.0", "")
	g.h.streamFrames = answerFrames("It is 330 metres tall.")
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.grokHears("q1", "How tall is the Eiffel tower?")
	prov.grokBegins("r1")
	prov.grokSays("r1", 480, "Let me check.")
	prov.callsJanus("r1", "call_1", "How tall is the Eiffel tower?")
	prov.send(map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "q2", "audio_start_ms": 5000})
	prov.grokDone("r1", "completed", 2)
	voiceWait(t, "the first output", func() bool { return prov.outputs()["call_1"] != "" })
	g.h.streamFrames = answerFrames("It is 93 metres tall.")
	prov.send(map[string]any{"type": "input_audio_buffer.speech_stopped", "item_id": "q2", "audio_end_ms": 6000})
	prov.send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "q2", "transcript": "And the Statue of Liberty?"})
	prov.grokBegins("r2")
	prov.grokSays("r2", 480, "Checking the statue.")
	prov.callsJanus("r2", "call_2", "How tall is the Statue of Liberty?")
	prov.grokDone("r2", "completed", 5)
	voiceWait(t, "both answers", func() bool {
		out := prov.outputs()["call_2"]
		return strings.Contains(out, "330") && strings.Contains(out, "93")
	})
	prov.grokBegins("r3")
	prov.grokSays("r3", 960, "330 and 93 metres.")
	prov.grokDone("r3", "completed", 7)
	p.heardUntil(1920)
	p.hangUp()
	_, msgs := g.thread(t, sess, p.conv)
	if len(msgs) != 4 || msgs[1]["spoken"].(map[string]any)["heard"] != "Let me check." || msgs[3]["spoken"].(map[string]any)["heard"] != "Checking the statue. 330 and 93 metres." {
		t.Errorf("messages = %v", msgs)
	}
}

// Grok's words come seconds ahead of its voice. What counts as heard goes by
// where they are in the speech.
func TestChatVoiceGrokInterrupted(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	g.useVoice(t, sess, "grok-voice-3.0", "")
	p, prov := g.startPage(t, g.urlB, sess, g.chat(t, sess, "test-model"))
	prov.grokHears("q1", "Say the numbers")
	prov.grokBegins("r1")
	words := "one two three four five six seven eight nine ten"
	prov.send(map[string]any{"type": "response.output_audio_transcript.delta", "response_id": "r1", "item_id": "r1", "delta": words})
	for range 10 {
		prov.send(map[string]any{"type": "response.output_audio.delta", "response_id": "r1", "item_id": "r1", "delta": pcm(400)})
	}
	prov.send(map[string]any{"type": "response.output_audio_transcript.done", "response_id": "r1", "item_id": "r1", "transcript": words})
	prov.grokDone("r1", "completed", 3)
	p.heardUntil(1200)
	p.send(map[string]any{"type": "interrupted", "at": 1200})
	prov.grokHears("q2", "Stop please")
	p.wait("discard")
	voiceWait(t, "the interruption's words", func() bool {
		all := p.events("caption")
		return len(all) > 0 && all[len(all)-1]["text"] == "Stop please"
	})
	p.hangUp()
	if n := len(prov.heard("conversation.item.truncate")); n != 0 {
		t.Errorf("%d truncations: xAI knows what was heard", n)
	}
	_, msgs := g.thread(t, sess, p.conv)
	if len(msgs) != 3 || msgs[1]["content"] != "one two three" || msgs[1]["spoken"].(map[string]any)["interrupted"] != true {
		t.Errorf("messages = %v", msgs)
	}
}

// Grok's voices are its own, and a voice of another provider is not sent to it.
func TestChatVoiceGrokVoices(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	rec := g.h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil)
	var out struct {
		Voice chatVoiceView `json:"voice"`
	}
	decodeInto(t, rec, &out)
	if m := out.Voice.has("grok-voice-3.0"); m == nil || m.Kind != voice.XAIRealtime || len(out.Voice.Voices[voice.XAIRealtime]) < 20 {
		t.Fatalf("voice = %+v", out.Voice)
	}
	if out.Voice.DefaultModel != "gpt-live-1.2" {
		t.Errorf("the default is %s", out.Voice.DefaultModel)
	}
	g.useVoice(t, sess, "grok-voice-3.0", "cedar")
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	p.hangUp()
	if v, sent := prov.heard("session.update")[0]["session"].(map[string]any)["voice"]; sent {
		t.Errorf("Grok was asked for the voice %v", v)
	}
}
