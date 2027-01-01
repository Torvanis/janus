package store

import (
	"context"
	"testing"
)

// The settings are replaced only while they are still the ones that were read.
func TestReplaceChatAdminSettingsOnlyWhileTheyAreUnchanged(t *testing.T) {
	eachStore(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		read := func() ChatAdminSettings {
			t.Helper()
			c, err := s.ChatAdminSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		replace := func(was ChatAdminSettings, text string, want bool) {
			t.Helper()
			next, err := was.Clone()
			if err != nil {
				t.Fatal(err)
			}
			next.OrgInstructions = text
			if ok, err := s.ReplaceChatAdminSettings(ctx, was, next); err != nil || ok != want {
				t.Fatalf("replace with %q = %v %v, want %v", text, ok, err, want)
			}
		}
		never := read()
		replace(never, "first", true)
		replace(never, "also first", false)
		one := read()
		replace(one, "second", true)
		replace(one, "too late", false)
		if got := read().OrgInstructions; got != "second" {
			t.Fatalf("stored %q", got)
		}
	})
}
