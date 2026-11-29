package store

import (
	"context"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/capability"
)

// A model's kind is a guess from its name at every discovery, but an
// administrator who stated its media output on the capability record has
// decided: the next poll keeps the administrator's kind.
func TestDiscoveryKeepsTheAdministratorsMediaKind(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	up, err := s.CreateUpstream(ctx, "omni", "vlm", "http://omni:8000/v1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "my-diffusion-svc", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	m, err := s.ModelByUpstreamAndName(ctx, up.ID, "my-diffusion-svc")
	if err != nil {
		t.Fatal(err)
	}
	// Nothing said: the guess is kept.
	if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "my-diffusion-svc", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ModelByID(ctx, m.ID); got.Modalities[0] != "chat" {
		t.Fatalf("modalities = %v", got.Modalities)
	}
	if _, err := s.UpdateModelCapabilities(ctx, m.ID, func(st *capability.State) (bool, error) {
		return true, st.SetAdmin(map[string]any{adapter.CapOutVideo: true}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "my-diffusion-svc", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ModelByID(ctx, m.ID); len(got.Modalities) != 1 || got.Modalities[0] != adapter.ModalityVideo {
		t.Fatalf("administrator said video; discovery wrote %v", got.Modalities)
	}
}

func TestAdminMediaModality(t *testing.T) {
	at := time.Now()
	cases := []struct {
		edits map[string]any
		want  string
	}{
		{nil, ""},
		{map[string]any{adapter.CapOutImage: true}, adapter.ModalityImage},
		{map[string]any{adapter.CapOutImage: true, adapter.CapOutText: true}, ""}, // a chat model that also draws
		{map[string]any{adapter.CapOutAudio: true}, ""},                           // text out unknown: could be an audio chat model
		{map[string]any{adapter.CapOutAudio: true, adapter.CapOutText: false}, adapter.ModalityTTS},
		{map[string]any{adapter.CapOutVideo: true}, adapter.ModalityVideo},
		{map[string]any{adapter.CapOutVideo: false}, ""},
	}
	for _, c := range cases {
		var st capability.State
		if c.edits != nil {
			if err := st.SetAdmin(c.edits, at); err != nil {
				t.Fatal(err)
			}
		}
		if got := st.AdminMediaModality(); got != c.want {
			t.Errorf("%v: got %q want %q", c.edits, got, c.want)
		}
	}
}
