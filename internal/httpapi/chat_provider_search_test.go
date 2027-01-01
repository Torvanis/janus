package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Who searches the web for a chat reply. On SQLite, and on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL is set.

// searchRig is a chat whose models sit on two providers: one that searches
// the web itself ("self") and one that does not ("plain"), and Janus's own
// search service.
type searchRig struct {
	*usableRig
	self, plain *testEngine

	mu       sync.Mutex
	got      []searchCall
	searched int    // times Janus's service was asked
	selfDown bool   // the searching provider answers 503
	refuse   string // or refuses the search with this
	sse      string // what it streams instead of the usual
}

// searchCall is one request a provider got.
type searchCall struct {
	host   string // self or plain
	hosted bool   // asked the provider to search
	janus  bool   // offered Janus's search
	reader bool   // offered Janus's page reader
	prompt string
}

func newSearchRig(t *testing.T) *searchRig {
	t.Helper()
	g := &searchRig{usableRig: newUsableRig(t)}
	provider := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(provider.Close)
	u, _ := url.Parse(provider.URL)
	adapter.HostedToolHosts[u.Hostname()] = map[string]bool{store.ChatToolWebSearch: true}
	t.Cleanup(func() { delete(adapter.HostedToolHosts, u.Hostname()) })
	searx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		g.searched++
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Janus found it","url":"https://example.com/janus","content":"c"}]}`))
	}))
	t.Cleanup(searx.Close)
	g.self, g.plain = g.engine("self", adapter.ModalityChat), g.engine("plain", adapter.ModalityChat)
	g.at(g.self, provider.URL+"/self/v1")
	g.at(g.plain, "http://localhost:"+u.Port()+"/plain/v1")
	g.admin(func(c *store.ChatAdminSettings) {
		c.Search = store.ChatSearchSettings{Enabled: true, Provider: store.SearchProviderSearXNG, URL: searx.URL}
	})
	return g
}

func (g *searchRig) at(e *testEngine, address string) {
	g.t.Helper()
	if err := g.store.UpdateUpstream(context.Background(), e.up, address, true, "", ""); err != nil {
		g.t.Fatal(err)
	}
}

const (
	searchAsksJanus = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"web_search\",\"arguments\":\"{\\\"query\\\":\\\"news\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"
	searchAnswers   = "data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"
)

func (g *searchRig) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body := string(raw)
	call := searchCall{host: strings.Split(r.URL.Path, "/")[1], prompt: body}
	var in struct {
		Tools []struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &in)
	for _, tool := range in.Tools {
		name := tool.Name + tool.Function.Name
		call.hosted = call.hosted || tool.Type == store.ChatToolWebSearch
		call.janus = call.janus || name == store.ChatToolWebSearch
		call.reader = call.reader || name == chatReadPageTool
	}
	g.mu.Lock()
	g.got = append(g.got, call)
	down, refuse, sse := g.selfDown && call.host == "self", g.refuse, g.sse
	g.mu.Unlock()
	if down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if call.hosted && refuse != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": refuse, "param": "tools"}})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	switch {
	case strings.HasSuffix(r.URL.Path, "/responses"):
		if sse == "" {
			sse = fakeSearchSSE
		}
		_, _ = w.Write([]byte(sse))
	case call.janus && !strings.Contains(body, `"role":"tool"`):
		_, _ = w.Write([]byte(searchAsksJanus))
	default:
		_, _ = w.Write([]byte(searchAnswers))
	}
}

// ask sends one message in a new chat and returns the finished reply and the
// requests the providers got for it.
func (g *searchRig) ask(model, text string) (map[string]any, []searchCall) {
	g.t.Helper()
	g.mu.Lock()
	g.got = nil
	g.mu.Unlock()
	conv := chatConversationFor(g.t, g.harness, g.sess, model)
	sent := chatSend(g.t, g.harness, g.sess, conv, map[string]any{"content": text})
	_, done := chatEvents(g.t, g.harness, g.sess, sent["run_id"].(string), "")
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.got) == 0 {
		g.t.Fatalf("no provider was asked: %v", done)
	}
	return done, slices.Clone(g.got)
}

// searchedBy is who searched for a reply, by its activity line.
func searchedBy(done map[string]any) string {
	var by []string
	acts, _ := done["activity"].([]any)
	for _, a := range acts {
		if m, _ := a.(map[string]any); m["type"] == store.ChatToolWebSearch {
			s, _ := m["by"].(string)
			by = append(by, s)
		}
	}
	return strings.Join(slices.Compact(by), ",")
}

func (g *searchRig) person(on bool) {
	g.t.Helper()
	if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"provider_search": on}); rec.Code != http.StatusOK {
		g.t.Fatalf("person's switch: %d %s", rec.Code, rec.Body.String())
	}
}

const searcher = "the provider" // the test host has no name of its own

// expect asks model and checks who searched; never may a request carry both.
func (g *searchRig) expect(when, model, by string) map[string]any {
	g.t.Helper()
	done, calls := g.ask(model, "What is new?")
	if done["status"] != store.ChatStatusComplete || searchedBy(done) != by {
		g.t.Errorf("%s, %s: %q searched, want %q (%v)", when, model, searchedBy(done), by, done)
	}
	for _, c := range calls {
		if c.hosted && c.janus {
			g.t.Errorf("%s, %s: a request offered both searches", when, model)
		}
		if by == chatSearchByJanus && c.hosted && !g.selfDown {
			g.t.Errorf("%s, %s: the provider was asked to search too", when, model)
		}
	}
	return done
}

func (g *searchRig) grant(id string) {
	g.t.Helper()
	if _, err := g.store.CreateGrant(context.Background(), id, store.ModelKindManaged, store.GranteeAllUsers, ""); err != nil {
		g.t.Fatal(err)
	}
	g.forget()
}

func (g *searchRig) managed(name string, members ...*testEngine) {
	g.t.Helper()
	ctx := context.Background()
	mm, err := g.store.CreateManagedModel(ctx, name, "", members[0].id, g.user.ID)
	if err != nil {
		g.t.Fatal(err)
	}
	if len(members) > 1 {
		pool := store.ManagedModelPool{Policy: store.PoolPolicyFailover}
		for i, m := range members {
			pool.Members = append(pool.Members, store.PoolMember{ModelID: m.id, Enabled: true, Priority: i})
		}
		if err := g.store.SetManagedModelPool(ctx, mm.ID, pool); err != nil {
			g.t.Fatal(err)
		}
	}
	g.grant(mm.ID)
}

func TestChatSearchFollowsTheModelThatServes(t *testing.T) {
	g := newSearchRig(t)
	g.managed("alias", g.self)
	g.managed("pool", g.self, g.plain)
	r, err := g.store.CreateRouter(context.Background(), store.RouterInput{Name: "auto/search", Status: store.RouterStatusLive, Config: store.RouterConfig{
		Default:  store.RouterDefault{ModelID: g.self.id},
		Routes:   []store.RouterRoute{{ID: "x", Name: "x", ModelID: g.plain.id, Categories: []string{"legal"}}},
		BudgetMs: 500}}, g.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	g.grant(r.ID)

	for _, m := range []string{"self", "alias", "pool", "auto/search"} {
		done := g.expect("on", m, searcher)
		if want := "Talks resume today. [[1]](https://apnews.com/a)"; done["content"] != want {
			t.Errorf("%s: content %q, want %q", m, done["content"], want)
		}
	}
	g.expect("a provider without a search", "plain", chatSearchByJanus)

	// The pool's first member fails: the one that takes over cannot search,
	// so Janus does.
	g.selfDown = true
	g.expect("the pool moved on", "pool", chatSearchByJanus)
	g.selfDown = false

	// The person's switch, then the administrator's.
	g.person(false)
	for _, m := range []string{"self", "alias", "auto/search"} {
		g.expect("off by the person", m, chatSearchByJanus)
	}
	g.person(true)
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
	g.expect("off by the administrator", "self", chatSearchByJanus)
	g.expect("off by the administrator", "alias", chatSearchByJanus)

	// Without Janus's search nobody searches, and the model is not told it can.
	g.admin(func(c *store.ChatAdminSettings) { c.Search.Enabled = false })
	done, calls := g.ask("self", "What is new?")
	if searchedBy(done) != "" || calls[0].hosted || calls[0].janus || strings.Contains(calls[0].prompt, "You can use web search") {
		t.Errorf("no search is set up: %v %+v", done, calls)
	}
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = true })
	g.expect("on again, without Janus's search", "alias", searcher)

	// Web search turned off wins over both.
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolWebSearch} })
	if done, calls := g.ask("self", "What is new?"); searchedBy(done) != "" || calls[0].hosted || calls[0].janus {
		t.Errorf("web search is off: %v %+v", done, calls)
	}
}

// The administrator's switch wins, is on until it is turned off, and the
// catalog tells the page whose search a model has.
func TestChatProviderSearchSwitches(t *testing.T) {
	g := newSearchRig(t)
	g.managed("pool", g.plain, g.self)
	on := func(path string) bool {
		t.Helper()
		var v struct {
			ProviderSearch bool `json:"provider_search"`
		}
		decodeInto(t, g.doAsSession(g.sess, http.MethodGet, path, nil), &v)
		return v.ProviderSearch
	}
	if !on("/api/v1/chat/settings") || !on("/api/v1/admin/chat") {
		t.Error("the provider's search is on by default")
	}
	searchBy := func(model string) int {
		t.Helper()
		var c struct {
			Models []chatCatalogModel `json:"models"`
		}
		decodeInto(t, g.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/catalog", nil), &c)
		for _, m := range c.Models {
			if m.Name == model {
				return len(m.SearchBy)
			}
		}
		t.Fatalf("%s is not in the catalog", model)
		return 0
	}
	if searchBy("self") != 1 || searchBy("pool") != 1 || searchBy("plain") != 0 {
		t.Errorf("search_by: self %d, pool %d, plain %d", searchBy("self"), searchBy("pool"), searchBy("plain"))
	}
	g.person(false)
	if on("/api/v1/chat/settings") {
		t.Error("the person's choice was not kept")
	}
	// Another setting leaves it alone.
	g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"instructions": "Be brief."})
	if on("/api/v1/chat/settings") {
		t.Error("another setting changed it")
	}
	var doc map[string]any
	decodeInto(t, g.doAsSession(g.sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
	doc["provider_search"] = false
	if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/admin/chat", doc); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	g.forget()
	if searchBy("self") != 0 {
		t.Error("turned off by the administrator, and still shown")
	}
	if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"provider_search": true}); rec.Code != http.StatusForbidden {
		t.Errorf("turning it on against the administrator: %d", rec.Code)
	}
}

// childRange is an age range of its own beside the built-in ones. It blocks
// nothing, so a test is about its web search only.
func childRange(id string, media map[string]any) map[string]any {
	off := map[string]any{}
	for _, slug := range store.ChildSafetyCategorySlugs {
		off[slug] = map[string]any{"outcome": store.ChildOutcomeOff}
	}
	p := map[string]any{"id": id, "name": id, "categories": off}
	if media != nil {
		p["media"] = media
	}
	return p
}

// child puts people or groups under Child Safety, each in its age range.
func (g *searchRig) child(m *store.Model, ranges []map[string]any, assign ...map[string]string) map[string]any {
	g.t.Helper()
	out := g.putFamily(g.t, g.sess, map[string]any{"enabled": true, "classifier_model_id": m.ID,
		"profiles": append(strictKids()[:3], ranges...), "assignments": assign})
	g.forget()
	return out
}

// searchBy is whose search the page offers for a model.
func (g *searchRig) searchBy(model string) []string {
	g.t.Helper()
	var c struct {
		Models []chatCatalogModel `json:"models"`
	}
	decodeInto(g.t, g.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/catalog", nil), &c)
	for _, m := range c.Models {
		if m.Name == model {
			return m.SearchBy
		}
	}
	g.t.Fatalf("%s is not in the catalog", model)
	return nil
}

func (g *searchRig) router(name string) {
	g.t.Helper()
	r, err := g.store.CreateRouter(context.Background(), store.RouterInput{Name: name, Status: store.RouterStatusLive, Config: store.RouterConfig{
		Default:  store.RouterDefault{ModelID: g.self.id},
		Routes:   []store.RouterRoute{{ID: "x", Name: "x", ModelID: g.plain.id, Categories: []string{"legal"}}},
		BudgetMs: 500}}, g.user.ID)
	if err != nil {
		g.t.Fatal(err)
	}
	g.grant(r.ID)
}

var searchingModels = []string{"self", "alias", "pool", "auto/search"}

// What Janus must read before the model does is searched by Janus: a child's
// results, unless the age range allows the provider's search.
func TestChatSearchIsJanussWhereResultsAreChecked(t *testing.T) {
	g := newSearchRig(t)
	g.managed("alias", g.self)
	g.managed("pool", g.self, g.plain)
	g.router("auto/search")
	ctx := context.Background()
	m := g.familyModel(t, newFamilyDecider(t))
	me := func(id string) map[string]string {
		return map[string]string{"scope_type": "user", "profile_id": id, "scope_id": g.user.ID}
	}
	all := func(when, by string) {
		t.Helper()
		if covered, err := g.store.SecgwFamilyCovers(ctx, g.user.ID); err != nil || !covered {
			t.Fatalf("%s: the person is not covered (%v)", when, err)
		}
		for _, model := range searchingModels {
			g.expect(when, model, by)
			if got := g.searchBy(model); (len(got) > 0) != (by != chatSearchByJanus) {
				t.Errorf("%s: the page offers %v for %s", when, got, model)
			}
		}
	}
	allows := []map[string]any{childRange("cs_yes", map[string]any{"provider_search": true}), childRange("cs_no", map[string]any{"provider_search": false}), childRange("cs_new", nil)}
	g.child(m, allows, me("cs_new"))
	all("nothing chosen", chatSearchByJanus)
	g.child(m, allows, me("cs_no"))
	all("not allowed", chatSearchByJanus)

	// The child cannot turn it on: the switch is refused, and one that was
	// on all along changes nothing (that is the case above).
	g.person(false)
	if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"provider_search": true}); rec.Code != http.StatusForbidden {
		t.Errorf("a child turned the provider's search on: %d %s", rec.Code, rec.Body.String())
	}
	g.child(m, allows, me("cs_yes"))
	g.expect("allowed, off by the child", "self", chatSearchByJanus)
	g.person(true)
	all("allowed", searcher)
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
	g.expect("allowed, off for everyone", "self", chatSearchByJanus)
	g.expect("allowed, off for everyone", "alias", chatSearchByJanus)
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = true })

	// A child in two groups: both have to allow it.
	var teams []string
	for _, name := range []string{"one", "two"} {
		team, err := g.store.CreateTeam(ctx, name, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := g.store.AddTeamMember(ctx, team.ID, g.user.ID, "member", "manual", ""); err != nil {
			t.Fatal(err)
		}
		teams = append(teams, team.ID)
	}
	group := func(i int, id string) map[string]string {
		return map[string]string{"scope_type": "team", "profile_id": id, "scope_id": teams[i]}
	}
	g.child(m, allows, group(0, "cs_yes"), group(1, "cs_new"))
	all("one of two groups does not allow it", chatSearchByJanus)
	g.child(m, allows, group(0, "cs_yes"), group(1, "cs_yes"))
	g.expect("both groups allow it", "self", searcher)

	// A policy that blocks does not change what the age range says.
	g.secgwPolicy(t, store.SecgwPolicy{Name: "p", Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckPromptInjection,
		Mode: store.SecgwModeBlock, Enabled: true, Direction: store.SecgwDirectionIngress, ClassifierModelID: promptGuard(t, g.harness).ID}}})
	g.expect("allowed, with a policy", "self", searcher)
	g.child(m, allows, me("cs_no"))
	g.expect("not allowed, with a policy", "self", chatSearchByJanus)

	// Without Janus's search such a child has none, and the administrator
	// page can say so.
	g.admin(func(c *store.ChatAdminSettings) { c.Search.Enabled = false })
	done, calls := g.ask("self", "What is new?")
	if searchedBy(done) != "" || calls[0].hosted || calls[0].janus || strings.Contains(calls[0].prompt, "You can use web search") {
		t.Errorf("no search is set up: %v %+v", done, calls)
	}
	var page struct {
		WebSearch map[string]bool `json:"web_search"`
	}
	decodeInto(t, g.doAsSession(g.sess, http.MethodGet, "/api/v1/admin/child-safety", nil), &page)
	if w := page.WebSearch; !w["on"] || !w["provider"] || w["janus"] {
		t.Errorf("web_search on the administrator page: %v", w)
	}

	// The audit log shows who may.
	entries, _, err := g.store.ListAudit(ctx, store.AuditFilter{Action: "secgw_family_updated", Limit: 1})
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit: %d entries, %v", len(entries), err)
	}
	if now := entries[0].NewValue; !strings.Contains(now, `"cs_yes":{"image":false`) || strings.Count(now, `"provider_search":true`) != 1 {
		t.Errorf("the audit log does not show the switch: %s", now)
	}
}

// When Child Safety cannot be read, Janus searches.
func TestChatSearchWhenChildSafetyCannotBeRead(t *testing.T) {
	g := newSearchRig(t)
	ctx := context.Background()
	if g.server.chatSearchMustBeRead(ctx, g.user) {
		t.Fatal("nobody is covered yet")
	}
	if _, err := g.store.DB().ExecContext(ctx, `ALTER TABLE secgw_family_assignment RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	g.forget()
	if !g.server.chatSearchMustBeRead(ctx, g.user) || g.server.chatProviderSearch(ctx, g.user, chatPrefs{}) {
		t.Error("the provider may search while nobody knows whether this is a child")
	}
}

// A security policy does not change who searches for people who are not
// children.
func TestChatSearchIsNotChangedByAPolicy(t *testing.T) {
	for _, c := range []struct {
		name, mode string
		kind       store.SecgwCheckKind
	}{
		{"injection, block", store.SecgwModeBlock, store.SecgwCheckPromptInjection},
		{"injection, observe", store.SecgwModeObserve, store.SecgwCheckPromptInjection},
		{"content safety, block", store.SecgwModeBlock, store.SecgwCheckContentSafety},
		{"terms, block", store.SecgwModeBlock, store.SecgwCheckTerms},
		{"secrets, redact", store.SecgwModeRedact, store.SecgwCheckSecrets},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newSearchRig(t)
			check := store.SecgwCheck{Kind: c.kind, Mode: c.mode, Enabled: true, Direction: store.SecgwDirectionIngress}
			switch c.kind {
			case store.SecgwCheckPromptInjection:
				check.ClassifierModelID = promptGuard(t, g.harness).ID
			case store.SecgwCheckContentSafety:
				check.ClassifierModelID = g.familyModel(t, newFamilyDecider(t)).ID
				check.Options = json.RawMessage(`{"method":"categories","safety":["indiscriminate_weapons"],"timeout_ms":3000}`)
			}
			g.secgwPolicy(t, store.SecgwPolicy{Name: "p", Enabled: true, Checks: []store.SecgwCheck{check}})
			g.managed("alias", g.self)
			g.router("auto/search")
			for _, model := range []string{"self", "alias", "auto/search"} {
				g.expect(c.name, model, searcher)
			}
			// Both switches still give it to Janus.
			g.person(false)
			g.expect(c.name+", off by the person", "self", chatSearchByJanus)
			g.person(true)
			g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
			g.expect(c.name+", off by the administrator", "alias", chatSearchByJanus)
		})
	}
}

// A provider that refuses to search, where Janus cannot either: a plain
// message, and no second request.
func TestChatSearchRefusedByTheProvider(t *testing.T) {
	g := newSearchRig(t)
	g.admin(func(c *store.ChatAdminSettings) { c.Search.Enabled = false })
	g.refuse = "Tool 'web_search_preview' is not supported with self."
	done, calls := g.ask("self", "What is new?")
	if done["error_code"] != chatSearchRefusedCode || len(calls) != 1 || g.searched != 0 {
		t.Fatalf("%v after %d calls and %d searches", done, len(calls), g.searched)
	}
	if msg, _ := done["error_message"].(string); !strings.Contains(msg, "Nothing was searched") || !strings.Contains(msg, "will answer without searching") {
		t.Errorf("message %q", msg)
	}
	if done, calls := g.ask("self", "What is new?"); done["status"] != store.ChatStatusComplete || len(calls) != 1 || calls[0].hosted {
		t.Errorf("the next message: %v %+v", done, calls)
	}
}

// Another failure is not taken for a refused search.
func TestChatSearchRefusalIsRecognized(t *testing.T) {
	for msg, want := range map[string]bool{
		"Tool 'web_search_preview' is not supported with gpt-4.1-nano.": true,
		"Web search is not enabled for this organization.":              true,
		"Invalid value for 'reasoning_effort'":                          false,
		"This model does not support tools.":                            false,
	} {
		if got := chatSearchWasRefused(http.StatusBadRequest, msg); got != want {
			t.Errorf("%q: %v", msg, got)
		}
	}
	if chatSearchWasRefused(http.StatusTooManyRequests, "web search rate limit") {
		t.Error("a rate limit is not a refusal")
	}
}

// An API client that asks for a provider's search is served as before,
// whatever Chat's switch says.
func TestProviderSearchForAPIClientsIgnoresTheChatSwitch(t *testing.T) {
	g := newSearchRig(t)
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
	rec := g.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "self", "stream": true,
		"messages": []map[string]string{{"role": "user", "content": "news"}}, "tools": []map[string]string{{"type": "web_search"}}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "url_citation") || len(g.got) != 1 || !g.got[0].hosted {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// Janus's page reader is not offered beside a search that opens pages
// itself, unless the person gave a link.
func TestChatPageReaderBesideTheProvidersSearch(t *testing.T) {
	g := newSearchRig(t)
	if _, calls := g.ask("self", "What is new?"); calls[0].reader {
		t.Error("two ways to read pages")
	}
	if _, calls := g.ask("self", "What is on https://example.com/a?"); !calls[0].reader {
		t.Error("a link needs the page reader")
	}
	if _, calls := g.ask("plain", "What is new?"); !calls[0].reader {
		t.Error("Janus's search needs the page reader")
	}
}

// The fee for a provider's searches is part of the cost: by the model's
// price line, by the published price, or marked as not known. Opening a page
// is not a search.
func TestProviderSearchFeeIsRecorded(t *testing.T) {
	g := newSearchRig(t)
	ctx := context.Background()
	free, line := int64(0), int64(7_000_000_000) // the line is for 1,000
	set := func(over map[string]*int64) {
		t.Helper()
		if err := g.store.PatchModel(ctx, g.self.id, store.ModelPatch{Overrides: over}); err != nil {
			t.Fatal(err)
		}
		g.forget()
	}
	g.sse = strings.Replace(fakeSearchSSE, `"usage":{"input_tokens":120,"output_tokens":9,"cost_in_usd_ticks":120000000}`,
		`"output":[{"type":"web_search_call","action":{"type":"search"}},{"type":"web_search_call","action":{"type":"open_page"}},{"type":"web_search_call","action":{"type":"search"}}],"usage":{"input_tokens":120,"output_tokens":9}`, 1)
	check := func(when string, cost int64, by string) {
		t.Helper()
		done, _ := g.ask("self", "What is new?")
		id, _ := done["id"].(string)
		m, err := g.store.ChatMessage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		e, err := g.store.UsageEventByRequestID(ctx, m.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		if d := e.BillingDetail; m.CostNano != cost || d == nil || d.Searches != 2 || d.SearchLine != by {
			t.Errorf("%s: cost %d, detail %+v", when, m.CostNano, d)
		}
	}
	set(map[string]*int64{"rate_in_nanousd": &free, "rate_out_nanousd": &free})
	check("no price known", 0, "")
	set(map[string]*int64{"price_ksearch_nanousd": &line})
	check("the model's price line", 2*line/1000, "price_ksearch_nanousd")
	for address, want := range map[string]int64{"https://api.openai.com/v1": 10_000_000, "https://api.x.ai/v1": 5_000_000, "https://api.grok.com/v1": 5_000_000, "http://localhost:1": 0} {
		if fee, ok := adapter.WebSearchFeeNano(address); fee != want || ok != (want > 0) {
			t.Errorf("%s: %d %v", address, fee, ok)
		}
	}
}

// The numbers and the source list are kept in an exported file and in a
// shared chat; Google's suggestions only where a page can show them.
func TestChatSourcesInExportsAndShares(t *testing.T) {
	g := newSearchRig(t)
	done, _ := g.ask("self", "What is new?")
	m, err := g.store.ChatMessage(context.Background(), done["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	m.ExtrasEnc = g.server.chatEncodeExtras(&chatExtras{SearchSuggestions: "<b>Google</b>",
		Sources: []chatSource{{URL: "https://apnews.com/a", Title: "Talks [resume] | AP", Host: "apnews.com"}}})
	if err := g.store.FinishChatMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	at := "/api/v1/chat/conversations/" + m.ConversationID
	md := g.doAsSession(g.sess, http.MethodGet, at+"/export?format=markdown", nil).Body.String()
	for _, want := range []string{"Talks resume today. [[1]](https://apnews.com/a)", "**Sources**", "1. [Talks (resume) | AP](https://apnews.com/a)"} {
		if !strings.Contains(md, want) {
			t.Errorf("the exported file lacks %q:\n%s", want, md)
		}
	}
	js := g.doAsSession(g.sess, http.MethodGet, at+"/export?format=json", nil).Body.String()
	if !strings.Contains(js, `"url":"https://apnews.com/a"`) || strings.Contains(js, "search_suggestions") {
		t.Errorf("json export: %s", js)
	}
	var share chatShareView
	decodeInto(t, g.doAsSession(g.sess, http.MethodPost, at+"/shares", nil), &share)
	var shared chatExport
	decodeInto(t, g.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/shared/"+share.ID, nil), &shared)
	last := shared.Messages[len(shared.Messages)-1]
	if len(last.Sources) != 1 || last.SearchSuggestions == "" || !strings.Contains(last.Content, "[[1]](") {
		t.Errorf("shared: %+v", last)
	}
}

func TestSearchCostFromThePublishedPrice(t *testing.T) {
	two := adapter.Usage{ToolCalls: map[string]int64{adapter.ToolWebSearch: 2}}
	if n, nano, line := searchCost(two, usage.Rates{}, nil, 10_000_000); n != 2 || nano != 20_000_000 || line != store.SearchLineProvider {
		t.Errorf("%d searches cost %d (%s)", n, nano, line)
	}
	// What the adapter read from the response comes first.
	two.ToolFeeNano = 14_000_000
	if _, nano, _ := searchCost(two, usage.Rates{}, nil, 10_000_000); nano != 14_000_000 {
		t.Errorf("cost %d", nano)
	}
	if _, nano, line := searchCost(adapter.Usage{}, usage.Rates{}, nil, 10_000_000); nano != 0 || line != "" {
		t.Errorf("no search: %d (%s)", nano, line)
	}
}

// A provider that opens the pages it finds gets no page reader from Janus. When
// the pool moves on to a model that Janus searches for, that model has one.
func TestNextPoolMemberGetsThePageReader(t *testing.T) {
	g := newSearchRig(t)
	g.managed("pool", g.self, g.plain)
	g.selfDown = true
	_, calls := g.ask("pool", "What is new?")
	moved := false
	for i, c := range calls {
		if i == 0 && (c.host != "self" || c.reader) {
			t.Errorf("the first model asked opens pages itself, but the request was %+v", c)
		}
		if c.host == "plain" && c.janus {
			moved = true
			if !c.reader {
				t.Errorf("call %d: Janus's search without the page reader", i+1)
			}
		}
	}
	if !moved {
		t.Fatalf("the pool did not move on: %+v", calls)
	}
}
