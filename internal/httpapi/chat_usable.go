package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// Which models a person can use in Chat right now. Everything that offers a
// model or a feature asks here: the catalog of the page, the tools a chat model
// is given, and the message being sent. So the page never shows a feature that
// the server then cannot serve.

// chatOffer is a model this person may use in Chat: enabled, granted or on a
// plan of theirs, not hidden from Chat, and not kept from them by Child Safety.
type chatOffer struct {
	Name string
	// Model is the catalog model, Managed the managed one. Both are nil for
	// a model of the person's own plan.
	Model   *store.Model
	Managed *store.ManagedModel
	// Responding is false while its provider fails check after check
	// (store.NotRespondingAfter). A name several providers serve responds
	// while one of them does. Janus does not check personal plans.
	Responding bool
}

func (o chatOffer) plan() bool { return o.Model == nil && o.Managed == nil }

// chats reports a model that answers in Chat, pictures aside.
func (o chatOffer) chats() bool {
	switch {
	case o.Model != nil:
		return slices.Contains(o.Model.Modalities, adapter.ModalityChat)
	case o.Managed != nil:
		return len(o.Managed.Modalities) == 0 || slices.Contains(o.Managed.Modalities, adapter.ModalityChat)
	}
	_, native, _ := subscription.ParseModel(o.Name)
	return slices.Contains(adapter.GuessModalities(native), adapter.ModalityChat)
}

// chatOffers are the models this person may use, those of their own plans
// first, whether they respond or not.
func (s *Server) chatOffers(ctx context.Context, user *store.User) []chatOffer {
	l := lookupsFrom(ctx)
	if l == nil || user == nil {
		return s.readChatOffers(ctx, user)
	}
	l.mu.Lock()
	out, ok := l.offers[user.ID]
	l.mu.Unlock()
	if !ok {
		out = s.readChatOffers(ctx, user)
		l.mu.Lock()
		l.offers[user.ID] = out
		l.mu.Unlock()
	}
	return out
}

func (s *Server) readChatOffers(ctx context.Context, user *store.User) []chatOffer {
	var out []chatOffer
	cfg, child := s.chatAdmin(ctx), s.childProfileFor(ctx, user)
	if cfg.PersonalPlans {
		names, err := s.personalModelNames(ctx, user)
		if err != nil {
			s.Logger.WarnContext(ctx, "list the models of personal plans", "error", err.Error())
		}
		for _, n := range names {
			if !child.Blocks(n) {
				out = append(out, chatOffer{Name: n, Responding: true})
			}
		}
	}
	catalog, err := s.grantedCatalog(ctx, user, nil)
	if err != nil {
		s.Logger.WarnContext(ctx, "list granted models", "error", err.Error())
		return out
	}
	s.childFilterCatalog(ctx, user, &catalog, nil)
	down := s.modelsDown(ctx)
	responds := map[string]bool{}
	first := len(out)
	add := func(o chatOffer, id string) {
		if cfg.Models[o.Name].Hidden {
			return
		}
		responds[o.Name] = responds[o.Name] || !down[id]
		out = append(out, o)
	}
	for _, m := range catalog.Models {
		add(chatOffer{Name: m.PublicName(), Model: m}, m.ID)
	}
	for _, m := range catalog.Managed {
		add(chatOffer{Name: m.Name, Managed: m}, m.ID)
	}
	for i := range out[first:] {
		out[first+i].Responding = responds[out[first+i].Name]
	}
	return out
}

// chatUsable are the models this person can use now.
func (s *Server) chatUsable(ctx context.Context, user *store.User) []chatOffer {
	return slices.DeleteFunc(slices.Clone(s.chatOffers(ctx, user)), func(o chatOffer) bool { return !o.Responding })
}

// modelsDown are the enabled models and managed models, granted or not, that
// nothing can answer for at the moment, by id. When it cannot be read, nothing
// counts as down: the request itself then says what is wrong.
func (s *Server) modelsDown(ctx context.Context) map[string]bool {
	l := lookupsFrom(ctx)
	if l == nil {
		return s.readModelsDown(ctx)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down == nil {
		l.down = s.readModelsDown(ctx)
	}
	return l.down
}

func (s *Server) readModelsDown(ctx context.Context) map[string]bool {
	responding, down, err := s.Store.ModelsByResponse(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "read which models respond", "error", err.Error())
		return map[string]bool{}
	}
	if len(down) == 0 {
		return map[string]bool{}
	}
	managed, err := s.Store.ListManagedModels(ctx, store.ManagedModelFilter{Status: store.ManagedModelEnabled})
	if err != nil {
		s.Logger.WarnContext(ctx, "read which managed models respond", "error", err.Error())
		return down
	}
	responds := s.managedRule(ctx, managed, responding, (*store.ManagedModel).ServesResponding)
	for _, m := range managed {
		if !responds(m) {
			down[m.ID] = true
		}
	}
	return down
}

// chatResponds reports whether the model a message is for answers now. A model
// the person may not use is none of its business: the send says so itself.
func (s *Server) chatResponds(ctx context.Context, user *store.User, name string) bool {
	if subscription.IsPersonalModel(name) {
		return true
	}
	down := s.modelsDown(ctx)
	if len(down) == 0 {
		return true
	}
	resolved, err := s.cachedResolveModel(ctx, name)
	if err != nil {
		return true
	}
	if resolved.Managed != nil {
		return !down[resolved.Managed.ID]
	}
	if resolved.Model == nil || !down[resolved.Model.ID] {
		return true
	}
	// Another provider may serve the same name.
	offers := s.chatOffers(ctx, user)
	at := slices.IndexFunc(offers, func(o chatOffer) bool { return o.Name == name })
	return at >= 0 && offers[at].Responding
}

// chatModelAnswers refuses a message (or a call) for a model that does not
// respond: with a plain reason at once, instead of a reply that fails after a
// wait. so says what did not happen.
func (s *Server) chatModelAnswers(ctx context.Context, user *store.User, model, so string) error {
	if s.chatResponds(ctx, user, model) {
		return nil
	}
	return newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error",
		model+" is not responding at the moment, so "+so+". Pick another model, or try again later.").WithParam("model")
}

// --- what a model can do in Chat -----------------------------------------------

// Why a person does not have a feature of Chat.
const (
	chatNoModel       = "no_model"       // none is enabled and theirs to use
	chatNotResponding = "not_responding" // there is one, and it does not answer
)

// offerMakesPictures, offerMakes and offerListens say what an offered model is
// for. Managed models are left out, as ever: people ask for these by name.
func offerMakesPictures(o chatOffer) bool {
	if o.plan() {
		return chatPlanImageModel(o.Name)
	}
	return o.Model != nil && onlyMakesPictures(o.Model.Modalities)
}

func offerMakes(o chatOffer, kind string) bool {
	if kind == store.ChatToolMusic {
		return o.Model != nil && adapter.MusicModel(o.Model.Name)
	}
	if o.plan() {
		_, native, ok := subscription.ParseModel(o.Name)
		return ok && slices.Contains(adapter.GuessModalities(native), adapter.ModalityVideo)
	}
	return o.Model != nil && slices.Contains(o.Model.Modalities, adapter.ModalityVideo)
}

func offerListens(o chatOffer) bool {
	if o.Model == nil || !slices.Contains(o.Model.Modalities, adapter.ModalitySTT) {
		return false
	}
	name := strings.ToLower(o.Model.Name)
	return !strings.Contains(name, "realtime") && !strings.Contains(name, "live") && !strings.Contains(name, "diarize")
}

// offerSpeaks reports a model that reads a text aloud, word for word. Live
// voices do not (they are typed realtime). Managed ones count: a stable name is
// what administrators are told to grant.
func offerSpeaks(o chatOffer) bool {
	switch {
	case o.Model != nil:
		return slices.Contains(o.Model.Modalities, adapter.ModalityTTS)
	case o.Managed != nil:
		return slices.Contains(o.Managed.Modalities, adapter.ModalityTTS)
	}
	_, native, ok := subscription.ParseModel(o.Name)
	return ok && slices.Contains(adapter.GuessModalities(native), adapter.ModalityTTS)
}

// offerNames are the names of the offers that can do something.
func offerNames(offers []chatOffer, can func(chatOffer) bool) []string {
	var out []string
	for _, o := range offers {
		if can(o) {
			out = append(out, o.Name)
		}
	}
	return out
}

// whyNot explains a feature nothing usable can serve, "" when something can.
func whyNot(offers []chatOffer, can func(chatOffer) bool) string {
	why := chatNoModel
	for _, o := range offers {
		if can(o) {
			if o.Responding {
				return ""
			}
			why = chatNotResponding
		}
	}
	return why
}

// chatCanSearch reports whether a model can search the web in Chat: its own
// provider does it, or Janus does. Deep research needs it, and choosing deep
// research is choosing search: the person's own switches do not count here
// (chatResearchPrefs).
func (s *Server) chatCanSearch(ctx context.Context, user *store.User, model string) bool {
	off := s.chatAdmin(ctx).ToolsOff
	provider := s.chatProviderSearch(ctx, user, chatPrefs{})
	tools := s.chatToolsWith(ctx, model, provider, func(id string) bool { return slices.Contains(off, id) })
	if !slices.Contains(tools, store.ChatToolWebSearch) {
		return false
	}
	return !s.chatOnlyJanusSearches(ctx, model, provider) || !s.chatModelRefusesTools(ctx, user, model)
}

// chatResearchPrefs are the person's settings for a reply of deep research. It
// searches the web even if they turned that off, for this reply only. Who
// searches stays their choice where there is one.
func (s *Server) chatResearchPrefs(ctx context.Context, user *store.User, model string, p chatPrefs) chatPrefs {
	p.ToolsOff = slices.DeleteFunc(slices.Clone(p.ToolsOff), func(id string) bool { return id == store.ChatToolWebSearch })
	if !s.chatSearchReady(ctx) || s.chatModelRefusesTools(ctx, user, model) {
		p.ProviderSearchOff = false
	}
	return p
}

// Why nothing may search, where that is a decision: the administrator turned
// web search off, or models may not use their provider's (everybody, or this
// child) and Janus's is not set up.
const (
	chatSearchOff  = "search_off"
	chatSearchNone = "no_search"
)

// chatNoSearch says which of the two keeps models that could search from it,
// "" when neither does.
func (s *Server) chatNoSearch(ctx context.Context, models []string) string {
	cfg := s.chatAdmin(ctx)
	provider := slices.ContainsFunc(models, func(m string) bool {
		by, _ := s.chatSearchers(ctx, m)
		return len(by) > 0
	})
	switch {
	case !provider && !cfg.Search.Ready():
		return ""
	case slices.Contains(cfg.ToolsOff, store.ChatToolWebSearch):
		return chatSearchOff
	case provider && !cfg.Search.Ready():
		return chatSearchNone
	}
	return ""
}

// errChatResearch refuses deep research with a model that cannot search now;
// why is chatNoSearch's.
func errChatResearch(model, why string) *APIError {
	switch why {
	case chatSearchOff:
		return ErrInvalidRequest("Deep research searches the web, and your administrator turned web search off. Turn off deep research and send the message again.").WithParam("research")
	case chatSearchNone:
		return ErrInvalidRequest("Deep research searches the web. Models may not use their provider's own web search here, and Janus's web search is not set up. Turn off deep research and send the message again.").WithParam("research")
	}
	return ErrInvalidRequest("Deep research searches the web, which " + model + " cannot do right now. Turn off deep research, or pick another model.").WithParam("research")
}

// chatUnavailable lists the features of Chat that nothing can serve for this
// person now, with the reason. What an administrator turned off, or Child
// Safety keeps from them, is told elsewhere.
func (s *Server) chatUnavailable(ctx context.Context, user *store.User, offers []chatOffer) map[string]string {
	out := map[string]string{}
	missing := func(feature, why string) {
		if why != "" {
			out[feature] = why
		}
	}
	missing("chat", whyNot(offers, chatOffer.chats))
	missing("image", whyNot(offers, offerMakesPictures))
	missing("image_edit", whyNot(offers, func(o chatOffer) bool {
		return offerMakesPictures(o) && s.chatImageEditLimit(ctx, user, o.Name) > 0
	}))
	missing("video", whyNot(offers, func(o chatOffer) bool { return offerMakes(o, store.ChatToolVideo) }))
	missing("music", whyNot(offers, func(o chatOffer) bool { return offerMakes(o, store.ChatToolMusic) }))
	missing("sound", whyNot(offers, offerListens))
	// Two different chat models to compare.
	names, answer := map[string]bool{}, map[string]bool{}
	for _, o := range offers {
		if o.chats() {
			names[o.Name] = true
			if o.Responding {
				answer[o.Name] = true
			}
		}
	}
	switch {
	case len(names) < 2:
		missing("compare", chatNoModel)
	case len(answer) < 2:
		missing("compare", chatNotResponding)
	}
	missing("research", whyNot(offers, func(o chatOffer) bool { return o.chats() && s.chatCanSearch(ctx, user, o.Name) }))
	if _, none := out["research"]; none {
		why := s.chatNoSearch(ctx, offerNames(offers, chatOffer.chats))
		switch {
		case why == chatSearchOff:
			out["research"] = why
		case s.chatAdmin(ctx).Search.Ready() && !s.chatSearchAnswers(ctx):
			out["research"] = chatNotResponding
		case why != "" && out["research"] == chatNoModel:
			out["research"] = why
		}
	}
	return out
}
