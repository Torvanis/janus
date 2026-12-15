package discovery_test

import (
	"context"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// TestDiscoveryCustomEngineListsTemplates: a custom engine's models are its
// saved templates; one whose template no longer parses is skipped, not a
// failed run.
func TestDiscoveryCustomEngineListsTemplates(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	up, err := h.store.CreateUpstream(ctx, "engine", adapter.CustomEngineType, h.server.URL, "", "")
	if err != nil {
		t.Fatalf("create upstream: %v", err)
	}
	good := `{"modalities":{"in":["text","image"],"out":["video"]},"operations":{}}`
	for name, tmpl := range map[string]string{"wan-i2v": good, "broken": `{"modalities":`} {
		if err := h.store.CreateCustomEngineModel(ctx, &store.CustomEngineModel{UpstreamID: up.ID, Name: name, Template: tmpl}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	res := h.svc.RunFor(ctx, up)
	if res.Error != "" {
		t.Fatalf("run failed: %s", res.Error)
	}
	st := h.modelStatuses(t, up.ID)
	if _, ok := st["wan-i2v"]; !ok || len(st) != 1 {
		t.Fatalf("models = %v, want only wan-i2v", st)
	}
	models, err := h.store.ListModels(ctx, store.ModelFilter{UpstreamID: up.ID})
	if err != nil || len(models) != 1 {
		t.Fatalf("list: %v %v", models, err)
	}
	if got := models[0].Modalities; len(got) != 1 || got[0] != adapter.ModalityVideo {
		t.Fatalf("modalities = %v, want video", got)
	}
}
