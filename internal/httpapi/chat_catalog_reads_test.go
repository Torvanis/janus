package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

func addModels(t *testing.T, h *harness, from, to int) {
	t.Helper()
	ctx := context.Background()
	for i := from; i < to; i++ {
		name := fmt.Sprintf("many-%d", i)
		if _, err := h.store.UpsertDiscoveredModel(ctx, h.model.UpstreamID, name, []string{"chat"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.DB().Exec(`UPDATE model SET status = 'enabled' WHERE name = '` + name + `'`); err != nil {
			t.Fatal(err)
		}
		m, err := h.store.ModelByName(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// Chat asks for its list of models every minute. It must not read the whole
// list again for each model on it.
func TestChatCatalogReadsTheModelListOnce(t *testing.T) {
	h, admin := chatHarness(t)
	count := func() (least int64) {
		least = 1 << 30
		for range 3 { // the server's own background reads count too
			h.server.InvalidateConfigCache()
			least = min(least, h.store.CountStatements(func() {
				if rec := h.doAsSession(admin, http.MethodGet, "/api/v1/chat/catalog", nil); rec.Code != http.StatusOK {
					t.Fatal(rec.Code, rec.Body)
				}
			}))
		}
		return least
	}
	addModels(t, h, 0, 5)
	few := count()
	addModels(t, h, 5, 25)
	many := count()
	// One statement a model asks whether a managed model has its name.
	if each := float64(many-few) / 20; each > 2 {
		t.Errorf("%d statements with 5 more models, %d with 25: %.1f for each model", few, many, each)
	}
}

// Chat leaves out the seven-day figures, which take a read of the last 14 days
// of the request log. The answer is the same otherwise.
func TestModelListWithoutActivity(t *testing.T) {
	h, admin := chatHarness(t)
	addModels(t, h, 0, 2)
	read := func(path string) (map[string]any, int64) {
		t.Helper()
		var out map[string]any
		n := h.store.CountStatements(func() {
			rec := h.doAsSession(admin, http.MethodGet, path, nil)
			if rec.Code != http.StatusOK {
				t.Fatal(rec.Code, rec.Body)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		})
		return out, n
	}
	without, _ := read("/api/v1/models?activity=false")
	if _, ok := h.server.activityCache.entries.Load("model_activity"); ok {
		t.Error("the figures were read all the same")
	}
	with, _ := read("/api/v1/models")
	n := 0
	for _, list := range []string{"models", "managed_models"} {
		for _, m := range with[list].([]any) {
			m := m.(map[string]any)
			if m["activity"] == nil {
				t.Errorf("%v has no activity", m["name"])
			}
			delete(m, "activity")
			n++
		}
	}
	if n < 3 || !reflect.DeepEqual(with, without) {
		t.Errorf("%d models; the two answers differ in more than activity:\n%v\n%v", n, with, without)
	}
}
