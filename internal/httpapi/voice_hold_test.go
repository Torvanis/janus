package httpapi

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/store"
)

// callAs is a call of someone nobody restricts, in either protocol.
func (g *voiceRig) callAs(t *testing.T, base string, live bool) *childCall {
	t.Helper()
	k := &childCall{live: live}
	if base == "" {
		base = g.urlA
	}
	if live {
		k.voiceClient, k.p = g.startLive(t, base)
	} else {
		k.voiceClient, k.p = g.startRealtime(t, base)
	}
	return k
}

func (k *childCall) speech() int {
	if k.live {
		return len(k.events("session.output_audio.delta"))
	}
	return len(k.events("response.output_audio.delta"))
}

// Under a check that blocks, no part of a term of several words is delivered
// as text, while the speech goes out at once.
func TestVoiceCaptionsWaitForTheirCheck(t *testing.T) {
	for protocol, live := range bothProtocols {
		t.Run("the model/"+protocol, func(t *testing.T) {
			g := newVoiceRig(t)
			g.policy(t, nil)
			k := g.callAs(t, g.urlB, live)
			k.begin()
			k.say(20, "This is ", "about pro", "ject ")
			voiceWait(t, "all the speech so far", func() bool { return k.speech() == 3 })
			if got := k.captions(); got != "This is " {
				t.Errorf("delivered %q", got)
			}
			k.say(20, "falcon ", "and more ")
			if _, last := k.ends(); last["code"] != CodeSecurityBlocked {
				t.Fatalf("ended with %v", last)
			}
			if got := k.all(); strings.Contains(got, "falcon") || strings.Contains(got, "project") || strings.Contains(got, "pro\"") {
				t.Errorf("delivered %s", got)
			}
		})
		t.Run("a false start/"+protocol, func(t *testing.T) {
			g := newVoiceRig(t)
			g.policy(t, nil)
			k := g.callAs(t, g.urlA, live)
			k.begin()
			k.say(20, "The project ", "plan ", "is ")
			voiceWait(t, "the words that proved harmless", func() bool { return k.captions() == "The project plan is " })
		})
		t.Run("the caller/"+protocol, func(t *testing.T) {
			g := newVoiceRig(t)
			g.policy(t, nil)
			k := g.callAs(t, g.urlA, live)
			kind := map[bool]string{true: "session.input_transcript.delta", false: "conversation.item.input_audio_transcription.delta"}[live]
			for _, d := range []string{"what about ", "project ", "falcon ", "then "} {
				k.p.send(map[string]any{"type": kind, "item_id": "c1", "delta": d})
			}
			if _, last := k.ends(); last["code"] != CodeSecurityBlocked {
				t.Fatalf("ended with %v", last)
			}
			if got := k.all(); strings.Contains(got, "project") || strings.Contains(got, "falcon") {
				t.Errorf("delivered %s", got)
			}
		})
		// Nobody waits where no check blocks.
		for _, policy := range []string{"none", "reports only"} {
			t.Run(policy+"/"+protocol, func(t *testing.T) {
				g := newVoiceRig(t)
				if policy != "none" {
					g.policy(t, func(p *store.SecgwPolicy) { p.Checks[0].Mode = store.SecgwModeObserve })
				}
				g.a.voice.timing.quiet = time.Minute
				k := g.callAs(t, g.urlA, live)
				k.begin()
				k.say(20, "All about project")
				voiceWait(t, "the caption", func() bool { return k.captions() == "All about project" })
			})
		}
	}
}

// Nothing held is lost: a pause, the end of the answer and the end of the call
// all let it go, in order.
func TestVoiceHeldCaptionsAreDelivered(t *testing.T) {
	rig := func(t *testing.T, quiet time.Duration) *voiceRig {
		g := newVoiceRig(t)
		g.policy(t, nil)
		g.a.voice.timing.quiet = quiet
		return g
	}
	for protocol, live := range bothProtocols {
		t.Run("after a pause/"+protocol, func(t *testing.T) {
			k := rig(t, 60*time.Millisecond).callAs(t, "", live)
			k.begin()
			k.say(20, "About ", "project")
			voiceWait(t, "the last word", func() bool { return k.captions() == "About project" })
		})
		t.Run("when the provider ends the call/"+protocol, func(t *testing.T) {
			k := rig(t, time.Minute).callAs(t, "", live)
			k.begin()
			k.say(20, "About ", "project")
			voiceWait(t, "the speech", func() bool { return k.speech() == 2 })
			if k.captions() != "About " {
				t.Fatalf("not held: %q", k.captions())
			}
			_ = k.p.ws.Close(websocket.StatusNormalClosure, "")
			k.ends()
			if got := k.captions(); got != "About project" {
				t.Errorf("delivered %q", got)
			}
		})
	}
	t.Run("when the caller ends the call", func(t *testing.T) {
		k := rig(t, time.Minute).callAs(t, "", true)
		k.p.send(map[string]any{"type": "session.input_transcript.delta", "delta": "what project"})
		k.say(20, "About ", "project")
		voiceWait(t, "the speech", func() bool { return k.speech() == 2 })
		k.send(map[string]any{"type": "session.close"})
		k.ends()
		k.mu.Lock()
		defer k.mu.Unlock()
		var order []string
		for _, ev := range k.got {
			switch ev["type"] {
			case "session.output_transcript.delta", "session.input_transcript.delta":
				order = append(order, ev["delta"].(string))
			case "session.closed":
				order = append(order, "closed")
			}
		}
		if got := strings.Join(order, "|"); got != "About |what project|project|closed" && got != "what project|About |project|closed" {
			t.Errorf("order: %s", got)
		}
	})
	t.Run("when the answer ends", func(t *testing.T) {
		k := rig(t, time.Minute).callAs(t, "", false)
		k.begin()
		k.p.send(map[string]any{"type": "response.output_item.added", "response_id": "resp_1", "item": map[string]any{"id": "m1"}})
		k.say(20, "About ", "project")
		k.finish("About project")
		k.wait("response.done")
		k.mu.Lock()
		defer k.mu.Unlock()
		var order []string
		for _, ev := range k.got {
			if kind, _ := ev["type"].(string); strings.HasPrefix(kind, "response.") && kind != "response.output_audio.delta" {
				order = append(order, strings.TrimPrefix(kind, "response."))
			}
		}
		want := "[created output_item.added output_audio_transcript.delta output_audio_transcript.delta output_audio_transcript.done output_item.done done]"
		if got := fmt.Sprint(order); got != want {
			t.Errorf("order: %s", got)
		}
	})
}

// On Realtime, whose text runs ahead of its speech, a child's captions also
// wait for Child Safety. GPT-Live writes as it speaks: there they do not.
func TestVoiceChildCaptionsWaitForTheJudge(t *testing.T) {
	for protocol, live := range bothProtocols {
		t.Run(protocol, func(t *testing.T) {
			g := newChildRig(t)
			g.judge.set(false, 400*time.Millisecond)
			k := g.call(t, g.urlA, live)
			k.begin()
			k.say(20, "It rains. ", "Take ", "care. ")
			k.finish("It rains. Take care. ")
			voiceWait(t, "the speech", func() bool { return k.speech() == 3 })
			if held := k.captions() == "" && len(k.events("response.output_audio_transcript.done")) == 0; held == live {
				t.Errorf("before the verdict: %q", k.captions())
			}
			voiceWait(t, "the captions", func() bool { return k.captions() == "It rains. Take care. " })
			if !live {
				k.wait("response.done")
			}
		})
	}
}
