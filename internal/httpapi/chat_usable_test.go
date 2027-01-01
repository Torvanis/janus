package httpapi

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/capability"
	"github.com/torvanis/janus/internal/store"
)

// Chat shows a feature only while something can serve it. On SQLite, and on
// PostgreSQL when JANUS_ROLLUP_TEST_DATABASE_URL is set; what people see is
// read from two replicas.

type usableRig struct {
	*harness
	t       *testing.T
	sess    *auth.Session
	replica *Server // the second one
	other   http.Handler
}

func newUsableRig(t *testing.T) *usableRig {
	t.Helper()
	h := signinTestHarness(t)
	a := h.server
	b := &Server{Config: a.Config, Store: a.Store, Sessions: a.Sessions, Cipher: a.Cipher, Quota: a.Quota,
		Metrics: a.Metrics, Alerts: a.Alerts, Discovery: a.Discovery, Logger: a.Logger, StartedAt: a.StartedAt}
	return &usableRig{harness: h, t: t, sess: adminSession(t, h), replica: b, other: b.Handler()}
}

// testEngine is a provider with one model on it.
type testEngine struct {
	r             *usableRig
	model, up, id string
}

func (r *usableRig) engine(model string, modalities ...string) *testEngine {
	r.t.Helper()
	ctx := context.Background()
	up, err := r.store.CreateUpstream(ctx, "engine of "+model+" "+store.NewID(), "openai_compatible", r.upstream.URL, "", "")
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.store.UpsertDiscoveredModel(ctx, up.ID, model, modalities); err != nil {
		r.t.Fatal(err)
	}
	m, err := r.store.ModelByUpstreamAndName(ctx, up.ID, model)
	if err != nil {
		r.t.Fatal(err)
	}
	e := &testEngine{r: r, model: model, up: up.ID, id: m.ID}
	e.set(store.ModelEnabled)
	e.grant()
	return e
}

func (e *testEngine) set(status string) {
	e.r.t.Helper()
	if err := e.r.store.SetModelStatus(context.Background(), e.id, status); err != nil {
		e.r.t.Fatal(err)
	}
	e.r.forget()
}

func (e *testEngine) grant() {
	e.r.t.Helper()
	if _, err := e.r.store.CreateGrant(context.Background(), e.id, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		e.r.t.Fatal(err)
	}
}

func (e *testEngine) ungrant() {
	e.r.t.Helper()
	if _, err := e.r.store.DB().Exec(`DELETE FROM model_grant WHERE model_id = '` + e.id + `'`); err != nil {
		e.r.t.Fatal(err)
	}
}

// fails notes n failed checks in a row, as discovery does.
func (e *testEngine) fails(n int) {
	e.r.t.Helper()
	for range n {
		if _, err := e.r.store.CountFailedCheck(context.Background(), store.UpstreamCheck(e.up), "replica", "connection refused"); err != nil {
			e.r.t.Fatal(err)
		}
	}
}

func (e *testEngine) answers() {
	e.r.t.Helper()
	if _, err := e.r.store.ClearFailedChecks(context.Background(), store.UpstreamCheck(e.up)); err != nil {
		e.r.t.Fatal(err)
	}
}

func (r *usableRig) forget() {
	r.server.InvalidateConfigCache()
	r.replica.InvalidateConfigCache()
}

type usableCatalog struct {
	Models       []chatCatalogModel `json:"models"`
	DefaultModel string             `json:"default_model"`
	DefaultImage string             `json:"default_image_model"`
	Images       []string           `json:"image_models"`
	Videos       []string           `json:"video_models"`
	Music        []string           `json:"music_models"`
	Unavailable  map[string]string  `json:"unavailable"`
	Voice        chatVoiceView      `json:"voice"`
}

func (c usableCatalog) model(name string) chatCatalogModel {
	at := slices.IndexFunc(c.Models, func(m chatCatalogModel) bool { return m.Name == name })
	if at < 0 {
		return chatCatalogModel{}
	}
	return c.Models[at]
}

// catalog is what the page gets, the same from both replicas.
func (r *usableRig) catalog() usableCatalog {
	r.t.Helper()
	var out usableCatalog
	a, b := doOn(r.handler, r.sess, http.MethodGet, "/api/v1/chat/catalog"), doOn(r.other, r.sess, http.MethodGet, "/api/v1/chat/catalog")
	if a.Code != http.StatusOK || a.Body.String() != b.Body.String() {
		r.t.Fatalf("the replicas disagree:\n%d %s\n%d %s", a.Code, a.Body.String(), b.Code, b.Body.String())
	}
	decodeInto(r.t, a, &out)
	return out
}

func (r *usableRig) admin(change func(*store.ChatAdminSettings)) {
	r.t.Helper()
	ctx := context.Background()
	cfg, err := r.store.ChatAdminSettings(ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	change(&cfg)
	if err := r.store.SetChatAdminSettings(ctx, cfg); err != nil {
		r.t.Fatal(err)
	}
	r.server.invalidateChatAdmin()
	r.replica.invalidateChatAdmin()
}

// Rules 1, 2 and 4: every feature goes and comes back with its model, whatever
// took the model away, and the page, the tools and the choice of the model
// agree.
func TestChatFeatureFollowsItsModel(t *testing.T) {
	r := newUsableRig(t)
	ctx, person := context.Background(), r.user
	r.engine("second-chat", adapter.ModalityChat)
	tool := func(c usableCatalog, id string) bool {
		m := c.model("test-model")
		return slices.Contains(m.Tools, id) || slices.Contains(m.Assist, id)
	}
	assist := func() chatAssist { return r.server.chatAssistFor(ctx, person, nil, chatPrefs{}, "test-model", false) }
	features := []struct {
		name, model, modality string
		shown                 func(usableCatalog) bool
		serves                func() string
	}{
		{"image", "paint-1", "image",
			func(c usableCatalog) bool {
				return slices.Contains(c.Images, "paint-1") && tool(c, store.ChatToolImage)
			},
			func() string { return r.server.chatImageModelFor(ctx, person, nil) }},
		{"image_edit", "retouch-1", "image",
			func(c usableCatalog) bool { return c.Unavailable["image_edit"] == "" },
			func() string { m, _ := r.server.chatEditModelFor(ctx, person, nil); return m }},
		{"video", "film-1", "video",
			func(c usableCatalog) bool { return slices.Contains(c.Videos, "film-1") && tool(c, store.ChatToolVideo) },
			func() string { return assist().VideoModel }},
		{"music", "lyria-3", "audio",
			func(c usableCatalog) bool { return slices.Contains(c.Music, "lyria-3") && tool(c, store.ChatToolMusic) },
			func() string { return assist().MusicModel }},
		{"sound", "scribe-1", adapter.ModalitySTT,
			func(c usableCatalog) bool { return c.Unavailable["sound"] == "" },
			func() string { return r.server.chatTranscribeModel(ctx, person) }},
		{"voice", "gpt-live-1.2", "realtime",
			func(c usableCatalog) bool { return c.Voice.Available },
			func() string { return r.server.chatVoiceFor(ctx, person, nil).DefaultModel }},
	}
	for _, f := range features {
		t.Run(f.name, func(t *testing.T) {
			e := r.engine(f.model, f.modality)
			if f.name == "image_edit" {
				if _, err := r.store.UpdateModelCapabilities(ctx, e.id, func(st *capability.State) (bool, error) {
					st.Admin = capability.Facts{adapter.CapImageEdit: capability.Fact{Value: true}}
					return true, nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			see := func(state, reason string) {
				t.Helper()
				r.forget()
				c, want := r.catalog(), reason == ""
				if f.shown(c) != want || (f.serves() == f.model) != want {
					t.Errorf("%s: shown %v, served by %q, want %v", state, f.shown(c), f.serves(), want)
				}
				why := c.Unavailable[f.name]
				if f.name == "voice" {
					why = c.Voice.Reason
				}
				if why != reason {
					t.Errorf("%s: reason %q, want %q", state, why, reason)
				}
			}
			see("fine", "")
			e.fails(store.NotRespondingAfter - 1)
			see("two failed checks", "")
			e.fails(1)
			see("the third one", chatNotResponding)
			e.answers()
			see("one good check", "")
			e.set(store.ModelDisabled)
			see("disabled", chatNoModel)
			e.set(store.ModelEnabled)
			see("enabled again", "")
			e.ungrant()
			see("no grant", chatNoModel)
			e.grant()
			see("granted again", "")
			provider := func(on bool) {
				t.Helper()
				if err := r.store.UpdateUpstream(ctx, e.up, r.upstream.URL, on, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			provider(false)
			see("provider turned off", chatNoModel)
			provider(true)
			see("provider on again", "")
			e.set(store.ModelDisabled) // out of the way of the next one
		})
	}
}

// Rule 1: a model hidden from Chat serves none of its features.
func TestChatHiddenModelServesNothing(t *testing.T) {
	r := newUsableRig(t)
	r.engine("scribe-1", adapter.ModalitySTT)
	r.engine("paint-1", "image")
	r.admin(func(c *store.ChatAdminSettings) {
		c.Models = map[string]store.ChatModelSetting{"scribe-1": {Hidden: true}, "paint-1": {Hidden: true}}
	})
	c := r.catalog()
	if c.Unavailable["sound"] != chatNoModel || c.Unavailable["image"] != chatNoModel || len(c.Images) != 0 {
		t.Fatalf("unavailable %v, images %v", c.Unavailable, c.Images)
	}
}
