package store

import (
	"context"
	"errors"
	"testing"
)

func TestCustomEngineModelCRUD(t *testing.T) {
	s := newMetadataTestStore(t)
	ctx := context.Background()
	const tpl = `{"modalities":{"in":["text"],"out":["image"]},"operations":{}}`
	m := &CustomEngineModel{UpstreamID: "up-1", Name: " flux-dev ", DisplayName: "Flux", Template: tpl, Warnings: `["w"]`, CreatedBy: "admin"}
	if err := s.CreateCustomEngineModel(ctx, m); err != nil {
		t.Fatal(err)
	}
	if m.ID == "" || m.Name != "flux-dev" || m.Version != 1 {
		t.Fatalf("created %+v", m)
	}
	got, err := s.GetCustomEngineModel(ctx, m.ID)
	if err != nil || got.Name != "flux-dev" || got.Template != tpl || got.Version != 1 || got.CreatedBy != "admin" || got.Warnings != `["w"]` {
		t.Fatalf("get %+v %v", got, err)
	}
	if byName, err := s.GetCustomEngineModelByName(ctx, "up-1", "flux-dev"); err != nil || byName.ID != m.ID {
		t.Fatalf("by name %v %v", byName, err)
	}
	// The same name on the same upstream is refused; another upstream is fine.
	var ve *ValidationError
	dup := &CustomEngineModel{UpstreamID: "up-1", Name: "flux-dev", Template: tpl}
	if err := s.CreateCustomEngineModel(ctx, dup); !errors.As(err, &ve) || ve.Field != "name" {
		t.Fatalf("duplicate: %v", err)
	}
	other := &CustomEngineModel{UpstreamID: "up-2", Name: "flux-dev", Template: tpl}
	if err := s.CreateCustomEngineModel(ctx, other); err != nil {
		t.Fatal(err)
	}
	second := &CustomEngineModel{UpstreamID: "up-1", Name: "a-video", Template: tpl}
	if err := s.CreateCustomEngineModel(ctx, second); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListCustomEngineModels(ctx, "up-1")
	if err != nil || len(list) != 2 || list[0].Name != "a-video" || list[1].Name != "flux-dev" {
		t.Fatalf("list %v %v", list, err)
	}

	// Update without a template change keeps the version; a change bumps it.
	m.Description = "fast"
	if err := s.UpdateCustomEngineModel(ctx, m); err != nil || m.Version != 1 {
		t.Fatalf("update same template: v%d %v", m.Version, err)
	}
	m.Template = `{"modalities":{"in":["text"],"out":["video"]},"operations":{}}`
	if err := s.UpdateCustomEngineModel(ctx, m); err != nil || m.Version != 2 {
		t.Fatalf("update template: v%d %v", m.Version, err)
	}
	got, _ = s.GetCustomEngineModel(ctx, m.ID)
	if got.Version != 2 || got.Description != "fast" || got.UpdatedAt.Before(got.CreatedAt) {
		t.Fatalf("after update %+v", got)
	}
	// Renaming onto another model's name is refused.
	m.Name = "a-video"
	if err := s.UpdateCustomEngineModel(ctx, m); !errors.As(err, &ve) || ve.Field != "name" {
		t.Fatalf("rename onto taken: %v", err)
	}
	// Updating through the wrong upstream is not found.
	wrong := *second
	wrong.UpstreamID = "up-2"
	if err := s.UpdateCustomEngineModel(ctx, &wrong); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong upstream: %v", err)
	}

	// Validation.
	for field, bad := range map[string]*CustomEngineModel{
		"name":        {UpstreamID: "up-1", Name: "has space", Template: tpl},
		"upstream_id": {Name: "x", Template: tpl},
		"template":    {UpstreamID: "up-1", Name: "x"},
	} {
		if err := s.CreateCustomEngineModel(ctx, bad); !errors.As(err, &ve) || ve.Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}

	// Delete.
	if err := s.DeleteCustomEngineModel(ctx, "up-2", m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete wrong upstream: %v", err)
	}
	if err := s.DeleteCustomEngineModel(ctx, "up-1", m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCustomEngineModel(ctx, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if _, err := s.GetCustomEngineModelByName(ctx, "up-1", "flux-dev"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("by name after delete: %v", err)
	}
}
