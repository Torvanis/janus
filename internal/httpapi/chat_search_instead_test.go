package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/websearch"
)

// Janus in place of a provider's own tools: for everybody when the
// administrator says so, for one reply when the provider refuses to search, and
// deep research, which always searches. On SQLite, and on PostgreSQL when
// JANUS_ROLLUP_TEST_DATABASE_URL is set.

// The administrator's switch covers web search, X search and the provider's
// page reader, for everybody. The person's own is about web search only.
func TestChatProviderToolsFollowTheAdministratorsSwitch(t *testing.T) {
	g := newSearchRig(t)
	g.readsAll()
	g.managed("alias", g.self)
	g.managed("pool", g.self, g.plain)
	g.router("auto/search")
	expect := g.providerTools(t)
	every := func(when string, provider bool) {
		t.Helper()
		for _, model := range searchingModels {
			expect(when, model, provider, true)
		}
	}
	every("on, as it is by default", true)
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
	every("off", false)
	// Reading pages turned off stays off: Janus does not read them instead.
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolWebFetch} })
	_, calls := g.ask("self", "What does https://example.com/page say?")
	if hosted, functions := calls[0].asked(); slices.Contains(hosted, store.ChatToolWebFetch) || slices.Contains(functions, chatReadPageTool) {
		t.Errorf("reading pages is off: %v %v", hosted, functions)
	}
	// Nor does it need web search to be on: the reader is Janus's all the same.
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolWebSearch} })
	_, calls = g.ask("self", "What does https://example.com/page say?")
	if hosted, functions := calls[0].asked(); slices.Contains(hosted, store.ChatToolWebFetch) || slices.Contains(hosted, store.ChatToolXSearch) || !slices.Contains(functions, chatReadPageTool) {
		t.Errorf("web search is off: %v %v", hosted, functions)
	}
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff, c.ProviderSearch = []string{}, true })
	every("on again", true)

	g.person(false)
	_, calls = g.ask("self", "What does https://example.com/page say?")
	hosted, _ := calls[0].asked()
	if slices.Contains(hosted, store.ChatToolWebSearch) || !slices.Contains(hosted, store.ChatToolXSearch) || !slices.Contains(hosted, store.ChatToolWebFetch) {
		t.Errorf("the person's switch: %v", hosted)
	}
}

// The switch is turned off while a reply is made: Janus's reader takes over in
// it for people whom no check covers, too.
func TestChatPageReaderTurnedOffDuringAReply(t *testing.T) {
	g := newSearchRig(t)
	g.readsAll()
	read := chatFetchPage
	t.Cleanup(func() { chatFetchPage = read })
	opened := 0
	chatFetchPage = func(_ context.Context, address string) (*websearch.Page, error) {
		opened++
		return &websearch.Page{URL: address, Title: "Otters", Text: "Otters hold hands while they sleep."}, nil
	}
	call := func(name, args string) string {
		return `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"` + name + `"}}` + "\n\n" +
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"` + name + `","arguments":` + citeJSON(args) + `}}` + "\n\n" + citedEnd
	}
	var requests []searchCall
	up := repointUpstream(t, g.harness, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, searchCall{prompt: string(raw)})
		w.Header().Set("Content-Type", "text/event-stream")
		sse := citedText("Otters hold hands.") + citedEnd
		switch len(requests) {
		case 1:
			g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
			sse = call(store.ChatToolFile, `{"filename":"otters.txt","content":"x"}`)
		case 2:
			sse = call(chatReadPageTool, `{"url":"https://example.com/otters"}`)
		}
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			// Without provider tools Janus asks the ordinary way.
			sse = searchAnswers
			if len(requests) == 2 {
				sse = strings.NewReplacer("web_search", chatReadPageTool, "query", "url", "news", "https://example.com/otters").Replace(searchAsksJanus)
			}
		}
		_, _ = w.Write([]byte(sse))
	})
	adapterHost(t, up.URL)
	g.at(g.self, up.URL+"/v1")
	g.forget()

	conv := chatConversationFor(t, g.harness, g.sess, "self")
	s := chatSend(t, g.harness, g.sess, conv, map[string]any{"content": "What does https://example.com/otters say?"})
	_, done := chatEvents(t, g.harness, g.sess, s["run_id"].(string), "")
	if len(requests) != 3 {
		t.Fatalf("%d requests: %v", len(requests), done)
	}
	if hosted, functions := requests[0].asked(); !slices.Contains(hosted, store.ChatToolWebFetch) || slices.Contains(functions, chatReadPageTool) {
		t.Errorf("the first request offered %v and %v", hosted, functions)
	}
	if hosted, functions := requests[1].asked(); slices.Contains(hosted, store.ChatToolWebFetch) || !slices.Contains(functions, chatReadPageTool) {
		t.Errorf("the second request offered %v and %v", hosted, functions)
	}
	if opened != 1 || !strings.Contains(requests[2].prompt, "Otters hold hands while") || done["status"] != store.ChatStatusComplete {
		t.Errorf("opened %d pages; %v", opened, done)
	}
}

const refusesSearch = "Tool 'web_search_preview' is not supported with self."

// rowsOf are the request-log rows of a reply.
func (g *searchRig) rowsOf(messageID string) []*store.UsageEvent {
	g.t.Helper()
	all, _, err := g.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true})
	if err != nil {
		g.t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(e *store.UsageEvent) bool { return e.ChatMessageID != messageID })
}

// A provider refuses to search: Janus searches in the same reply, once, and
// says so. Nothing is billed twice.
func TestChatJanusSearchesWhenTheProviderRefuses(t *testing.T) {
	g := newSearchRig(t)
	g.managed("alias", g.self)
	g.refuse = refusesSearch
	done, calls := g.ask("alias", "What is new?")
	// Refused, Janus's search offered, the answer.
	if done["status"] != store.ChatStatusComplete || done["content"] != "Done." || done["error_code"] != nil && done["error_code"] != "" {
		t.Fatalf("%v", done)
	}
	if len(calls) != 3 || !calls[0].hosted || calls[1].hosted || !calls[1].janus || calls[2].hosted || g.searched != 1 {
		t.Fatalf("%d searches, requests %+v", g.searched, calls)
	}
	act := done["activity"].([]any)
	if len(act) != 1 || act[0].(map[string]any)["by"] != chatSearchByJanus || act[0].(map[string]any)["instead_of"] != searcher {
		t.Errorf("activity %v", act)
	}
	id, _ := done["id"].(string)
	rows := g.rowsOf(id)
	requests := 0
	var cost, searches, in int64
	for _, e := range rows {
		in, cost = in+e.TokensIn, cost+e.CostNano
		if !e.ChatSubcall {
			requests++
		}
		if e.BillingDetail != nil {
			searches += e.BillingDetail.Searches
		}
		if e.HTTPStatus == http.StatusBadRequest && (e.CostNano != 0 || e.TokensIn+e.TokensOut != 0) {
			t.Errorf("the refused request is billed: %+v", e)
		}
	}
	m, err := g.store.ChatMessage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || requests != 1 || searches != 0 || m.CostNano != cost || m.TokensIn != in || m.ServedModel != "self" {
		t.Errorf("%d rows, %d requests, %d provider searches, cost %d and %d, tokens %d and %d, served by %q", len(rows), requests, searches, m.CostNano, cost, m.TokensIn, in, m.ServedModel)
	}

	// It is remembered: the next message is not refused first, and is no
	// longer an exception.
	done = g.expect("the next message", "alias", chatSearchByJanus)
	if act := done["activity"].([]any)[0].(map[string]any); act["instead_of"] != nil {
		t.Errorf("activity %v", act)
	}
}

// What Janus may not do it does not do instead.
func TestChatJanusDoesNotSearchInsteadWhenItMayNot(t *testing.T) {
	for name, prepare := range map[string]func(*searchRig){
		"not set up": func(g *searchRig) { g.admin(func(c *store.ChatAdminSettings) { c.Search.Enabled = false }) },
		"not working": func(g *searchRig) {
			_, _ = g.store.DB().Exec(`INSERT INTO failed_check (name, failures) VALUES ('` + store.ChatSearchCheck + `', 3)`)
		},
		"the model takes no function tools": (*searchRig).refuseTools,
	} {
		t.Run(name, func(t *testing.T) {
			g := newSearchRig(t)
			g.refuse = refusesSearch
			prepare(g)
			done, calls := g.ask("self", "What is new?")
			msg, _ := done["error_message"].(string)
			if done["error_code"] != chatSearchRefusedCode || !strings.Contains(msg, "Nothing was searched") || strings.Contains(msg, "Janus will") || g.searched != 0 || len(calls) > 2 {
				t.Errorf("%v after %d requests and %d searches", done, len(calls), g.searched)
			}
		})
	}
}

// refuseTools puts "self" at a provider that also refuses function tools.
func (g *searchRig) refuseTools() {
	g.t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		g.serve(rec, r)
		g.mu.Lock()
		last := g.got[len(g.got)-1]
		g.mu.Unlock()
		if last.janus {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model does not support tools."}}`))
			return
		}
		w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	g.t.Cleanup(srv.Close)
	g.at(g.self, srv.URL+"/self/v1")
}

// The thinking effort is raised first, as ever. Only when there is no higher
// one does Janus search, and nothing is remembered about the model.
func TestChatJanusSearchesWhenNoEffortIsHighEnough(t *testing.T) {
	g := newSearchRig(t)
	g.refuse = "The following tools cannot be used with reasoning.effort 'max': web_search."
	if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"reasoning_effort": "max"}); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	done := g.refusedThenJanus("self")
	if notes, _ := done["notes"].(map[string]any); notes["reasoning_adjustment"] != nil {
		t.Errorf("the answer was made with the person's thinking level: %v", notes)
	}
	if g.server.searchRefused(g.self.id) {
		t.Error("the model counts as one that cannot search")
	}
}

// refusedThenJanus asks a model whose provider refuses to search, and checks
// that Janus did.
func (g *searchRig) refusedThenJanus(model string) map[string]any {
	g.t.Helper()
	done, calls := g.ask(model, "What is new?")
	for i := range calls {
		calls[i].prompt = ""
	}
	// Asked, asked with more effort where there is more, then Janus's search
	// offered, and the answer.
	n := len(calls)
	if done["status"] != store.ChatStatusComplete || searchedBy(done) != chatSearchByJanus || n < 3 || n > 4 || !calls[0].hosted || calls[n-2].hosted || calls[n-1].hosted || g.searched != 1 {
		g.t.Errorf("%v, %d searches, %+v", done, g.searched, calls)
	}
	return done
}

// A child whose provider may search: what Janus finds in its place is checked
// like everything Janus finds for a child.
func TestChatSearchInsteadIsJudgedForAChild(t *testing.T) {
	g := newSearchRig(t)
	decider := newFamilyDecider(t)
	m := g.familyModel(t, decider)
	g.child(m, []map[string]any{childRange("cs_yes", map[string]any{"provider_search": true})}, map[string]string{"scope_type": "user", "profile_id": "cs_yes", "scope_id": g.user.ID})
	g.refuse = refusesSearch
	g.refusedThenJanus("self")
	decider.mu.Lock()
	defer decider.mu.Unlock()
	if !slices.ContainsFunc(decider.states, func(p string) bool { return strings.Contains(p, "Janus found it") }) {
		t.Error("what Janus found was not judged")
	}
}

// Choosing deep research is choosing search: the person's own switches do not
// keep it from searching, and stay as they are.
func TestChatDeepResearchSearchesWhateverThePersonTurnedOff(t *testing.T) {
	for name, c := range map[string]struct {
		off   map[string]any
		janus bool // Janus's search is set up
		by    string
	}{
		"provider's search off, only the provider can": {map[string]any{"provider_search": false}, false, searcher},
		"provider's search off, Janus can":             {map[string]any{"provider_search": false}, true, chatSearchByJanus},
		"web search off":                               {map[string]any{"tools_off": []string{store.ChatToolWebSearch}}, true, searcher},
		"web search off, only the provider can":        {map[string]any{"tools_off": []string{store.ChatToolWebSearch}}, false, searcher},
		"both off":                                     {map[string]any{"provider_search": false, "tools_off": []string{store.ChatToolWebSearch}}, false, searcher},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSearchRig(t)
			g.admin(func(a *store.ChatAdminSettings) { a.Search.Enabled = c.janus })
			if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", c.off); rec.Code != http.StatusOK {
				t.Fatal(rec.Body)
			}
			before := g.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/settings", nil).Body.String()
			if !g.catalog().model("self").Research {
				t.Error("deep research is not offered")
			}
			conv := chatConversationFor(t, g.harness, g.sess, "self")
			sent := chatSend(t, g.harness, g.sess, conv, map[string]any{"content": "What is new?", "research": true})
			_, done := chatEvents(t, g.harness, g.sess, sent["run_id"].(string), "")
			if done["status"] != store.ChatStatusComplete || searchedBy(done) != c.by {
				t.Errorf("%q searched, want %q: %v", searchedBy(done), c.by, done)
			}
			if after := g.doAsSession(g.sess, http.MethodGet, "/api/v1/chat/settings", nil).Body.String(); after != before {
				t.Errorf("the settings changed: %s", after)
			}
			// The next message is an ordinary one again.
			_, calls := g.ask("self", "What is new?")
			if off, _ := c.off["tools_off"].([]string); len(off) > 0 && (calls[0].hosted || calls[0].janus) {
				t.Errorf("web search is off: %+v", calls[0])
			}
		})
	}
}

// Where nothing may search, deep research is not offered, and both the page and
// the refusal say why.
func TestChatDeepResearchSaysWhyNothingMaySearch(t *testing.T) {
	g := newSearchRig(t)
	conv := chatConversationFor(t, g.harness, g.sess, "self")
	see := func(when, why, says string) {
		t.Helper()
		seen := g.catalog()
		if seen.model("self").Research != (why == "") || seen.Unavailable["research"] != why {
			t.Errorf("%s: offered %v, reason %q, want %q", when, seen.model("self").Research, seen.Unavailable["research"], why)
		}
		if why == "" {
			return
		}
		rec := g.doAsSession(g.sess, http.MethodPost, "/api/v1/chat/conversations/"+conv+"/messages", map[string]any{"content": "What is new?", "research": true})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), says) {
			t.Errorf("%s: %d %s", when, rec.Code, rec.Body)
		}
	}
	see("everything on", "", "")
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff = []string{store.ChatToolWebSearch} })
	see("web search off for everyone", chatSearchOff, "your administrator turned web search off")
	g.admin(func(c *store.ChatAdminSettings) { c.ToolsOff, c.ProviderSearch, c.Search.Enabled = nil, false, false })
	see("no provider's search, and none of Janus's", chatSearchNone, "Janus's web search is not set up")
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = true })
	see("the provider's again", "", "")
	g.child(g.familyModel(t, newFamilyDecider(t)), []map[string]any{childRange("cs_no", nil)}, map[string]string{"scope_type": "user", "profile_id": "cs_no", "scope_id": g.user.ID})
	see("a child", chatSearchNone, "Janus's web search is not set up")
}

// What a refused search leaves behind when a price per request, a mandatory
// policy and a team's policy are in force. The refused request costs nothing
// and the answered ones their price, once each; what Janus finds is judged by
// the policies combined, and recorded once, on the request that answered. The
// question went to the provider twice, and both requests say what is in it.
func TestChatSearchInsteadIsBilledAndRecordedOnce(t *testing.T) {
	g := newSearchRig(t)
	g.priced("self", perRequest)
	ctx := context.Background()
	guard := promptGuardFor(t, g.harness, "janus found it").ID
	injection := func(mode string) store.SecgwCheck {
		return store.SecgwCheck{Kind: store.SecgwCheckPromptInjection, Enabled: true, Mode: mode, Fail: store.SecgwFailClosed, Direction: store.SecgwDirectionIngress, ClassifierModelID: guard}
	}
	org := g.secgwPolicy(t, store.SecgwPolicy{Name: "Watch", Enabled: true, Mandatory: true, Checks: []store.SecgwCheck{injection(store.SecgwModeObserve),
		{Kind: store.SecgwCheckPII, Enabled: true, Mode: store.SecgwModeObserve, Direction: store.SecgwDirectionBoth}}})
	group, err := g.store.CreateGroup(ctx, "research")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.store.SetGroupMembers(ctx, group.ID, []string{g.user.ID}); err != nil {
		t.Fatal(err)
	}
	team := &store.SecgwPolicy{Name: "Research", Enabled: true, Checks: []store.SecgwCheck{injection(store.SecgwModeBlock)}}
	if err := g.store.CreateSecgwPolicy(ctx, team); err != nil {
		t.Fatal(err)
	}
	if err := g.store.CreateSecgwBinding(ctx, &store.SecgwBinding{PolicyID: team.ID, ScopeType: store.SecgwScopeGroup, ScopeID: group.ID}); err != nil {
		t.Fatal(err)
	}
	g.forget()
	g.refuse = refusesSearch

	done, calls := g.ask("self", mailText)
	if done["status"] != store.ChatStatusComplete || len(calls) != 3 || !hasWithheld(done) || strings.Contains(calls[2].prompt, "Janus found it") {
		t.Fatalf("%d requests: %v", len(calls), done)
	}
	id, _ := done["id"].(string)
	m, err := g.store.ChatMessage(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var fees, answered int64
	for _, e := range g.rowsOf(id) {
		if e.HTTPStatus != http.StatusOK {
			if e.CostNano != 0 || e.RequestID == m.RequestID {
				t.Errorf("the refused request: %+v", e)
			}
			continue
		}
		answered++
		if e.BillingDetail == nil || e.BillingDetail.Requests != 1 {
			t.Fatalf("an answered request without its price: %+v", e)
		}
		fees += e.BillingDetail.RequestCostNano
	}
	if answered != 2 || fees != 2*perRequest || m.CostNano != fees {
		t.Errorf("%d requests answered, their prices %d, the reply shows %d", answered, fees, m.CostNano)
	}

	g.waitForViolations(t, 3)
	g.server.pending.Wait(context.Background())
	vs, err := g.store.ListSecgwViolations(ctx, store.SecgwViolationFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, v := range vs {
		found[v.Kind+" "+v.Direction+" "+v.Action]++
		if v.RequestID == m.RequestID {
			found["on the answer"]++
		}
		if want := map[string]string{string(store.SecgwCheckPII): org.ID, string(store.SecgwCheckPromptInjection): team.ID}[v.Kind]; v.PolicyID != want {
			t.Errorf("%s belongs to %q, want %q", v.Kind, v.PolicyID, want)
		}
	}
	if len(vs) != 3 || found["pii ingress observed"] != 2 || found["prompt_injection tool_output blocked"] != 1 || found["on the answer"] != 2 {
		t.Errorf("recorded: %v", found)
	}
}

// priced gives an engine's model a price per request and nothing else.
func (g *searchRig) priced(model string, nano int64) {
	g.t.Helper()
	models, err := g.store.ModelsByName(context.Background(), model)
	if err != nil || len(models) != 1 {
		g.t.Fatal(len(models), err)
	}
	patchModel(g.t, g.harness, models[0].ID, map[string]any{"price_lines": map[string]any{usage.LineRequest: usage.USD(nano)}})
	g.forget()
}
