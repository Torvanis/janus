package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

// heardSample is what the page got.
type heardSample struct {
	status int
	pcm    []byte
	done   bool
	err    map[string]any // of an error response, or in the middle
}

func (g *voiceRig) sample(t *testing.T, sess *auth.Session, model, name string) heardSample {
	t.Helper()
	rec := g.h.doAsSession(sess, http.MethodPost, "/api/v1/chat/voice/sample", map[string]any{"voice_model": model, "voice": name})
	out := heardSample{status: rec.Code}
	lines := bufio.NewScanner(bytes.NewReader(rec.Body.Bytes()))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var l struct {
			PCM   []byte         `json:"pcm"`
			Done  bool           `json:"done"`
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(lines.Bytes(), &l); err != nil {
			t.Fatalf("line %q: %v", lines.Text(), err)
		}
		out.pcm, out.done = append(out.pcm, l.PCM...), out.done || l.Done
		if l.Error != nil {
			out.err = l.Error
		}
	}
	return out
}

func (h heardSample) refused(t *testing.T, status int, code, says string) {
	t.Helper()
	message, _ := h.err["message"].(string)
	if h.status != status || h.err["code"] != code || !strings.Contains(message, says) || len(h.pcm) > 0 {
		t.Errorf("got %d %v with %d bytes, want %d %s %q", h.status, h.err, len(h.pcm), status, code, says)
	}
}

func (g *voiceRig) adminChat(t *testing.T, change func(*store.ChatAdminSettings)) {
	t.Helper()
	cfg, err := g.h.store.ChatAdminSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	change(&cfg)
	if err := g.h.store.SetChatAdminSettings(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	g.a.invalidateChatAdmin()
}

// noSessions waits until no call is on record any more.
func (g *voiceRig) noSessions(t *testing.T) {
	t.Helper()
	voiceWait(t, "the call's record to be closed", func() bool {
		open, err := g.h.store.RunningVoiceSessions(context.Background())
		return err == nil && len(open) == 0
	})
}

// A voice says Janus's sentence, unasked, in both protocols. The page gets the
// speech without the silence around it, the session is closed properly, and
// the call is one priced row in the request log and nothing in any chat.
func TestVoiceSampleSpeaks(t *testing.T) {
	for _, tc := range []struct{ model, voice string }{{"gpt-live-1.2", "halo"}, {"gpt-realtime-2.1", "cedar"}, {"grok-voice-3.0", "eve"}} {
		t.Run(tc.model, func(t *testing.T) {
			g := newVoiceRig(t)
			g.f.recites, g.f.liveSeconds = &recitation{}, 3
			sess := adminSession(t, g.h)
			got := g.sample(t, sess, tc.model, tc.voice)
			// Ten words of 100 ms, 300 ms more, and at most 100 ms of silence
			// on either side.
			if ms := len(got.pcm) / 48; got.status != http.StatusOK || !got.done || got.err != nil || ms < 1300 || ms > 1500 {
				t.Fatalf("got %d done=%v err=%v %d ms", got.status, got.done, got.err, ms)
			}
			prov := g.f.call(0)
			row := g.row(t)
			if row.ClientApp != voiceSampleClientApp || row.ModelName != tc.model || row.FinishReason != voiceCompleted || row.CostNano <= 0 || row.UserID != g.h.user.ID ||
				row.HTTPStatus != http.StatusSwitchingProtocols || row.ErrorCode != "" {
				t.Errorf("row = %+v", row)
			}
			switch tc.model {
			case "grok-voice-3.0":
				// Nobody speaks, so only the sentence is billed.
				s := prov.heard("session.update")[0]["session"].(map[string]any)
				if td, set := s["turn_detection"]; !strings.Contains(s["instructions"].(string), voiceSampleText) || s["voice"] != tc.voice || !set || td != nil {
					t.Errorf("session = %v", s)
				}
				if len(prov.heard("input_audio_buffer.append")) != 0 || !near(row.CostNano, 4_000_000) || row.BillingDetail.Voice.Messages != 0 {
					t.Errorf("cost %d, %+v", row.CostNano, row.BillingDetail.Voice)
				}
			case "gpt-live-1.2":
				start := prov.heard("session.start")[0]["session"].(map[string]any)
				if out := start["audio"].(map[string]any)["output"].(map[string]any); out["voice"] != tc.voice {
					t.Errorf("voice = %v", out)
				}
				if say := prov.heard("session.commentary.append"); len(say) != 1 || say[0]["content"] != voiceSampleText {
					t.Errorf("to say: %v", say)
				}
				if len(prov.heard("session.close")) != 1 || row.CostNano != 2_500_000 {
					t.Errorf("closed %d times, cost %d", len(prov.heard("session.close")), row.CostNano)
				}
			default:
				s := prov.heard("session.update")[0]["session"].(map[string]any)
				if !strings.Contains(s["instructions"].(string), voiceSampleText) || s["audio"].(map[string]any)["output"].(map[string]any)["voice"] != tc.voice {
					t.Errorf("session = %v", s)
				}
				if row.TokensOut != 83 || len(prov.heard("response.cancel")) != 0 {
					t.Errorf("tokens out %d, cancelled %d times", row.TokensOut, len(prov.heard("response.cancel")))
				}
			}
			g.noSessions(t)
			chats, err := g.h.store.ListChatConversations(context.Background(), g.h.user.ID, 10)
			if err != nil || len(chats) != 0 {
				t.Errorf("chats = %v (%v)", chats, err)
			}
		})
	}
}

// Everything that refuses a call refuses a sample, before the provider hears
// of it.
func TestVoiceSampleRefusals(t *testing.T) {
	g := newVoiceRig(t)
	g.f.recites = &recitation{}
	ctx := context.Background()
	admin := adminSession(t, g.h)
	user, _ := g.h.otherUser(t, "pat", "pat@example.com")
	sess, err := g.h.server.Sessions.Create(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, model, voice, code, says string
		status                         int
	}{
		{"a text model", "gpt-6-luna", "marin", CodeModelNotGranted, "", http.StatusForbidden},
		{"no model", "", "marin", CodeInvalidRequest, "Name the voice model", http.StatusBadRequest},
		{"a voice of another model", "gpt-realtime-2.1", "halo", CodeInvalidRequest, "no voice by that name", http.StatusBadRequest},
		{"no voice", "gpt-live-1.2", "", CodeInvalidRequest, "no voice by that name", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g.sample(t, sess, tc.model, tc.voice).refused(t, tc.status, tc.code, tc.says)
		})
	}
	if rec := g.h.doAsSessionCSRF(sess, http.MethodPost, "/api/v1/chat/voice/sample", "", map[string]any{"voice_model": "gpt-live-1.2", "voice": "halo"}); rec.Code != http.StatusForbidden {
		t.Errorf("without the CSRF header: %d", rec.Code)
	}
	if rec := g.h.do(http.MethodPost, "/api/v1/chat/voice/sample", map[string]any{"voice_model": "gpt-live-1.2", "voice": "halo"}); rec.Code != http.StatusForbidden {
		t.Errorf("with an API token: %d", rec.Code)
	}

	// The administrator's list of voice models binds people. Administrators
	// choosing the default try any model that is turned on, as with the
	// console's other tests: no grant needed.
	g.adminChat(t, func(c *store.ChatAdminSettings) { c.VoiceModels = []string{"gpt-realtime-2.1"} })
	g.sample(t, sess, "gpt-live-1.2", "halo").refused(t, http.StatusForbidden, CodeModelNotGranted, "")
	grants, err := g.h.store.ListGrants(ctx, g.live.ID)
	if err != nil || len(grants) != 1 {
		t.Fatal(grants, err)
	}
	if err := g.h.store.DeleteGrant(ctx, grants[0].ID); err != nil {
		t.Fatal(err)
	}
	g.adminChat(t, func(c *store.ChatAdminSettings) { c.VoiceModels = nil })
	time.Sleep(40 * time.Millisecond)
	g.sample(t, sess, "gpt-live-1.2", "halo").refused(t, http.StatusForbidden, CodeModelNotGranted, "")
	if n := g.f.calls(); n != 0 {
		t.Fatalf("the provider was called %d times", n)
	}
	if got := g.sample(t, admin, "gpt-live-1.2", "halo"); !got.done {
		t.Errorf("an administrator without a grant: %+v", got.err)
	}

	g.adminChat(t, func(c *store.ChatAdminSettings) { c.VoiceEnabled = false })
	for _, who := range []*auth.Session{sess, admin} {
		g.sample(t, who, "gpt-realtime-2.1", "cedar").refused(t, http.StatusForbidden, CodePermission, "administrator")
	}
	g.adminChat(t, func(c *store.ChatAdminSettings) { c.VoiceEnabled = true })
	if err := g.h.store.SetModelStatus(ctx, g.live.ID, store.ModelDisabled); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	g.sample(t, admin, "gpt-live-1.2", "halo").refused(t, http.StatusForbidden, CodeModelNotGranted, "")
	if n := g.f.calls(); n != 1 {
		t.Errorf("the provider was called %d times", n)
	}
}

func TestVoiceSampleQuotaIsUsedUp(t *testing.T) {
	g := newVoiceRig(t)
	g.f.recites = &recitation{}
	sess := adminSession(t, g.h)
	if err := g.h.store.CreateQuota(context.Background(), &store.Quota{SubjectType: "user", SubjectID: g.h.user.ID, Metric: store.MetricCostUSD, Limit: 1_000_000, Window: store.WindowDaily, BreachBehavior: store.BreachLetFinish}); err != nil {
		t.Fatal(err)
	}
	g.sample(t, sess, "gpt-live-1.2", "halo") // $0.0058 with the fake's 7 seconds
	g.row(t)
	time.Sleep(100 * time.Millisecond)
	g.sample(t, sess, "gpt-live-1.2", "halo").refused(t, http.StatusTooManyRequests, CodeQuotaExceeded, "")
	if n := g.f.calls(); n != 1 {
		t.Errorf("the provider was called %d times", n)
	}
}

// A covered child gets samples only where the age range allows voice; the age
// range's instructions then stand first.
func TestVoiceSampleForAChild(t *testing.T) {
	g := newChildRig(t)
	g.f.recites = &recitation{}
	sess := g.session(t)
	for _, model := range []string{"gpt-live-1.2", "gpt-realtime-2.1"} {
		if got := g.sample(t, sess, model, "marin"); !got.done {
			t.Errorf("%s where voice is allowed: %d %v", model, got.status, got.err)
		}
	}
	if rules := g.f.call(0).heard("session.start")[0]["session"].(map[string]any)["instructions"].(string); !strings.HasPrefix(rules, "You are talking with a child") {
		t.Errorf("instructions = %q", rules)
	}
	g.save(t, func(kids map[string]any) { kids["blocked_models"] = []string{"gpt-live-1.2"} })
	g.sample(t, sess, "gpt-live-1.2", "marin").refused(t, http.StatusForbidden, CodeModelNotGranted, "")
	g.save(t, func(kids map[string]any) { kids["media"] = map[string]bool{"voice": false} })
	if got := g.sample(t, sess, "gpt-live-1.2", "marin"); got.status != http.StatusForbidden || got.err["message"] != errFamily(familyVoiceNotice).Message {
		t.Errorf("where voice is off: %d %v", got.status, got.err)
	}
	if n := g.f.calls(); n != 2 {
		t.Errorf("the provider was called %d times", n)
	}
}

// What the voice says is checked as on a call.
func TestVoiceSampleIsChecked(t *testing.T) {
	g := newVoiceRig(t)
	g.f.recites = &recitation{words: "Welcome to project falcon my dear friend and so on"}
	pol := g.policy(t, nil)
	got := g.sample(t, adminSession(t, g.h), "gpt-live-1.2", "halo")
	if got.done || got.err["code"] != CodeSecurityBlocked {
		t.Errorf("done=%v err=%v", got.done, got.err)
	}
	if row := g.row(t); row.SecgwAction != store.SecgwActionBlocked || row.FinishReason != voiceSecurityBlocked {
		t.Errorf("row = %+v", row)
	}
	p, err := g.h.store.SecgwPolicyByID(context.Background(), pol.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.RefuseVoice = true
	if err := g.h.store.UpdateSecgwPolicy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	g.sample(t, adminSession(t, g.h), "gpt-live-1.2", "halo").refused(t, http.StatusForbidden, CodeSecurityBlocked, "")
}

// A provider that says nothing, refuses, stops half way or cannot be reached
// ends in a plain reason and a closed session, within the time limit.
func TestVoiceSampleProviderTrouble(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	began := time.Now()
	g.sample(t, sess, "gpt-live-1.2", "halo").refused(t, http.StatusGatewayTimeout, CodeUpstreamDown, "in time")
	if d := time.Since(began); d > 2*testVoiceTiming.sample {
		t.Errorf("it took %v", d)
	}
	prov := g.f.call(0)
	voiceWait(t, "the session to be closed", func() bool { return len(prov.heard("session.close")) == 1 })
	if row := g.row(t); row.FinishReason != voiceUnsaid || row.ErrorCode != CodeUpstreamDown || row.CostNano <= 0 {
		t.Errorf("row = %+v", row)
	}
	g.noSessions(t)

	g.f.mu.Lock()
	g.f.recites = &recitation{stops: true}
	g.f.mu.Unlock()
	if got := g.sample(t, sess, "gpt-live-1.2", "halo"); got.status != http.StatusOK || len(got.pcm) == 0 || got.done || got.err["code"] != CodeUpstreamDown {
		t.Errorf("stopped half way: %d done=%v err=%v", got.status, got.done, got.err)
	}
	g.f.mu.Lock()
	g.f.refuse = http.StatusUnauthorized
	g.f.mu.Unlock()
	g.sample(t, sess, "gpt-realtime-2.1", "cedar").refused(t, http.StatusServiceUnavailable, CodeUpstreamDown, "")
	g.noSessions(t)
}

// Leaving the page closes the provider's session at once and properly, and the
// time until then is billed once.
func TestVoiceSampleClientGone(t *testing.T) {
	g := newVoiceRig(t)
	sess := adminSession(t, g.h)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http"+strings.TrimPrefix(g.urlA, "ws")+"/api/v1/chat/voice/sample", strings.NewReader(`{"voice_model":"gpt-live-1.2","voice":"halo"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(auth.CSRFHeader, sess.CSRFToken)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: sess.ID})
	over := make(chan struct{})
	go func() {
		defer close(over)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	prov := g.f.call(0)
	voiceWait(t, "the sample to run", func() bool { return len(prov.heard("session.input_audio.append")) > 2 })
	leave()
	<-over
	left := time.Now()
	voiceWait(t, "the session to be closed", func() bool { return len(prov.heard("session.close")) == 1 })
	if d := time.Since(left); d > testVoiceTiming.sample/2 {
		t.Errorf("closed after %v", d)
	}
	if row := g.row(t); row.FinishReason != voiceCallerDropped || row.CostNano <= 0 || row.ClientApp != voiceSampleClientApp {
		t.Errorf("row = %+v", row)
	}
	g.noSessions(t)
	time.Sleep(100 * time.Millisecond)
	g.row(t) // still one
}

// A sample counts among a person's calls: not the one before it, which is still
// being closed, but it says so when real calls take all the room.
func TestVoiceSampleAndOtherCalls(t *testing.T) {
	g := newVoiceRig(t)
	g.f.recites = &recitation{closing: 300 * time.Millisecond}
	g.set(t, func(v *store.VoiceSetting) { v.PerCaller = 1 })
	sess := adminSession(t, g.h)
	for i := range 2 {
		if got := g.sample(t, sess, "gpt-live-1.2", "halo"); !got.done {
			t.Fatalf("sample %d: %d %v", i, got.status, got.err)
		}
	}
	g.noSessions(t)
	c, _ := g.startLive(t, g.urlB)
	g.sample(t, sess, "gpt-live-1.2", "halo").refused(t, http.StatusTooManyRequests, CodeVoiceLimit, "You already have 1 voice call in progress")
	if n := g.f.calls(); n != 3 {
		t.Errorf("the provider was called %d times", n)
	}
	c.send(map[string]any{"type": "session.close"})
	c.ends()
}

func TestVoiceSamplesPerMinute(t *testing.T) {
	g := newVoiceRig(t)
	g.f.refuse = http.StatusUnauthorized // quick
	sess := adminSession(t, g.h)
	g.sample(t, sess, "gpt-realtime-2.1", "cedar").refused(t, http.StatusServiceUnavailable, CodeUpstreamDown, "")
	// A minute's worth, taken in an hour's time so that a slow machine gives
	// none of it back before the next press.
	for range voiceSamplesPerMinute {
		if ok, _ := g.a.RateLimits.Allow("voice_sample|"+g.h.user.ID, voiceSamplesPerMinute, time.Now().Add(time.Hour)); !ok {
			t.Fatal("fewer than a minute's worth")
		}
	}
	got := g.sample(t, sess, "gpt-realtime-2.1", "cedar")
	got.refused(t, http.StatusTooManyRequests, CodeRateLimit, "Wait a moment")
	if got.err["retry_after"] == nil {
		t.Errorf("error = %v", got.err)
	}
}
