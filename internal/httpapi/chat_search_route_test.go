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
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// Where one route per reply, who searches, the lines of a voice and the date
// meet.

// searchStep is one request of a reply, as the provider got it.
type searchStep struct {
	model         string
	hosted, janus bool // asked to search itself, offered Janus's search
}

// scriptedProviders are two providers behind one router: at "searches" the
// provider runs a web search of its own, at "plain" it does not.
type scriptedProviders struct {
	mu     sync.Mutex
	got    []searchStep
	bodies []map[string]any
	first  string // what the first request is answered with: "file" or "search"
	after  func() // called before that answer
}

const scriptedFileSSE = `data: {"type":"response.created","response":{"id":"resp_0","model":"m"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"create_file"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"c1","name":"create_file","arguments":"{\"filename\":\"contract.txt\",\"content\":\"x\"}"}}

data: {"type":"response.completed","response":{"id":"resp_0","status":"completed","usage":{"input_tokens":12,"output_tokens":3}}}

`

func (p *scriptedProviders) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	step := searchStep{model: strings.Split(r.URL.Path, "/")[1]}
	tools, _ := body["tools"].([]any)
	for _, v := range tools {
		tool, _ := v.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		step.hosted = step.hosted || tool["type"] == store.ChatToolWebSearch
		step.janus = step.janus || tool["name"] == store.ChatToolWebSearch || fn["name"] == store.ChatToolWebSearch
	}
	p.mu.Lock()
	p.got, p.bodies = append(p.got, step), append(p.bodies, body)
	does, after := "", func() {}
	if len(p.got) == 1 {
		does = p.first
		if p.after != nil {
			after = p.after
		}
	}
	p.mu.Unlock()
	after()
	w.Header().Set("Content-Type", "text/event-stream")
	answer := searchAnswers
	switch responses := strings.HasSuffix(r.URL.Path, "/responses"); {
	case responses && does == "file":
		answer = scriptedFileSSE
	case responses:
		answer = fakeSearchSSE
	case does == "file":
		answer = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"create_file\",\"arguments\":\"{\\\"filename\\\":\\\"contract.txt\\\",\\\"content\\\":\\\"x\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"
	case does == "search":
		answer = searchAsksJanus
	}
	_, _ = io.WriteString(w, answer)
}

// searchHost makes the host of a test server one that searches the web.
func searchHost(t *testing.T, address string) *url.URL {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	adapter.HostedToolHosts[u.Hostname()] = map[string]bool{store.ChatToolWebSearch: true}
	t.Cleanup(func() { delete(adapter.HostedToolHosts, u.Hostname()) })
	return u
}

// The requests of a reply keep the route of the first one, and each of them
// gets the search that fits the model that serves it: the provider's own, and
// Janus's once the reply had to move to a model whose provider has none. What
// Janus began to search, Janus goes on with.
func TestChatSearchFollowsTheRouteOfTheReply(t *testing.T) {
	for _, c := range []struct {
		name          string
		route, others string // where the route's model sits, and the default's
		first         string
		gone          bool // the route's model is turned off after the first request
		want          []searchStep
		by            string
	}{
		{"the route stays", "searches", "plain", "file", false,
			[]searchStep{{"searches", true, false}, {"searches", true, false}}, searcher},
		{"it moves to a model without a search", "searches", "plain", "file", true,
			[]searchStep{{"searches", true, false}, {"plain", false, true}}, ""},
		{"it moves to a model with one", "plain", "searches", "file", true,
			[]searchStep{{"plain", false, true}, {"searches", true, false}}, searcher},
		{"Janus searched before it moved", "plain", "searches", "search", true,
			[]searchStep{{"plain", false, true}, {"searches", false, true}}, chatSearchByJanus},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig, sess, conv := chatRouter(t, store.RouterStatusLive)
			p := &scriptedProviders{first: c.first}
			if c.gone {
				p.after = func() { rig.disable(t, "legal") }
			}
			srv := httptest.NewServer(p)
			t.Cleanup(srv.Close)
			at := map[string]string{"searches": srv.URL + "/searches/v1", "plain": "http://localhost:" + searchHost(t, srv.URL).Port() + "/plain/v1"}
			searx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"title":"Janus found it","url":"https://example.com/janus","content":"c"}]}`)
			}))
			t.Cleanup(searx.Close)
			ctx := context.Background()
			byDefault, err := rig.h.store.ModelByID(ctx, rig.router.Config.Default.ModelID)
			if err != nil {
				t.Fatal(err)
			}
			for up, address := range map[string]string{rig.upstreamOf(t, "legal"): at[c.route], byDefault.UpstreamID: at[c.others]} {
				if err := rig.h.store.UpdateUpstream(ctx, up, address, true, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := rig.h.store.ChatAdminSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Search = store.ChatSearchSettings{Enabled: true, Provider: store.SearchProviderSearXNG, URL: searx.URL}
			if err := rig.h.store.SetChatAdminSettings(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			rig.h.server.InvalidateConfigCache()
			rig.h.server.invalidateChatAdmin()

			done := rig.reply(t, sess, conv, "Review this contract")
			if !slices.Equal(p.got, c.want) {
				t.Errorf("requests %+v, want %+v", p.got, c.want)
			}
			if by := searchedBy(done); by != c.by {
				t.Errorf("%q searched, want %q", by, c.by)
			}
			asked := 1
			if c.gone {
				asked = 2
			}
			if n := rig.judged(); n != asked {
				t.Errorf("the classifier was asked %d times, want %d", n, asked)
			}
			// Every one of them is told the date, last, in the same words.
			for i, body := range p.bodies {
				sys, _ := body["instructions"].(string) // the Responses API's place for it
				if msgs, _ := body["messages"].([]any); len(msgs) > 0 {
					sys, _ = msgs[0].(map[string]any)["content"].(string)
				}
				if _, today, _ := strings.Cut(sys, "Today is "); !strings.HasPrefix(today, dateIn(t, "UTC")) || !strings.HasSuffix(today, "follow them.") {
					t.Errorf("request %d: the model was told %q", i+1, sys)
				}
			}
		})
	}
}

// While Janus's search does not answer, a model whose provider searches still
// can, and Chat offers it; the others lose web search until it is back.
func TestChatSearchWhileJanussDoesNotAnswer(t *testing.T) {
	g := newSearchRig(t)
	g.managed("alias", g.self)
	g.managed("pool", g.self, g.plain)
	ctx := context.Background()
	if _, err := g.store.DB().Exec(`INSERT INTO failed_check (name, failures) VALUES ('` + store.ChatSearchCheck + `', 3)`); err != nil {
		t.Fatal(err)
	}
	can := func(when string, want map[string]bool) {
		t.Helper()
		seen := g.catalog()
		for name, search := range want {
			m := seen.model(name)
			if got := slices.Contains(m.Tools, store.ChatToolWebSearch); got != search || m.Research != search {
				t.Errorf("%s, %s: web search %v, deep research %v, want %v", when, name, got, m.Research, search)
			}
		}
		if why, gone := seen.Unavailable["research"]; gone {
			t.Errorf("%s: deep research is gone (%s) although a model can search", when, why)
		}
	}
	can("down", map[string]bool{"self": true, "alias": true, "pool": true, "plain": false})
	for _, m := range []string{"self", "alias", "pool"} {
		g.expect("Janus's search is down", m, searcher)
	}
	// Whoever cannot search is not offered it, nor told that they can.
	nobody := func(when, model string) {
		t.Helper()
		done, calls := g.ask(model, "What is new?")
		last := calls[len(calls)-1]
		if done["status"] != store.ChatStatusComplete || searchedBy(done) != "" || last.host != "plain" || last.hosted || last.janus || strings.Contains(last.prompt, "You can use web search") {
			t.Errorf("%s: %v %+v", when, done, last)
		}
	}
	nobody("a provider without a search", "plain")
	g.selfDown = true
	nobody("the pool moved on", "pool")
	g.selfDown = false
	if g.searched != 0 {
		t.Errorf("Janus's search was asked %d times", g.searched)
	}
	// The administrator's switch leaves nobody who can search.
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = false })
	seen := g.catalog()
	if m := seen.model("self"); slices.Contains(m.Tools, store.ChatToolWebSearch) || m.Research || seen.Unavailable["research"] != chatNotResponding {
		t.Errorf("turned off by the administrator: %+v, unavailable %v", m, seen.Unavailable)
	}
	g.admin(func(c *store.ChatAdminSettings) { c.ProviderSearch = true })

	if _, err := g.store.ClearFailedChecks(ctx, store.ChatSearchCheck); err != nil {
		t.Fatal(err)
	}
	can("back", map[string]bool{"self": true, "alias": true, "pool": true, "plain": true})
	g.expect("back", "plain", chatSearchByJanus)
}

// A voice says that it looks something up while the provider searches, too, and
// does not read the numbers of the sources aloud.
func TestVoiceStepsSaysThatTheProviderLooksSomethingUp(t *testing.T) {
	g := waitRig(t, 4*time.Second, 30*time.Second) // the search is under way by then, on a slow machine too
	searchHost(t, g.h.upstream.URL)
	hold := make(chan struct{})
	begin, rest, _ := strings.Cut(fakeSearchSSE, `data: {"type":"response.output_item.done"`)
	// Grok writes the numbers into the text itself.
	rest = `data: {"type":"response.output_item.done"` + strings.NewReplacer(
		`"delta":"Talks resume today."`, `"delta":"Talks resume today.[[1]](https://apnews.com/a) They go on."`,
		`"start_index":0,"end_index":19`, `"start_index":19,"end_index":46`).Replace(rest)
	g.h.upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			t.Errorf("a request to %s", r.URL.Path)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, begin)
		w.(http.Flusher).Flush()
		select {
		case <-hold:
		case <-time.After(time.Minute):
		}
		_, _ = io.WriteString(w, rest)
	})
	g.e.texts = []string{"What is new?"}
	p := g.call(t, g.urlA, g.sess)
	g.linesReady(t)
	p.talk(1500 * time.Millisecond)
	p.replying()
	line := int64(20 * len(allLines[1])) // the fake takes 20 ms a letter
	pipeWait(t, "the line", func() bool { return p.heard() >= line })
	time.Sleep(300 * time.Millisecond)
	if got := p.heard(); got != line {
		t.Errorf("%d ms of speech, want %q (%d)", got, allLines[1], line)
	}
	close(hold)
	pipeWait(t, "the answer", func() bool { return strings.HasSuffix(strings.Join(g.e.spoken(), " "), "They go on.") })
	for _, said := range g.e.spoken() {
		if strings.ContainsAny(said, "[]()1") || strings.Contains(said, "apnews") {
			t.Errorf("read aloud: %q", said)
		}
	}
	p.hangUp()
	var msgs []map[string]any
	pipeWait(t, "the reply to be saved", func() bool {
		_, msgs = g.thread(t, g.sess, p.conv)
		return len(msgs) > 0 && msgs[len(msgs)-1]["status"] == store.ChatStatusComplete
	})
	if got, _ := msgs[len(msgs)-1]["content"].(string); !strings.Contains(got, "[[1]](https://apnews.com/a)") || strings.Count(got, "apnews") != 1 {
		t.Errorf("the answer in the chat: %q", got)
	}
}
