package httpapi

import (
	"net/http"
	"slices"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

func (r *usableRig) gaps() map[string]chatFeatureGap {
	r.t.Helper()
	r.forget()
	var out struct {
		Gaps []chatFeatureGap `json:"gaps"`
	}
	a, b := doOn(r.handler, r.sess, http.MethodGet, "/api/v1/admin/chat/features"), doOn(r.other, r.sess, http.MethodGet, "/api/v1/admin/chat/features")
	if a.Code != http.StatusOK || a.Body.String() != b.Body.String() {
		r.t.Fatalf("the replicas disagree:\n%d %s\n%d %s", a.Code, a.Body.String(), b.Code, b.Body.String())
	}
	decodeInto(r.t, a, &out)
	found := map[string]chatFeatureGap{}
	for _, g := range out.Gaps {
		if _, twice := found[g.Feature]; twice {
			r.t.Fatalf("%s is listed twice: %s", g.Feature, a.Body.String())
		}
		found[g.Feature] = g
	}
	return found
}

// Rule 7: Administration → Chat names each feature people do not have, the
// reason, the model, and the page where it is put right.
func TestAdminChatNamesWhyAFeatureIsMissing(t *testing.T) {
	r := newUsableRig(t)
	see := func(when, feature, reason, link string, e *testEngine) {
		t.Helper()
		g, listed := r.gaps()[feature]
		if reason == "" {
			if listed {
				t.Errorf("%s: %s is listed: %+v", when, feature, g)
			}
			return
		}
		if g.Reason != reason || g.Link != link || g.Default != "" {
			t.Errorf("%s: %+v, want %s at %s", when, g, reason, link)
		}
		if e != nil && (!slices.Contains(g.Models, e.model) || len(g.Upstreams) != 1) {
			t.Errorf("%s: does not name %s: %+v", when, e.model, g)
		}
	}
	see("no model at all", "image", chatNotEnabled, "/admin/models", nil)
	e := r.engine("paint-1", "image")
	see("fine", "image", "", "", nil)
	e.set(store.ModelDisabled)
	see("disabled", "image", chatNotEnabled, "/admin/models", e)
	e.set(store.ModelEnabled)
	e.ungrant()
	see("not granted", "image", chatNotGranted, "/admin/grants", e)
	e.grant()
	e.fails(2)
	see("two failed checks", "image", "", "", nil)
	e.fails(1)
	see("down", "image", chatNotResponding, "/admin/upstreams", e)
	// Turned off on purpose is no gap.
	r.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolImage} })
	see("turned off", "image", "", "", nil)
	r.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = nil })

	see("one chat model", "compare", chatNotEnabled, "/admin/models", nil)
	see("nothing searches", "web_search", chatNotConfigured, "/admin/chat/tools", nil)
	see("nothing searches", "research", chatNeedsOther, "/admin/chat/tools", nil)
	r.admin(func(c *store.ChatAdminSettings) {
		c.Search = store.ChatSearchSettings{Enabled: true, Provider: store.SearchProviderSearXNG, URL: "http://search.invalid"}
	})
	see("a search service", "web_search", "", "", nil)
	see("a search service", "research", "", "", nil)
	if _, err := r.store.DB().Exec(`INSERT INTO failed_check (name, failures) VALUES ('` + store.ChatSearchCheck + `', 3)`); err != nil {
		t.Fatal(err)
	}
	see("search service down", "web_search", chatNotResponding, "/admin/chat/tools", nil)
	see("search service down", "research", chatNeedsOther, "/admin/chat/tools", nil)
}

// A default that is passed over is named although the feature still works.
func TestAdminChatNamesAPassedOverDefault(t *testing.T) {
	r := newUsableRig(t)
	usual := r.engine("paint-1", "image")
	r.engine("paint-2", "image")
	ear, mouth := r.engine("ear-1", adapter.ModalitySTT), r.engine("mouth-1", adapter.ModalityTTS)
	ear.ungrant() // the parts of a voice need no grant
	mouth.ungrant()
	r.admin(func(c *store.ChatAdminSettings) {
		c.ImageModel, c.VoiceModel = usual.model, "steps:v1"
		c.VoiceSteps = []store.ChatVoiceSteps{{ID: "v1", Name: "Ours", Listen: "ear-1", Speak: "mouth-1", Voice: "a", Live: "off"}}
	})
	if g := r.gaps(); g["image"].Reason != "" || g["voice"].Reason != "" {
		t.Fatalf("all fine: %+v", g)
	}
	usual.fails(3)
	mouth.fails(3)
	g := r.gaps()
	if g["image"].Default != usual.model || g["image"].Reason != chatNotResponding {
		t.Errorf("image: %+v", g["image"])
	}
	if v := g["voice"]; v.Default != "" || v.Reason != chatNotResponding || !slices.Equal(v.Models, []string{"mouth-1"}) {
		t.Errorf("no voice works: %+v", v)
	}
	r.engine("gpt-live-1.2", "realtime")
	if v := r.gaps()["voice"]; v.Default != "Ours" || v.Reason != chatNotResponding {
		t.Errorf("another voice works: %+v", v)
	}
	usual.answers()
	mouth.answers()
	if g := r.gaps(); g["image"].Reason != "" || g["voice"].Reason != "" {
		t.Errorf("back: %+v", g)
	}
}

// Nothing serves the feature, for different reasons: the one that counts is
// that of the model the administrator chose.
func TestAdminChatExplainsTheChosenModelFirst(t *testing.T) {
	r := newUsableRig(t)
	chosen, other := r.engine("paint-1", "image"), r.engine("paint-2", "image")
	r.admin(func(c *store.ChatAdminSettings) { c.ImageModel = chosen.model })
	other.ungrant()
	chosen.set(store.ModelDisabled)
	if g := r.gaps()["image"]; g.Reason != chatNotEnabled || g.Default != "" || !slices.Equal(g.Models, []string{chosen.model}) {
		t.Errorf("chosen model disabled: %+v", g)
	}
	chosen.set(store.ModelEnabled)
	chosen.fails(3)
	if g := r.gaps()["image"]; g.Reason != chatNotResponding || !slices.Equal(g.Models, []string{chosen.model}) {
		t.Errorf("chosen model down: %+v", g)
	}
}
