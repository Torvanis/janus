package store

import (
	"context"
	"testing"
)

// Media switches are stored per age range (default all off) and merge
// strictest-wins across teams.
func TestChildSafetyMediaSwitchesStoreAndMerge(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	cfg, err := s.SecgwFamily(ctx)
	if err != nil {
		t.Fatal(err)
	}
	kids := *cfg.Profile(ChildProfileKids)
	if kids.Media != (ChildMedia{}) {
		t.Fatalf("default media = %+v, want all off", kids.Media)
	}
	kids.Media = ChildMedia{Image: true, Transcription: true}
	teens := *cfg.Profile(ChildProfileTeens)
	teens.Media = ChildMedia{Image: true, Video: true, Music: true, Transcription: true}
	in := SecgwFamilyInput{Enabled: true, ClassifierModelID: "m1", Profiles: []ChildProfile{*cfg.Profile(ChildProfileLittle), kids, teens}}
	if err := s.SetSecgwFamily(ctx, in, "admin"); err != nil {
		t.Fatal(err)
	}
	cfg, _ = s.SecgwFamily(ctx)
	if got := cfg.Profile(ChildProfileKids).Media; got != kids.Media {
		t.Fatalf("stored kids media = %+v", got)
	}
	merged := mergeChildProfiles([]*ChildProfile{cfg.Profile(ChildProfileKids), cfg.Profile(ChildProfileTeens)})
	if merged.Media != (ChildMedia{Image: true, Transcription: true}) {
		t.Fatalf("merged media = %+v, want the strictest", merged.Media)
	}
}

// Deleting (archiving) a team drops its Child Safety assignment.
func TestDeleteTeamDropsChildSafetyAssignment(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	team, err := s.CreateTeam(ctx, "Kids", "")
	if err != nil {
		t.Fatal(err)
	}
	in := SecgwFamilyInput{Enabled: true, ClassifierModelID: "m1", Assignments: []SecgwFamilyAssignment{
		{ScopeType: SecgwFamilyScopeTeam, ScopeID: team.ID, ProfileID: ChildProfileKids}}}
	if err := s.SetSecgwFamily(ctx, in, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTeam(ctx, team.ID); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.SecgwFamily(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Assignments) != 0 {
		t.Fatalf("assignments after team delete = %+v", cfg.Assignments)
	}
}

// Voice is off in every age range until switched on, also in one saved before
// the switch existed, and one age range without it is enough to refuse it.
func TestChildSafetyVoiceSwitch(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	cfg, err := s.SecgwFamily(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cfg.Profiles {
		if p.Media.Voice {
			t.Errorf("%s allows voice by default", p.ID)
		}
	}
	if err := s.exec(ctx, `UPDATE child_safety_profile SET config = ? WHERE id = ?`,
		`{"categories":{},"blocked_models":[],"media":{"image":true,"video":true,"music":true,"transcription":true}}`, ChildProfileTeens); err != nil {
		t.Fatal(err)
	}
	if cfg, err = s.SecgwFamily(ctx); err != nil {
		t.Fatal(err)
	}
	teens := *cfg.Profile(ChildProfileTeens)
	if !teens.Media.Image || teens.Media.Voice {
		t.Fatalf("saved before the switch: %+v", teens.Media)
	}
	teens.Media.Voice = true
	in := SecgwFamilyInput{Enabled: true, ClassifierModelID: "m1", Profiles: []ChildProfile{*cfg.Profile(ChildProfileLittle), *cfg.Profile(ChildProfileKids), teens}}
	if err := s.SetSecgwFamily(ctx, in, "admin"); err != nil {
		t.Fatal(err)
	}
	cfg, _ = s.SecgwFamily(ctx)
	on, off := cfg.Profile(ChildProfileTeens), cfg.Profile(ChildProfileKids)
	if !on.Media.Voice || off.Media.Voice {
		t.Fatalf("stored: teens %v, kids %v", on.Media.Voice, off.Media.Voice)
	}
	if mergeChildProfiles([]*ChildProfile{on, off}).Media.Voice || !mergeChildProfiles([]*ChildProfile{on, on}).Media.Voice {
		t.Error("the strictest age range does not win")
	}
}

// Turning a blocked model's saved name into its id keeps the media switches.
func TestChildSafetyBlockedModelRewriteKeepsMedia(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	up, err := s.CreateUpstream(ctx, "u", "openai_compatible", "https://u.example/v1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertDiscoveredModel(ctx, up.ID, "voice-x", []string{"chat"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SecgwFamily(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.exec(ctx, `UPDATE child_safety_profile SET config = ? WHERE id = ?`,
		`{"categories":{},"blocked_models":["voice-x"],"media":{"image":true,"voice":true}}`, ChildProfileTeens); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the first read rewrites the row
		cfg, err := s.SecgwFamily(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if p := cfg.Profile(ChildProfileTeens); !p.Media.Voice || !p.Media.Image || len(p.BlockedModels) != 1 || p.BlockedModels[0] == "voice-x" {
			t.Fatalf("teens: %+v", p)
		}
	}
}

// Janus searches the web for every age range until the provider's search is
// allowed: the built-in ranges, one saved before the switch existed, one that
// cannot be read, and one that is gone. One range without it is enough.
func TestChildSafetyProviderSearchSwitch(t *testing.T) {
	s := newRollupStore(t)
	ctx := context.Background()
	config := func(id, cfg string) {
		t.Helper()
		if err := s.exec(ctx, `UPDATE child_safety_profile SET config = ? WHERE id = ?`, cfg, id); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *SecgwFamilyConfig {
		t.Helper()
		cfg, err := s.SecgwFamily(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for _, p := range read().Profiles {
		if p.Media.ProviderSearch {
			t.Errorf("%s allows it by default", p.ID)
		}
	}
	config(ChildProfileTeens, `{"categories":{},"blocked_models":[],"media":{"image":true,"voice":true}}`)
	if m := read().Profile(ChildProfileTeens).Media; !m.Voice || m.ProviderSearch {
		t.Errorf("saved before the switch: %+v", m)
	}
	config(ChildProfileTeens, `{"media":{"provider_search":true},"base":7}`)
	if m := read().Profile(ChildProfileTeens).Media; m.ProviderSearch {
		t.Error("allowed by settings that cannot be read")
	}
	config(ChildProfileTeens, `{}`)

	// Saved and read back, in a built-in range and in one of their own.
	cfg := read()
	little, kids := *cfg.Profile(ChildProfileLittle), *cfg.Profile(ChildProfileKids)
	little.Media.ProviderSearch = true
	in := SecgwFamilyInput{Enabled: true, ClassifierModelID: "m1", Profiles: []ChildProfile{little, kids, *cfg.Profile(ChildProfileTeens),
		{ID: "cs_own", Name: "Own", Media: ChildMedia{ProviderSearch: true}}, {ID: "cs_plain", Name: "Plain"}}}
	if err := s.SetSecgwFamily(ctx, in, "admin"); err != nil {
		t.Fatal(err)
	}
	cfg = read()
	for id, want := range map[string]bool{ChildProfileLittle: true, ChildProfileKids: false, "cs_own": true, "cs_plain": false} {
		if got := cfg.Profile(id).Media.ProviderSearch; got != want {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
	own, plain := cfg.Profile("cs_own"), cfg.Profile("cs_plain")
	if mergeChildProfiles([]*ChildProfile{own, plain}).Media.ProviderSearch || mergeChildProfiles([]*ChildProfile{plain, own}).Media.ProviderSearch ||
		!mergeChildProfiles([]*ChildProfile{own, own}).Media.ProviderSearch {
		t.Error("the strictest age range does not win")
	}

	// A child whose age range is gone gets the strictest rules, and Janus
	// searches even if those allow the provider's search.
	if err := s.exec(ctx, `INSERT INTO secgw_family_assignment (scope_type, scope_id, profile_id, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
		SecgwFamilyScopeUser, "kid", "cs_gone", "admin", "2026-12-30T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	cov, err := s.childCoverage(ctx, cfg.Profiles)
	if err != nil {
		t.Fatal(err)
	}
	if p := cov["kid"]; p == nil || p.ID != ChildProfileLittle || p.Media.ProviderSearch {
		t.Errorf("a missing age range: %+v", p)
	}
	if !cfg.Profile(ChildProfileLittle).Media.ProviderSearch {
		t.Error("the built-in range itself was changed")
	}
}
