package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// fakeVoice stands in for OpenAI's two voice APIs with the event shapes and
// usage figures measured on the real ones (2026-12-28): GPT-Live ends the TCP
// connection after session.closed without a close frame and says nothing when
// it is dropped; Realtime counts the conversation so far again in every
// response's input.
type fakeVoice struct {
	t   *testing.T
	srv *httptest.Server

	mu    sync.Mutex
	conns []*fakeVoiceConn
	// refuse answers the handshake with this status.
	refuse int
	// silent never answers session.close or response.cancel.
	silent bool
	// deaf ignores the instructions of an xAI session.
	deaf bool
	late time.Duration // before Grok says that its session runs
	// liveSeconds is what session.closed reports.
	liveSeconds float64
	// recites makes it say what it is asked to, as the real API does when
	// nobody talks to it.
	recites *recitation
}

// recitation is how the fake says a sentence.
type recitation struct {
	words string // instead of the sentence
	stops bool   // after half of it
	// closing is how long it takes to close the session afterwards: about
	// half a second with the real API.
	closing time.Duration
}

type fakeVoiceConn struct {
	f      *fakeVoice
	ws     *websocket.Conn
	path   string
	query  string
	header http.Header
	mu     sync.Mutex
	got    []map[string]any
	ended  chan struct{}
	resp   int
	// grok answers as xAI does (voice_grok_test.go).
	grok  *fakeGrok
	toSay []map[string]any
}

func newFakeVoice(t *testing.T) *fakeVoice {
	f := &fakeVoice{t: t, liveSeconds: 7}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeVoice) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	refuse := f.refuse
	f.mu.Unlock()
	if refuse != 0 {
		http.Error(w, `{"error":{"message":"Incorrect API key provided: sk-up-secret"}}`, refuse)
		return
	}
	ws, err := voice.Accept(w, r)
	if err != nil {
		return
	}
	ws.SetReadLimit(-1)
	c := &fakeVoiceConn{f: f, ws: ws, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(), ended: make(chan struct{})}
	f.mu.Lock()
	f.conns = append(f.conns, c)
	f.mu.Unlock()
	defer close(c.ended)
	defer func() { _ = ws.CloseNow() }()
	if strings.Contains(c.query, "grok-voice") {
		c.beginGrok()
	} else if c.path == "/v1/realtime" {
		c.send(map[string]any{"type": "session.created", "session": realtimeSession(nil)})
	}
	for {
		_, raw, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		var ev map[string]any
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		c.mu.Lock()
		c.got = append(c.got, ev)
		c.mu.Unlock()
		if !c.answer(ev) {
			return
		}
	}
}

func realtimeSession(transcription any) map[string]any {
	return map[string]any{"type": "realtime", "expires_at": time.Now().Add(time.Hour).Unix(), "client_secret": map[string]any{"value": "ek_leak"},
		"audio": map[string]any{
			"input":  map[string]any{"transcription": transcription, "turn_detection": map[string]any{"type": "server_vad", "interrupt_response": true}},
			"output": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000}}}}
}

func (c *fakeVoiceConn) answer(ev map[string]any) bool {
	c.f.mu.Lock()
	silent, seconds := c.f.silent, c.f.liveSeconds
	c.f.mu.Unlock()
	if c.grok != nil {
		return c.answerGrok(ev, silent)
	}
	switch ev["type"] {
	case "session.commentary.append":
		c.recite(ev["content"].(string), "session.output_audio.delta", "session.output_transcript.delta", 12)
	case "session.input_audio.append":
		// GPT-Live's clock runs on the caller's audio.
		for n := 0; n < 2 && len(c.toSay) > 0; n++ {
			c.send(c.toSay[0])
			c.toSay = c.toSay[1:]
		}
	case "response.create":
		if c.f.recites != nil {
			c.respond()
			c.recite(voiceSampleText, "response.output_audio.delta", "response.output_audio_transcript.delta", 0)
			for _, ev := range c.toSay {
				c.send(ev)
			}
			c.done("completed", 47, 0, 0, 0, 26, 57)
		}
	case "session.start":
		c.send(map[string]any{"type": "session.started", "session": map[string]any{"id": "live_1", "expires_at": time.Now().Add(2 * time.Hour).Unix(),
			"audio": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": 24000}}}})
	case "session.close":
		if !silent {
			c.f.mu.Lock()
			how := c.f.recites
			c.f.mu.Unlock()
			if how != nil {
				time.Sleep(how.closing)
			}
			c.send(map[string]any{"type": "session.closed", "reason": "close_requested", "usage": map[string]any{"seconds": seconds}})
			return false // the real server just ends TCP
		}
	case "session.update":
		s, _ := ev["session"].(map[string]any)
		audio, _ := s["audio"].(map[string]any)
		in, _ := audio["input"].(map[string]any)
		c.send(map[string]any{"type": "session.updated", "event_id": "ack", "session": realtimeSession(in["transcription"])})
	case "response.cancel":
		if !silent {
			c.done("cancelled", 26, 38, 0, 0, 144, 396)
		}
	}
	return true
}

// recite prepares a sentence as both APIs send one: silence, then speech with
// its words ahead of it, then silence for as many tenths of a second as after.
func (c *fakeVoiceConn) recite(text, audio, words string, after int) {
	c.f.mu.Lock()
	how := c.f.recites
	c.f.mu.Unlock()
	if how == nil {
		return
	}
	if how.words != "" {
		text = how.words
	}
	say := func(delta string) { c.toSay = append(c.toSay, map[string]any{"type": audio, "delta": delta}) }
	for range 4 {
		say(pcm(100))
	}
	for i, w := range strings.SplitAfter(text, " ") {
		if how.stops && i == 4 {
			return
		}
		c.toSay = append(c.toSay, map[string]any{"type": words, "delta": w})
		say(tone(100))
	}
	say(tone(300))
	for range after {
		say(pcm(100))
	}
}

// tone is speech as far as its loudness goes.
func tone(ms int) string {
	b := make([]byte, 48*ms)
	for i := 0; i < len(b); i += 2 {
		b[i+1] = byte(8 * (i / 2 % 3)) // up to 4096 of 32768
	}
	return base64.StdEncoding.EncodeToString(b)
}

func (c *fakeVoiceConn) send(ev map[string]any) {
	raw, _ := json.Marshal(ev)
	_ = c.ws.Write(context.Background(), websocket.MessageText, raw)
}

// respond begins a Realtime response.
func (c *fakeVoiceConn) respond() {
	c.mu.Lock()
	c.resp++
	c.mu.Unlock()
	c.send(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1", "status": "in_progress", "usage": nil}})
}

// done ends it with a usage block as the real API reports one.
func (c *fakeVoiceConn) done(status string, textIn, audioIn, cachedText, cachedAudio, textOut, audioOut int) {
	c.send(map[string]any{"type": "response.done", "response": map[string]any{"id": "resp_1", "status": status, "usage": map[string]any{
		"input_tokens": textIn + audioIn, "output_tokens": textOut + audioOut, "total_tokens": textIn + audioIn + textOut + audioOut,
		"input_token_details": map[string]any{"text_tokens": textIn, "audio_tokens": audioIn, "image_tokens": 0, "cached_tokens": cachedText + cachedAudio,
			"cached_tokens_details": map[string]any{"text_tokens": cachedText, "audio_tokens": cachedAudio, "image_tokens": 0}},
		"output_token_details": map[string]any{"text_tokens": textOut, "audio_tokens": audioOut, "reasoning_tokens": 28}}}})
}

func pcm(ms int) string { return base64.StdEncoding.EncodeToString(make([]byte, 48*ms)) }

func (c *fakeVoiceConn) heard(kind string) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, ev := range c.got {
		if ev["type"] == kind {
			out = append(out, ev)
		}
	}
	return out
}

// call waits for the nth connection to the provider.
func (f *fakeVoice) call(n int) *fakeVoiceConn {
	f.t.Helper()
	var c *fakeVoiceConn
	voiceWait(f.t, "the provider to be called", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.conns) > n {
			c = f.conns[n]
		}
		return c != nil
	})
	return c
}

func (f *fakeVoice) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

// voiceRig is two gateway replicas on one database, in front of a fake
// provider with one model of each kind and a text model.
type voiceRig struct {
	h     *harness
	f     *fakeVoice
	a, b  *Server
	urlA  string
	urlB  string
	live  *store.Model
	rt    *store.Model
	grok  *store.Model
	brain *store.Model
	up    *store.Upstream
}

var testVoiceTiming = voiceTiming{firstEvent: 2 * time.Second, dial: 2 * time.Second, open: 10 * time.Second, check: 40 * time.Millisecond, save: 30 * time.Millisecond, write: 5 * time.Second,
	finish: 700 * time.Millisecond, ping: 5 * time.Second, lead: 200 * time.Millisecond, quiet: 60 * time.Millisecond, unheard: 5 * time.Second, minute: time.Minute,
	sample: 5 * time.Second, room: 2 * time.Second, knock: 40 * time.Millisecond, silent: 600 * time.Millisecond, lost: 5 * time.Second}

func newVoiceRig(t *testing.T) *voiceRig {
	t.Helper()
	return newVoiceRigOn(t, newHarness(t))
}

func newVoiceRigOn(t *testing.T, h *harness) *voiceRig {
	t.Helper()
	g := &voiceRig{h: h, f: newFakeVoice(t), a: h.server, b: h.replica()}
	g.b.Quota, g.b.Sessions = quota.NewEngine(h.store), h.server.Sessions
	ctx := context.Background()
	sealed, err := h.server.Cipher.Encrypt("sk-up-secret")
	if err != nil {
		t.Fatal(err)
	}
	if g.up, err = h.store.CreateUpstream(ctx, "voice-upstream", "openai_compatible", g.f.srv.URL+"/v1", sealed, "cret"); err != nil {
		t.Fatal(err)
	}
	add := func(name, kind string, card map[string]int64) *store.Model {
		t.Helper()
		if _, err := h.store.UpsertDiscoveredModel(ctx, g.up.ID, name, []string{kind}); err != nil {
			t.Fatal(err)
		}
		m := h.modelNamed(t, name)
		prices := map[string]*int64{}
		for k, v := range card {
			prices[k] = &v
		}
		if err := h.store.PatchModel(ctx, m.ID, store.ModelPatch{EffectiveFrom: time.Now().UTC().Add(-time.Hour), Overrides: prices}); err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
			t.Fatal(err)
		}
		return h.modelNamed(t, name)
	}
	g.live = add("gpt-live-1.2", "realtime", map[string]int64{usage.LineAudioMinute: 50_000_000}) // $0.05
	g.rt = add("gpt-realtime-2.1", "realtime", map[string]int64{"rate_in_nanousd": 4e9, "rate_out_nanousd": 24e9, "rate_cached_nanousd": 4e8,
		"rate_in_audio_nanousd": 32e9, "rate_out_audio_nanousd": 64e9, "rate_cached_audio_nanousd": 4e8})
	g.grok = add("grok-voice-3.0", "realtime", map[string]int64{usage.LineAudioMinute: 80_000_000}) // $0.08
	g.brain = add("gpt-6-luna", "chat", map[string]int64{"rate_in_nanousd": 1e9, "rate_out_nanousd": 2e9})
	timing := testVoiceTiming
	for _, s := range []*Server{g.a, g.b} {
		s.voice.timing = &timing
		s.configCache.ttl = 20 * time.Millisecond
	}
	g.urlA, g.urlB = g.listen(t, g.a), g.listen(t, g.b)
	return g
}

func (g *voiceRig) listen(t *testing.T, s *Server) string {
	handler := s.Handler()
	s.configCache.ttl = 20 * time.Millisecond
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// voiceClient is a caller.
type voiceClient struct {
	t    *testing.T
	ws   *websocket.Conn
	mu   sync.Mutex
	got  []map[string]any
	at   []time.Time
	err  error
	over chan struct{}
}

func (g *voiceRig) dial(t *testing.T, base, path, token string) (*voiceClient, *http.Response, error) {
	t.Helper()
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return g.dialWith(t, base, path, header)
}

func (g *voiceRig) dialWith(t *testing.T, base, path string, header http.Header) (*voiceClient, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), voicePatience)
	defer cancel()
	ws, resp, err := voice.Dial(ctx, http.DefaultClient, base+path, header)
	if err != nil {
		return nil, resp, err
	}
	ws.SetReadLimit(-1)
	c := &voiceClient{t: t, ws: ws, over: make(chan struct{})}
	t.Cleanup(func() { _ = ws.CloseNow() })
	go func() {
		defer close(c.over)
		for {
			_, raw, err := ws.Read(context.Background())
			if err != nil {
				c.mu.Lock()
				c.err = err
				c.mu.Unlock()
				return
			}
			var ev map[string]any
			_ = json.Unmarshal(raw, &ev)
			c.mu.Lock()
			c.got, c.at = append(c.got, ev), append(c.at, time.Now())
			c.mu.Unlock()
		}
	}()
	return c, resp, nil
}

func (c *voiceClient) send(ev map[string]any) {
	c.t.Helper()
	raw, _ := json.Marshal(ev)
	c.raw(string(raw))
}

func (c *voiceClient) raw(s string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.ws.Write(ctx, websocket.MessageText, []byte(s))
}

func (c *voiceClient) events(kind string) []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, ev := range c.got {
		if ev["type"] == kind {
			out = append(out, ev)
		}
	}
	return out
}

func (c *voiceClient) wait(kind string) map[string]any {
	c.t.Helper()
	voiceWait(c.t, "event "+kind, func() bool { return len(c.events(kind)) > 0 })
	return c.events(kind)[0]
}

// ends waits for the close and returns its code and the error event before it.
func (c *voiceClient) ends() (websocket.StatusCode, map[string]any) {
	c.t.Helper()
	select {
	case <-c.over:
	case <-time.After(voicePatience):
		c.t.Fatal("the call did not end")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var last map[string]any
	for _, ev := range c.got {
		if ev["type"] == "error" {
			last, _ = ev["error"].(map[string]any)
		}
	}
	return websocket.CloseStatus(c.err), last
}

// startLive opens a GPT-Live call and waits until it runs.
func (g *voiceRig) startLive(t *testing.T, base string) (*voiceClient, *fakeVoiceConn) {
	t.Helper()
	n := g.f.calls()
	c, _, err := g.dial(t, base, "/v1/live/sessions", g.h.token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.send(map[string]any{"type": "session.start", "event_id": "event_start", "session": map[string]any{"model": "gpt-live-1.2", "instructions": "Be brief."}})
	c.wait("session.started")
	return c, g.f.call(n)
}

func (g *voiceRig) startRealtime(t *testing.T, base string) (*voiceClient, *fakeVoiceConn) {
	t.Helper()
	n := g.f.calls()
	c, _, err := g.dial(t, base, "/v1/realtime?model=gpt-realtime-2.1", g.h.token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.wait("session.created")
	return c, g.f.call(n)
}

// row waits for the call's request-log row (status 101 or 499).
func (g *voiceRig) row(t *testing.T) *store.UsageEvent {
	t.Helper()
	var found *store.UsageEvent
	voiceWait(t, "the call's usage event", func() bool {
		events, _, err := g.h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range events {
			if e.FinishReason != "" && e.Modality == "realtime" {
				found = e
				n++
			}
		}
		if n > 1 {
			t.Fatalf("%d rows for one call", n)
		}
		return found != nil
	})
	return found
}

func (g *voiceRig) set(t *testing.T, change func(*store.VoiceSetting)) {
	t.Helper()
	v := store.DefaultVoiceSetting()
	change(&v)
	if err := g.h.store.PutVoiceSetting(context.Background(), v); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
}

// policy binds a one-check policy to the whole organization.
func (g *voiceRig) policy(t *testing.T, change func(*store.SecgwPolicy)) *store.SecgwPolicy {
	t.Helper()
	ctx := context.Background()
	list := &store.SecgwTermList{Name: "Banned", Terms: []string{"project falcon"}, MatchMode: store.SecgwTermExact, Severity: "high"}
	if err := g.h.store.CreateSecgwTermList(ctx, list, g.h.server.Cipher); err != nil {
		t.Fatal(err)
	}
	p := &store.SecgwPolicy{Name: "Voice", Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckTerms, Enabled: true, Mode: store.SecgwModeBlock,
		Direction: store.SecgwDirectionBoth, Options: json.RawMessage(`{"term_list_ids":["` + list.ID + `"]}`)}}}
	if change != nil {
		change(p)
	}
	if err := g.h.store.CreateSecgwPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.CreateSecgwBinding(ctx, &store.SecgwBinding{PolicyID: p.ID, ScopeType: store.SecgwScopeOrg}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	return p
}

// voicePatience ends a test that waits for something that never comes. It is no
// measure of how fast anything is: a busy machine can take many seconds.
const voicePatience = time.Minute

// voiceWait polls for something that happens in the background.
func voiceWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(voicePatience)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
