package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

func chatAdminSave(h *harness, sess *auth.Session, body map[string]any) (int, string) {
	rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/chat", body)
	return rec.Code, rec.Body.String()
}

// The console sends what a tab changed and what that was before (base). Two
// administrators then keep each other's changes, and are told when they change
// the same thing. A client that sends the whole document works as before.
func TestChatAdminSavesOfTwoAdministratorsDoNotUndoEachOther(t *testing.T) {
	h, admin := chatHarness(t)
	ctx := context.Background()
	now := func() store.ChatAdminSettings {
		t.Helper()
		cfg, err := h.store.ChatAdminSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	save := func(want int, body map[string]any) string {
		t.Helper()
		code, answer := chatAdminSave(h, admin, body)
		if code != want {
			t.Fatalf("save %v = %d %s, want %d", body, code, answer, want)
		}
		return answer
	}
	// Different tabs.
	save(200, map[string]any{"org_instructions": "Never share prices.", "voice_enabled": false, "base": map[string]any{"org_instructions": "", "voice_enabled": true}})
	save(200, map[string]any{"models": map[string]any{"a": map[string]any{"recommended": true}}, "base": map[string]any{"models": map[string]any{"a": nil}}})
	if c := now(); c.OrgInstructions != "Never share prices." || c.VoiceEnabled || !c.Models["a"].Recommended {
		t.Fatalf("one save undid another: %+v", c)
	}
	// The same tab, another model and another web page rule.
	save(200, map[string]any{"models": map[string]any{"b": map[string]any{"hidden": true}}, "base": map[string]any{"models": map[string]any{"b": nil}}})
	save(200, map[string]any{"web_pages": map[string]any{"deny_domains": []string{"a.example"}}, "base": map[string]any{"web_pages": map[string]any{"deny_domains": []string{}}}})
	save(200, map[string]any{"web_pages": map[string]any{"https_only": true}, "base": map[string]any{"web_pages": map[string]any{"https_only": false}}})
	if c := now(); !c.Models["a"].Recommended || !c.Models["b"].Hidden || !c.WebPages.HTTPSOnly || len(c.WebPages.DenyDomains) != 1 {
		t.Fatalf("one save undid another: %+v", c)
	}
	// The same thing: the second one is told, and nothing of that save is kept.
	for field, body := range map[string]map[string]any{
		"org_instructions": {"org_instructions": "Mine.", "export_enabled": false, "base": map[string]any{"org_instructions": "", "export_enabled": true}},
		"models":           {"models": map[string]any{"a": map[string]any{"hidden": true}}, "base": map[string]any{"models": map[string]any{"a": nil}}},
		"web_pages":        {"web_pages": map[string]any{"https_only": false}, "base": map[string]any{"web_pages": map[string]any{"https_only": false}}},
	} {
		if answer := save(409, body); !strings.Contains(answer, `"param":"`+field+`"`) {
			t.Errorf("the refusal does not name %s: %s", field, answer)
		}
	}
	if c := now(); c.OrgInstructions != "Never share prices." || !c.ExportEnabled || c.Models["a"].Hidden || !c.WebPages.HTTPSOnly {
		t.Fatalf("a refused save changed something: %+v", c)
	}
	// Without base nothing is compared: GET, edit, PUT.
	if res := chatAdminPut(t, h, admin, func(m map[string]any) { m["org_instructions"] = "From a script." }); res.StatusCode != 200 {
		t.Fatalf("the whole document = %d", res.StatusCode)
	}
	if c := now(); c.OrgInstructions != "From a script." || c.VoiceEnabled {
		t.Fatalf("after the whole document: %+v", c)
	}
}

// Saves that arrive at the same moment are all kept.
func TestChatAdminSavesAtTheSameMomentAreAllKept(t *testing.T) {
	h, admin := chatHarness(t)
	const n = 4
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			model := map[string]any{fmt.Sprintf("m%d", i): map[string]any{"recommended": true}}
			if code, answer := chatAdminSave(h, admin, map[string]any{"models": model}); code != 200 {
				t.Errorf("save %d = %d %s", i, code, answer)
			}
		})
	}
	wg.Wait()
	cfg, err := h.store.ChatAdminSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Models) != n {
		t.Fatalf("kept %d of %d saves: %v", len(cfg.Models), n, cfg.Models)
	}
}

// The audit log names the people Chat was limited to before, also when the new
// list is as long as the old one.
func TestChatAccessChangeIsAuditedWithWhatItReplaced(t *testing.T) {
	h, admin := chatHarness(t)
	withBusinessLicense(t, h)
	h.sessionFor(t, "ann@example.com")
	h.sessionFor(t, "bob@example.com")
	ann, bob := chatUserID(t, h, "ann@example.com"), chatUserID(t, h, "bob@example.com")
	for _, id := range []string{ann, bob} {
		if code, answer := chatAdminSave(h, admin, map[string]any{"access": map[string]any{"mode": "restricted", "users": []string{id}}}); code != 200 {
			t.Fatalf("limit to %s = %d %s", id, code, answer)
		}
	}
	entries, _, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: "chat_settings_updated", Limit: 1})
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit = %v %v", entries, err)
	}
	if e := entries[0]; !strings.Contains(fmt.Sprint(e.OldValue), ann) || strings.Contains(fmt.Sprint(e.OldValue), bob) || !strings.Contains(fmt.Sprint(e.NewValue), bob) {
		t.Fatalf("before %v\nafter %v\nann %s bob %s", e.OldValue, e.NewValue, ann, bob)
	}
}
