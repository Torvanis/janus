package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// A page that looks up every model by its name reads the list once, and gets
// the same answers. A model that is turned off while the page is being put
// together is gone at once: the lookup may be cached for requests that follow.
func TestManyModelLookupsReadTheListOnce(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		plain := context.Background()
		for _, up := range []string{"one", "two"} {
			u, err := s.CreateUpstream(plain, up, "openai_compatible", "http://127.0.0.1:1", "", "")
			if err != nil {
				t.Fatal(err)
			}
			for i := range 4 {
				if _, err := s.UpsertDiscoveredModel(plain, u.ID, fmt.Sprintf("m%d", i), []string{"chat"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		all, err := s.ListModels(plain, ModelFilter{})
		if err != nil || len(all) != 8 {
			t.Fatal(len(all), err)
		}
		for _, m := range all {
			if err := s.exec(plain, `UPDATE model SET status = ? WHERE id = ?`, ModelEnabled, m.ID); err != nil {
				t.Fatal(err)
			}
		}
		ids := func(ctx context.Context, name string) string {
			models, err := s.ModelsByName(ctx, name)
			if err != nil && !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
			out := ""
			for _, m := range models {
				out += m.ID + " "
			}
			return out
		}
		page := WithEnabledModels(plain)
		names := []string{"m0", "M1", "one/m2", "two/m3", "nothing"}
		once := s.CountStatements(func() { ids(page, "m0") })
		if n := s.CountStatements(func() {
			for _, name := range names {
				ids(page, name)
			}
		}); n != 0 || once == 0 {
			t.Errorf("%d statements for the first lookup, %d for the next ones", once, n)
		}
		for _, name := range names {
			if a, b := ids(page, name), ids(plain, name); a != b {
				t.Errorf("%s: %q within the page, %q outside", name, a, b)
			}
		}
		for _, m := range all {
			if m.Name == "m0" {
				off := ModelDisabled
				if err := s.PatchModel(plain, m.ID, ModelPatch{Status: &off}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := ids(page, "m0"); got != "" {
			t.Errorf("a model that was turned off is still found: %s", got)
		}
	})
}
