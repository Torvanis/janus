package store

import (
	"context"
	"slices"
	"testing"
)

// The chat tray's lasting switches are stored per person (0108): tool
// switches and thinking effort survive a save of their other settings, and
// memory stays its own column.
func TestChatUserPrefsRoundTrip(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	st, err := s.ChatUserSettings(ctx, "u1")
	if err != nil || len(st.ToolsOff) != 0 || st.ReasoningEffort != "" || st.MemoryOff {
		t.Fatalf("fresh = %+v %v", st, err)
	}
	st.ToolsOff = []string{ChatToolWebFetch, "teleport", ChatToolMemory, ChatToolWebFetch}
	st.ReasoningEffort = "high"
	if err := s.SaveChatUserSettings(ctx, st); err != nil {
		t.Fatal(err)
	}
	got, err := s.ChatUserSettings(ctx, "u1")
	if err != nil || !slices.Equal(got.ToolsOff, []string{ChatToolWebFetch}) || got.ReasoningEffort != "high" || got.MemoryOff {
		t.Fatalf("read back = %+v %v", got, err)
	}
	if err := s.SetChatMemoryOff(ctx, "u1", true); err != nil {
		t.Fatal(err)
	}
	got.DefaultModel = "m"
	if err := s.SaveChatUserSettings(ctx, got); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ChatUserSettings(ctx, "u1")
	if !got.MemoryOff || got.ReasoningEffort != "high" || got.DefaultModel != "m" || !slices.Equal(got.ToolsOff, []string{ChatToolWebFetch}) {
		t.Fatalf("after another save = %+v", got)
	}
	// Other people are unaffected.
	if other, _ := s.ChatUserSettings(ctx, "u2"); len(other.ToolsOff) != 0 || other.ReasoningEffort != "" {
		t.Fatalf("u2 = %+v", other)
	}
}

// The administrator's feature switches default to on, including for a
// document saved before they existed.
func TestChatAdminFeatureSwitchesDefaultOn(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if err := s.putSystemSetting(ctx, SettingChat, `{"enabled":true,"temporary_ttl_hours":24,"shares_enabled":false}`); err != nil {
		t.Fatal(err)
	}
	c, err := s.ChatAdminSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.SharesEnabled || !c.TemporaryEnabled || !c.AttachmentsEnabled || !c.ResearchEnabled || !c.CompareEnabled || !c.InstructionsEnabled || !c.EffortEnabled {
		t.Fatalf("defaults = %+v", c)
	}
	c.ResearchEnabled = false
	c.WebPages = ChatWebPages{AllowNetworks: []string{" 10.0.0.0/8 ", "10.0.0.0/8", ""}, TLSTrust: "System"}
	if err := s.SetChatAdminSettings(ctx, c); err != nil {
		t.Fatal(err)
	}
	c, _ = s.ChatAdminSettings(ctx)
	if c.ResearchEnabled || !slices.Equal(c.WebPages.AllowNetworks, []string{"10.0.0.0/8"}) || c.WebPages.TLSTrust != "" {
		t.Fatalf("saved = %+v", c)
	}
}
