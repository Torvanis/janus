package httpapi

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// Who searches the web for a chat reply: the
// model's own provider when the administrator and the person allow it, else
// Janus's search when it is set up, else nobody. Never both.
//
// A router, pool or managed model is served by a model that is known only
// inside the gateway, so Chat does not put the search in its request. It
// says who may search (chatSearchTurn, in the request's context, which no
// API client can set) and the gateway adds the one that applies for the
// model that serves, again for every pool member it tries.
//
// What a provider's search finds goes to the model without Janus seeing it.
// For a child Janus therefore searches, and judges what it found before the
// model reads it (chat_tool_output.go), unless the age range allows the
// provider's search (an option for children only).
// The same switch covers the other two ways a provider reads what Janus does
// not see: X search, and the provider's own page reader, whose place Janus's
// reader takes. Run code reads nothing from outside and is not part of it.
// The administrator's own switch for the provider's search covers the same
// three, for everybody.
// A security policy does not change who searches. The administrator who
// relies on one to read what models read turns that switch off.
//
// A provider that refuses to search gets no second chance in that reply:
// Janus searches instead, at once, when it may (runChat).

// chatSearchTurn is who may search in one request a chat reply makes, and
// who did.
type chatSearchTurn struct {
	// Provider: both switches allow the provider's own search.
	Provider bool
	// Janus: Janus's search is set up, answers, and has rounds left.
	Janus bool
	// KeepReader leaves Janus's page reader beside a provider search that
	// opens pages itself.
	KeepReader bool
	// NoFunctions: the reply runs no more function tools.
	NoFunctions bool
	// chosen is told whose search the request got ("" = none).
	chosen func(by string)

	mu sync.Mutex
	by string // the provider's name, chatSearchByJanus or ""
	// modelKey names the model for noteSearchRefused.
	modelKey string
	// redacted: the reply was changed on its way, so a provider's
	// positions no longer fit it.
	redacted bool
	// gaveReader: Janus's page reader took the place of the provider's.
	gaveReader bool
	// asked is the thinking effort the reply runs with, and effort the one
	// sent: a higher one when the provider does not search with the first.
	asked, effort string
	// instead: Janus could have searched for the model that got its
	// provider's search.
	instead bool
}

// chatSearchByJanus is Janus in "Searched with …".
const chatSearchByJanus = "Janus"

type chatSearchTurnKey struct{}

func withChatSearchTurn(ctx context.Context, t *chatSearchTurn) context.Context {
	return context.WithValue(ctx, chatSearchTurnKey{}, t)
}

func chatSearchTurnFrom(ctx context.Context) *chatSearchTurn {
	t, _ := ctx.Value(chatSearchTurnKey{}).(*chatSearchTurn)
	return t
}

func (t *chatSearchTurn) choose(by, modelKey string) {
	t.mu.Lock()
	t.by, t.modelKey = by, modelKey
	t.mu.Unlock()
	if t.chosen != nil {
		t.chosen(by)
	}
}

// who is whose search the request got, and the model's key.
func (t *chatSearchTurn) who() (by, modelKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.by, t.modelKey
}

// replyRedacted notes that the gateway changed the reply. (A redacted
// question leaves the reply as it is.)
func (t *chatSearchTurn) replyRedacted() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.redacted = true
	t.mu.Unlock()
}

func (t *chatSearchTurn) wasRedacted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.redacted
}

// hostedToolsOf is which tools the provider at baseURL runs for a model, by
// the name the provider knows it by.
func hostedToolsOf(adapterType, baseURL, model string) map[string]bool {
	runs := adapter.HostedToolsFor(adapterType, baseURL)
	switch adapterType {
	case "gemini":
		return geminiToolsGate(model, runs)
	case "anthropic":
		// Claude's search/fetch/code tools: Claude 4.5 and newer.
		if n := strings.ToLower(model); strings.Contains(n, "claude-3") || strings.Contains(n, "claude-2") {
			return nil
		}
	}
	return runs
}

// searchMustBeRead reports a child whose age range does not allow a
// provider's own search, X search or page reader.
func searchMustBeRead(eng *secgw.Engine, userID string) bool {
	if !eng.FamilyCovers(userID) {
		return false
	}
	p := eng.FamilyProfile(userID)
	return p == nil || !p.Media.ProviderSearch
}

// readsUnseen reports a tool, besides web search, with which a provider reads
// what Janus does not see.
func readsUnseen(tool string) bool {
	return tool == store.ChatToolXSearch || tool == store.ChatToolWebFetch
}

// chatWithoutUnread leaves out of a chat's tools the ones that read what Janus
// does not see, where that is not allowed (unread is chatSearchMustBeRead).
func chatWithoutUnread(tools []string, unread bool) []string {
	if !unread {
		return tools
	}
	return slices.DeleteFunc(slices.Clone(tools), readsUnseen)
}

// placeChatSearch puts the one web search a chat request gets into body, for
// the model that is about to serve it (plan is the personal plan that does,
// if one does). body is the request as Chat sent it, not what an earlier pool
// member got: a tool taken out for that one must be there for the next. A
// search already in it is replaced, and what a provider may not read unseen
// (mustRead) is taken out.
func (s *Server) placeChatSearch(turn *chatSearchTurn, body []byte, upstream *store.Upstream, model *store.Model, plan string, mustRead bool) []byte {
	turn.mu.Lock() // what an earlier member's request got is not in this one
	turn.asked, turn.effort, turn.gaveReader, turn.instead = "", "", false, false
	turn.mu.Unlock()
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	var tools []json.RawMessage
	if raw, ok := m["tools"]; ok && json.Unmarshal(raw, &tools) != nil {
		return body
	}
	key := model.ID
	if plan != "" {
		key = chatPlanSearchKey(plan, model.Name)
	}
	provider := turn.Provider && !mustRead && hostedToolsOf(upstream.AdapterType, upstream.BaseURL, model.Name)[store.ChatToolWebSearch] && !s.searchRefused(key)
	takes, known := model.CapabilityProfile().Bool(adapter.CapTools)
	functions := (takes || !known) && !turn.NoFunctions
	janus := turn.Janus && functions
	reader, unread := false, false
	opensPages := provider && !turn.KeepReader && adapter.SearchOpensPages(upstream.AdapterType, upstream.BaseURL)
	tools = slices.DeleteFunc(tools, func(raw json.RawMessage) bool {
		var t struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(raw, &t) != nil {
			return false
		}
		reader = reader || t.Function.Name == chatReadPageTool
		if mustRead && readsUnseen(t.Type) {
			unread = unread || t.Type == store.ChatToolWebFetch
			return true
		}
		return t.Type == store.ChatToolWebSearch || t.Function.Name == store.ChatToolWebSearch || (opensPages && t.Function.Name == chatReadPageTool)
	})
	if unread && !reader && functions {
		// The provider's reader was allowed when the reply began.
		if def, err := json.Marshal(chatReadPageToolDef); err == nil {
			tools = append(tools, def)
			turn.mu.Lock()
			turn.gaveReader = true
			turn.mu.Unlock()
		}
	}
	by := ""
	switch {
	case provider:
		by = adapter.SearchProvider(upstream.AdapterType, upstream.BaseURL)
		tools = append([]json.RawMessage{json.RawMessage(`{"type":"` + store.ChatToolWebSearch + `"}`)}, tools...)
		s.raiseSearchEffort(turn, key, m)
		turn.mu.Lock()
		turn.instead = janus
		turn.mu.Unlock()
	case janus:
		by = chatSearchByJanus
		def, err := json.Marshal(chatSearchToolDef)
		if err != nil {
			return body
		}
		tools = append([]json.RawMessage{def}, tools...)
	}
	if len(tools) == 0 {
		delete(m, "tools")
	} else {
		raw, err := json.Marshal(tools)
		if err != nil {
			return body
		}
		m["tools"] = raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	turn.choose(by, key)
	return out
}

// --- models whose provider refuses to search for them ----------------------

// chatSearchRefusedFor is how long Janus remembers that a provider does not
// search for one of its models (small and old models, or an organization
// that turned the tool off at the provider).
const chatSearchRefusedFor = 24 * time.Hour

func chatPlanSearchKey(plan, model string) string { return "plan/" + plan + "/" + model }

func (s *Server) searchRefused(modelKey string) bool {
	at, ok := s.chatRT().searchRefused.Load(modelKey)
	if !ok {
		return false
	}
	when, _ := at.(time.Time)
	return time.Since(when) < chatSearchRefusedFor
}

func (s *Server) noteSearchRefused(modelKey string) {
	s.chatRT().searchRefused.Store(modelKey, time.Now())
}

// chatSearchWasRefused reads a provider's refusal of a request: it is about
// the web search, not about a function tool of Janus's.
func chatSearchWasRefused(status int, msg string) bool {
	if status != 400 && status != 403 && status != 404 && status != 422 {
		return false
	}
	if _, effort := chatSearchEffortRefused(msg); effort {
		return false // the model searches, not with this thinking effort
	}
	return chatNamesSearch(msg)
}

// chatNamesSearch reports a message about a provider's web search.
func chatNamesSearch(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "web_search") || strings.Contains(msg, "web search") || strings.Contains(msg, "google_search") ||
		strings.Contains(msg, "search grounding") || strings.Contains(msg, "search as a tool")
}

// chatEffortNamed finds the thinking effort a refusal names, and its value.
var chatEffortNamed = regexp.MustCompile(`(?i)(?:reasoning|thinking)[ _.]?(?:effort|level)(?:(?: of| value| level| set to|:|=)?\W{0,3}\b(none|minimal|low|medium|high|xhigh|max)\b)?`)

// chatSearchEffortRefused reads a refusal of the web search together with a
// thinking effort ("The following tools cannot be used with reasoning.effort
// 'minimal': web_search."). It says nothing about the model with another
// effort. level is the effort it names ("" = none).
func chatSearchEffortRefused(msg string) (level string, ok bool) {
	if !chatNamesSearch(msg) {
		return "", false
	}
	found := chatEffortNamed.FindStringSubmatch(msg)
	if found == nil {
		return "", false
	}
	return strings.ToLower(found[1]), true
}

// chatSearchEffort is what Janus learned from such a refusal: the next effort
// to try for one model and one effort. Kept like searchRefused.
type chatSearchEffort struct {
	use string
	at  time.Time
}

// higherSearchEffort reads a provider's 400: when it refused to search with the
// thinking effort sent ("" = the model's own), it returns the next higher one
// and remembers that for this model and this effort, and for nothing else.
// refused is true for every such refusal, whatever comes of it: other readers
// of refusals leave it alone, because the model takes the effort as such.
func (s *Server) higherSearchEffort(ctx context.Context, sent string, raw []byte) (use string, refused bool) {
	turn := chatSearchTurnFrom(ctx)
	if turn == nil {
		return "", false
	}
	by, key := turn.who()
	if by == "" || by == chatSearchByJanus {
		return "", false
	}
	named, refused := chatSearchEffortRefused(upstreamErrorText(raw))
	if !refused {
		return "", false
	}
	from := sent
	if sent == "" || higherEffort(named, sent) {
		from = named
	}
	if use = subscription.NextEffort(from); use == "" {
		return "", true
	}
	learned := chatSearchEffort{use: use, at: time.Now()}
	s.chatRT().searchEffort.Store([2]string{key, sent}, learned)
	// The model's limits may have changed the effort after it was placed:
	// the next request starts from that one.
	turn.mu.Lock()
	placed := turn.effort
	turn.mu.Unlock()
	if higherEffort(use, placed) {
		s.chatRT().searchEffort.Store([2]string{key, placed}, learned)
	}
	return use, true
}

// higherEffort reports that thinking effort a is above b.
func higherEffort(a, b string) bool {
	for e := subscription.NextEffort(b); e != ""; e = subscription.NextEffort(e) {
		if e == a {
			return true
		}
	}
	return false
}

// raiseSearchEffort sets the effort with which the provider searches, when
// Janus knows that it does not with the one in the request.
func (s *Server) raiseSearchEffort(turn *chatSearchTurn, modelKey string, body map[string]json.RawMessage) {
	asked := subscription.RequestedEffort(body)
	use := asked
	for { // each step goes up (higherSearchEffort), so this ends
		v, ok := s.chatRT().searchEffort.Load([2]string{modelKey, use})
		if !ok {
			break
		}
		next, _ := v.(chatSearchEffort)
		if time.Since(next.at) >= chatSearchRefusedFor {
			break
		}
		use = next.use
	}
	turn.mu.Lock()
	turn.asked, turn.effort = asked, use
	turn.mu.Unlock()
	if raw, err := json.Marshal(use); err == nil && use != asked {
		body["reasoning_effort"] = raw
	}
}

// raised is the effort the reply runs with and the one sent, when they differ.
func (t *chatSearchTurn) raised() (fit reasoningFit, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.asked == t.effort {
		return reasoningFit{}, false
	}
	return reasoningFit{requested: firstNonEmpty(t.asked, "default"), sent: t.effort}, true
}

// readerGiven reports that the request offered Janus's page reader in place
// of the provider's.
func (t *chatSearchTurn) readerGiven() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gaveReader
}

// janusInstead reports that the provider was asked to search and Janus could
// have done it.
func (t *chatSearchTurn) janusInstead() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.instead
}

const chatSearchRefusedCode = "chat.provider_search_refused"

// chatSearchRefusedMessage says it plainly, where Janus cannot search either.
func chatSearchRefusedMessage(by string) string {
	return by + " does not run its own web search for this model. Nothing was searched. Send the message again and the model will answer without searching the web."
}

// --- what a chat's model could do ------------------------------------------

// chatSearchers names the providers whose own search a chat's model could
// use, and says whether every model that may serve has one. A router, pool
// or managed model may be served by several.
func (s *Server) chatSearchers(ctx context.Context, model string) (names []string, all bool) {
	if subscription.IsPersonalModel(model) {
		provider, native, ok := subscription.ParseModel(model)
		if !ok {
			return nil, false
		}
		p, found := subscription.Get(provider)
		if !found || !hostedToolsOf(p.AdapterType(), p.InferenceBaseURL(), native)[store.ChatToolWebSearch] || s.searchRefused(chatPlanSearchKey(provider, native)) {
			return nil, false
		}
		return []string{adapter.SearchProvider(p.AdapterType(), p.InferenceBaseURL())}, true
	}
	models := s.chatServing(ctx, model)
	all = len(models) > 0
	for _, m := range models {
		up, err := s.cachedUpstreamByID(ctx, m.UpstreamID)
		if err != nil || up == nil || !hostedToolsOf(up.AdapterType, up.BaseURL, m.Name)[store.ChatToolWebSearch] || s.searchRefused(m.ID) {
			all = false
			continue
		}
		if n := adapter.SearchProvider(up.AdapterType, up.BaseURL); !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names, all
}

// chatServing is every catalog model that may serve a chat with model.
func (s *Server) chatServing(ctx context.Context, model string) []*store.Model {
	resolved, err := s.cachedResolveModel(ctx, model)
	if err != nil {
		return nil
	}
	if resolved.Managed == nil {
		if resolved.Model == nil {
			return nil
		}
		return []*store.Model{resolved.Model}
	}
	var out []*store.Model
	add := func(m *store.Model) {
		if m != nil && m.Status == store.ModelEnabled && !slices.ContainsFunc(out, func(o *store.Model) bool { return o.ID == m.ID }) {
			out = append(out, m)
		}
	}
	member := func(id string) {
		if id == "" {
			return
		}
		if m, err := s.cachedModelByID(ctx, id); err == nil {
			add(m)
		}
	}
	alias := func(res store.ResolvedModel) {
		add(res.Model)
		if res.Managed == nil {
			return
		}
		member(res.Managed.FallbackModelID)
		for _, p := range res.Managed.Pool.Members {
			if p.Servable() {
				member(p.ModelID)
			}
		}
	}
	if resolved.Managed.Kind != store.ManagedKindRouter {
		alias(resolved)
		return out
	}
	_, cfg, err := s.routerConfig(ctx, resolved.Managed.ID)
	if err != nil {
		return out
	}
	for _, id := range store.RouterModelIDs(resolved.Managed, cfg) {
		if res, err := s.resolveRouteTarget(ctx, id); err == nil {
			alias(res)
		}
	}
	return out
}

// chatProviderSearch reports whether the person's chats may use a provider's
// own search: the administrator's switch, then theirs, then a child's age
// range.
func (s *Server) chatProviderSearch(ctx context.Context, user *store.User, prefs chatPrefs) bool {
	return !prefs.ProviderSearchOff && !s.chatSearchMustBeRead(ctx, user)
}

// chatSearchMustBeRead reports that nothing a provider reads unseen may be
// used: the administrator's switch is off, or a child's age range does not
// allow it. It is for the page and for a reply that starts (the gateway asks
// again for every request).
func (s *Server) chatSearchMustBeRead(ctx context.Context, user *store.User) bool {
	return !s.chatAdmin(ctx).ProviderSearch || s.childSearchMustBeRead(ctx, user)
}

// childSearchMustBeRead is searchMustBeRead for a person. When Child Safety
// cannot be read, Janus searches.
func (s *Server) childSearchMustBeRead(ctx context.Context, user *store.User) bool {
	if user == nil {
		return false
	}
	eng, err := s.secgwEngine(ctx)
	return err != nil || searchMustBeRead(eng, user.ID)
}
