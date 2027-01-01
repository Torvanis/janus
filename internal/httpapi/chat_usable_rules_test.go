package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// A voice made of two speech models needs both of them.
func TestChatStepsVoiceNeedsBothModels(t *testing.T) {
	r := newUsableRig(t)
	hears, speaks := r.engine("ear-1", adapter.ModalitySTT), r.engine("mouth-1", adapter.ModalityTTS)
	r.admin(func(c *store.ChatAdminSettings) {
		c.VoiceSteps = []store.ChatVoiceSteps{{ID: "v1", Name: "Ours", Listen: "ear-1", Speak: "mouth-1", Voice: "a", Live: "off"}}
	})
	if v := r.catalog().Voice; !v.Available || v.DefaultModel != "steps:v1" {
		t.Fatalf("voice = %+v", v)
	}
	conv := chatConversationFor(t, r.harness, r.sess, "test-model")
	for _, e := range []*testEngine{hears, speaks} {
		e.fails(store.NotRespondingAfter)
		if v := r.catalog().Voice; v.Available || v.Reason != chatNotResponding {
			t.Errorf("without %s: %+v", e.model, v)
		}
		if _, err := r.server.chatVoiceStart(context.Background(), r.user, conv, ""); err == nil || !strings.Contains(err.Error(), "not responding") {
			t.Errorf("without %s a call starts: %v", e.model, err)
		}
		e.answers()
	}
}

// Rule 3: a default that cannot be used is passed over, the administrator's and
// the person's own, and each is used again once it is back.
func TestChatDefaultIsPassedOverAndKept(t *testing.T) {
	r := newUsableRig(t)
	ctx := context.Background()
	first, usual, mine := r.engine("aaa-paint", "image"), r.engine("bbb-paint", "image"), r.engine("ccc-paint", "image")
	chat := r.engine("zzz-chat", adapter.ModalityChat)
	r.admin(func(c *store.ChatAdminSettings) { c.ImageModel, c.DefaultModel = usual.model, chat.model })
	if rec := r.doAsSession(r.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"image_model": mine.model}); rec.Code != http.StatusOK {
		t.Fatalf("own choice: %d %s", rec.Code, rec.Body.String())
	}
	picks := func(when, want string) {
		t.Helper()
		if got := r.server.chatImageModelFor(ctx, r.user, nil); got != want {
			t.Errorf("%s: pictures by %q, want %q", when, got, want)
		}
	}
	picks("all fine", mine.model)
	mine.fails(3)
	picks("own choice down", usual.model)
	usual.fails(3)
	picks("both down", first.model)
	if c := r.catalog(); c.DefaultImage != "" {
		t.Errorf("the page is told of the default %q", c.DefaultImage)
	}
	usual.answers()
	picks("the default is back", usual.model)
	mine.answers()
	picks("own choice is back", mine.model)
	chat.fails(3)
	if c := r.catalog(); c.DefaultModel != "" || !c.model(chat.model).NotResponding {
		t.Errorf("chat default %q, %+v", c.DefaultModel, c.model(chat.model))
	}
	chat.answers()
	if c := r.catalog(); c.DefaultModel != chat.model || c.model(chat.model).NotResponding {
		t.Errorf("after it is back: %q", c.DefaultModel)
	}
	// Whatever else keeps it away: a default that is turned off is not named.
	usual.set(store.ModelDisabled)
	if c := r.catalog(); c.DefaultImage != "" {
		t.Errorf("the page is told of the disabled default %q", c.DefaultImage)
	}
	usual.set(store.ModelEnabled)
	if c := r.catalog(); c.DefaultImage != usual.model {
		t.Errorf("enabled again: %q", c.DefaultImage)
	}
	cfg, err := r.store.ChatAdminSettings(ctx)
	if err != nil || cfg.ImageModel != usual.model || cfg.DefaultModel != chat.model {
		t.Fatalf("the settings changed: %q %q %v", cfg.ImageModel, cfg.DefaultModel, err)
	}
}

// Rule 5: a chat model that does not respond stays in the list, marked, and
// takes no message. Nothing of the chat is changed by the refusal.
func TestChatModelNotResponding(t *testing.T) {
	r := newUsableRig(t)
	e := r.engine("sleepy", adapter.ModalityChat)
	conv := chatConversationFor(t, r.harness, r.sess, e.model)
	send := func(body map[string]any) *httptest.ResponseRecorder {
		body["content"] = "hello"
		return r.doAsSession(r.sess, http.MethodPost, "/api/v1/chat/conversations/"+conv+"/messages", body)
	}
	e.fails(3)
	if m := r.catalog().model(e.model); m.Name == "" || !m.NotResponding {
		t.Fatalf("in the list: %+v", m)
	}
	for name, body := range map[string]map[string]any{"own": {}, "compared": {"model": "test-model", "compare_models": []string{e.model}}} {
		rec := send(body)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "sleepy is not responding at the moment, so the message was not sent") {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	msgs, err := r.store.ListChatMessages(context.Background(), conv)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("%d messages were written, %v", len(msgs), err)
	}
	r.engine("gpt-live-1.2", "realtime")
	if _, err := r.server.chatVoiceStart(context.Background(), r.user, conv, ""); err == nil || !strings.Contains(err.Error(), "sleepy is not responding") {
		t.Errorf("a call starts with a chat model that does not respond: %v", err)
	}
	// Who may not use the model is told that, not how it is doing.
	e.ungrant()
	if u := r.catalog().Unavailable; u["compare"] != chatNoModel {
		t.Errorf("one chat model: %v", u)
	}
	e.grant()
	if u := r.catalog().Unavailable; u["chat"] != "" || u["compare"] != chatNotResponding {
		t.Errorf("one of two responds: %v", u)
	}
	base := &testEngine{r: r, up: r.model.UpstreamID}
	base.fails(3)
	if u := r.catalog().Unavailable; u["chat"] != chatNotResponding {
		t.Errorf("none responds: %v", u)
	}
	base.answers()
	e.answers()
	if u := r.catalog().Unavailable; u["chat"] != "" || u["compare"] != "" {
		t.Errorf("all back: %v", u)
	}
	if rec := send(map[string]any{}); rec.Code != http.StatusAccepted {
		t.Fatalf("back again: %d %s", rec.Code, rec.Body.String())
	}
}

// Rule 2: a pool, and a name that two providers serve, respond while one of
// them does.
func TestChatPoolRespondsWithOneMember(t *testing.T) {
	r := newUsableRig(t)
	ctx := context.Background()
	a, b := r.engine("twin", adapter.ModalityChat), r.engine("twin", adapter.ModalityChat)
	pool, err := r.store.CreateManagedModel(ctx, "both", "", a.id, r.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetManagedModelPool(ctx, pool.ID, store.ManagedModelPool{Policy: store.PoolPolicyFailover,
		Members: []store.PoolMember{{ModelID: a.id, Enabled: true}, {ModelID: b.id, Enabled: true}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.CreateGrant(ctx, pool.ID, store.ModelKindManaged, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	r.forget()
	see := func(when string, down bool) {
		t.Helper()
		c := r.catalog()
		for _, name := range []string{"twin", "both"} {
			if m := c.model(name); m.Name == "" || m.NotResponding != down {
				t.Errorf("%s: %q not responding = %v", when, name, m.NotResponding)
			}
			if got := r.server.chatResponds(ctx, r.user, name); got == down {
				t.Errorf("%s: a message for %s: %v", when, name, got)
			}
		}
	}
	see("both up", false)
	a.fails(3)
	see("the first down", false)
	b.fails(3)
	see("both down", true)
	a.answers()
	see("one back", false)
}

// Rule 4: web search that Janus runs is offered while the service answers, and
// deep research while a model can search.
func TestChatSearchServiceNotAnswering(t *testing.T) {
	r := newUsableRig(t)
	ctx := context.Background()
	up, asked := true, 0
	searx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		if !up {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"title": "t", "url": "https://example.com/", "content": "c"}}})
	}))
	t.Cleanup(searx.Close)
	conv := chatConversationFor(t, r.harness, r.sess, "test-model")
	see := func(when string, works bool, why string) {
		t.Helper()
		c := r.catalog()
		if m := c.model("test-model"); slices.Contains(m.Tools, store.ChatToolWebSearch) != works || m.Research != works || c.Unavailable["research"] != why {
			t.Errorf("%s: tools %v, research %v, reason %q", when, m.Tools, m.Research, c.Unavailable["research"])
		}
		if got := slices.Contains(r.server.chatToolsFor(ctx, nil, true, "test-model"), store.ChatToolWebSearch); got != works {
			t.Errorf("%s: the model is given web search: %v", when, got)
		}
		want := http.StatusBadRequest
		if works {
			want = http.StatusAccepted
		}
		rec := r.doAsSession(r.sess, http.MethodPost, "/api/v1/chat/conversations/"+conv+"/messages", map[string]any{"content": "look it up", "research": true})
		if rec.Code != want {
			t.Errorf("%s: deep research: %d %s", when, rec.Code, rec.Body.String())
		}
	}
	see("not set up", false, chatNoModel)
	r.admin(func(c *store.ChatAdminSettings) {
		c.Search = store.ChatSearchSettings{Enabled: true, Provider: store.SearchProviderSearXNG, URL: searx.URL}
	})
	see("set up", true, "")
	cfg, err := r.store.ChatAdminSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fail := func() {
		t.Helper()
		if _, err := r.server.chatSearch(ctx, cfg.Search, "x"); err == nil {
			t.Fatal("the search worked")
		}
	}
	up = false
	for range 5 { // the searches of one reply
		fail()
	}
	see("one bad moment", true, "")
	for range 2 { // and again, minutes later
		if _, err := r.store.DB().Exec(`UPDATE failed_check SET failed_at = '2020-01-01T00:00:00.000000000Z'`); err != nil {
			t.Fatal(err)
		}
		fail()
	}
	see("three in a row", false, chatNotResponding)
	// Nobody searches now: Janus tries by itself, one replica for all.
	before := asked
	r.server.chatCheckSearch(ctx, 0)
	r.replica.chatCheckSearch(ctx, 0)
	if asked != before+1 {
		t.Errorf("%d tries by two replicas, want 1", asked-before)
	}
	see("still down", false, chatNotResponding)
	up = true
	if _, err := r.store.ReleaseAlert(ctx, "chat_search_retry"); err != nil { // a minute later
		t.Fatal(err)
	}
	r.replica.chatCheckSearch(ctx, 0)
	see("back", true, "")
	// While all is well only a service that bills nothing is tried, at times.
	before = asked
	r.server.chatCheckSearch(ctx, 0)
	if asked != before {
		t.Error("tried right after the start")
	}
	r.server.chatCheckSearch(ctx, chatSearchCheckEvery)
	r.replica.chatCheckSearch(ctx, chatSearchCheckEvery)
	if asked != before+1 {
		t.Errorf("%d regular tries, want 1", asked-before)
	}
	// With web search turned off, deep research has nothing to look things up with.
	r.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolWebSearch} })
	if c := r.catalog(); c.model("test-model").Research || c.Unavailable["research"] == "" {
		t.Errorf("web search off: %+v", c.Unavailable)
	}
}
