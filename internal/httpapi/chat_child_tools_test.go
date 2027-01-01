package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/websearch"
)

// X search and the provider's own page reader follow the same switch of a
// child's age range as the provider's web search. On
// SQLite, and on PostgreSQL when JANUS_ROLLUP_TEST_DATABASE_URL is set.

// asked is which tools a request carried, by type or function name.
func (c searchCall) asked() (hosted, functions []string) {
	var in struct {
		Tools []struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.Unmarshal([]byte(c.prompt), &in)
	for _, t := range in.Tools {
		if t.Type == "function" {
			functions = append(functions, t.Name+t.Function.Name)
		} else {
			hosted = append(hosted, t.Type)
		}
	}
	slices.Sort(hosted)
	return hosted, functions
}

// readsAll lets the provider of "self" run everything a provider can.
func (g *searchRig) readsAll() {
	for host, runs := range adapter.HostedToolHosts {
		if host == "127.0.0.1" {
			runs[store.ChatToolXSearch], runs[store.ChatToolWebFetch], runs[store.ChatToolCode] = true, true, true
		}
	}
}

// providerTools returns a check of what a chat's requests carry, and what the
// tray lists: what the provider runs, or Janus's page reader.
func (g *searchRig) providerTools(t *testing.T) func(when, model string, provider, reader bool) {
	const link = "What does https://example.com/page say?"
	return func(when, model string, provider, reader bool) {
		t.Helper()
		_, calls := g.ask(model, link)
		direct := model == "self"
		for _, c := range calls {
			hosted, functions := c.asked()
			for _, tool := range []string{store.ChatToolXSearch, store.ChatToolWebFetch} {
				if got := slices.Contains(hosted, tool); got != (provider && direct) {
					t.Errorf("%s, %s: the provider's %s in the request: %v", when, model, tool, got)
				}
			}
			if !provider && slices.Contains(hosted, store.ChatToolWebSearch) {
				t.Errorf("%s, %s: the provider was asked to search, and it opens pages then", when, model)
			}
			if got := strings.Contains(c.prompt, "X (Twitter) search"); got != (provider && direct) {
				t.Errorf("%s, %s: the model is told that it can search X: %v", when, model, got)
			}
			if direct && !slices.Contains(hosted, "code_interpreter") {
				t.Errorf("%s, %s: run code is gone (%v)", when, model, hosted)
			}
			if got := slices.Contains(functions, chatReadPageTool); got != (reader && (!direct || !provider)) {
				t.Errorf("%s, %s: Janus's page reader in the request: %v (%v)", when, model, got, functions)
			}
		}
		row := g.catalog().model(model)
		if got := slices.Contains(row.Tools, store.ChatToolXSearch); got != (provider && direct) {
			t.Errorf("%s, %s: the tray lists X search: %v", when, model, got)
		}
		if !slices.Contains(append(slices.Clone(row.Tools), row.Assist...), store.ChatToolWebFetch) {
			t.Errorf("%s, %s: the tray does not list reading pages", when, model)
		}
		if got := slices.Contains(row.Tools, store.ChatToolWebFetch); got != (provider && direct) {
			t.Errorf("%s, %s: the tray says the provider reads pages: %v", when, model, got)
		}
	}
}

func TestChildProviderToolsFollowTheAgeRange(t *testing.T) {
	g := newSearchRig(t)
	g.readsAll()
	g.managed("alias", g.self)
	g.managed("pool", g.self, g.plain)
	g.router("auto/search")
	m := g.familyModel(t, newFamilyDecider(t))
	me := func(id string) map[string]string {
		return map[string]string{"scope_type": "user", "profile_id": id, "scope_id": g.user.ID}
	}
	const link = "What does https://example.com/page say?"
	expect := g.providerTools(t)
	every := func(when string, provider bool) {
		t.Helper()
		for _, model := range searchingModels {
			expect(when, model, provider, true)
		}
	}
	every("an adult", true)

	ranges := []map[string]any{childRange("cs_yes", map[string]any{"provider_search": true}), childRange("cs_no", map[string]any{"provider_search": false}), childRange("cs_new", nil)}
	g.child(m, ranges, me("cs_new"))
	every("a child, nothing chosen", false)
	g.child(m, ranges, me("cs_no"))
	expect("a child, not allowed", "self", false, true)
	g.child(m, ranges, me("cs_yes"))
	every("a child, allowed", true)

	// The administrator's switch covers the same three and wins.
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
	expect("a child, allowed, but nobody is", "self", false, true)
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = true })

	// In two groups both have to allow it.
	var teams []string
	for _, name := range []string{"one", "two"} {
		team, err := g.store.CreateTeam(context.Background(), name, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := g.store.AddTeamMember(context.Background(), team.ID, g.user.ID, "member", "manual", ""); err != nil {
			t.Fatal(err)
		}
		teams = append(teams, team.ID)
	}
	group := func(i int, id string) map[string]string {
		return map[string]string{"scope_type": "team", "profile_id": id, "scope_id": teams[i]}
	}
	g.child(m, ranges, group(0, "cs_yes"), group(1, "cs_no"))
	expect("a child, one of two groups does not allow it", "self", false, true)
	g.child(m, ranges, group(0, "cs_yes"), group(1, "cs_yes"))
	expect("a child, both groups allow it", "self", true, true)

	// Reading pages turned off for everyone gives a child no reader at all.
	g.child(m, ranges, me("cs_no"))
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolWebFetch} })
	_, calls := g.ask("self", link)
	if hosted, functions := calls[0].asked(); slices.Contains(hosted, store.ChatToolWebFetch) || slices.Contains(functions, chatReadPageTool) {
		t.Errorf("reading pages is off: %v %v", hosted, functions)
	}
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{} })

	// Nobody can say whether this is a child: not allowed.
	g.child(m, ranges)
	if _, err := g.store.DB().ExecContext(context.Background(), `ALTER TABLE secgw_family_assignment RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	g.forget()
	if got := chatWithoutUnread([]string{store.ChatToolXSearch, store.ChatToolWebFetch, store.ChatToolCode}, g.server.chatSearchMustBeRead(context.Background(), g.user)); !slices.Equal(got, []string{store.ChatToolCode}) {
		t.Errorf("Child Safety cannot be read: %v", got)
	}
	if a := g.server.chatAssistWith(context.Background(), g.user, nil, "self", false, func(string) bool { return false }); !a.ReadPage {
		t.Error("Child Safety cannot be read, and Janus does not read pages")
	}
}

// The gateway takes the tools out whatever the chat asked for, for instance
// when the age range changed while the reply was made.
func TestChildProviderToolsAreTakenOutByTheGateway(t *testing.T) {
	g := newSearchRig(t)
	g.readsAll()
	ctx := context.Background()
	model, err := g.store.ModelByID(ctx, g.self.id)
	if err != nil {
		t.Fatal(err)
	}
	up, err := g.store.UpstreamByID(ctx, g.self.up)
	if err != nil {
		t.Fatal(err)
	}
	tools := func(body []byte) string {
		hosted, functions := searchCall{prompt: string(body)}.asked()
		return strings.Join(append(hosted, functions...), " ")
	}
	place := func(body string, mustRead bool) string {
		return tools(g.server.placeChatSearch(&chatSearchTurn{}, []byte(body), up, model, "", mustRead))
	}
	const all = `{"messages":[],"tools":[{"type":"x_search"},{"type":"web_fetch"},{"type":"code_execution"}]}`
	if got := place(all, true); got != "code_execution read_page" {
		t.Errorf("a child's request went out with %q", got)
	}
	if got := place(all, false); got != "code_execution web_fetch x_search" {
		t.Errorf("another person's request went out with %q", got)
	}
	if got := place(`{"messages":[],"tools":[{"type":"x_search"}]}`, true); got != "" {
		t.Errorf("X search only: %q", got)
	}
	if got := place(`{"messages":[],"tools":[{"type":"web_fetch"},{"type":"function","function":{"name":"read_page"}}]}`, true); got != "read_page" {
		t.Errorf("with Janus's reader there already: %q", got)
	}
}

// The page a child's model asks for is opened by Janus, and checked.
func TestChildPageIsReadAndJudgedByJanus(t *testing.T) {
	g := newSearchRig(t)
	g.readsAll()
	read := chatFetchPage
	t.Cleanup(func() { chatFetchPage = read })
	var opened []string
	chatFetchPage = func(_ context.Context, address string) (*websearch.Page, error) {
		opened = append(opened, address)
		return &websearch.Page{URL: address, Title: "Otters", Text: "Otters hold hands while they sleep."}, nil
	}
	m := g.familyModel(t, newFamilyDecider(t))
	g.child(m, []map[string]any{childRange("cs_no", nil)}, map[string]string{"scope_type": "user", "profile_id": "cs_no", "scope_id": g.user.ID})
	g.sse = "data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read_page\"}}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read_page\",\"arguments\":\"{\\\"url\\\":\\\"https://example.com/otters\\\"}\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}}\n\n"
	done, calls := g.ask("self", "What does https://example.com/otters say?")
	if len(opened) == 0 || opened[0] != "https://example.com/otters" {
		t.Fatalf("Janus opened %v (%v, %d requests)", opened, done, len(calls))
	}
	if last := calls[len(calls)-1].prompt; !strings.Contains(last, "Otters hold hands") {
		t.Errorf("the model did not get the page: %.400s", last)
	}
	if rec := g.doAsSession(g.sess, http.MethodGet, "/api/v1/admin/child-safety", nil); !strings.Contains(rec.Body.String(), `"others":true`) {
		t.Error("the page is not told that the switch decides about more than web search")
	}
}
