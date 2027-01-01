package httpapi

import (
	"context"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Calling again after a lost connection, and talking as activity. Two
// replicas on one database: SQLite, and PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL is set.

// deadLine is a network that swallows everything from one moment on.
type deadLine struct {
	addr string
	dead atomic.Bool
}

func newDeadLine(t *testing.T, to string) *deadLine {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	d := &deadLine{addr: "ws://" + l.Addr().String()}
	pump := func(a, b net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := a.Read(buf)
			if err != nil {
				return
			}
			if !d.dead.Load() {
				_, _ = b.Write(buf[:n])
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			o, err := net.Dial("tcp", strings.TrimPrefix(to, "ws://"))
			if err != nil {
				return
			}
			t.Cleanup(func() { _, _ = c.Close(), o.Close() })
			go pump(c, o)
			go pump(o, c)
		}
	}()
	return d
}

// microphone sends silence, as a muted page does.
func (p *voicePage) microphone() {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-p.over:
			return
		case <-tick.C:
		}
		if p.ws.Write(context.Background(), websocket.MessageBinary, make([]byte, 480)) != nil {
			return
		}
	}
}

// callRows are the request-log rows of calls, by request id.
func (g *voiceRig) callRows(t *testing.T) map[string]*store.UsageEvent {
	t.Helper()
	events, _, err := g.h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*store.UsageEvent{}
	for _, e := range events {
		if e.FinishReason == "" || e.Modality != "realtime" {
			continue
		}
		if out[e.RequestID] != nil {
			t.Fatalf("two rows for the call %s", e.RequestID)
		}
		out[e.RequestID] = e
	}
	return out
}

func TestChatVoiceCallAgainAfterTheConnectionWasLost(t *testing.T) {
	for name, old := range map[string]func(*voiceRig) string{"same replica": func(g *voiceRig) string { return g.urlA }, "other replica": func(g *voiceRig) string { return g.urlB }} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRigOn(t, signinTestHarness(t))
			g.callFee(t)
			sess := adminSession(t, g.h)
			line := newDeadLine(t, old(g))
			p, prov := g.startPage(t, line.addr, sess, g.chat(t, sess, "test-model"))
			go p.microphone()
			prov.ask("dlg_1", "Do otters hold hands?", 1000, 2000, 2400)
			voiceWait(t, "the answer", func() bool { return len(prov.heard("session.commentary.append")) == 1 })
			line.dead.Store(true)

			// "Try again": no ping of the relay has gone unanswered yet.
			from := time.Now()
			code, tk := g.ticket(t, sess, p.conv, testOrigin)
			if code != http.StatusCreated {
				t.Fatalf("after %v: %d %v", time.Since(from), code, tk)
			}
			if busy, err := g.h.store.ChatHasVoiceCall(context.Background(), p.conv, ""); err != nil || busy {
				t.Errorf("the old call still runs: %v", err)
			}
			again, _, err := g.dialPage(t, g.urlA, sess, tk["ticket"].(string), testOrigin)
			if err != nil {
				t.Fatal(err)
			}
			again.conv = p.conv
			again.wait("ready")
			second := g.f.call(1)
			second.ask("dlg_2", "And when they sleep?", 1000, 2000, 2400)
			voiceWait(t, "the second answer", func() bool { return len(second.heard("session.commentary.append")) == 1 })
			again.hangUp()

			var rows map[string]*store.UsageEvent
			voiceWait(t, "both calls in the request log", func() bool { rows = g.callRows(t); return len(rows) == 2 })
			reasons := []string{}
			for _, e := range rows {
				reasons = append(reasons, e.FinishReason)
				if d := e.BillingDetail; d == nil || d.Requests != 1 || d.RequestCostNano != perRequest || e.CostNano <= perRequest {
					t.Errorf("a call without its cost, or without its own price: %+v %+v", e, d)
				}
			}
			slices.Sort(reasons)
			if !slices.Equal(reasons, []string{voiceCallerDropped, voiceCompleted}) {
				t.Errorf("the calls ended with %v", reasons)
			}
			if got := g.shown(t, p.conv); got != "Do otters hold hands? | And when they sleep?" {
				t.Errorf("the chat shows %q", got)
			}
		})
	}
}

// callFee gives the live voice model a price per request beside its others: a
// call is one request, whichever way it ends.
func (g *voiceRig) callFee(t *testing.T) {
	t.Helper()
	patchModel(t, g.h, g.live.ID, map[string]any{"price_lines": map[string]any{usage.LineRequest: 0.01}})
	g.a.InvalidateConfigCache()
	g.b.InvalidateConfigCache()
}

// The same with a voice put together from speech models, which has no provider
// session to close. What was heard and said before is billed once, and the
// parts that were read out use up no sound clips.
func TestChatVoiceCallAgainWithAVoiceOfSteps(t *testing.T) {
	g := newStepsRig(t, false)
	g.quota(t, store.MetricSoundCount, 1)
	g.h.streamFrames = answerFrames("Rome is in Italy. It is old.")
	g.e.texts = []string{"Where is Rome?", "And how old is it?"}
	line := newDeadLine(t, g.urlB)
	p := g.call(t, line.addr, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "speech", func() bool { return p.heard() > 200 })
	line.dead.Store(true)

	code, tk := g.ticket(t, g.sess, p.conv, testOrigin)
	if code != http.StatusCreated {
		t.Fatalf("%d %v", code, tk)
	}
	v, _, err := g.dialPage(t, g.urlA, g.sess, tk["ticket"].(string), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	v.conv = p.conv
	v.wait("ready")
	again := &stepsPage{voicePage: v, pace: g.pace}
	go again.microphone()
	again.talk(1200 * time.Millisecond)
	pipeWait(t, "speech in the second call", func() bool { return again.heard() > 200 })
	again.hangUp()

	var calls map[string]*store.UsageEvent
	pipeWait(t, "both calls in the request log", func() bool { calls = g.callRows(t); return len(calls) == 2 })
	ids, reasons := map[string]bool{}, []string{}
	for _, e := range calls {
		ids[e.ID] = true
		reasons = append(reasons, e.FinishReason)
	}
	slices.Sort(reasons)
	if !slices.Equal(reasons, []string{voiceCallerDropped, voiceCompleted}) {
		t.Errorf("the calls ended with %v", reasons)
	}
	if n := g.used(t, store.MetricSoundCount); n != 0 {
		t.Errorf("%d sound clips used", n)
	}
	seen, parts := map[string]bool{}, 0
	for _, e := range g.h.waitForUsageEventsNoWait() {
		if e.ClientApp != voiceListenClientApp && e.ClientApp != voiceSpeakClientApp {
			continue
		}
		parts++
		if seen[e.RequestID] || !ids[e.VoiceCallID] {
			t.Errorf("recorded twice, or with no call: %+v", e)
		}
		seen[e.RequestID] = true
	}
	if parts < 4 {
		t.Errorf("%d requests to the speech models", parts)
	}
}

// A call that is alive stays, and so does one of another sign-in session,
// whatever its line does.
func TestChatVoiceLiveCallIsNotTakenOver(t *testing.T) {
	for name, c := range map[string]struct {
		mic, dead, other bool
	}{
		"another window, muted":                       {mic: true},
		"another window, a phone call has the sound":  {},
		"another device, alive":                       {mic: true, other: true},
		"another device that has lost its connection": {mic: true, dead: true, other: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newVoiceRigOn(t, signinTestHarness(t))
			sess := adminSession(t, g.h)
			asks := sess
			if c.other {
				asks = adminSession(t, g.h)
			}
			line := newDeadLine(t, g.urlB)
			p, prov := g.startPage(t, line.addr, sess, g.chat(t, sess, "test-model"))
			if c.mic {
				go p.microphone()
			}
			line.dead.Store(c.dead)
			code, body := g.ticket(t, asks, p.conv, testOrigin)
			if told, _ := body["error"].(map[string]any); code != http.StatusConflict || told["code"] != CodeVoiceLimit || !strings.Contains(told["message"].(string), "already open in this chat") {
				t.Errorf("%d %v", code, body)
			}
			if busy, err := g.h.store.ChatHasVoiceCall(context.Background(), p.conv, ""); err != nil || !busy {
				t.Errorf("the call was ended (%v)", err)
			}
			if c.dead {
				return
			}
			prov.ask("dlg_1", "Still here?", 1000, 2000, 2400)
			voiceWait(t, "the call to go on", func() bool { return len(prov.heard("session.commentary.append")) == 1 })
			p.hangUp()
		})
	}
}

// The replica of the old call is gone: nobody answers for it, so its record is
// closed from what it saved, once.
func TestChatVoiceCallAgainAfterTheReplicaDied(t *testing.T) {
	g := newVoiceRigOn(t, signinTestHarness(t))
	g.a.voice.timing.lost = 700 * time.Millisecond
	g.callFee(t)
	ctx := context.Background()
	sess := adminSession(t, g.h)
	p, _ := g.startPage(t, g.urlB, sess, g.chat(t, sess, "test-model"))
	var saved *store.VoiceSession
	voiceWait(t, "the call to be saved", func() bool {
		running, err := g.h.store.RunningVoiceSessions(ctx)
		if err != nil || len(running) != 1 || running[0].CostNano == 0 {
			return false
		}
		saved = running[0]
		return true
	})
	// The same record in another chat, as a replica leaves it that died a
	// moment ago.
	dead := *saved
	dead.ID, dead.UsageEventID, dead.RequestID, dead.Replica = store.NewID(), store.NewID(), "lost-call", "gone"
	dead.ConversationID = g.chat(t, sess, "test-model")
	snapshot := strings.ReplaceAll(strings.ReplaceAll(saved.Snapshot, saved.UsageEventID, dead.UsageEventID), saved.RequestID, dead.RequestID)
	dead.Snapshot = ""
	if ok, err := g.h.store.StartVoiceSession(ctx, &dead, 100); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.hangUp()

	// A call that has only begun to connect looks the same, but nothing was
	// ever saved for it. It is left to its replica.
	if code, body := g.ticket(t, sess, dead.ConversationID, testOrigin); code != http.StatusConflict {
		t.Fatalf("a call that is connecting: %d %v", code, body)
	}
	dead.Snapshot, dead.CostNano = snapshot, saved.CostNano
	if open, err := g.h.store.SaveVoiceSession(ctx, &dead); err != nil || !open {
		t.Fatal(open, err)
	}
	if code, body := g.ticket(t, sess, dead.ConversationID, testOrigin); code != http.StatusCreated {
		t.Fatalf("%d %v", code, body)
	}
	e := g.callRows(t)["lost-call"]
	if e == nil || e.FinishReason != voiceReplicaLost || e.CostNano != saved.CostNano || e.BillingDetail == nil || e.BillingDetail.RequestCostNano != perRequest {
		t.Fatalf("the lost call's row: %+v", e)
	}
	// It cannot write any more, should it come back.
	if open, err := g.h.store.SaveVoiceSession(ctx, &dead); err != nil || open {
		t.Errorf("the old replica still has the call: %v %v", open, err)
	}
}

// checkedSessions counts the looks at sessions that calls take.
type checkedSessions struct {
	auth.SessionStore
	looks atomic.Int64
}

func (c *checkedSessions) Get(ctx context.Context, id string) (*auth.Session, error) {
	c.looks.Add(1)
	return c.SessionStore.Get(ctx, id)
}

// What the person says keeps them signed in. An open microphone, noise without
// words and the voice's own speech do not.
func TestChatVoiceTalkingIsActivity(t *testing.T) {
	h := signinTestHarness(t)
	sessions := &checkedSessions{SessionStore: auth.NewDBSessionStore(h.store, 24*time.Hour, time.Hour)}
	h.server.Sessions = sessions
	g := newVoiceRigOn(t, h)
	ctx := context.Background()
	sess := adminSession(t, g.h)
	p, prov := g.startPage(t, g.urlB, sess, g.chat(t, sess, "test-model"))
	go p.microphone()

	past := time.Now().UTC().Add(-50 * time.Minute).Truncate(time.Second)
	if err := g.h.store.TouchWebSession(ctx, sess.ID, past); err != nil {
		t.Fatal(err)
	}
	seen := func() time.Time {
		ws, err := g.h.store.WebSessionByID(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ws.LastSeenAt
	}
	stays := func(what string) {
		t.Helper()
		from := sessions.looks.Load()
		voiceWait(t, "a few checks", func() bool { return sessions.looks.Load() >= from+5 })
		if at := seen(); !at.Equal(past) {
			t.Errorf("%s counts as activity (%v)", what, at)
		}
	}
	stays("an open microphone")
	prov.callerSays("… ?", 1000, 1200)
	stays("noise without words")
	prov.voiceSays("Are you still there?", 2000, 3000)
	stays("the voice")
	prov.callerSays("Yes, I am here.", 4000, 5000)
	voiceWait(t, "speech to count", func() bool { return seen().After(past) })
	p.hangUp()
}
