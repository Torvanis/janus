package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// Read aloud, on SQLite, and on PostgreSQL when JANUS_ROLLUP_TEST_DATABASE_URL
// is set. The speech engine is the one of the voices made of steps.

// reply puts a question and a finished reply in a new chat.
func (g *stepsRig) reply(t *testing.T, sess *auth.Session, text string, change func(*store.ChatMessage)) (conversation, message string) {
	t.Helper()
	ctx := context.Background()
	conversation = g.chat(t, sess, "test-model")
	enc := func(s string) string {
		out, err := g.a.chatEncrypt(s)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	q := &store.ChatMessage{ConversationID: conversation, Role: store.ChatRoleUser, ContentEnc: enc("Tell me."), Status: store.ChatStatusComplete}
	if err := g.h.store.InsertChatMessage(ctx, q); err != nil {
		t.Fatal(err)
	}
	m := &store.ChatMessage{ConversationID: conversation, ParentID: q.ID, Role: store.ChatRoleAssistant, ContentEnc: enc(text), Status: store.ChatStatusComplete, ModelName: "test-model"}
	if change != nil {
		change(m)
	}
	if err := g.h.store.InsertChatMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	return conversation, m.ID
}

type readPart struct {
	heardSample
	parts int
}

func readLines(t *testing.T, rec *httptest.ResponseRecorder) readPart {
	t.Helper()
	out := readPart{heardSample: heardSample{status: rec.Code}}
	lines := bufio.NewScanner(bytes.NewReader(rec.Body.Bytes()))
	lines.Buffer(nil, 4<<20)
	for lines.Scan() {
		var l struct {
			PCM   []byte         `json:"pcm"`
			Parts int            `json:"parts"`
			Done  bool           `json:"done"`
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(lines.Bytes(), &l); err != nil {
			t.Fatalf("line %q: %v", lines.Text(), err)
		}
		out.pcm, out.done, out.parts = append(out.pcm, l.PCM...), out.done || l.Done, max(out.parts, l.Parts)
		if l.Error != nil {
			out.err = l.Error
		}
	}
	return out
}

func speechPath(conversation, message string) string {
	return "/api/v1/chat/conversations/" + conversation + "/messages/" + message + "/speech"
}

func (g *stepsRig) read(t *testing.T, sess *auth.Session, conversation, message string, part int) readPart {
	t.Helper()
	return readLines(t, g.h.doAsSession(sess, http.MethodPost, speechPath(conversation, message), map[string]any{"part": part}))
}

func (r readPart) refusedWith(t *testing.T, what string, status int, says string) {
	t.Helper()
	if message, _ := r.err["message"].(string); r.status != status || !strings.Contains(message, says) || len(r.pcm) > 0 {
		t.Errorf("%s: got %d %v with %d bytes, want %d %q", what, r.status, r.err, len(r.pcm), status, says)
	}
}

// reader is Read aloud as the page is told.
func (g *stepsRig) reader(t *testing.T, sess *auth.Session) chatReaderView {
	t.Helper()
	time.Sleep(30 * time.Millisecond) // the settings are kept for 20 ms
	g.a.invalidateChatAdmin()
	var c struct {
		ReadAloud chatReaderView `json:"read_aloud"`
	}
	decodeInto(t, g.h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &c)
	return c.ReadAloud
}

const longReply = `## Rome

Rome is the capital of Italy [[1]](https://example.com/rome). It lies on the Tiber and has about 2.8 million people, which makes it the largest city of the country.

` + "```python\nprint('never said')\n```" + `

| Hill | Height |
|---|---|
| Palatine | 51 m |

- The Colosseum
- The Pantheon

See https://example.com/more for the rest. The empire fell in 476. After that the city shrank for centuries, and at times fewer than thirty thousand people lived among the ruins. It became the capital again in 1871, ten years after Italy was united.
`

func TestReadAloud(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, longReply, nil)
	before, _ := g.h.store.ChatMessage(context.Background(), id)
	first := g.read(t, g.sess, conv, id, 0)
	if first.status != http.StatusOK || !first.done || first.parts < 3 || len(first.pcm) == 0 {
		t.Fatalf("the first part: %d %v, %d parts, %d bytes", first.status, first.err, first.parts, len(first.pcm))
	}
	if said := g.e.spoken(); len(said) != 1 || len(said[0]) > 120 {
		t.Errorf("one short sentence comes first, got %q", said)
	}
	for part := 1; part < first.parts; part++ {
		if got := g.read(t, g.sess, conv, id, part); !got.done || got.parts != first.parts {
			t.Fatalf("part %d: %d %v", part, got.status, got.err)
		}
	}
	said := g.e.spoken()
	all := strings.Join(said, " ")
	for _, want := range []string{"Rome is the capital of Italy.", "The Colosseum. The Pantheon", "for the rest.", "after Italy was united."} {
		if !strings.Contains(all, want) {
			t.Errorf("%q is missing in %q", want, said)
		}
	}
	for _, never := range []string{"never said", "Palatine", "http", "[", "1]", "#"} {
		if strings.Contains(all, never) {
			t.Errorf("%q was read aloud: %q", never, said)
		}
	}
	for _, s := range said {
		if len([]rune(s)) > readAloudPart+40 {
			t.Errorf("a part of %d letters: %q", len([]rune(s)), s)
		}
	}

	// Each part is a priced sub-call of Chat, on the reply.
	rows := g.h.waitForUsageEvents(first.parts)
	letters, cost := 0, int64(0)
	for _, s := range said {
		letters += len([]rune(s))
	}
	for _, e := range rows {
		cost += e.CostNano
		if e.ClientApp != readAloudClientApp || e.UserID != g.h.user.ID || !e.ChatSubcall || e.ChatMessageID != id || e.VoiceCallID != "" || e.ModelName != "speaker" || e.CostNano <= 0 {
			t.Errorf("row = %+v", e)
		}
	}
	if want := int64(letters) * 15_000; cost != want {
		t.Errorf("cost %d nano-dollars for %d letters, want %d", cost, letters, want)
	}
	// The cost under the reply stays what making it cost.
	if tot, err := g.h.store.ChatMessageUsage(context.Background(), id); err != nil || tot.Events != 0 || tot.CostNano != 0 {
		t.Errorf("counted as part of the reply: %+v %v", tot, err)
	}
	// Nothing of it is kept.
	after, _ := g.h.store.ChatMessage(context.Background(), id)
	if *after != *before {
		t.Errorf("the reply changed: %+v", after)
	}
	if atts, err := g.h.store.ChatAttachmentsForConversation(context.Background(), g.h.user.ID, conv); err != nil || len(atts) != 0 {
		t.Errorf("kept %v (%v)", atts, err)
	}
	// The other replica reads the same parts.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, speechPath(conv, id), strings.NewReader(`{"part":1}`))
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: g.sess.ID})
	req.Header.Set(auth.CSRFHeader, g.sess.CSRFToken)
	req.Header.Set("Content-Type", "application/json")
	g.b.Handler().ServeHTTP(rec, req)
	if got := readLines(t, rec); !got.done || g.e.spoken()[len(said)] != said[1] {
		t.Errorf("the other replica: %d %v", got.status, got.err)
	}
}

// Only a finished reply of the person's own chat is read, whatever the page
// sends.
func TestReadAloudRefusals(t *testing.T) {
	g := newStepsRig(t, false)
	other, _ := g.h.otherUser(t, "other", "other@example.com")
	theirs, err := g.h.server.Sessions.Create(context.Background(), other.ID)
	if err != nil {
		t.Fatal(err)
	}
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	conv2, _ := g.reply(t, g.sess, "Paris is in France.", nil)
	theirConv, theirID := g.reply(t, theirs, "A secret of somebody else.", nil)
	g.read(t, theirs, conv, id, 0).refusedWith(t, "another person", http.StatusNotFound, "")
	g.read(t, g.sess, conv, theirID, 0).refusedWith(t, "a reply of another person through the own chat", http.StatusNotFound, "")
	g.read(t, g.sess, theirConv, theirID, 0).refusedWith(t, "a chat of another person", http.StatusNotFound, "")
	g.read(t, g.sess, conv2, id, 0).refusedWith(t, "a reply of another chat", http.StatusNotFound, "")
	g.read(t, g.sess, conv, id, 1).refusedWith(t, "a part that is not there", http.StatusBadRequest, "no such part")
	g.read(t, g.sess, conv, id, -1).refusedWith(t, "a part before the first", http.StatusBadRequest, "no such part")
	if rec := g.h.doAsSession(g.sess, http.MethodPost, speechPath(conv, id), map[string]any{"part": 0, "text": "Say this."}); rec.Code != http.StatusBadRequest {
		t.Errorf("a text from the page: %d %.200s", rec.Code, rec.Body.String())
	}
	for what, c := range map[string]struct {
		text, says string
		change     func(*store.ChatMessage)
	}{
		"the person's own words": {"Hello there.", "Only replies", func(m *store.ChatMessage) { m.Role = store.ChatRoleUser }},
		"still written":          {"Rome is", "still being written", func(m *store.ChatMessage) { m.Status = store.ChatStatusStreaming }},
		"blocked":                {"Rome is", "not finished", func(m *store.ChatMessage) { m.Status = store.ChatStatusBlocked }},
		"failed":                 {"Rome is", "not finished", func(m *store.ChatMessage) { m.Status = store.ChatStatusError }},
		"empty":                  {"", "nothing to read aloud", nil},
		"only code":              {"```go\nfmt.Println()\n```\n", "nothing to read aloud", nil},
		"said by the voice":      {"Hi.", "already spoken", func(m *store.ChatMessage) { m.SpokenEnc = g.a.chatEncodeSpoken(chatSpoken{Voice: true}) }},
		"heard in a call":        {"Rome is big.", "already spoken", func(m *store.ChatMessage) { m.SpokenEnc = g.a.chatEncodeSpoken(chatSpoken{Heard: "Rome"}) }},
	} {
		conv, id := g.reply(t, g.sess, c.text, c.change)
		g.read(t, g.sess, conv, id, 0).refusedWith(t, what, http.StatusBadRequest, c.says)
	}
	if rec := g.h.doAsSession(g.sess, http.MethodDelete, "/api/v1/chat/conversations/"+conv, nil); rec.Code >= 300 {
		t.Fatal(rec.Code)
	}
	g.read(t, g.sess, conv, id, 0).refusedWith(t, "a deleted chat", http.StatusNotFound, "")
	if said := g.e.spoken(); len(said) != 0 {
		t.Errorf("the speech model was sent %q", said)
	}
	// A stopped reply has an end too, and so has one that was typed during a
	// call and carries only what the call came to.
	for _, change := range []func(*store.ChatMessage){
		func(m *store.ChatMessage) { m.Status = store.ChatStatusStopped },
		func(m *store.ChatMessage) {
			m.SpokenEnc = g.a.chatEncodeSpoken(chatSpoken{Call: &chatVoiceSummary{Seconds: 3}})
		},
	} {
		conv, id := g.reply(t, g.sess, "Rome is in Italy.", change)
		if got := g.read(t, g.sess, conv, id, 0); !got.done {
			t.Errorf("not read: %d %v", got.status, got.err)
		}
	}
}

// Who has it: Voice is on, the age range allows it, and a speech model answers.
func TestReadAloudIsOfferedWhileItWorks(t *testing.T) {
	g := newStepsRig(t, false)
	ctx := context.Background()
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	want := func(when string, sess *auth.Session, conv, id, reason string, status int) {
		t.Helper()
		if got := g.reader(t, sess); got.Available != (reason == "") || got.Reason != reason {
			t.Errorf("%s: the page is told %+v, want %q", when, got, reason)
		}
		if got := g.read(t, sess, conv, id, 0); got.status != status {
			t.Errorf("%s: %d %v, want %d", when, got.status, got.err, status)
		}
	}
	want("as it is set up", g.sess, conv, id, "", http.StatusOK)
	g.admin(t, func(doc map[string]any) { doc["voice_enabled"] = false })
	want("voice is off", g.sess, conv, id, "off", http.StatusForbidden)
	g.admin(t, func(doc map[string]any) { doc["voice_enabled"] = true })

	// The speech-to-text model is not needed for this.
	if err := g.h.store.SetModelStatus(ctx, g.h.modelNamed(t, "listener").ID, store.ModelDisabled); err != nil {
		t.Fatal(err)
	}
	want("nobody listens", g.sess, conv, id, "", http.StatusOK)

	up := g.h.modelNamed(t, "speaker").UpstreamID
	for range store.NotRespondingAfter {
		if _, err := g.h.store.CountFailedCheck(ctx, store.UpstreamCheck(up), "replica", "connection refused"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.h.store.DB().Exec(`UPDATE failed_check SET last_at = '2020-01-01T00:00:00.000000000Z'`); err != nil {
			t.Logf("failed_check: %v", err)
		}
	}
	want("the engine is down", g.sess, conv, id, chatNotResponding, http.StatusServiceUnavailable)
	if _, err := g.h.store.ClearFailedChecks(ctx, store.UpstreamCheck(up)); err != nil {
		t.Fatal(err)
	}
	want("it is back", g.sess, conv, id, "", http.StatusOK)

	// A child: the switch for live voice calls decides.
	kid, _ := g.h.otherUser(t, "kid", "kid@example.com")
	theirs, err := g.h.server.Sessions.Create(ctx, kid.ID)
	if err != nil {
		t.Fatal(err)
	}
	kidConv, kidID := g.reply(t, theirs, "Rome is in Italy.", nil)
	judge := g.h.familyModel(t, newFamilyDecider(t))
	for _, allowed := range []bool{false, true} {
		g.h.putFamily(t, g.sess, map[string]any{"enabled": true, "classifier_model_id": judge.ID,
			"profiles":    append(strictKids()[:3], childRange("cs_k", map[string]any{"voice": allowed})),
			"assignments": []map[string]string{{"scope_type": "user", "scope_id": kid.ID, "profile_id": "cs_k"}}})
		time.Sleep(30 * time.Millisecond)
		if allowed {
			want("a child whose range has voice", theirs, kidConv, kidID, "", http.StatusOK)
		} else {
			want("a child whose range has no voice", theirs, kidConv, kidID, "child", http.StatusForbidden)
		}
	}

	if err := g.h.store.SetModelStatus(ctx, g.h.modelNamed(t, "speaker").ID, store.ModelDisabled); err != nil {
		t.Fatal(err)
	}
	want("the speech model is off", g.sess, conv, id, chatNoModel, http.StatusForbidden)
}

// speaker adds a text-to-speech model at an address, granted or not.
func (g *stepsRig) speaker(t *testing.T, name, adapterType, address string, granted bool) {
	t.Helper()
	ctx := context.Background()
	up, err := g.h.store.CreateUpstream(ctx, "of "+name, adapterType, address, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.UpsertDiscoveredModel(ctx, up.ID, name, []string{"tts"}); err != nil {
		t.Fatal(err)
	}
	m := g.h.modelNamed(t, name)
	price := int64(15_000_000_000)
	if err := g.h.store.PatchModel(ctx, m.ID, store.ModelPatch{EffectiveFrom: time.Now().UTC().Add(-time.Hour), Overrides: map[string]*int64{usage.LineCharacters: &price}}); err != nil {
		t.Fatal(err)
	}
	if err := g.h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if granted {
		g.grantTo(t, m.ID, store.ModelKindModel, store.GranteeAllUsers, "")
	}
}

// Which voice reads: the person's own if it is made of steps, then what runs
// here, then what costs, and never a live voice.
func TestReadAloudVoice(t *testing.T) {
	g := newStepsRig(t, false)
	choose := func(model, name string) {
		t.Helper()
		if rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"voice_model": model, "voice_name": name}); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
	want := func(when, name, voice string, chosen bool) {
		t.Helper()
		if got := g.reader(t, g.sess); got.Name != name || got.Voice != voice || got.Chosen != chosen {
			t.Errorf("%s: %+v, want %s with voice %q", when, got, name, voice)
		}
	}
	steps := func(list ...map[string]any) (refs []string) {
		t.Helper()
		if list == nil {
			list = []map[string]any{} // null would leave them as they are
		}
		doc := g.admin(t, func(doc map[string]any) { doc["voice_steps"], doc["voice_model"] = list, "" })
		for _, v := range doc["voice_steps"].([]any) {
			refs = append(refs, "steps:"+v.(map[string]any)["id"].(string))
		}
		return refs
	}
	want("nothing chosen", "Our own voice", "Anna", false)
	choose(g.ref, "ben")
	want("their own voice", "Our own voice", "Ben", true)
	choose("gpt-live-1.2", "marin")
	want("a live voice is chosen", "Our own voice", "Anna", false)
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	if got := g.read(t, g.sess, conv, id, 0); !got.done || g.f.calls() != 0 {
		t.Errorf("read by a live voice? %v, %d calls", got.err, g.f.calls())
	}

	// A paid voice is only used when the person picked it, even if it stands
	// first and is the organization's default.
	g.speaker(t, "gpt-9-tts", "openai_compatible", "https://api.openai.com/v1", true)
	g.speaker(t, "tts-1", "openai_compatible", "https://api.openai.com/v1", true)
	g.speaker(t, "secret-tts", "openai_compatible", "http://10.0.0.9:8880/v1", false)
	paid := map[string]any{"name": "Paid", "listen": "listener", "speak": "gpt-9-tts", "voice": "nova"}
	ours := map[string]any{"name": "Ours", "listen": "listener", "speak": "speaker", "voice": "anna"}
	refs := steps(paid, ours)
	g.admin(t, func(doc map[string]any) { doc["voice_model"] = refs[0] })
	want("a paid voice stands first", "Ours", "Anna", false)
	choose(refs[0], "")
	want("the person picked the paid one", "Paid", "Nova", true)
	choose("", "")

	// Without voices made of steps: the models they may use themselves.
	steps()
	want("only paid models", "gpt-9-tts", "Alloy", false)
	g.speaker(t, "own-tts", "openai_compatible", "http://tts.speech.svc:8880/v1", true)
	want("one of our own", "own-tts", "", false)
	for _, name := range []string{"own-tts", "gpt-9-tts"} {
		if err := g.h.store.SetModelStatus(context.Background(), g.h.modelNamed(t, name).ID, store.ModelDisabled); err != nil {
			t.Fatal(err)
		}
	}
	want("only one that OpenAI turns off soon", "tts-1", "Alloy", false)
	if err := g.h.store.SetModelStatus(context.Background(), g.h.modelNamed(t, "tts-1").ID, store.ModelDisabled); err != nil {
		t.Fatal(err)
	}
	if got := g.reader(t, g.sess); got.Available {
		t.Errorf("a model that is not granted reads: %+v", got)
	}
}

func TestSpeechPlace(t *testing.T) {
	for address, want := range map[string]int{
		"http://kokoro.speech.svc:8880/v1": speaksHere, "http://192.168.10.5:8880": speaksHere, "http://localhost:8880/v1": speaksHere, "http://kokoro:8880/v1": speaksHere,
		"http://tts.internal.home/v1": speaksHere, "https://tts.example.com/v1": speaksOutside, "https://8.8.8.8/v1": speaksOutside,
		"https://api.groq.com/openai/v1": speaksCloud, "https://api.x.ai/v1": speaksCloud, "https://api.openai.com/v1": speaksCloud,
	} {
		if got := speechPlace("openai_compatible", address, "some-tts"); got != want {
			t.Errorf("%s: %d, want %d", address, got, want)
		}
	}
	if speechPlace("gemini", "http://10.0.0.1", "x-tts") != speaksCloud {
		t.Error("Gemini is a provider that charges")
	}
	for _, model := range []string{"tts-1", "tts-1-hd", "gpt-4o-mini-tts", "gpt-4o-mini-tts-2025-12-15"} {
		if speechPlace("openai_compatible", "https://api.openai.com/v1", model) != speaksEnding {
			t.Errorf("%s ends on 2027-01-06", model)
		}
	}
}

// A model that needs a grant is read with it only: losing the grant ends it,
// and the voice made of steps never lends its freedom to it.
func TestReadAloudNeedsTheGrant(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	g.admin(t, func(doc map[string]any) { doc["voice_steps"], doc["voice_model"] = []any{}, "" })
	g.read(t, g.sess, conv, id, 0).refusedWith(t, "no grant", http.StatusForbidden, "No speech model")
	g.grantTo(t, g.h.modelNamed(t, "speaker").ID, store.ModelKindModel, store.GranteeAllUsers, "")
	g.a.InvalidateConfigCache()
	if got := g.read(t, g.sess, conv, id, 0); !got.done {
		t.Fatalf("granted: %d %v", got.status, got.err)
	}
	up := g.h.modelNamed(t, "speaker").UpstreamID
	for range store.NotRespondingAfter {
		if _, err := g.h.store.CountFailedCheck(context.Background(), store.UpstreamCheck(up), "replica", "connection refused"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.h.store.DB().Exec(`UPDATE failed_check SET last_at = '2020-01-01T00:00:00.000000000Z'`); err != nil {
			t.Logf("failed_check: %v", err)
		}
	}
	if got := g.reader(t, g.sess); got.Available || got.Reason != chatNotResponding {
		t.Errorf("a granted model that is down: %+v", got)
	}
	g.read(t, g.sess, conv, id, 0).refusedWith(t, "a granted model that is down", http.StatusServiceUnavailable, "not responding")
	step := &voiceStep{model: "speaker", granted: true}
	if step.grantFree(httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil), "speaker") {
		t.Error("the gateway would not look for a grant")
	}
}

// Once the person stops, the engine is told to stop too.
func TestReadAloudStops(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, longReply, nil)
	hold := make(chan struct{})
	defer close(hold)
	g.e.set(func() { g.e.hold = hold })
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.Replace(g.urlA, "ws", "http", 1)+speechPath(conv, id), strings.NewReader(`{"part":0}`))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: g.sess.ID})
	req.Header.Set(auth.CSRFHeader, g.sess.CSRFToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	lines := bufio.NewReader(resp.Body)
	for range 2 { // how many parts there are, and the first sound
		if line, err := lines.ReadString('\n'); err != nil {
			t.Fatalf("%q %v", line, err)
		}
	}
	stop()
	pipeWait(t, "the engine to be stopped", func() bool {
		g.e.mu.Lock()
		defer g.e.mu.Unlock()
		return g.e.stopped == 1
	})
	time.Sleep(200 * time.Millisecond)
	if said := g.e.spoken(); len(said) != 1 {
		t.Errorf("asked for more: %q", said)
	}
	if e := g.h.waitForUsageEvents(1)[0]; e.ClientApp != readAloudClientApp || e.CostNano <= 0 {
		t.Errorf("what was made is recorded: %+v", e)
	}
}

// What goes wrong is said in plain words: a policy, a quota, an engine.
func TestReadAloudTrouble(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, "It is called project falcon by some.", nil)
	g.policy(t, refusesLiveVoice)
	got := g.read(t, g.sess, conv, id, 0)
	if why, _ := got.err["message"].(string); got.done || len(got.pcm) > 0 || why == "" {
		t.Errorf("a blocked term: %d %v", got.status, got.err)
	}
	if said := g.e.spoken(); len(said) != 0 {
		t.Errorf("the speech model was sent %q", said)
	}
	conv, id = g.reply(t, g.sess, "Rome is in Italy.", nil)
	g.e.set(func() { g.e.speak = speaks(failsWith(500)) })
	got = g.read(t, g.sess, conv, id, 0)
	if why, _ := got.err["message"].(string); got.done || why == "" || strings.Contains(why, "sk-123") {
		t.Errorf("a broken engine: %d %v", got.status, got.err)
	}
	// An engine that takes only one format, and answers in one piece.
	g.e.set(func() {
		g.e.speak = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
			if format := g.e.formats[len(g.e.formats)-1]; format != "pcm" {
				http.Error(w, `{"error":"only pcm"}`, http.StatusBadRequest)
				return true
			}
			w.Header().Set("Content-Type", "audio/pcm")
			_, _ = w.Write(bytes.Repeat([]byte{8}, 48*400))
			return true
		}
	})
	if got = g.read(t, g.sess, conv, id, 0); !got.done || len(got.pcm) == 0 {
		t.Errorf("an engine without WAV: %d %v", got.status, got.err)
	}
	g.quota(t, store.MetricCostUSD, 1)
	got = g.read(t, g.sess, conv, id, 0)
	if why, _ := got.err["message"].(string); got.done || !strings.Contains(strings.ToLower(why), "limit") && !strings.Contains(strings.ToLower(why), "quota") {
		t.Errorf("a used-up budget: %d %v", got.status, got.err)
	}
	// Requests come back into the allowance as time passes, so on a slow machine
	// one may be there again by the time the next request asks.
	allowed := 0
	voiceWait(t, "a request too many to be refused", func() bool {
		for range readAloudPerMinute + 2 {
			if ok, _ := g.a.RateLimits.Allow("read_aloud|"+g.h.user.ID, readAloudPerMinute, time.Now()); ok {
				allowed++
			}
		}
		got = g.read(t, g.sess, conv, id, 0)
		return got.status == http.StatusTooManyRequests
	})
	if allowed == 0 {
		t.Errorf("nothing was allowed before: %v", got.err)
	}
}

func TestReadAloudParts(t *testing.T) {
	sentence := "This sentence has exactly the length that it has, no more. "
	parts := readAloudParts(strings.Repeat(sentence, 40))
	if parts[0] == "" || len(parts[0]) > len(sentence) {
		t.Errorf("the first part is one sentence: %q", parts[0])
	}
	for i, p := range parts {
		if len(p) > readAloudPart {
			t.Errorf("part %d has %d letters", i, len(p))
		}
		if i > 1 && i < len(parts)-1 && len(p) < readAloudPart/2 {
			t.Errorf("part %d is short: %q", i, p)
		}
	}
	strip := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if got := strip(strings.Join(parts, " ")); got != strip(strings.Repeat(sentence, 40)) {
		t.Error("words were lost or added")
	}
	for in, want := range map[string]string{"A heading": "A heading.", "Is it?": "Is it?", "one,": "one,", "十分": "十分。", "(a note)": "(a note).", "“Yes.”": "“Yes.”"} {
		if got := voice.Pausing(in); got != want {
			t.Errorf("Pausing(%q) = %q", in, got)
		}
	}
	if got := readAloudParts("```\nx\n```\n\n| a | b |\n|---|---|\n\nhttps://example.com"); len(got) != 0 {
		t.Errorf("nothing to say, got %q", got)
	}
	if !slices.Equal(readAloudParts("Yes."), []string{"Yes."}) {
		t.Error("a very short reply is read")
	}
}
