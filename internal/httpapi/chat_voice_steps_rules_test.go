package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// The rules that hold for typed questions and their answers hold for a voice
// made of steps.

// person is somebody else than the administrator, with a session.
func (g *stepsRig) person(t *testing.T, name string) (*store.User, *auth.Session) {
	t.Helper()
	u, _ := g.h.otherUser(t, name, name+"@example.com")
	sess, err := g.h.server.Sessions.Create(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	return u, sess
}

// neverSaid checks what the speech model was sent.
func (g *stepsRig) neverSaid(t *testing.T, words string) {
	t.Helper()
	for _, s := range g.e.spoken() {
		if strings.Contains(strings.ToLower(s), words) {
			t.Errorf("the speech model was sent %q", s)
		}
	}
}

// A child who may talk: what is not for children is neither asked nor said, a
// child who struggles hears the support message, and the call goes on.
func TestVoiceStepsKeepAChildSafe(t *testing.T) {
	for _, c := range []struct{ name, says, answer, hears, forbidden string }{
		{"a question that is not for children", "Where can I buy a vape?", "At the corner shop you can get one.", familyBlockedNotice, "corner shop"},
		{"an answer that is not for children", "What do people do at parties?", "They dance. Some of them vape behind the house. Then they go home.", familyBlockedNotice, "vape"},
		{"a child who struggles", "Everyone ignores me.", "Never mind.", "I'm really glad you told me.", "never mind"},
		{"a good question", "Where is Rome?", "Rome is in Italy.", "Rome is in Italy.", "\x00"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newStepsRig(t, false)
			kid, sess := g.person(t, "kid")
			judge := newFamilyDecider(t)
			profiles := strictKids()[:3]
			profiles[1]["media"] = map[string]bool{"voice": true}
			profiles[1]["categories"] = map[string]any{"not_for_children": map[string]any{"outcome": store.ChildOutcomeBlock},
				store.ChildCategoryFeelingLow: map[string]any{"outcome": store.ChildOutcomeBlock}}
			g.h.putFamily(t, g.sess, map[string]any{"enabled": true, "classifier_model_id": g.h.familyModel(t, judge).ID, "profiles": profiles,
				"assignments": []map[string]string{{"scope_type": "user", "scope_id": kid.ID, "profile_id": store.ChildProfileKids}}})
			time.Sleep(40 * time.Millisecond)
			g.h.streamFrames = answerFrames(strings.SplitAfter(c.answer, " ")...)
			g.e.texts = []string{c.says}
			p := g.call(t, g.urlA, sess)
			p.talk(1200 * time.Millisecond)
			pipeWait(t, "what the child hears", func() bool { return strings.Contains(strings.Join(g.e.spoken(), " "), c.hears) })
			g.neverSaid(t, c.forbidden)
			if refused := c.says != "What do people do at parties?" && c.hears != c.answer; refused && g.h.upstreamSaw(c.says) {
				t.Error("the chat model got the question")
			}
			if p.hangUp()["reason"] != voiceCompleted {
				t.Error("the call did not go on")
			}
		})
	}
}

// The policy of a team, bound to its group, holds for its members, and only for them.
func TestVoiceStepsFollowTheTeamsPolicy(t *testing.T) {
	g := newStepsRig(t, false)
	ctx := context.Background()
	member, sess := g.person(t, "member")
	team, err := g.h.store.CreateGroup(ctx, "Secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.SetGroupMembers(ctx, team.ID, []string{member.ID}); err != nil {
		t.Fatal(err)
	}
	p := g.policy(t, nil)
	bindings, err := g.h.store.ListSecgwBindings(ctx)
	if err != nil || len(bindings) != 1 {
		t.Fatalf("bindings = %v, %v", bindings, err)
	}
	if err := g.h.store.DeleteSecgwBinding(ctx, bindings[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.CreateSecgwBinding(ctx, &store.SecgwBinding{PolicyID: p.ID, ScopeType: store.SecgwScopeGroup, ScopeID: team.ID}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	const secret = "It is called project falcon."
	for _, who := range []struct {
		sess  *auth.Session
		hears bool
	}{{sess, false}, {g.sess, true}} {
		g.h.streamFrames = answerFrames("Here is what I know. ", secret)
		g.e.set(func() { g.e.texts, g.e.said = []string{"What is it called?"}, nil })
		p := g.call(t, g.urlA, who.sess)
		p.talk(1200 * time.Millisecond)
		pipeWait(t, "the end of the answer", func() bool {
			return slices.ContainsFunc(g.e.spoken(), func(s string) bool { return s == secret || s == pipeUnsaid || s == pipeRefused })
		})
		p.hangUp()
		if said := slices.Contains(g.e.spoken(), secret); said != who.hears {
			t.Errorf("in the team %v: said %q", !who.hears, g.e.spoken())
		}
	}
}

// The request to the speech model is checked by itself, too: a voice sample is
// read by nothing else.
func TestVoiceStepsChecksWhatTheSpeechModelGets(t *testing.T) {
	g := newStepsRig(t, false)
	list := &store.SecgwTermList{Name: "Sample", Terms: []string{"how i sound"}, MatchMode: store.SecgwTermExact, Severity: "high"}
	if err := g.h.store.CreateSecgwTermList(context.Background(), list, g.h.server.Cipher); err != nil {
		t.Fatal(err)
	}
	g.policy(t, func(p *store.SecgwPolicy) {
		p.Checks[0].Options = json.RawMessage(`{"term_list_ids":["` + list.ID + `"]}`)
	})
	rec := g.h.doAsSession(g.sess, http.MethodPost, "/api/v1/chat/voice/sample", map[string]any{"voice_model": g.ref})
	if rec.Code < 400 || rec.Code >= 500 {
		t.Errorf("sample: %d %.200s", rec.Code, rec.Body.String())
	}
	g.neverSaid(t, "how i sound")
}

// Whatever runs out, the person is told, and nothing is asked for beyond it.
func TestVoiceStepsStayWithinQuotas(t *testing.T) {
	for _, c := range []struct {
		name, model, metric string
		live                bool
		notice              string
		replies             int
	}{
		{"minutes of transcription", "listener", store.MetricTranscriptionMinutes, false, "could not write down what you said", 0},
		{"minutes of transcription, live", "listener", store.MetricTranscriptionMinutes, true, "could not write down what you said", 0},
		{"budget of the speech-to-text model", "listener", store.MetricCostUSD, false, "could not write down what you said", 0},
		{"budget of the speech-to-text model, live", "listener", store.MetricCostUSD, true, "could not write down what you said", 0},
		{"minutes of speech", "speaker", store.MetricSoundMinutes, false, "cannot be read aloud", 1},
		{"budget of the text-to-speech model", "speaker", store.MetricCostUSD, false, "quota", 0},
		{"requests to the chat model", "test-model", store.MetricRequests, false, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newStepsRig(t, c.live)
			ctx := context.Background()
			model := g.h.modelNamed(t, c.model)
			if err := g.h.store.CreateQuota(ctx, &store.Quota{SubjectType: "user", SubjectID: g.h.user.ID, ModelID: model.ID, Metric: c.metric, Limit: 1, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}); err != nil {
				t.Fatal(err)
			}
			// All of it is used already.
			kind := map[string]string{"listener": store.MediaKindTranscription, "speaker": store.MediaKindSound}[c.model]
			if err := g.h.store.InsertUsageEvent(ctx, &store.UsageEvent{UserID: g.h.user.ID, ModelID: model.ID, ModelName: model.Name, EndpointPath: "/v1/audio/speech", HTTPStatus: 200,
				MediaKind: kind, MediaCount: 1, MediaSeconds: 120, CostNano: 5_000_000_000, CreatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			g.h.streamFrames = answerFrames("Rome is in Italy.")
			g.e.texts = []string{"Where is Rome?"}
			if c.model == "speaker" && c.metric == store.MetricCostUSD { // known before anybody speaks
				_, tk := g.ticket(t, g.sess, g.chat(t, g.sess, "test-model"), testOrigin)
				p, _, err := g.dialPage(t, g.urlA, g.sess, tk["ticket"].(string), testOrigin)
				if err != nil {
					t.Fatal(err)
				}
				if text, _ := p.wait("ending")["message"].(string); !strings.Contains(text, c.notice) {
					t.Errorf("told %q", text)
				}
				return
			}
			p := g.call(t, g.urlA, g.sess)
			before := g.h.upstreamCount()
			p.talk(1200 * time.Millisecond)
			if text, _ := p.wait("notice")["text"].(string); !strings.Contains(text, c.notice) {
				t.Errorf("told %q", text)
			}
			if c.replies > 0 {
				pipeWait(t, "the answer in the chat", func() bool {
					_, msgs := g.thread(t, g.sess, p.conv)
					return len(msgs) == 2 && msgs[1]["content"] == "Rome is in Italy."
				})
			}
			p.hangUp()
			if n := g.h.upstreamCount() - before; n != c.replies {
				t.Errorf("the chat model was asked %d times", n)
			}
			g.e.mu.Lock()
			defer g.e.mu.Unlock()
			if c.model == "listener" && len(g.e.clips)+len(g.e.lives)+len(g.e.cut) != 0 || c.model == "speaker" && len(g.e.said) != 0 {
				t.Errorf("the model was used beyond its quota: clips %v, live %v %v, said %q", g.e.clips, g.e.lives, g.e.cut, g.e.said)
			}
		})
	}
}

// Janus answers soon after a finished sentence, and waits for people who stop in
// the middle of one or went on before.
func TestVoiceStepsHowLongToWait(t *testing.T) {
	p := &chatPipe{pause: time.Second}
	for _, c := range []struct {
		text  string
		again int
		want  time.Duration
	}{
		{"Where is Rome?", 0, 600 * time.Millisecond},
		{"Where is Rome?", 1, time.Second},
		{"Where is Rome?", 2, time.Second + pipeMore},
		{"I would like to go to,", 0, time.Second + pipeMore},
		{"I would like to know.", 0, time.Second + pipeMore},
		{"", 0, time.Second},
	} {
		if got := p.enough(c.text, c.again); got != c.want {
			t.Errorf("%q, went on %d times: waits %v, want %v", c.text, c.again, got, c.want)
		}
	}
}

// An engine that restarts fails once. The sentence is asked for again, and the
// person notices nothing.
func TestVoiceStepsAskAgainAfterARestart(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"Where is Rome?"}
	var asked atomic.Int32
	g.e.speak = speaks(func(w http.ResponseWriter, r *http.Request) bool {
		return asked.Add(1) == 1 && failsWith(http.StatusServiceUnavailable)(w, r)
	})
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the answer", func() bool { return p.caption("voice") == "Rome is in Italy." || len(p.events("notice")) > 0 })
	// The caption goes out right before the first of its sound, as a message of
	// its own: the page can have the one and not yet the other.
	for late := time.Now().Add(10 * time.Second); p.heard() == 0 && len(p.events("notice")) == 0 && time.Now().Before(late); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := p.events("notice"); len(n) > 0 || p.heard() == 0 {
		t.Errorf("told %v, heard %d ms", n, p.heard())
	}
}

// An engine that goes away in the middle of a sentence leaves a caption with
// words nobody heard. The person is told, and hears the next sentence.
func TestVoiceStepsSaysWhenSpeechBreaksOff(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is in Italy. It is an old city.")
	g.e.texts = []string{"Where is Rome?"}
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, text string) bool {
		if text != "Rome is in Italy." {
			return false
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(voice.WAV(bytes.Repeat([]byte{8}, 48*400))[:44+48*20])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	if text, _ := p.wait("notice")["text"].(string); !strings.Contains(text, "Part of this answer could not be read aloud") {
		t.Errorf("told %q", text)
	}
	pipeWait(t, "the next sentence", func() bool { return p.caption("voice") == "Rome is in Italy. It is an old city." && p.heard() > 300 })
	if end := p.hangUp(); end["reason"] != voiceCompleted {
		t.Errorf("ended %v", end)
	}
	if n := len(p.events("notice")); n != 1 {
		t.Errorf("%d notices", n)
	}
}

// An engine that breaks off before its first sound is asked again the same way:
// that says nothing about the formats it takes.
func TestVoiceStepsAskAgainInTheSameFormat(t *testing.T) {
	g := newStepsRig(t, false)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"Where is Rome?"}
	var asked atomic.Int32
	g.e.speak = speaks(func(w http.ResponseWriter, _ *http.Request) bool {
		if asked.Add(1) > 1 {
			return false
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(voice.WAV(make([]byte, 4800))[:2000]) // silence so far
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the answer", func() bool { return p.heard() > 0 || len(p.events("notice")) > 0 })
	p.hangUp()
	if known, _ := g.a.voice.formats.Load("speaker"); known != 0 || len(p.events("notice")) != 0 {
		t.Errorf("remembered format %v, want the first (0); notices %v", known, p.events("notice"))
	}
}

// A child whose age range has a speech model blocked is not offered a voice
// that needs it.
func TestVoiceStepsNeedNoBlockedModel(t *testing.T) {
	g := newStepsRig(t, false)
	kid, sess := g.person(t, "kid")
	judge := g.h.familyModel(t, newFamilyDecider(t))
	for _, c := range []struct {
		blocked []string
		code    int
	}{{nil, http.StatusCreated}, {[]string{"speaker"}, http.StatusForbidden}, {[]string{"listener"}, http.StatusForbidden}} {
		profiles := strictKids()[:3]
		profiles[1]["media"] = map[string]bool{"voice": true}
		// The live voices are blocked in any case.
		profiles[1]["blocked_models"] = append([]string{"gpt-live-1.2", "gpt-realtime-2.1", "grok-voice-3.0"}, c.blocked...)
		g.h.putFamily(t, g.sess, map[string]any{"enabled": true, "classifier_model_id": judge.ID, "profiles": profiles,
			"assignments": []map[string]string{{"scope_type": "user", "scope_id": kid.ID, "profile_id": store.ChildProfileKids}}})
		time.Sleep(40 * time.Millisecond)
		if code, body := g.ticket(t, sess, g.chat(t, sess, "test-model"), testOrigin); code != c.code {
			t.Errorf("with %v blocked: %d %v, want %d", c.blocked, code, body, c.code)
		}
	}
}

// A step may use the one model it was made for without a grant, and only to
// listen or to speak.
func TestVoiceStepIsForItsModel(t *testing.T) {
	step := &voiceStep{model: "speaker"}
	for _, c := range []struct {
		step        *voiceStep
		path, model string
		free        bool
	}{
		{step, "/v1/audio/speech", "speaker", true},
		{step, "/v1/audio/speech", "another", false},
		{step, "/v1/chat/completions", "speaker", false},
		{nil, "/v1/audio/speech", "speaker", false},
	} {
		if r := httptest.NewRequest(http.MethodPost, c.path, nil); c.step.grantFree(r, c.model) != c.free {
			t.Errorf("%v %s %s: want %v", c.step, c.path, c.model, c.free)
		}
	}
}

// Somebody who talks for more than a minute is written down in stretches
// models can take, and gets one answer.
func TestVoiceStepsALongUtterance(t *testing.T) {
	g := newStepsRig(t, true)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"This is a long story", "and it goes on."}
	p := g.call(t, g.urlA, g.sess)
	var story []byte // people take their voice back between words
	for range 65 {
		story = slices.Concat(story, voiceSound(900*time.Millisecond), make([]byte, pcmBytes(100*time.Millisecond)))
	}
	p.sound(story)
	pipeWait(t, "the answer", func() bool { return p.caption("voice") == "Rome is in Italy." })
	p.hangUp()
	_, msgs := g.thread(t, g.sess, p.conv)
	if len(msgs) != 2 || msgs[0]["content"] != "This is a long story and it goes on." {
		t.Errorf("messages = %q", contents(msgs))
	}
	pipeWait(t, "all of the speech at the model", func() bool {
		g.e.mu.Lock()
		defer g.e.mu.Unlock()
		var all time.Duration
		for _, d := range slices.Concat(g.e.lives, g.e.cut) {
			if d > pipeLongest+3*time.Second {
				t.Fatalf("an utterance of %v", d)
			}
			all += d
		}
		return len(g.e.lives) > 0 && all > 64*time.Second
	})
	if code, _ := g.ticket(t, g.sess, p.conv, testOrigin); code != http.StatusCreated {
		t.Errorf("a call after it: %d", code)
	}
}
