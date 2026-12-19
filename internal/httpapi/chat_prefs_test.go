package httpapi

import (
	"context"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// Owner ruling (feat/chat-user-prefs): the chat tray's switches and the
// thinking setting belong to the PERSON and apply to every chat, new and
// existing (temporary ones too), not to the one chat they were set in.
func TestChatSwitchesApplyToEveryChatOfThePerson(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	chatA := chatConversationFor(t, h, sess, "test-model")
	chatB := chatConversationFor(t, h, sess, "test-model")

	// Read web pages turned off in chat A's tray (the SPA saves it to the
	// person's settings).
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{
		"tools_off": []string{store.ChatToolWebFetch}, "reasoning_effort": "high"}); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/chat/settings", nil), &got)
	if off, _ := got["tools_off"].([]any); len(off) != 1 || off[0] != store.ChatToolWebFetch || got["reasoning_effort"] != "high" {
		t.Fatalf("settings = %v", got)
	}

	sendIn := func(conv string) string {
		t.Helper()
		sent := chatSend(t, h, sess, conv, map[string]any{"content": "read https://example.com/notes"})
		chatEvents(t, h, sess, sent["run_id"].(string), "")
		return f.lastChat()
	}
	// Chat B (an existing chat), chat A, and a brand-new chat: all off.
	for name, conv := range map[string]string{"chat B": chatB, "chat A": chatA, "a new chat": chatConversationFor(t, h, sess, "test-model")} {
		body := sendIn(conv)
		if offered(body, "read_page") {
			t.Fatalf("%s: read_page still offered after the person turned it off: %s", name, body)
		}
		if !strings.Contains(body, `"reasoning_effort":"high"`) {
			t.Fatalf("%s: the person's thinking effort was not sent: %s", name, body)
		}
	}
	// A temporary chat uses the same settings.
	rec := h.doAsSession(sess, http.MethodPost, "/api/v1/chat/conversations", map[string]any{"model": "test-model", "temporary": true})
	if rec.Code != http.StatusCreated {
		t.Fatalf("temporary: %d %s", rec.Code, rec.Body.String())
	}
	var tmp store.ChatConversation
	decodeInto(t, rec, &tmp)
	if body := sendIn(tmp.ID); offered(body, "read_page") {
		t.Fatalf("temporary chat ignores the person's settings: %s", body)
	}

	// An older client that still PATCHes a conversation changes the
	// person's setting (every chat), never only that chat.
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/chat/conversations/"+chatA, map[string]any{"tools_off": []string{}}); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	if body := sendIn(chatB); !offered(body, "read_page") {
		t.Fatalf("turned back on (in chat A) but still off in chat B: %s", body)
	}

	// The tray's Memory switch is the memory setting.
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"tools_off": []string{store.ChatToolMemory}}); rec.Code != http.StatusOK {
		t.Fatalf("memory off: %d %s", rec.Code, rec.Body.String())
	}
	var mem map[string]any
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/chat/memory", nil), &mem)
	if mem["enabled"] != false {
		t.Fatalf("memory switch = %v", mem)
	}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/memory", map[string]any{"enabled": true}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/chat/settings", nil), &got)
	if off, _ := got["tools_off"].([]any); len(off) != 0 {
		t.Fatalf("memory turned on in Settings but the tray still shows it off: %v", got)
	}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"tools_off": []string{"teleport"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown tool = %d", rec.Code)
	}
}

// An administrator can turn off for everyone every chat feature a person
// can use or set. Off wins over the person's own setting, the server
// refuses (or ignores) it, and the catalog says so for the chat to show.
func TestChatAdminOffWinsOverThePerson(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	// The person's own settings, made while everything was allowed.
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{
		"instructions": "Call me Sam.", "reasoning_effort": "high"}); rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}

	// Administration → Chat: everything a person can use, off for everyone.
	doc := map[string]any{}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
	for k, v := range map[string]any{"tools_off": []string{store.ChatToolWebFetch}, "temporary_enabled": false, "attachments_enabled": false,
		"research_enabled": false, "compare_enabled": false, "instructions_enabled": false, "effort_enabled": false} {
		doc[k] = v
	}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/chat", doc); rec.Code != http.StatusOK {
		t.Fatalf("admin save: %d %s", rec.Code, rec.Body.String())
	}

	// The toolbox refuses: read_page is not offered even though the
	// person never turned it off; their instructions and effort are not sent.
	f.call = []struct{ name, args string }{{"read_page", `{"url":"https://example.com/notes"}`}}
	conv, _ := toolChat(t, h, sess, map[string]any{"content": "read https://example.com/notes"})
	body := f.lastChat()
	if offered(body, "read_page") || strings.Contains(body, "Call me Sam") || strings.Contains(body, "reasoning_effort") {
		t.Fatalf("admin-off features reached the model: %s", body)
	}

	for name, req := range map[string]struct {
		method, path string
		body         map[string]any
	}{
		"deep research":  {http.MethodPost, "/api/v1/chat/conversations/" + conv + "/messages", map[string]any{"content": "x", "research": true}},
		"compare":        {http.MethodPost, "/api/v1/chat/conversations/" + conv + "/messages", map[string]any{"content": "x", "compare_models": []string{"other"}}},
		"attachments":    {http.MethodPost, "/api/v1/chat/conversations/" + conv + "/messages", map[string]any{"content": "x", "attachment_ids": []string{"a1"}}},
		"temporary chat": {http.MethodPost, "/api/v1/chat/conversations", map[string]any{"model": "test-model", "temporary": true}},
		"effort":         {http.MethodPut, "/api/v1/chat/settings", map[string]any{"reasoning_effort": "low"}},
		"instructions":   {http.MethodPut, "/api/v1/chat/settings", map[string]any{"instructions": "Be terse."}},
		"chat instructions": {http.MethodPatch, "/api/v1/chat/conversations/" + conv,
			map[string]any{"instructions": "Tutor mode."}},
	} {
		rec := h.doAsSession(sess, req.method, req.path, req.body)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "turned off by your administrator") {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if rec := chatUpload(t, h, sess, "notes.txt", []byte("hello")); rec.Code != http.StatusForbidden {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}

	// The catalog tells the chat what is off, and still lists the tool so
	// the tray can show it switched off with the reason.
	var cat struct {
		AdminOff []string        `json:"admin_off"`
		Features map[string]bool `json:"features"`
		Models   []struct {
			Name   string   `json:"name"`
			Assist []string `json:"assist"`
		} `json:"models"`
	}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/chat/catalog", nil), &cat)
	if !slices.Contains(cat.AdminOff, store.ChatToolWebFetch) {
		t.Fatalf("admin_off = %v", cat.AdminOff)
	}
	for _, k := range []string{"temporary", "attachments", "research", "compare", "instructions", "effort"} {
		if v, ok := cat.Features[k]; !ok || v {
			t.Fatalf("features[%s] = %v (%v)", k, v, cat.Features)
		}
	}
	listed := false
	for _, m := range cat.Models {
		if m.Name == "test-model" {
			listed = slices.Contains(m.Assist, store.ChatToolWebFetch)
		}
	}
	if !listed {
		t.Fatalf("an admin-off tool must still be listed for the tray: %+v", cat.Models)
	}

	// Turned back on: the person's own settings apply again.
	for k := range map[string]bool{"temporary_enabled": true, "instructions_enabled": true, "effort_enabled": true} {
		doc[k] = true
	}
	doc["tools_off"] = []string{}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/chat", doc); rec.Code != http.StatusOK {
		t.Fatalf("admin save: %d %s", rec.Code, rec.Body.String())
	}
	toolChat(t, h, sess, map[string]any{"content": "hello"})
	if body := f.lastChat(); !strings.Contains(body, "Call me Sam") || !strings.Contains(body, `"reasoning_effort":"high"`) || !offered(body, "read_page") {
		t.Fatalf("settings not restored once allowed again: %s", body)
	}
}

// The web page rules are edited in Administration → Chat → Web pages and
// apply without a restart; a JANUS_WEB_* variable set at startup wins and
// shows locked; mistakes are refused by name; every change is audited.
func TestChatWebPageRulesFromAdminApplyLive(t *testing.T) {
	var ip string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
			ip = n.IP.String()
			break
		}
	}
	if ip == "" {
		t.Skip("no private IPv4 address on this host")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Skip(err)
	}
	intranet := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><title>Runbook</title><body><p>Restart from the bastion.</p></body></html>"))
	})}
	go func() { _ = intranet.Serve(ln) }()
	t.Cleanup(func() { _ = intranet.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	link := "http://" + ln.Addr().String() + "/runbook"
	noEnv := func(string) string { return "" }
	if err := websearch.ConfigurePageEnv(noEnv, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = websearch.ConfigurePageEnv(noEnv, "") })

	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	read := func() string {
		t.Helper()
		f.call = []struct{ name, args string }{{"read_page", `{"url":"` + link + `"}`}}
		toolChat(t, h, sess, map[string]any{"content": "how do I restart? " + link})
		return f.lastChat()
	}
	put := func(pages map[string]any) (int, string) {
		t.Helper()
		doc := map[string]any{}
		decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
		doc["web_pages"] = pages
		rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/chat", doc)
		return rec.Code, rec.Body.String()
	}

	if last := read(); !strings.Contains(last, "The page could not be read") {
		t.Fatalf("the default policy must refuse an intranet page: %s", last)
	}
	// The administrator adds the subnet (and the port): no restart.
	if code, body := put(map[string]any{"allow_networks": []string{ip + "/32"}, "ports": []string{port}}); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	if last := read(); !strings.Contains(last, "Restart from the bastion") {
		t.Fatalf("an admin-allowed subnet must be readable at once: %s", last)
	}
	// Another replica (its own settings cache) picks it up from the store.
	h.server.invalidateChatAdmin()
	if last := read(); !strings.Contains(last, "Restart from the bastion") {
		t.Fatalf("after a fresh settings read: %s", last)
	}
	// Removed again: refused. (The console sends the whole web_pages
	// object back; a key left out keeps its saved value.)
	if code, body := put(map[string]any{"allow_networks": []string{}, "ports": []string{port}}); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	if last := read(); !strings.Contains(last, "The page could not be read") {
		t.Fatalf("removed from the allow list but still read (policy %v): %.300s", websearch.CurrentPagePolicy().Summary(), last)
	}

	// Mistakes are refused by name, and nothing changes.
	for _, bad := range []map[string]any{
		{"allow_networks": []string{"10.0.0.0/33"}},
		{"allow_networks": []string{"169.254.169.254"}},
		{"allow_networks": []string{"127.0.0.0/8"}},
		{"deny_networks": []string{"intranet"}},
		{"allow_domains": []string{"https://docs.example/"}},
		{"ports": []string{"70000"}},
		{"tls_trust": "anything"},
	} {
		code, body := put(bad)
		if code != http.StatusBadRequest || !strings.Contains(body, "web_pages") {
			t.Fatalf("%v: %d %s", bad, code, body)
		}
	}
	code, body := put(map[string]any{"allow_networks": []string{"169.254.0.0/16"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "Only these networks contains 169.254.0.0/16") {
		t.Fatalf("link-local allow: %d %s", code, body)
	}

	// A variable set at startup wins and is reported locked.
	if err := websearch.ConfigurePageEnv(func(k string) string {
		return map[string]string{"JANUS_WEB_DENY_NETWORKS": ip + "/32"}[k]
	}, ""); err != nil {
		t.Fatal(err)
	}
	h.server.invalidateChatAdmin()
	if code, body := put(map[string]any{"allow_networks": []string{ip + "/32"}, "ports": []string{port}}); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	if last := read(); !strings.Contains(last, "The page could not be read") {
		t.Fatalf("JANUS_WEB_DENY_NETWORKS must win over the admin's allow list: %s", last)
	}
	var view struct {
		Locks  map[string]string `json:"web_page_locks"`
		Policy map[string]any    `json:"web_page_policy"`
	}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/chat", nil), &view)
	if view.Locks["deny_networks"] != "JANUS_WEB_DENY_NETWORKS" || len(view.Locks) != 1 {
		t.Fatalf("locks = %v", view.Locks)
	}
	if nets, _ := view.Policy["allow_networks"].([]any); len(nets) != 1 || nets[0] != ip+"/32" {
		t.Fatalf("policy in use = %v", view.Policy)
	}

	// The proxy is write-only: stored encrypted, shown without its password.
	doc := map[string]any{}
	decodeInto(t, h.doAsSession(sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
	doc["web_proxy"] = "http://user:topsecret@proxy.corp:3128"
	rec := h.doAsSession(sess, http.MethodPut, "/api/v1/admin/chat", doc)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "topsecret") || !strings.Contains(rec.Body.String(), `"web_page_proxy":"http://proxy.corp:3128"`) {
		t.Fatalf("proxy: %d %s", rec.Code, rec.Body.String())
	}
	entries, _, err := h.store.ListAudit(context.Background(), store.AuditFilter{Action: "chat_settings_updated", Limit: 50})
	if err != nil || len(entries) < 4 {
		t.Fatalf("audit = %d %v", len(entries), err)
	}
	for _, e := range entries {
		if strings.Contains(e.NewValue+e.OldValue, "topsecret") {
			t.Fatalf("the proxy password reached the audit log: %+v", e)
		}
	}
}

// The owner's case, through the conversation API an older client uses:
// Read web pages switched off in chat A is off in chat B and in a new chat.
func TestChatToolSwitchInOneChatAppliesToTheOthers(t *testing.T) {
	h, sess := chatHarness(t)
	f := newFakeToolUpstream(t, h)
	chatA := chatConversationFor(t, h, sess, "test-model")
	chatB := chatConversationFor(t, h, sess, "test-model")
	if rec := h.doAsSession(sess, http.MethodPatch, "/api/v1/chat/conversations/"+chatA, map[string]any{"tools_off": []string{store.ChatToolWebFetch}}); rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	for name, conv := range map[string]string{"chat B": chatB, "a new chat": chatConversationFor(t, h, sess, "test-model")} {
		sent := chatSend(t, h, sess, conv, map[string]any{"content": "read https://example.com/notes"})
		chatEvents(t, h, sess, sent["run_id"].(string), "")
		if offered(f.lastChat(), "read_page") {
			t.Fatalf("Read web pages turned off in chat A is still offered in %s", name)
		}
	}
}
