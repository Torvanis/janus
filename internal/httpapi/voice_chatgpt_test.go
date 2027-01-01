//go:build !fips

package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/opus"
	"github.com/pion/webrtc/v4"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/voice"
)

const chatgptVoiceModel = "my/openai/gpt-live-1.1-codex"

// fakePlan stands in for OpenAI's plan route, built from the events of two
// real calls (2026-12-29): the call is made over HTTP with an SDP offer, the
// caller's speech comes over WebRTC only, events go over a WebSocket at
// /v1/live/<call id> with the names and shapes below, and the caller's speech
// is echoed there.
type fakePlan struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	refuse   int    // status of a refused creation
	code     string // its error code
	refuseWS int
	changed  bool // the route now speaks another protocol
	noMedia  bool // nobody answers at the media address
	calls    []*fakePlanCall
	tries    int
}

type fakePlanCall struct {
	*fakeVoiceConn
	created map[string]any
	create  http.Header
	peer    *webrtc.PeerConnection
	loudMu  sync.Mutex
	loud    int // frames of speech that arrived over WebRTC
	packets int
}

func newFakePlan(t *testing.T) *fakePlan {
	f := &fakePlan{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	p, _ := subscription.Get("openai")
	o := p.(*subscription.OpenAI)
	saved := *o
	o.InferenceURL, o.VoiceURL, o.TokenURL = f.srv.URL+"/codex", f.srv.URL+"/v1/live/", f.srv.URL+"/token"
	t.Cleanup(func() { *o = saved })
	return f
}

func (f *fakePlan) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakePlan) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/codex/realtime/calls" && r.Method == http.MethodPost:
		f.create(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/live/rtc_"):
		f.control(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakePlan) create(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.tries++
	refuse, code, noMedia := f.refuse, f.code, f.noMedia
	f.mu.Unlock()
	if refuse != 0 {
		w.WriteHeader(refuse)
		_, _ = io.WriteString(w, `{"error":{"code":"`+code+`","message":"Secret words about plan-token"}}`)
		return
	}
	var body struct {
		SDP     string         `json:"sdp"`
		Session map[string]any `json:"session"`
	}
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if strings.Contains(body.SDP, "a=candidate") {
		f.t.Error("the offer names Janus's own addresses")
	}
	c := &fakePlanCall{created: body.Session, create: r.Header.Clone()}
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetLite(true)
	peer, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		f.t.Error(err)
		return
	}
	c.peer = peer
	f.t.Cleanup(func() { _ = peer.Close() })
	peer.OnTrack(c.listen)
	if err := peer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: body.SDP}); err != nil {
		f.t.Error(err)
		return
	}
	answer, err := peer.CreateAnswer(nil)
	if err != nil {
		f.t.Error(err)
		return
	}
	gathered := webrtc.GatheringCompletePromise(peer)
	if err := peer.SetLocalDescription(answer); err != nil {
		f.t.Error(err)
		return
	}
	<-gathered
	sdp := peer.LocalDescription().SDP
	if noMedia {
		var kept []string
		for _, l := range strings.SplitAfter(sdp, "\n") {
			if !strings.HasPrefix(l, "a=candidate") {
				kept = append(kept, l)
			}
		}
		sdp = strings.Join(kept, "")
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Location", "/v1/realtime/calls/rtc_test")
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, sdp)
}

// listen decodes the caller's speech.
func (c *fakePlanCall) listen(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
	dec, err := opus.NewDecoderWithOutput(48000, 1)
	if err != nil {
		return
	}
	pcm := make([]int16, 5760)
	for {
		p, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		n, err := dec.DecodeToInt16(p.Payload, pcm)
		if err != nil {
			continue
		}
		var sum float64
		for _, s := range pcm[:n] {
			sum += float64(s) * float64(s)
		}
		c.loudMu.Lock()
		c.packets++
		if math.Sqrt(sum/float64(max(n, 1))) > 2000 {
			c.loud++
		}
		c.loudMu.Unlock()
	}
}

func (c *fakePlanCall) speech() (loud, packets int) {
	c.loudMu.Lock()
	defer c.loudMu.Unlock()
	return c.loud, c.packets
}

func (f *fakePlan) control(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	c, refuse, changed := f.calls[len(f.calls)-1], f.refuseWS, f.changed
	f.mu.Unlock()
	if refuse != 0 {
		http.Error(w, "no", refuse)
		return
	}
	ws, err := voice.Accept(w, r)
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	conn := &fakeVoiceConn{ws: ws, path: r.URL.Path, header: r.Header.Clone(), ended: make(chan struct{})}
	defer close(conn.ended)
	f.mu.Lock()
	c.fakeVoiceConn = conn
	f.mu.Unlock()
	if changed {
		conn.send(map[string]any{"type": "session.begun", "session": map[string]any{"id": "x"}})
	} else {
		conn.send(map[string]any{"type": "session.started", "session": map[string]any{"id": "live_1", "status": "active", "expires_at": time.Now().Add(time.Hour).Unix()}})
	}
	for {
		_, raw, err := ws.Read(context.Background())
		if err != nil {
			return
		}
		var ev map[string]any
		_ = json.Unmarshal(raw, &ev)
		conn.mu.Lock()
		conn.got = append(conn.got, ev)
		conn.mu.Unlock()
		if ev["type"] == "session.close" {
			conn.send(map[string]any{"type": "session.closed", "reason": "client_request", "usage": map[string]any{"audio_duration_ms": 20600, "backend_model_usage": []any{}}})
			time.Sleep(200 * time.Millisecond) // the real one stays open for two seconds
			return
		}
	}
}

func (c *fakePlanCall) words(kind, text string, start, end int64) {
	words := strings.SplitAfter(text, " ")
	step := (end - start) / int64(len(words))
	for i, w := range words {
		c.send(map[string]any{"type": kind + ".added", "start_ms": start + int64(i)*step, "end_ms": start + int64(i+1)*step,
			"item": map[string]any{"id": "item_1", "type": kind, "text": w}})
	}
}

func (c *fakePlanCall) delegation(id, text string, offset int64) {
	c.send(map[string]any{"type": "delegation.created", "offset_ms": offset, "item": map[string]any{"id": id, "type": "delegation", "target": "client", "handoff_id": "handoff_1",
		"content": []any{map[string]any{"type": "input_text", "text": text}}}})
}

func (c *fakePlanCall) speaks(ms int) {
	for ; ms > 0; ms -= 200 {
		c.send(map[string]any{"type": "session.input_audio.append", "audio": pcm(200)}) // the echo
		c.send(map[string]any{"type": "session.output_audio.delta", "delta": pcm(min(ms, 200)), "start_ms": 0, "end_ms": 200})
	}
}

// chatgptRig is a voice rig whose first user has a ChatGPT plan connected, with
// the administrator's switch on.
func chatgptRig(t *testing.T) (*voiceRig, *fakePlan, *auth.Session) {
	t.Helper()
	g, f := newVoiceRig(t), newFakePlan(t)
	sess := adminSession(t, g.h)
	g.allowPlans(t, sess)
	g.connectPlan(t, sess.UserID)
	return g, f, sess
}

// allowPlans turns on everything an administrator has to.
func (g *voiceRig) allowPlans(t *testing.T, sess *auth.Session) {
	t.Helper()
	g.h.setSubscriptionFeature(t, sess, true)
	if rec := g.h.doAsSession(sess, http.MethodPut, "/api/v1/admin/subscriptions/providers", map[string]any{"enabled": map[string]bool{"openai": true}}); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	g.planSwitch(t, sess, true)
}

func (g *voiceRig) connectPlan(t *testing.T, user string) {
	t.Helper()
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acct_1"}}`))
	access, err := g.h.server.Cipher.Encrypt("plan-token." + claims + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.UpsertSubscription(context.Background(), store.SubscriptionUpsert{UserID: user, Provider: "openai", AccountSubject: "s-" + user, AccountEmail: "a@b.c",
		EncryptedAccess: access, EncryptedRefresh: "", AccessExpiresAt: time.Now().Add(time.Hour), Models: []string{"gpt-6-astra"}}); err != nil {
		t.Fatal(err)
	}
}

func (g *voiceRig) planSwitch(t *testing.T, sess *auth.Session, on bool) {
	t.Helper()
	if rec := g.h.doAsSession(sess, http.MethodPut, "/api/v1/admin/voice", map[string]any{"chatgpt_plan": on}); rec.Code != http.StatusOK {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body.String())
	}
	time.Sleep(30 * time.Millisecond)
}

func (g *voiceRig) chooseVoice(t *testing.T, sess *auth.Session, model string) {
	t.Helper()
	if rec := g.h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"voice_model": model}); rec.Code != http.StatusOK {
		t.Fatalf("choose voice: %d %s", rec.Code, rec.Body.String())
	}
}

func (g *voiceRig) voiceView(t *testing.T, sess *auth.Session) (names []string, view map[string]any) {
	t.Helper()
	var out struct {
		Voice map[string]any `json:"voice"`
	}
	decodeInto(t, g.h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &out)
	for _, m := range out.Voice["models"].([]any) {
		names = append(names, m.(map[string]any)["name"].(string))
	}
	return names, out.Voice
}

func (f *fakePlan) last() *fakePlanCall {
	f.t.Helper()
	var c *fakePlanCall
	voiceWait(f.t, "the plan to be called", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if n := len(f.calls); n > 0 && f.calls[n-1].fakeVoiceConn != nil {
			c = f.calls[n-1]
		}
		return c != nil
	})
	return c
}

func (f *fakePlan) tried() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tries
}

func planTone(ms int) []byte {
	out := make([]byte, 48*ms)
	for i := range 24 * ms {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(int16(12000*math.Sin(2*math.Pi*440*float64(i)/24000))))
	}
	return out
}

func (g *voiceRig) chatgptPage(t *testing.T, sess *auth.Session) *voicePage {
	t.Helper()
	conv := g.chat(t, sess, "test-model")
	code, tk := g.ticket(t, sess, conv, testOrigin)
	if code != http.StatusCreated || tk["voice_model"] != chatgptVoiceModel {
		t.Fatalf("ticket: %d %v", code, tk)
	}
	p, _, err := g.dialPage(t, g.urlA, sess, tk["ticket"].(string), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	p.conv = conv
	return p
}

// One question on the person's plan: speech goes out over WebRTC, the chat
// model they picked answers, the organization pays nothing for the voice and
// nothing of the plan reaches the browser.
func TestChatGPTVoiceQuestionIsAnsweredByTheChatModel(t *testing.T) {
	g, f, sess := chatgptRig(t)
	g.chooseVoice(t, sess, chatgptVoiceModel)
	long := strings.TrimSpace(strings.Repeat("Größe zählt hier sehr. ", 40))
	g.h.streamFrames = answerFrames("The tower is 330 metres tall.", "\n\n", long)
	p := g.chatgptPage(t, sess)
	p.wait("ready")
	c := f.last()
	if h := c.create; h.Get("originator") != "janus_gateway" || h.Get("User-Agent") != "Janus-Gateway" || h.Get("ChatGPT-Account-ID") != "acct_1" ||
		!strings.HasPrefix(h.Get("Authorization"), "Bearer plan-token.") {
		t.Errorf("identity: %v", h)
	}
	if c.header.Get("Authorization") != c.create.Get("Authorization") || c.path != "/v1/live/rtc_test" {
		t.Errorf("control connection: %s %v", c.path, c.header)
	}
	items, _ := c.created["initial_items"].([]any)
	if c.created["model"] != "gpt-live-1.1-codex" || len(items) == 0 || items[0].(map[string]any)["role"] != "developer" ||
		c.created["audio"].(map[string]any)["output"].(map[string]any)["voice"] != "cove" {
		t.Errorf("session = %v", c.created)
	}
	for range 10 {
		_ = p.ws.Write(context.Background(), websocket.MessageBinary, planTone(40))
	}
	voiceWait(t, "speech to arrive over WebRTC", func() bool { loud, _ := c.speech(); return loud >= 15 })
	if len(c.heard("session.input_audio.append")) != 0 {
		t.Error("speech went over the control connection")
	}

	c.words("input_transcript", "How tall is the Eiffel tower?", 1000, 2200)
	c.delegation("dlg_1", "How tall is the Eiffel tower?", 2600)
	voiceWait(t, "the answer to be handed over", func() bool { return len(c.heard("delegation.context.append")) > 3 })
	told := c.heard("delegation.context.append")
	if text := told[0]["content"].([]any)[0].(map[string]any)["text"]; text != "The tower is 330 metres tall." || told[0]["channel"] != "speakable" || told[0]["delegation_item_id"] != "dlg_1" {
		t.Errorf("to be said: %v", told[0])
	}
	rest := ""
	for _, ev := range told[1:] {
		text := ev["content"].([]any)[0].(map[string]any)["text"].(string)
		if len(text) > 500 || ev["channel"] != "commentary" {
			t.Errorf("%d bytes on %v", len(text), ev["channel"])
		}
		rest += text
	}
	if !strings.Contains(rest, long) {
		t.Errorf("the rest was damaged on its way: %q", rest)
	}
	c.words("output_transcript", "It is 330 metres tall.", 3000, 4000)
	c.speaks(6000)
	p.heardUntil(6000)
	if end := p.hangUp(); end["reason"] != voiceCompleted || (end["cost_usd"] != nil && end["cost_usd"].(float64) != 0) {
		t.Errorf("ended = %v", end)
	}
	if _, msgs := g.thread(t, sess, p.conv); len(msgs) != 2 || msgs[0]["content"] != "How tall is the Eiffel tower?" || msgs[1]["model"] != "test-model" {
		t.Errorf("messages = %v", msgs)
	}
	row := g.row(t)
	if row.SubscriptionID == "" || row.CostNano != 0 || row.ModelName != chatgptVoiceModel || row.BillingDetail == nil || row.BillingDetail.Voice.BilledSeconds != 20.6 ||
		row.BillingDetail.Voice.SecondsFrom != store.VoiceSecondsProvider {
		t.Errorf("row = %+v, voice %+v", row, row.BillingDetail)
	}
	if status := g.costStatus(t, row.ID); status != "known_free" {
		t.Errorf("cost status %q", status)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, _ := json.Marshal(p.got)
	for _, secret := range []string{"plan-token", "acct_1", "rtc_test", "candidate"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the browser saw %q", secret)
		}
	}
	if g.f.calls() != 0 {
		t.Error("the organization's voice provider was called too")
	}
}

// A plan that does not take the call ends it with a reason. The
// organization's paid voice model is there, and is not used.
func TestChatGPTVoiceFailsWithoutAnotherAccount(t *testing.T) {
	g, f, sess := chatgptRig(t)
	g.chooseVoice(t, sess, chatgptVoiceModel)
	for name, tc := range map[string]struct {
		set   func()
		code  string
		says  string
		tries int
	}{
		"used up":          {func() { f.refuse, f.code = 429, "usage_limit_reached" }, CodeUpstreamLimit, "usage is used up", 1},
		"not in the plan":  {func() { f.refuse, f.code = 403, "access_denied" }, CodeUpstreamLimit, "did not allow", 1},
		"signed out":       {func() { f.refuse, f.code = 401, "token_expired" }, CodeSubscriptionReauth, "reconnected", 1},
		"route gone":       {func() { f.refuse, f.code = 404, "" }, CodeUpstreamDown, "may have changed", 1},
		"other protocol":   {func() { f.changed = true }, CodeUpstreamDown, "may have changed", 1},
		"control refused":  {func() { f.refuseWS = 403 }, CodeUpstreamLimit, "did not allow", 1},
		"media is blocked": {func() { f.noMedia = true }, CodeUpstreamDown, "TCP 443", 1},
		"provider down":    {func() { f.refuse = 503 }, CodeUpstreamDown, "could not be reached", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f.set(func() { f.refuse, f.code, f.changed, f.refuseWS, f.noMedia = 0, "", false, 0, false; tc.set() })
			g.connectPlan(t, sess.UserID)
			before := f.tried()
			p := g.chatgptPage(t, sess)
			why := p.wait("ending")
			if message, _ := why["message"].(string); why["code"] != tc.code || !strings.Contains(message, tc.says) || strings.Contains(message, "Secret words") {
				t.Errorf("ending = %v", why)
			}
			p.ends()
			if n := f.tried() - before; n != tc.tries {
				t.Errorf("%d tries", n)
			}
			if g.f.calls() != 0 {
				t.Fatal("a paid voice model was called instead")
			}
		})
	}
}

// Who is offered the plan's voice, and that a running call ends with the
// offer.
func TestChatGPTVoiceSwitches(t *testing.T) {
	g, f, sess := chatgptRig(t)
	offered := func() bool {
		names, _ := g.voiceView(t, sess)
		return strings.Contains(strings.Join(names, " "), chatgptVoiceModel)
	}
	if !offered() {
		t.Fatal("not offered with every switch on")
	}
	names, view := g.voiceView(t, sess)
	if names[len(names)-1] != chatgptVoiceModel || view["default_model"] == chatgptVoiceModel {
		t.Errorf("the experimental voice comes first: %v, default %v", names, view["default_model"])
	}
	if fresh := store.DefaultVoiceSetting(); fresh.ChatGPTPlan {
		t.Error("on by default")
	}
	g.chooseVoice(t, sess, chatgptVoiceModel)

	p := g.chatgptPage(t, sess)
	p.wait("ready")
	f.last()
	g.planSwitch(t, sess, false)
	p.ends()
	if why := p.wait("ending"); !strings.Contains(why["message"].(string), "turned off") {
		t.Errorf("ending = %v", why)
	}
	if offered() {
		t.Error("offered with the switch off")
	}
	tries := f.tried()
	// The person chose their plan: no other voice stands in for it.
	if code, body := g.ticket(t, sess, g.chat(t, sess, "test-model"), testOrigin); code != http.StatusForbidden || !strings.Contains(body["error"].(map[string]any)["message"].(string), "turned off") {
		t.Errorf("ticket with the switch off: %d %v", code, body)
	}
	c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": chatgptVoiceModel, "delegation": map[string]any{"type": "client"}}})
	if _, last := c.ends(); last["code"] != CodePermission {
		t.Errorf("gateway with the switch off: %v", last)
	}
	g.planSwitch(t, sess, true)

	for name, off := range map[string]map[string]any{
		"/api/v1/admin/subscriptions/providers": {"enabled": map[string]bool{"openai": false}},
		"/api/v1/admin/subscriptions/feature":   {"enabled": false},
	} {
		if rec := g.h.doAsSession(sess, http.MethodPut, name, off); rec.Code != http.StatusOK {
			t.Fatal(rec.Body.String())
		}
		time.Sleep(30 * time.Millisecond)
		if offered() {
			t.Errorf("offered after %s", name)
		}
	}
	if f.tried() != tries || g.f.calls() != 0 {
		t.Error("a provider was called while the plan's voice was off")
	}
}

func TestChatGPTVoiceIsNotForCoveredPeople(t *testing.T) {
	kids := newChildRig(t) // whose age range allows calls to other voices
	g, f := kids.voiceRig, newFakePlan(t)
	g.allowPlans(t, kids.admin)
	kid, token := kids.kid, kids.token
	g.connectPlan(t, kid.ID)
	theirs, err := g.h.server.Sessions.Create(context.Background(), kid.ID)
	if err != nil {
		t.Fatal(err)
	}
	g.chooseVoice(t, theirs, chatgptVoiceModel)
	names, _ := g.voiceView(t, theirs)
	if joined := strings.Join(names, " "); strings.Contains(joined, chatgptVoiceModel) || !strings.Contains(joined, "gpt-live-1.2") {
		t.Errorf("offered %v", names)
	}
	if code, body := g.ticket(t, theirs, g.chat(t, theirs, "test-model"), testOrigin); code != http.StatusForbidden || !strings.Contains(body["error"].(map[string]any)["message"].(string), "not available on this account") {
		t.Errorf("ticket: %d %v", code, body)
	}
	c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", token)
	if err != nil {
		t.Fatal(err)
	}
	c.send(map[string]any{"type": "session.start", "session": map[string]any{"model": chatgptVoiceModel, "delegation": map[string]any{"type": "client"}}})
	c.ends()
	if f.tried() != 0 {
		t.Error("the plan was called")
	}
}

// Programs call the plan's voice at the GPT-Live address with GPT-Live's
// events.
func TestChatGPTVoiceOnTheGateway(t *testing.T) {
	g, f, _ := chatgptRig(t)
	open := func(session map[string]any) *voiceClient {
		c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
		if err != nil {
			t.Fatal(err)
		}
		c.send(map[string]any{"type": "session.start", "session": session})
		return c
	}
	client := map[string]any{"type": "client"}
	for what, session := range map[string]map[string]any{
		"session.audio.output.voice": {"model": chatgptVoiceModel, "delegation": client, "audio": map[string]any{"output": map[string]any{"voice": "marin"}}},
		"session.delegation.type":    {"model": chatgptVoiceModel},
		"session.audio.format":       {"model": chatgptVoiceModel, "delegation": client, "audio": map[string]any{"format": map[string]any{"type": "audio/pcmu"}}},
		"session.speech_eagerness":   {"model": chatgptVoiceModel, "delegation": client, "speech_eagerness": "high"},
	} {
		if _, last := open(session).ends(); last["param"] != what {
			t.Errorf("%s: %v", what, last)
		}
	}
	if f.tried() != 0 {
		t.Fatal("the plan was called for a refused session")
	}
	c := open(map[string]any{"model": chatgptVoiceModel, "delegation": client, "instructions": "Be brief.", "audio": map[string]any{"output": map[string]any{"voice": "sol"}}})
	if s := c.wait("session.started")["session"].(map[string]any); s["expires_at"] == nil {
		t.Errorf("started: %v", s)
	}
	prov := f.last()
	c.send(map[string]any{"type": "session.input_audio.append", "audio": base64.StdEncoding.EncodeToString(planTone(400))})
	voiceWait(t, "speech to arrive over WebRTC", func() bool { loud, _ := prov.speech(); return loud >= 15 })
	prov.send(map[string]any{"type": "turn.created", "turn": map[string]any{"id": "turn_1"}})
	prov.words("output_transcript", "Hello there", 0, 400)
	prov.speaks(200)
	voiceWait(t, "both words", func() bool { return len(c.events("session.output_transcript.delta")) == 2 })
	if d := c.wait("session.output_audio.delta")["delta"].(string); len(d) != len(pcm(200)) {
		t.Errorf("%d base64 characters of speech", len(d))
	}
	if len(c.events("turn.created"))+len(c.events("session.input_audio.append")) != 0 {
		t.Error("events of the undocumented protocol went through")
	}
	c.send(map[string]any{"type": "session.instructions.append", "content": "x"})
	if e := c.wait("error")["error"].(map[string]any); e["code"] != CodeVoiceEvent {
		t.Errorf("error = %v", e)
	}
	c.send(map[string]any{"type": "session.close"})
	if code, _ := c.ends(); code != websocket.StatusNormalClosure {
		t.Errorf("closed with %d", code)
	}
	if u := c.wait("session.closed")["usage"].(map[string]any); u["seconds"] != 20.6 {
		t.Errorf("usage = %v", u)
	}
	if row := g.row(t); row.FinishReason != voiceCompleted || row.CostNano != 0 || row.SubscriptionID == "" {
		t.Errorf("row = %+v", row)
	}
}

// When the media connection dies the call ends; it does not go on deaf.
func TestChatGPTVoiceLostMediaEndsTheCall(t *testing.T) {
	g, f, sess := chatgptRig(t)
	g.chooseVoice(t, sess, chatgptVoiceModel)
	p := g.chatgptPage(t, sess)
	p.wait("ready")
	_ = f.last().peer.Close()
	p.ends()
	if why := p.wait("ending"); why["code"] != CodeUpstreamInterrupted {
		t.Errorf("ending = %v", why)
	}
}

// The sample of a voice of the plan is a short call on the plan.
func TestChatGPTVoiceSample(t *testing.T) {
	g, f, sess := chatgptRig(t)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- g.h.doAsSession(sess, http.MethodPost, "/api/v1/chat/voice/sample", map[string]any{"voice_model": chatgptVoiceModel, "voice": "sol"})
	}()
	c := f.last()
	voiceWait(t, "the sentence to be handed over", func() bool { return len(c.heard("session.context.append")) == 1 })
	say := c.heard("session.context.append")[0]
	if say["channel"] != "speakable" || say["content"].([]any)[0].(map[string]any)["text"] != voiceSampleText || c.created["audio"].(map[string]any)["output"].(map[string]any)["voice"] != "sol" {
		t.Errorf("said %v in %v", say, c.created)
	}
	c.words("output_transcript", voiceSampleText, 0, 800)
	loud := base64.StdEncoding.EncodeToString(planTone(200))
	for range 4 {
		c.send(map[string]any{"type": "session.output_audio.delta", "delta": loud})
	}
	c.speaks(1000)
	rec := <-done
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"done":true`) {
		t.Errorf("sample: %d %.200s", rec.Code, rec.Body.String())
	}
	if row := g.row(t); row.ClientApp != voiceSampleClientApp || row.CostNano != 0 || row.SubscriptionID == "" {
		t.Errorf("row = %+v", row)
	}
	if g.f.calls() != 0 {
		t.Error("the paid provider was called")
	}
}

// Every kind of voice side by side: one order, the organization's before the
// person's own plans, and each can be chosen and gets its answers from the chat
// model the person picked.
func TestEveryVoiceInOneList(t *testing.T) {
	g := newStepsRig(t, false)
	newFakePlan(t)
	xai := newFakeXAI(t)
	xai.pendingLeft = 0
	g.h.enableXAISubscriptions(t, g.sess, true)
	conn, _ := g.h.connectXAI(t, g.sess)
	if rec := g.h.selectModels(t, g.sess, conn, "grok-voice-latest"); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	g.allowPlans(t, g.sess)
	g.connectPlan(t, g.sess.UserID)
	want := []string{"gpt-live-1.2", "gpt-realtime-2.1", "grok-voice-3.0", g.ref, planVoiceModel, chatgptVoiceModel}
	names, view := g.voiceView(t, g.sess)
	if !slices.Equal(names, want) || view["default_model"] != g.ref {
		t.Errorf("offered %v, default %v", names, view["default_model"])
	}
	conv := g.chat(t, g.sess, "test-model")
	for _, name := range want {
		g.chooseVoice(t, g.sess, name)
		if start, err := g.a.chatVoiceStart(context.Background(), g.h.user, conv, ""); err != nil || start.VoiceModel != name || start.Model != "test-model" {
			t.Errorf("%s: %+v (%v)", name, start, err)
		}
	}
	g.admin(t, func(doc map[string]any) { doc["voice_model"], doc["voice_steps"] = "", []any{} })
	if _, view := g.voiceView(t, g.sess); view["default_model"] != "gpt-live-1.2" {
		t.Errorf("without a choice the default is %v", view["default_model"])
	}
}
