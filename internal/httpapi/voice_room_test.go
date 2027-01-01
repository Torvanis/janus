package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// A call that is over takes none of its caller's room, however long the
// provider takes to close it: whoever hangs up can call again at once, on any
// replica. Calls that still run do count.
func TestVoiceEndedCallLeavesRoom(t *testing.T) {
	for _, on := range []string{"the same replica", "another replica"} {
		t.Run(on, func(t *testing.T) {
			g := newVoiceRig(t)
			g.a.voice.timing.finish = 20 * time.Second
			g.f.silent = true // the provider never reports the end of a session
			g.set(t, func(v *store.VoiceSetting) { v.PerCaller = 1 })
			next := g.urlA
			if on == "another replica" {
				next = g.urlB
			}
			c, prov := g.startLive(t, g.urlA)
			_ = c.ws.CloseNow()
			voiceWait(t, "the provider to be told", func() bool { return len(prov.heard("session.close")) == 1 })
			voiceWait(t, "room for the next call", func() bool {
				_, _, err := g.dial(t, next, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
				return err == nil
			})
			if _, resp, err := g.dial(t, g.urlB, "/v1/realtime?model=gpt-realtime-2.1", g.h.token); err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
				t.Errorf("a second call beside a running one: %v %v", resp, err)
			}
			select {
			case <-prov.ended:
				t.Error("the first call was closed by now: nothing is proven")
			default:
			}
			prov.send(map[string]any{"type": "session.closed", "reason": "close_requested", "usage": map[string]any{"seconds": 1}})
		})
	}
}

// A refused call was never one: the caller can correct it and call again as
// soon as it reads why, before the connection is closed.
func TestVoiceRefusedCallLeavesRoom(t *testing.T) {
	g := newVoiceRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := range 3 {
		ws, _, err := voice.Dial(ctx, g.h.upstream.Client(), g.urlA+"/v1/live/sessions", map[string][]string{"Authorization": {"Bearer " + g.h.token}})
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		defer func() { _ = ws.CloseNow() }()
		if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"session.start","session":{"model":"no-such-model"}}`)); err != nil {
			t.Fatal(err)
		}
		// Reads the refusal and nothing after it, so Janus waits for the close.
		if _, _, err := ws.Read(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// Voices tried one after the other, each before the provider closed the ones
// before it.
func TestVoiceSamplesInARow(t *testing.T) {
	g := newVoiceRig(t)
	g.a.voice.timing.finish, g.a.voice.timing.room = 6*time.Second, 300*time.Millisecond
	g.f.recites = &recitation{closing: 4 * time.Second}
	sess := adminSession(t, g.h)
	for i := range 4 {
		if got := g.sample(t, sess, "gpt-live-1.2", "halo"); !got.done {
			t.Fatalf("sample %d: %d %v", i, got.status, got.err)
		}
	}
	c, _ := g.startLive(t, g.urlA)
	_ = c.ws.CloseNow()
}
