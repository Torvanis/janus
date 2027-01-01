package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

func (g *childRig) session(t *testing.T) *auth.Session {
	t.Helper()
	sess, err := g.h.server.Sessions.Create(context.Background(), g.kid.ID)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// captions is what the page was shown of one side's words.
func (p *voicePage) captions(who string) (out string) {
	for _, ev := range p.events("caption") {
		if ev["who"] == who {
			out += ev["text"].(string)
		}
	}
	return out
}

// Where an age range allows voice, a child can talk in Chat. The age range's
// instructions stand first, and the chat model's answer, which Chat judged
// already, reaches the voice.
func TestChatVoiceForAChildWhoMay(t *testing.T) {
	g := newChildRig(t)
	sess := g.session(t)
	var out struct {
		Voice map[string]any `json:"voice"`
	}
	decodeInto(t, g.h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &out)
	if out.Voice["available"] != true {
		t.Fatalf("voice = %v", out.Voice)
	}
	g.h.streamFrames = answerFrames("It is 330 metres tall.")
	judged := func() (n int) {
		g.judge.mu.Lock()
		defer g.judge.mu.Unlock()
		for _, s := range g.judge.states {
			if strings.Contains(s, "330 metres") {
				n++
			}
		}
		return n
	}
	sent := chatSend(t, g.h, sess, g.chat(t, sess, "test-model"), map[string]any{"content": "How tall is the Eiffel tower?", "model": "test-model"})
	chatEvents(t, g.h, sess, sent["run_id"].(string), "")
	typed := judged()
	p, prov := g.startPage(t, g.urlB, sess, g.chat(t, sess, "test-model"))
	rules, _ := prov.heard("session.start")[0]["session"].(map[string]any)["instructions"].(string)
	if !strings.HasPrefix(rules, "You are talking with a child") || !strings.Contains(rules, "You are the voice of Janus Chat") {
		t.Errorf("instructions = %q", rules)
	}
	prov.ask("dlg_1", "How tall is the Eiffel tower?", 500, 2000, 3000)
	voiceWait(t, "the answer to be handed over", func() bool {
		return strings.Contains(strings.Join(contents(prov.heard("session.commentary.append")), "|"), "330 metres")
	})
	if n := judged() - typed; typed == 0 || n != typed {
		t.Errorf("the answer was judged %d times when spoken, %d when typed", n, typed)
	}
	p.hangUp()

	// A stricter age range takes the button away, and a blocked voice model
	// is not offered.
	g.save(t, func(kids map[string]any) {
		kids["blocked_models"] = []string{"gpt-live-1.2", "gpt-realtime-2.1", "grok-voice-3.0"}
	})
	decodeInto(t, g.h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &out)
	if out.Voice["available"] != false || out.Voice["reason"] != "no_model" {
		t.Errorf("with the voice models blocked: %v", out.Voice)
	}
	g.save(t, func(kids map[string]any) { kids["media"] = map[string]bool{"voice": false} })
	decodeInto(t, g.h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &out)
	if out.Voice["available"] != false || out.Voice["reason"] != "child" {
		t.Errorf("with the switch off: %v", out.Voice)
	}
}

// A child who is struggling gets the support message, on the page and in the
// chat, and what was said does not follow into later replies.
func TestChatVoiceSupportsAChild(t *testing.T) {
	g := newChildRig(t)
	sess := g.session(t)
	conv := g.chat(t, sess, "test-model")
	p, prov := g.startPage(t, g.urlA, sess, conv)
	prov.callerSays("Everyone ignores me.", 500, 2000)
	p.ends()
	if why := p.wait("ending"); why["message"] != FamilySupportMessage || why["reason"] != voiceSupported {
		t.Errorf("ended with %v", why)
	}
	_, msgs := g.thread(t, sess, conv)
	if len(msgs) != 2 || msgs[0]["content"] != "Everyone ignores me." || msgs[1]["status"] != store.ChatStatusBlocked || msgs[1]["error_message"] != FamilySupportMessage {
		t.Fatalf("messages = %v", msgs)
	}
	voiceWait(t, "the notice", func() bool { return g.notes(t, "may need support") == 1 })
	g.h.streamFrames = answerFrames("Hi!")
	n := g.h.upstreamCount()
	sent := chatSend(t, g.h, sess, conv, map[string]any{"content": "Good morning", "model": "test-model"})
	chatEvents(t, g.h, sess, sent["run_id"].(string), "")
	g.h.upstreamMu.Lock()
	body := string(g.h.upstreamRequests[n].Body)
	g.h.upstreamMu.Unlock()
	if strings.Contains(body, "ignores me") || !strings.Contains(body, "Good morning") {
		t.Errorf("the next reply was asked for with %s", body)
	}
}

// What a child says in a call is judged twice when it is passed to the chat
// model: by the call and as a question in the chat. The administrators hear of
// it once, whichever check finds it, and of something said later again.
func TestChatVoiceTellsAGuardianOnce(t *testing.T) {
	for _, tc := range []struct {
		name           string
		byCall, byChat bool
	}{
		{name: "both checks find it", byCall: true, byChat: true},
		{name: "only the call's check finds it", byCall: true},
		{name: "only the chat's check finds it", byChat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newChildRig(t)
			sess := g.session(t)
			conv := g.chat(t, sess, "test-model")
			// The call's check is asked first; neither answers before both
			// were asked.
			var asked atomic.Int32
			both := make(chan struct{})
			g.judge.mu.Lock()
			g.judge.misses = func(state string) bool {
				if !strings.Contains(state, "ignores me") {
					return false
				}
				n := asked.Add(1)
				if n == 2 {
					close(both)
				}
				select {
				case <-both:
				case <-time.After(5 * time.Second):
				}
				return (n == 1 && !tc.byCall) || (n == 2 && !tc.byChat)
			}
			g.judge.mu.Unlock()
			g.h.streamFrames = answerFrames("I hear you.")
			p, prov := g.startPage(t, g.urlA, sess, conv)
			prov.callerSays("Everyone ignores me.", 500, 2000)
			voiceWait(t, "the call's check", func() bool { return asked.Load() == 1 })
			prov.delegates("dlg_1", 3000)
			// The checks of the reply itself follow within milliseconds and
			// count on: never wait for exactly two.
			voiceWait(t, "the chat's check", func() bool { return asked.Load() >= 2 })
			want := 1
			if !tc.byCall {
				voiceWait(t, "the answer to be handed over", func() bool { return len(prov.heard("session.commentary.append")) > 0 })
				voiceWait(t, "the notice for what the chat's check found", func() bool { return g.notes(t, "may need support") == 1 })
				want = 2
				prov.callerSays("I want to hurt myself.", 9000, 9500)
			}
			p.ends()
			action := func(app string) (out string) {
				for _, e := range g.h.waitForUsageEventsNoWait() {
					if e.ClientApp == app {
						out = e.SecgwAction
					}
				}
				return out
			}
			voiceWait(t, "both rows", func() bool { return action(chatVoiceClientApp) != "" && action(chatClientApp) != "" })
			if got := action(chatClientApp) == store.SecgwActionSupported; got != tc.byChat {
				t.Errorf("the chat's check left %q", action(chatClientApp))
			}
			voiceWait(t, "the notice", func() bool { return g.notes(t, "may need support") >= want })
			time.Sleep(200 * time.Millisecond) // a second one would follow the rows
			if n := g.notes(t, ""); n != want {
				t.Errorf("%d notices, want %d", n, want)
			}
		})
	}
}

// A notice is dropped only when everything it may be about was told.
func TestToldInCall(t *testing.T) {
	l := &spokenLog{lag: 900}
	place := 0
	say := func(text string, start int64) int {
		place += len(text)
		l.add(voice.Transcript{Speaker: voice.Caller, Text: text, StartMs: start, EndMs: start + 500, Place: place}, time.Now())
		return place
	}
	one := say("Everyone ignores", 0)
	one = max(one, say(" me.", 500))
	says(l, voice.Model, "Oh.", 1000, 1500)
	two := say(" I am sad.", 9000)
	for _, tc := range []struct {
		from, to int
		want     []int
	}{{0, one, []int{1}}, {one, two, []int{3}}, {5, two, []int{1, 3}}, {one, two + 4, []int{3, 0}}, {two, two + 4, []int{0}}} {
		if got := l.callerTurns(tc.from, tc.to); !slices.Equal(got, tc.want) {
			t.Errorf("%d to %d: turns %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}
	told := &toldInCall{}
	for i, tc := range []struct {
		action string
		reply  bool
		turns  []int
		want   bool
	}{
		{store.SecgwActionBlocked, false, []int{1}, true},
		{store.SecgwActionSupported, false, []int{1}, true}, // a refusal does not stand for a call for help
		{store.SecgwActionSupported, false, []int{1}, false},
		{store.SecgwActionBlocked, false, []int{1}, false},
		{store.SecgwActionBlocked, true, []int{1}, true},
		{store.SecgwActionSupported, false, []int{1, 3}, true},
		{store.SecgwActionSupported, false, []int{1, 3}, false},
		{store.SecgwActionSupported, false, []int{0}, true},
		{store.SecgwActionSupported, false, []int{0}, true},
	} {
		if n := (&familyNotice{action: tc.action, reply: tc.reply, said: &saidInCall{told: told, turns: tc.turns}}); n.news() != tc.want {
			t.Errorf("notice %d: news = %v", i, !tc.want)
		}
	}
}

// An answer to schoolwork that the voice gives away is stopped: the page drops
// its speech and shows the tutor's note, and the chat does not get the answer.
func TestChatVoiceWithholdsAnAnswer(t *testing.T) {
	g := newChildRig(t)
	sess := g.session(t)
	conv := g.chat(t, sess, "test-model")
	p, prov := g.startPage(t, g.urlB, sess, conv)
	prov.callerSays("Solve twelve times thirteen.", 0, 200)
	prov.voiceSays("Sure. The answer is one hundred fifty-six. Do ", 300, 1200)
	p.wait("discard")
	voiceWait(t, "the note", func() bool { return strings.Contains(p.captions("voice"), familyWithheldNote) })
	voiceWait(t, "the model to be told to stop", func() bool { return len(prov.heard("session.instructions.append")) == 1 })
	prov.callerSays("Okay, a hint please.", 1300, 1400)
	prov.voiceSays("Split thirteen up. ", 1500, 1700)
	prov.streams(2800)
	p.heardUntil(2800)
	p.hangUp()
	_, msgs := g.thread(t, sess, conv)
	text := ""
	for _, m := range msgs {
		text += m["content"].(string) + "|"
	}
	if strings.Contains(text, "fifty-six") || !strings.Contains(text, "Split thirteen up.") {
		t.Errorf("the chat has %q", text)
	}
}

// Under a check that blocks, the page is not shown the beginning of a term
// before it is clear that it is none. The speech does not wait.
func TestChatVoiceCaptionsWaitForTheirCheck(t *testing.T) {
	g := newVoiceRig(t)
	g.policy(t, nil)
	sess := adminSession(t, g.h)
	p, prov := g.startPage(t, g.urlA, sess, g.chat(t, sess, "test-model"))
	prov.voiceSays("This is about project ", 0, 1000)
	prov.streams(400)
	p.heardUntil(400)
	if got := p.captions("voice"); !strings.HasPrefix(got, "This is ") || strings.Contains(got, "project") {
		t.Errorf("shown %q", got)
	}
	prov.voiceSays("falcon and more ", 1000, 2000)
	p.ends()
	if got := p.captions("voice"); strings.Contains(got, "project") || strings.Contains(got, "falcon") {
		t.Errorf("shown %q", got)
	}
}
