package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/store"
)

// The sources of a finished reply, from the provider's stream to what is kept.

type streamCite struct {
	url        string
	start, end int
}

const (
	citedBegin = "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"m\"}}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"web_search_call\",\"status\":\"completed\",\"action\":{\"type\":\"search\",\"query\":\"q\"}}}\n\n"
	citedEnd = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":12,\"output_tokens\":9}}}\n\n"
)

func citedText(text string) string {
	return "data: {\"type\":\"response.output_text.delta\",\"output_index\":1,\"delta\":" + citeJSON(text) + "}\n\n"
}

func citedPlace(c streamCite) string {
	return fmt.Sprintf("data: {\"type\":\"response.output_text.annotation.added\",\"output_index\":1,\"annotation\":{\"type\":\"url_citation\",\"url\":%q,\"title\":\"Harbor news\",\"start_index\":%d,\"end_index\":%d}}\n\n", c.url, c.start, c.end)
}

// citedAnswer is a Responses stream that says text and cites it.
func citedAnswer(text string, cites ...streamCite) string {
	out := citedBegin + citedText(text)
	for _, c := range cites {
		out += citedPlace(c)
	}
	return out + citedEnd
}

func TestChatStoppedOrInterruptedReplyKeepsItsSourceNumbers(t *testing.T) {
	for _, end := range []string{store.ChatStatusStopped, store.ChatStatusInterrupted} {
		t.Run(end, func(t *testing.T) {
			h, sess := chatHarness(t)
			up := repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, citedBegin+citedText("Talks resume today. ")+citedPlace(streamCite{"https://a.example/x", 0, 19})+citedText("And they"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			searchHost(t, up.URL)
			conv := chatConversationFor(t, h, sess, "test-model")
			s := chatSend(t, h, sess, conv, map[string]any{"content": "What is new?"})
			id := s["assistant_message"].(map[string]any)["id"].(string)
			saved := func() (string, string) {
				m, err := h.store.ChatMessage(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return m.Status, h.server.chatDecrypt(m.ContentEnc)
			}
			waitUntil(t, "the text is there", func() bool { _, text := saved(); return strings.HasSuffix(text, "And they") })
			if end == store.ChatStatusStopped {
				if rec := h.doAsSession(sess, http.MethodPost, "/api/v1/chat/runs/"+s["run_id"].(string)+"/stop", nil); rec.Code != http.StatusAccepted {
					t.Fatal(rec.Code)
				}
			} else {
				now, cancel := context.WithCancel(context.Background())
				cancel()
				h.server.FinishChatReplies(now)
			}
			waitUntil(t, "the reply ended", func() bool { return h.server.chatRunsLeft() == 0 })
			if status, text := saved(); status != end || text != "Talks resume today. [[1]](https://a.example/x) And they" {
				t.Errorf("%s: %q", status, text)
			}
		})
	}
}

// waitUntil waits for a state, not for a time.
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

// A redacted question changes nothing in the answer. A redacted answer has
// other places, so it has no numbers.
func TestChatSourceNumbersAndRedaction(t *testing.T) {
	for dir, want := range map[string]string{
		store.SecgwDirectionIngress: "Talks resume today. [[1]](https://a.example/x)",
		store.SecgwDirectionEgress:  "",
	} {
		t.Run(dir, func(t *testing.T) {
			g := newSearchRig(t)
			g.termList(t, "fruit", "", scanTerm)
			g.secgwPolicy(t, termsPolicy("p", store.SecgwModeRedact, dir))
			answer := "Talks resume today."
			if dir == store.SecgwDirectionEgress {
				answer = "A " + scanTerm + " costs more today."
			}
			g.sse = citedAnswer(answer, streamCite{"https://a.example/x", 0, len(answer)})
			done, _ := g.ask("self", "What is new about "+scanTerm+"?")
			got, _ := done["content"].(string)
			if want != "" && got != want {
				t.Errorf("got %q, want %q (notes %v)", got, want, done["notes"])
			}
			if want == "" && (got == "" || strings.Contains(got, scanTerm) || strings.Contains(got, "[[1]]")) {
				t.Errorf("the redacted answer: %q", got)
			}
			if src, _ := done["sources"].([]any); len(src) != 1 {
				t.Errorf("sources %v", done["sources"])
			}
		})
	}
}

// Every page a provider cites is listed. Only https ones become links in the
// text, and an address with a sign-in in it is nothing to click on.
func TestChatSourceListHasEveryCitedPage(t *testing.T) {
	g := newSearchRig(t)
	g.sse = citedAnswer("Talks resume today.", streamCite{"http://a.example/x", 0, 19}, streamCite{"https://bank.example@evil.example/", 0, 19})
	done, _ := g.ask("self", "What is new?")
	src, _ := done["sources"].([]any)
	if len(src) != 1 || src[0].(map[string]any)["url"] != "http://a.example/x" || done["content"] != "Talks resume today." {
		t.Errorf("content %q, sources %v", done["content"], src)
	}

	// A long answer cites more pages than a list usually holds.
	var text strings.Builder
	var cites []streamCite
	for i := range 20 {
		s := fmt.Sprintf("Fact number %d is known. ", i)
		from := utf8.RuneCountInString(text.String())
		text.WriteString(s)
		for j := range 4 {
			cites = append(cites, streamCite{fmt.Sprintf("https://s%d-%d.example/p", i, j), from, from + len(s) - 1})
		}
	}
	g.sse = citedAnswer(text.String(), cites...)
	done, _ = g.ask("self", "What is new?")
	src, _ = done["sources"].([]any)
	marks := chatCiteMark.FindAllStringSubmatch(done["content"].(string), -1)
	if len(marks) != 80 {
		t.Fatalf("%d numbers in the text", len(marks))
	}
	for _, m := range marks {
		var n int
		_, _ = fmt.Sscan(m[1], &n)
		if n > len(src) || src[n-1].(map[string]any)["url"] != m[2] {
			t.Fatalf("number %d is not in the list of %d", n, len(src))
		}
	}
}

// research runs deep research in a new chat and returns the chat, the reply
// and its file.
func (g *searchRig) research(question string) (conv string, m *store.ChatMessage, file *store.ChatAttachment, text string) {
	g.t.Helper()
	ctx := context.Background()
	conv = chatConversationFor(g.t, g.harness, g.sess, "self")
	s := chatSend(g.t, g.harness, g.sess, conv, map[string]any{"content": question, "research": true})
	_, _ = chatEvents(g.t, g.harness, g.sess, s["run_id"].(string), "")
	id := s["assistant_message"].(map[string]any)["id"].(string)
	m, err := g.store.ChatMessage(ctx, id)
	if err != nil {
		g.t.Fatal(err)
	}
	atts, err := g.store.ChatAttachmentsForMessages(ctx, []string{id})
	if err != nil || len(atts) > 1 {
		g.t.Fatalf("%d files, %v", len(atts), err)
	}
	if len(atts) == 0 {
		return conv, m, nil, ""
	}
	data, err := g.server.chatReadBlob(ctx, atts[0].StorageRef)
	if err != nil {
		g.t.Fatal(err)
	}
	return conv, m, atts[0], string(data)
}

func TestChatResearchReportFileHasItsSources(t *testing.T) {
	g := newSearchRig(t)
	g.sse = citedAnswer("Talks resume today.", streamCite{"https://a.example/x", 0, 19})
	_, _, _, file := g.research("What is new?")
	if want := "Talks resume today. [[1]](https://a.example/x)\n\n**Sources**\n\n1. [Harbor news](https://a.example/x)"; file != want {
		t.Errorf("got  %q\nwant %q", file, want)
	}
	// A model that wrote its own list keeps it as the only one.
	own := "Talks resume today [1](https://a.example/x).\n\n## Sources\n\n1. https://a.example/x"
	g.sse = citedAnswer(own, streamCite{"https://a.example/x", 0, 0})
	if _, _, _, file := g.research("What is new?"); file != own {
		t.Errorf("got  %q\nwant %q", file, own)
	}
}

// Later questions carry the report once. Its file stays within reach for the
// time when the reply no longer fits the model's context window.
func TestChatResearchReportIsSentOnceAndStaysReadable(t *testing.T) {
	g := newSearchRig(t)
	const google = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/AbC_-="
	report := "Harbor talks resume today, says the ministry."
	g.sse = citedAnswer(report, streamCite{google, 0, utf8.RuneCountInString(report)})
	conv, m, file, saved := g.research("What is new?")
	if file == nil || strings.Count(saved, google) != 2 || !strings.Contains(g.server.chatDecrypt(m.ContentEnc), google) {
		t.Fatalf("saved %q", saved)
	}
	ask := func() string {
		s := chatSend(t, g.harness, g.sess, conv, map[string]any{"content": "Thanks"})
		_, _ = chatEvents(t, g.harness, g.sess, s["run_id"].(string), "")
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.got[len(g.got)-1].prompt
	}
	next := ask()
	name := g.server.chatDecrypt(file.FilenameEnc)
	if strings.Count(next, "Harbor talks resume today") != 1 || !strings.Contains(next, name) || !strings.Contains(next, `"`+chatReadFileTool+`"`) {
		t.Errorf("the next request: %s", next)
	}
	if strings.Contains(next, "vertexaisearch") {
		t.Error("Google's addresses went to the model")
	}
	box := &chatToolbox{s: g.server, user: g.user, live: &chatLiveRun{}, plan: chatRunPlan{Assist: chatAssist{Files: []*store.ChatAttachment{file}}}}
	args, _ := json.Marshal(map[string]string{"filename": name})
	if out := box.readFile(context.Background(), string(args)); !strings.Contains(out, report) || !strings.Contains(out, "1. [Harbor news]") || strings.Contains(out, "vertexaisearch") {
		t.Errorf("read_file: %q", out)
	}
}

// Another file of the same reply is sent as before, also one named like a
// report.
func TestChatFileThatIsNotTheReplyIsStillSent(t *testing.T) {
	for file, want := range map[string]bool{
		"Talks resume today.": true,
		"Talks resume today. [[1]](https://a.example/x)\n\n**Sources**\n\n1. [T](https://a.example/x)": true,
		"Talks ended.": false,
		"Talks resume today. They end on Friday.":    false,
		"Talks resume today.\n\nThey end on Friday.": false,
		"": false,
	} {
		if got := chatIsReply(file, "Talks resume today. [[1]](https://a.example/x)"); got != want {
			t.Errorf("%q: %v", file, got)
		}
	}
	if chatIsReply("anything", " ") {
		t.Error("a reply without text")
	}
}

func TestChatRefusalIsShown(t *testing.T) {
	refusal := func(text string) string {
		return "data: {\"type\":\"response.refusal.delta\",\"output_index\":1,\"delta\":" + citeJSON(text) + "}\n\n"
	}
	g := newSearchRig(t)
	for name, c := range map[string]struct{ sse, want string }{
		"instead of an answer": {citedBegin + refusal("I can't ") + refusal("help with that.") + citedEnd, "I can't help with that."},
		"after a part of one":  {citedBegin + citedText("The harbor was") + refusal("Google's content filter stopped the reply (SAFETY)") + citedEnd, "The harbor was\n\nGoogle's content filter stopped the reply (SAFETY)."},
	} {
		t.Run(name, func(t *testing.T) {
			g.sse = c.sse
			if done, _ := g.ask("self", "What is new?"); done["content"] != c.want || done["status"] != store.ChatStatusComplete {
				t.Errorf("%v %q, error %q; want %q", done["status"], done["content"], done["error_message"], c.want)
			}
		})
	}
	// It is no report either.
	g.sse = citedBegin + refusal("I can't help with that.") + citedEnd
	if _, _, file, text := g.research("What is new?"); file != nil {
		t.Errorf("a refusal was saved as a report: %q", text)
	}
	// An answer that is not streamed.
	live := &chatLiveRun{}
	sink := &chatSink{header: http.Header{"Content-Type": {"application/json"}}, live: live}
	_, _ = sink.Write([]byte(`{"choices":[{"message":{"content":null,"refusal":"Google's content filter blocked this prompt (PROHIBITED_CONTENT)"},"finish_reason":"content_filter"}]}`))
	sink.finishRaw()
	sink.finishRefusal()
	if text, _, _ := live.snapshot(); text != "Google's content filter blocked this prompt (PROHIBITED_CONTENT)." {
		t.Errorf("not streamed: %q", text)
	}
}

// refusesEffort makes the provider of "self" refuse to search with some
// thinking efforts, in the given words (%s is the effort).
func (g *searchRig) refusesEffort(words string, efforts ...string) (sent func() []string) {
	g.t.Helper()
	var got []string
	up := repointUpstream(g.t, g.harness, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Chat      string `json:"reasoning_effort"`
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		_ = json.Unmarshal(raw, &body)
		effort := body.Reasoning.Effort + body.Chat
		hosted := searchCall{prompt: string(raw)}
		tools, _ := hosted.asked()
		g.mu.Lock()
		got = append(got, effort)
		g.mu.Unlock()
		if slices.Contains(tools, store.ChatToolWebSearch) && slices.Contains(efforts, effort) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": fmt.Sprintf(words, effort), "param": "tools"}})
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		r.URL.Path = "/self" + r.URL.Path
		g.serve(w, r)
	})
	g.at(g.self, up.URL+"/v1")
	g.forget()
	return func() []string {
		g.mu.Lock()
		defer g.mu.Unlock()
		out := got
		got = nil
		return out
	}
}

func (g *searchRig) effort(v string) {
	g.t.Helper()
	if rec := g.doAsSession(g.sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"reasoning_effort": v}); rec.Code != http.StatusOK {
		g.t.Fatal(rec.Body)
	}
}

// A provider that searches, but not with one thinking effort: that message is
// sent with the next higher one. Only this effort of this model is remembered.
func TestChatThinkingEffortDoesNotTurnTheProvidersSearchOff(t *testing.T) {
	for _, words := range []string{
		"The following tools cannot be used with reasoning.effort '%s': web_search.",
		"web_search is not supported with reasoning effort '%s'",
	} {
		t.Run(words, func(t *testing.T) {
			g := newSearchRig(t)
			sent := g.refusesEffort(words, "minimal", "low")
			expect := func(when, effort string, want ...string) {
				t.Helper()
				g.effort(effort)
				g.expect(when, "self", searcher)
				if got := sent(); !slices.Equal(got, want) {
					t.Errorf("%s: efforts sent %q, want %q", when, got, want)
				}
			}
			expect("the first time", "minimal", "minimal", "low", "medium")
			expect("remembered", "minimal", "medium")
			expect("another setting", "high", "high")
			expect("no setting", "", "")
			// The effort itself is not refused: it is used without the search.
			g.person(false)
			g.effort("minimal")
			g.expect("the provider's search is off", "self", chatSearchByJanus)
			if got := sent(); !slices.Equal(slices.Compact(got), []string{"minimal"}) {
				t.Errorf("without the provider's search: efforts sent %q", got)
			}
		})
	}
}

// The same on a personal plan, whose model keeps the effort for messages
// without a search.
func TestChatThinkingEffortBesideSearchOnAPersonalPlan(t *testing.T) {
	h, sess := chatHarness(t)
	fake := newFakeXAI(t)
	var mu sync.Mutex
	var sent []string
	fake.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			fake.serve(w, r)
			return
		}
		var body struct {
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		sent = append(sent, body.Reasoning.Effort)
		mu.Unlock()
		if body.Reasoning.Effort == "minimal" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"The following tools cannot be used with reasoning.effort 'minimal': web_search."}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, citedAnswer("Talks resume today."))
	})
	searchHost(t, fake.srv.URL)
	h.enableXAISubscriptions(t, sess, true)
	connID, out := h.connectXAI(t, sess)
	if connID == "" {
		t.Fatalf("connect: %v", out)
	}
	if rec := h.selectModels(t, sess, connID, "grok-test"); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"reasoning_effort": "minimal"}); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	for i, want := range [][]string{{"minimal", "low"}, {"low"}} {
		conv := chatConversationFor(t, h, sess, "my/xai/grok-test")
		s := chatSend(t, h, sess, conv, map[string]any{"content": "What is new?"})
		_, done := chatEvents(t, h, sess, s["run_id"].(string), "")
		mu.Lock()
		if done["status"] != store.ChatStatusComplete || searchedBy(done) == "" || !slices.Equal(sent, want) {
			t.Errorf("message %d: efforts sent %q, want %q (%v)", i+1, sent, want, done)
		}
		sent = nil
		mu.Unlock()
	}
	conn, err := h.store.SubscriptionByID(context.Background(), connID)
	if err != nil {
		t.Fatal(err)
	}
	if r := connReasoning(conn)["grok-test"]; len(r.Levels)+len(r.Rejected) != 0 {
		t.Errorf("learned about the model itself: %+v", r)
	}
}

// What was refused only ever leads to a higher effort, also when the provider
// names another one than was sent, or the model's limits changed it on the way.
func TestChatRefusedEffortsLeadUp(t *testing.T) {
	efforts := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	for _, placed := range append([]string{""}, efforts...) {
		for _, sent := range append([]string{""}, efforts...) {
			for _, named := range efforts {
				s := &Server{}
				turn := &chatSearchTurn{by: "Grok", modelKey: "m", asked: placed, effort: placed}
				ctx := withChatSearchTurn(context.Background(), turn)
				use, refused := s.higherSearchEffort(ctx, sent, []byte(`{"error":{"message":"web_search cannot be used with reasoning effort '`+named+`'"}}`))
				if !refused || use != "" && !higherEffort(use, sent) && sent != "" {
					t.Fatalf("placed %q, sent %q, named %q: %q %v", placed, sent, named, use, refused)
				}
				for _, asked := range efforts {
					next := &chatSearchTurn{}
					s.raiseSearchEffort(next, "m", map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"` + asked + `"`)})
					if next.effort != asked && !higherEffort(next.effort, asked) {
						t.Fatalf("placed %q, sent %q, named %q: %q became %q", placed, sent, named, asked, next.effort)
					}
				}
			}
		}
	}
}

func TestChatRefusedEffortIsRead(t *testing.T) {
	for msg, want := range map[string]string{
		"The following tools cannot be used with reasoning.effort 'minimal': web_search.": "minimal",
		"web_search is not supported when reasoning_effort is minimal":                    "?",
		"Web search needs a thinking level of low or higher":                              "low",
		"Tool 'web_search_preview' is not supported with gpt-4.1-nano.":                   "",
		"Unsupported value: 'minimal' for reasoning.effort":                               "",
	} {
		level, ok := chatSearchEffortRefused(msg)
		if ok != (want != "") || ok && level != strings.Trim(want, "?") {
			t.Errorf("%q: %q %v", msg, level, ok)
		}
		if ok && chatSearchWasRefused(http.StatusBadRequest, msg) {
			t.Errorf("%q counts as a model that cannot search", msg)
		}
	}
}
