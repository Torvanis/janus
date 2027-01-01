package httpapi

import (
	"context"
	"net/http"
	"slices"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// What Administration → Chat says about features that people do not have right
// now: which, why, and where to put it right. It looks at the whole instance,
// not at one person: a feature is listed when nobody can have it from the
// organization's models. What an administrator turned off is left out, since
// that is no surprise.

const (
	chatNotEnabled    = "not_enabled"
	chatNotGranted    = "not_granted"
	chatNotConfigured = "not_configured"
	chatNeedsOther    = "needs_other" // another feature it is built on is missing
)

// chatFeatureGap is a feature nothing serves, or a default that is passed over.
type chatFeatureGap struct {
	Feature string `json:"feature"`
	Reason  string `json:"reason"`
	// Default is the model chosen in the settings, when only that one cannot
	// be used and others serve the feature.
	Default string `json:"default,omitempty"`
	// Models and Upstreams are the ones that would serve it.
	Models    []string `json:"models"`
	Upstreams []string `json:"upstreams"`
	// Link is the page of the console where it can be put right.
	Link string `json:"link"`
}

var chatGapLinks = map[string]string{
	chatNotEnabled:    "/admin/models",
	chatNotGranted:    "/admin/grants",
	chatNotResponding: "/admin/upstreams",
	chatNotConfigured: "/admin/chat/tools",
}

// chatCandidate is a model of the instance, whoever may use it.
type chatCandidate struct {
	offer    chatOffer // as if granted; Responding is set
	enabled  bool      // enabled, on a provider that is on, not hidden from Chat
	granted  bool
	upstream string
}

func (c chatCandidate) state() string {
	switch {
	case !c.enabled:
		return chatNotEnabled
	case !c.granted:
		return chatNotGranted
	case !c.offer.Responding:
		return chatNotResponding
	}
	return ""
}

func (s *Server) chatCandidates(ctx context.Context) ([]chatCandidate, error) {
	models, err := s.Store.ListModels(ctx, store.ModelFilter{Servable: true})
	if err != nil {
		return nil, err
	}
	managed, err := s.Store.ListManagedModels(ctx, store.ManagedModelFilter{})
	if err != nil {
		return nil, err
	}
	grants, err := s.Store.ListGrants(ctx, "")
	if err != nil {
		return nil, err
	}
	granted := map[string]bool{}
	for _, g := range grants {
		granted[g.ModelID] = true
	}
	cfg, down := s.chatAdmin(ctx), s.modelsDown(ctx)
	out := make([]chatCandidate, 0, len(models)+len(managed))
	for _, m := range models {
		name := m.PublicName()
		out = append(out, chatCandidate{offer: chatOffer{Name: name, Model: m, Responding: !down[m.ID]},
			enabled: m.Live() && !cfg.Models[name].Hidden, granted: granted[m.ID], upstream: m.UpstreamName})
	}
	for _, m := range managed {
		out = append(out, chatCandidate{offer: chatOffer{Name: m.Name, Managed: m, Responding: !down[m.ID]},
			enabled: m.Status == store.ManagedModelEnabled && m.Servable && !cfg.Models[m.Name].Hidden, granted: granted[m.ID]})
	}
	return out, nil
}

// chatGap explains a feature that at least need models have to serve: nil when
// they do. The reason is the last step missing, for the models that got
// furthest: one that is granted and does not respond matters more than ten that
// were never enabled.
func chatGap(feature string, all []chatCandidate, need int, can func(chatOffer) bool) *chatFeatureGap {
	steps := []string{chatNotEnabled, chatNotGranted, chatNotResponding}
	reached, names := map[string][]chatCandidate{}, map[string]bool{}
	for _, c := range all {
		if can(c.offer) {
			reached[c.state()] = append(reached[c.state()], c)
			if c.state() == "" {
				names[c.offer.Name] = true
			}
		}
	}
	if len(names) >= need {
		return nil
	}
	gap := &chatFeatureGap{Feature: feature, Reason: chatNotEnabled, Models: []string{}, Upstreams: []string{}}
	for _, step := range steps {
		if len(reached[step]) > 0 {
			gap.Reason = step
		}
	}
	for _, c := range reached[gap.Reason] {
		gap.name(c)
	}
	gap.Link = chatGapLinks[gap.Reason]
	return gap
}

// name adds a model to the ones named; a handful is enough to find the page.
func (g *chatFeatureGap) name(c chatCandidate) {
	const most = 5
	if len(g.Models) < most && !slices.Contains(g.Models, c.offer.Name) {
		g.Models = append(g.Models, c.offer.Name)
	}
	if c.upstream != "" && len(g.Upstreams) < most && !slices.Contains(g.Upstreams, c.upstream) {
		g.Upstreams = append(g.Upstreams, c.upstream)
	}
}

func (s *Server) chatFeatureGaps(ctx context.Context) ([]chatFeatureGap, error) {
	ctx = withLookups(ctx)
	all, err := s.chatCandidates(ctx)
	if err != nil {
		return nil, err
	}
	cfg := s.chatAdmin(ctx)
	out := []chatFeatureGap{}
	on := func(tool string) bool { return !slices.Contains(cfg.ToolsOff, tool) }
	makes := func(kind string) func(chatOffer) bool {
		return func(o chatOffer) bool { return offerMakes(o, kind) }
	}
	add := func(shown bool, feature string, need int, can func(chatOffer) bool, usual string) {
		if !shown {
			return
		}
		gap := chatGap(feature, all, need, can)
		var chosen *chatFeatureGap
		if usual != "" && !subscription.IsPersonalModel(usual) {
			chosen = chatGap(feature, all, 1, func(o chatOffer) bool { return o.Name == usual })
		}
		switch {
		case gap == nil && chosen != nil:
			// Served, but not by the model chosen as the default.
			chosen.Default = usual
			out = append(out, *chosen)
		case gap != nil && chosen != nil && len(chosen.Models) > 0:
			// Nothing serves it: what keeps the chosen model away says
			// more than what keeps the others away.
			out = append(out, *chosen)
		case gap != nil:
			out = append(out, *gap)
		}
	}
	add(true, "chat", 1, chatOffer.chats, cfg.DefaultModel)
	add(on(store.ChatToolImage), "image", 1, offerMakesPictures, cfg.ImageModel)
	add(on(store.ChatToolImage), "image_edit", 1, func(o chatOffer) bool {
		return o.Model != nil && offerMakesPictures(o) && imageEditLimit(o.Model.CapabilityProfile()) > 0
	}, "")
	add(on(store.ChatToolVideo), "video", 1, makes(store.ChatToolVideo), cfg.VideoModel)
	add(on(store.ChatToolMusic), "music", 1, makes(store.ChatToolMusic), cfg.MusicModel)
	add(cfg.AttachmentsEnabled, "sound", 1, offerListens, cfg.TranscribeModel)
	add(cfg.CompareEnabled, "compare", 2, chatOffer.chats, "")
	if gap := s.chatVoiceGap(ctx, cfg, all); cfg.VoiceEnabled && gap != nil {
		out = append(out, *gap)
	}
	return append(out, s.chatSearchGaps(ctx, cfg, all)...), nil
}

// chatVoiceGap: a live voice model serves calls, and so does a voice made of
// two speech models, which need no grant.
func (s *Server) chatVoiceGap(ctx context.Context, cfg store.ChatAdminSettings, all []chatCandidate) *chatFeatureGap {
	talks := func(o chatOffer) bool {
		m := o.Model
		if o.Managed != nil {
			resolved, err := s.cachedResolveModel(ctx, o.Name)
			if err != nil {
				return false
			}
			m = resolved.Model
		}
		return m != nil && relayable(m) && chatVoiceModelOn(cfg, o.Name)
	}
	gap := chatGap("voice", all, 1, talks)
	served := gap == nil
	parts := map[string]*chatFeatureGap{}
	for _, v := range cfg.VoiceSteps {
		missing := chatStepsGap(all, v)
		parts[v.Ref()] = missing
		if missing == nil {
			served = true
		} else if gap == nil || len(gap.Models) == 0 || missing.Reason == chatNotResponding {
			gap = missing
		}
	}
	if !served {
		return gap
	}
	// Calls work, but perhaps not with the voice chosen as the default.
	usual, isSteps := parts[cfg.VoiceModel]
	name := cfg.VoiceModel
	if isSteps {
		name = cfg.StepsVoice(cfg.VoiceModel).Name
	} else if name != "" && !subscription.IsPersonalModel(name) {
		usual = chatGap("voice", all, 1, func(o chatOffer) bool { return o.Name == name })
	}
	if usual != nil {
		usual.Default = name
	}
	return usual
}

// chatStepsGap: both speech models of a voice have to work. They need no grant.
func chatStepsGap(all []chatCandidate, v store.ChatVoiceSteps) *chatFeatureGap {
	ready := slices.Clone(all)
	for i := range ready {
		ready[i].granted = true
	}
	for _, part := range []string{v.Listen, v.Speak} {
		if gap := chatGap("voice", ready, 1, func(o chatOffer) bool { return o.Name == part }); gap != nil {
			return gap
		}
	}
	return nil
}

// chatSearchGaps: web search by the models' own providers, or by the search
// service, and deep research, which needs one of them.
func (s *Server) chatSearchGaps(ctx context.Context, cfg store.ChatAdminSettings, all []chatCandidate) []chatFeatureGap {
	off := slices.Contains(cfg.ToolsOff, store.ChatToolWebSearch)
	works := slices.ContainsFunc(all, func(c chatCandidate) bool {
		return c.state() == "" && c.offer.chats() && s.chatCanSearch(ctx, nil, c.offer.Name)
	})
	answers := s.chatSearchAnswers(ctx)
	out := []chatFeatureGap{}
	gap := func(feature, reason string) {
		out = append(out, chatFeatureGap{Feature: feature, Reason: reason, Models: []string{}, Upstreams: []string{}, Link: chatGapLinks[chatNotConfigured]})
	}
	switch {
	case off:
	case cfg.Search.Ready() && !answers:
		// Some models may search by themselves; the others have lost it.
		gap("web_search", chatNotResponding)
	case !works && !cfg.Search.Ready():
		gap("web_search", chatNotConfigured)
	}
	if cfg.ResearchEnabled && !works {
		gap("research", chatNeedsOther)
	}
	return out
}

func (s *Server) handleAdminChatFeatures(w http.ResponseWriter, r *http.Request) {
	gaps, err := s.chatFeatureGaps(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"gaps": gaps})
}
