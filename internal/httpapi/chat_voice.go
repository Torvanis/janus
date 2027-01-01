package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/voice"
)

// Voice calls in Janus Chat.
//
// The browser talks to Janus and Janus talks to the voice provider: the call
// is a relay call like any other (voice.go), with the same limits, checks,
// quotas, metering, record and shutdown. What differs is here and in
// chat_voice_call.go: it is opened by a signed-in person's browser instead of
// a token, Janus writes the session itself, and what is said becomes messages
// of the chat. The voice model only talks. When it needs an answer, the
// person's own chat model gives it, as a normal chat reply.

const (
	// chatVoiceClientApp names the call in the request log.
	chatVoiceClientApp = "janus-chat-voice"
	// chatVoiceProtocol is the WebSocket subprotocol. The browser offers it
	// with the ticket beside it: unlike the address, that is not logged.
	chatVoiceProtocol = "janus-chat-voice"
	chatVoiceTicket   = "ticket."
	// chatVoiceTicketLife is how long a ticket waits for its call.
	chatVoiceTicketLife = 30 * time.Second
)

// --- who may talk, and to which voice models -----------------------------------

type chatVoiceModel struct {
	Name  string         `json:"name"`
	Label string         `json:"label"`
	Kind  voice.Protocol `json:"kind"`
	// Voices are the model's own; without them those of its kind apply.
	Voices []voice.Voice `json:"voices,omitempty"`
	// Plan marks a model of the person's own plan.
	Plan bool `json:"plan,omitempty"`
}

// chatVoiceView is voice as the chat page needs it (part of the catalog).
type chatVoiceView struct {
	Available bool `json:"available"`
	// Reason says why not: off (the administrator), child (Child Safety),
	// no_model or not_responding.
	Reason       string                           `json:"reason,omitempty"`
	Models       []chatVoiceModel                 `json:"models"`
	DefaultModel string                           `json:"default_model"`
	DefaultVoice string                           `json:"default_voice"`
	Voices       map[voice.Protocol][]voice.Voice `json:"voices"`
}

// chatVoiceFor is what a person may talk to.
func (s *Server) chatVoiceFor(ctx context.Context, user *store.User, labels map[string]store.ChatLabel) chatVoiceView {
	cfg := s.chatAdmin(ctx)
	out := chatVoiceView{Models: []chatVoiceModel{}, Voices: map[voice.Protocol][]voice.Voice{}}
	if !cfg.VoiceEnabled {
		out.Reason = "off"
		return out
	}
	eng, err := s.secgwEngine(ctx)
	if err != nil || childVoiceRefused(eng, user.ID) {
		out.Reason = "child"
		return out
	}
	none := chatNoModel
	add := func(id, name string, m *store.Model, responding bool) {
		if m == nil || !relayable(m) || !chatVoiceModelOn(cfg, name) || familyModelBlocked(eng, user.ID, id, name, m.ID, m.PublicName(), m.Name) {
			return
		}
		if !responding {
			none = chatNotResponding
			return
		}
		kind, _ := voice.ForModel(m.Name)
		label := labels[id].Name
		if label == "" {
			label = name
		}
		out.Models = append(out.Models, chatVoiceModel{Name: name, Label: label, Kind: kind})
		out.Voices[kind] = voice.Voices(kind)
	}
	for _, o := range s.chatOffers(ctx, user) {
		if o.Model != nil {
			add(o.Model.ID, o.Name, o.Model, o.Responding)
		} else if o.Managed != nil {
			if resolved, err := s.cachedResolveModel(ctx, o.Name); err == nil {
				add(o.Managed.ID, o.Name, resolved.Model, o.Responding)
			}
		}
	}
	for _, v := range cfg.VoiceSteps {
		m, why := s.chatVoiceSteps(ctx, eng, user.ID, v)
		if m != nil {
			out.Models = append(out.Models, *m)
		} else if why == chatNotResponding {
			none = why
		}
	}
	for _, m := range s.planVoiceModels(ctx, user, cfg) {
		if familyModelBlocked(eng, user.ID, m.Name) {
			continue
		}
		out.Models = append(out.Models, m)
		out.Voices[m.Kind] = voice.Voices(m.Kind)
	}
	if len(out.Models) == 0 {
		out.Reason = none
		return out
	}
	out.Available = true
	sortVoices(out.Models)
	out.DefaultModel, out.DefaultVoice = out.Models[0].Name, cfg.VoiceName
	if out.has(cfg.VoiceModel) != nil {
		out.DefaultModel = cfg.VoiceModel
	}
	return out
}

// voiceOrder is the order voices are listed in; the first one is the default
// until somebody chooses. What the organization offers comes first: GPT-Live,
// which hears the person while it speaks, the other live voices, then the ones
// made of two speech models. After them the person's own plans, the
// experimental ChatGPT one last.
var voiceOrder = []voice.Protocol{voice.OpenAILive, voice.OpenAIRealtime, voice.XAIRealtime, voice.Steps, voice.ChatGPTLive}

func sortVoices(models []chatVoiceModel) {
	place := func(m chatVoiceModel) int {
		at := slices.Index(voiceOrder, m.Kind)
		if m.Plan {
			at += len(voiceOrder)
		}
		return at
	}
	slices.SortStableFunc(models, func(a, b chatVoiceModel) int { return place(a) - place(b) })
}

// planVoiceModels are the voice models of the person's own plans that they
// turned on. The list of the organization's voice models does not name them:
// whether personal plans can be used in Chat is a switch of its own.
func (s *Server) planVoiceModels(ctx context.Context, user *store.User, cfg store.ChatAdminSettings) (out []chatVoiceModel) {
	if !cfg.PersonalPlans {
		return nil
	}
	plans, err := s.personalCatalog(ctx, user)
	if err != nil {
		s.Logger.WarnContext(ctx, "list the voice models of personal plans", "error", err.Error())
		return nil
	}
	for _, m := range plans {
		name, _ := m["id"].(string)
		id, native, _ := subscription.ParseModel(name)
		provider, _ := subscription.Get(id)
		if _, offers := provider.(subscription.LiveVoice); !offers {
			continue
		}
		if kind, ok := voice.ForModel(native); ok {
			label := native + " (your plan)"
			if kind == voice.ChatGPTLive {
				label = "Your ChatGPT plan (experimental)"
			}
			out = append(out, chatVoiceModel{Name: name, Label: label, Kind: kind, Plan: true})
		}
	}
	return out
}

// planVoiceRefusal says why the voice of a person's plan is not on offer.
func (s *Server) planVoiceRefusal(ctx context.Context, user *store.User, model string) error {
	if err := s.chatModelAllowed(ctx, model); err != nil {
		return err
	}
	if _, apiErr := s.planVoiceRoute(ctx, user, nil, model); apiErr != nil {
		return apiErr
	}
	return ErrForbidden("The voice of your own plan is not available to you in Chat. Pick another voice model in the chat's settings.")
}

func (v chatVoiceView) has(name string) *chatVoiceModel {
	for i := range v.Models {
		if v.Models[i].Name == name {
			return &v.Models[i]
		}
	}
	return nil
}

func chatVoiceModelOn(cfg store.ChatAdminSettings, name string) bool {
	return len(cfg.VoiceModels) == 0 || slices.Contains(cfg.VoiceModels, name)
}

func errChatVoice(reason string) *APIError {
	switch reason {
	case "off":
		return chatTurnedOff("Voice")
	case "child":
		return errFamily(familyVoiceNotice)
	case chatNotResponding:
		return newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error",
			"Voice calls are not possible at the moment: the voice model is not responding. Try again later.")
	}
	return ErrForbidden("No voice model is available to you. An administrator can turn one on.")
}

// --- the ticket -------------------------------------------------------------------

// chatVoiceStart is what a ticket opens (stored with it).
type chatVoiceStart struct {
	ConversationID string         `json:"conversation_id"`
	TeamID         string         `json:"team_id"`
	Model          string         `json:"model"` // the chat model that answers
	VoiceModel     string         `json:"voice_model"`
	Voice          string         `json:"voice"`
	Kind           voice.Protocol `json:"kind"`
	// Steps is the voice the administrator put together, for Kind
	// voice.Steps, and Pause the person's own setting for it.
	Steps *store.ChatVoiceSteps `json:"steps,omitempty"`
	Pause string                `json:"pause,omitempty"`
	// TimeZone is the browser's. It can say so when it asks for the ticket,
	// not when it opens the call.
	TimeZone string `json:"time_zone,omitempty"`
}

// name is what the voice is called where a model's name is shown.
func (v *chatVoiceStart) name() string {
	if v.Steps != nil {
		return v.Steps.Name
	}
	return v.VoiceModel
}

// sameOrigin holds a request a browser made against the address people use
// Janus at. A cookie goes along with a WebSocket that any website opens, and
// neither CORS nor the CSRF header protects those.
func (s *Server) sameOrigin(r *http.Request) *APIError {
	want := originOf(s.Config.PublicURL)
	if got := r.Header.Get("Origin"); want == "" || got != want {
		return ErrForbidden("Voice works only at the address this Janus is set up with, " + want + ". Open it there and try again.")
	}
	return nil
}

// originOf is the origin a browser sends for an address: no path, and no
// port when it is the scheme's own.
func originOf(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if p := u.Port(); (scheme == "https" && p == "443") || (scheme == "http" && p == "80") {
		host = strings.TrimSuffix(host, ":"+p)
	}
	return scheme + "://" + host
}

// handleChatVoiceTicket prepares a call. Everything that can be refused
// without calling the provider is refused here, where the page can show why.
func (s *Server) handleChatVoiceTicket(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFrom(ctx)
	var body struct {
		ConversationID string `json:"conversation_id"`
		Model          string `json:"model"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if apiErr := s.sameOrigin(r); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	start, err := s.chatVoiceStart(ctx, user, body.ConversationID, strings.TrimSpace(body.Model))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	start.TimeZone = truncate(r.Header.Get(headerTimeZone), 64)
	// Asked again when the call opens: this is where the page can say it best.
	switch free, err := s.callAgain(ctx, start.ConversationID, user.ID, SessionFrom(ctx).ID); {
	case err != nil:
		WriteError(w, r, err)
		return
	case !free:
		WriteError(w, r, errChatHasCall())
		return
	}
	payload, err := json.Marshal(start)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		WriteError(w, r, err)
		return
	}
	ticket := hex.EncodeToString(secret)
	if err := s.Store.PutChatVoiceTicket(ctx, &store.ChatVoiceTicket{IDHash: ticketHash(ticket), UserID: user.ID, SessionID: SessionFrom(ctx).ID,
		Payload: string(payload), ExpiresAt: time.Now().UTC().Add(chatVoiceTicketLife)}); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusCreated, map[string]any{"ticket": ticket, "expires_in": int(chatVoiceTicketLife / time.Second),
		"voice_model": start.VoiceModel, "voice": start.Voice, "model": start.Model, "protocol": chatVoiceProtocol})
}

func ticketHash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

func (s *Server) chatVoiceStart(ctx context.Context, user *store.User, conversationID, model string) (*chatVoiceStart, error) {
	conv, err := s.Store.ChatConversation(ctx, user.ID, conversationID)
	if err != nil {
		return nil, chatNotFound(err)
	}
	view := s.chatVoiceFor(ctx, user, nil)
	if !view.Available {
		return nil, errChatVoice(view.Reason)
	}
	settings, err := s.Store.ChatUserSettings(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	chosen := view.has(settings.VoiceModel)
	if chosen == nil && subscription.IsPersonalModel(settings.VoiceModel) {
		// Their own plan cannot take the call. Another model would cost the
		// organization money, so the person decides, not Janus.
		return nil, s.planVoiceRefusal(ctx, user, settings.VoiceModel)
	}
	if chosen == nil {
		chosen = view.has(view.DefaultModel)
	}
	if model == "" {
		model = conv.ModelName
	}
	switch {
	case model == "":
		return nil, ErrInvalidRequest("Pick a chat model first. It gives the answers.").WithParam("model")
	case s.chatImageModel(ctx, model):
		return nil, ErrInvalidRequest("An image model cannot answer in a voice call. Pick a chat model.").WithParam("model")
	}
	if err := s.chatModelAllowed(ctx, model); err != nil {
		return nil, err
	}
	if err := s.chatModelAnswers(ctx, user, model, "the call was not started"); err != nil {
		return nil, err
	}
	team, err := s.chatBillingTeam(ctx, user)
	if err != nil {
		return nil, err
	}
	out := &chatVoiceStart{ConversationID: conv.ID, TeamID: team, Model: model, VoiceModel: chosen.Name, Kind: chosen.Kind}
	usual := []string{settings.VoiceName, view.DefaultVoice}
	if chosen.Kind == voice.Steps {
		usual = usual[:1] // it has a default of its own
	}
	for _, name := range usual {
		if out.Voice == "" && chosen.knows(name) {
			out.Voice = name
		}
	}
	if chosen.Kind == voice.Steps {
		out.Steps, out.Pause = s.chatAdmin(ctx).StepsVoice(chosen.Name), settings.VoicePause
		if out.Steps == nil {
			return nil, errChatVoice("no_model")
		}
		if out.Voice == "" {
			out.Voice = s.spokenVoice(ctx, *out.Steps)
		}
	}
	return out, nil
}

// --- the call ---------------------------------------------------------------------

// handleChatVoiceCall opens the call a ticket was made for.
func (s *Server) handleChatVoiceCall(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if apiErr := s.sameOrigin(r); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if !headerHas(r.Header, "Connection", "upgrade") || !headerHas(r.Header, "Upgrade", "websocket") {
		w.Header().Set("Upgrade", "websocket")
		WriteError(w, r, newError(http.StatusUpgradeRequired, CodeInvalidRequest, "invalid_request_error", "Voice calls use a WebSocket."))
		return
	}
	user, session := UserFrom(ctx), SessionFrom(ctx)
	payload, err := s.Store.UseChatVoiceTicket(ctx, ticketHash(offeredTicket(r)), user.ID, session.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		WriteError(w, r, ErrForbidden("This voice call was already opened, or took too long to open. Start it again."))
		return
	case err != nil:
		WriteError(w, r, err)
		return
	}
	var start chatVoiceStart
	if err := json.Unmarshal([]byte(payload), &start); err != nil {
		WriteError(w, r, err)
		return
	}
	token, err := s.Store.ChatToken(ctx, user.ID, start.TeamID)
	if err != nil {
		WriteError(w, r, teamContextError(err))
		return
	}
	call, v := s.newChatVoice(r, &start, token)
	if apiErr := s.voice.add(call, s.voiceSetting(ctx)); apiErr != nil {
		// The page cannot read an HTTP refusal of a WebSocket.
		v.refuseWith(w, r, apiErr)
		return
	}
	defer s.voice.remove(call)
	v.serve(w, r)
}

func offeredTicket(r *http.Request) string {
	for _, header := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(header, ",") {
			if t, ok := strings.CutPrefix(strings.TrimSpace(p), chatVoiceTicket); ok {
				return t
			}
		}
	}
	return ""
}

// newChatVoice builds the relay call for a browser. To the gateway's rules it
// is a call to the provider endpoint, made by the person from the browser's
// address with Chat's hidden token, like every other call Chat makes.
func (s *Server) newChatVoice(r *http.Request, start *chatVoiceStart, token *store.Token) (*voiceCall, *chatVoice) {
	c := s.voiceCallFromPage(r, start.Kind, start.ConversationID, token, chatVoiceClientApp)
	ctx := c.r.Context()
	page := r.Clone(ctx)
	page.Header.Set(headerTimeZone, start.TimeZone)
	v := &chatVoice{s: s, c: c, talk: c.codec.(voice.Dialogue), start: start, page: page, userID: UserFrom(ctx).ID,
		do: make(chan func(context.Context), 256), leave: make(chan struct{}), left: make(chan struct{})}
	v.log.lag = v.talk.SpeechLag().Milliseconds()
	c.chat = v
	if start.Steps != nil {
		c.pipe = newChatPipe(v)
	}
	c.confirm = func(ctx context.Context) (*voicePrincipal, error) { return c.confirmPage(ctx, start.VoiceModel) }
	return c, v
}

// voiceCallFromPage is a relay call opened by a signed-in person's browser.
func (s *Server) voiceCallFromPage(r *http.Request, kind voice.Protocol, conversationID string, token *store.Token, app string) *voiceCall {
	origin := s.chatOriginFor(r, conversationID, "", "")
	as := r.Clone(context.WithValue(r.Context(), ctxToken, token))
	as.URL = &url.URL{Path: voicePath(kind)}
	as.Header = origin.header
	as.Header.Set("X-Janus-Agent", app)
	return s.newVoiceCall(as, kind, time.Now())
}

// conversationID is the chat the call belongs to, "" for any other call.
func (c *voiceCall) conversationID() string {
	if c.chat == nil {
		return ""
	}
	return c.chat.start.ConversationID
}

// refuseWith answers a call there is no room for.
func (v *chatVoice) refuseWith(w http.ResponseWriter, r *http.Request, apiErr *APIError) {
	client, err := voice.Accept(w, r, chatVoiceProtocol)
	if err != nil {
		return
	}
	v.c.client = client
	v.c.refuse(context.WithoutCancel(r.Context()), apiErr)
}

// serve opens the browser's side, then the provider's, and runs the call.
func (v *chatVoice) serve(w http.ResponseWriter, r *http.Request) {
	c := v.c
	client, err := voice.Accept(w, r, chatVoiceProtocol)
	if err != nil {
		v.s.Logger.InfoContext(r.Context(), "voice: browser handshake failed", "error", err.Error(), "request_id", c.event.RequestID)
		return
	}
	client.SetReadLimit(4 * maxMicrophone)
	c.client = client
	ctx := context.WithoutCancel(v.page.Context())
	opening, cancel := context.WithTimeout(ctx, c.timing.open)
	defer cancel()
	if apiErr := v.open(opening); apiErr != nil {
		c.refuse(ctx, apiErr)
		v.dropEmpty(ctx)
		return
	}
	c.run(ctx)
}

// open admits the call, connects it and writes the session.
func (v *chatVoice) open(ctx context.Context) *APIError {
	c := v.c
	model := v.start.VoiceModel
	if c.pipe != nil {
		model = c.pipe.steps.Speak // the call is its model's in the request log
	}
	if apiErr := c.admit(ctx, model); apiErr != nil {
		return apiErr
	}
	setup, apiErr := v.setup(ctx)
	if apiErr != nil {
		return apiErr
	}
	if apiErr := c.openAs(ctx, v.talk.Open(*setup)); apiErr != nil {
		return apiErr
	}
	if v.talk.Asks() {
		// Who said what before, as context for judging a child's call: the
		// session has it as one text.
		var before []voice.Message
		for _, m := range setup.History {
			role := "assistant"
			if m.Caller {
				role = "user"
			}
			before = append(before, voice.Message{Role: role, Text: m.Text})
		}
		c.guard.childKnows(before)
	}
	return nil
}

// openAs connects an admitted call and begins the session with events Janus
// wrote.
func (c *voiceCall) openAs(ctx context.Context, events []map[string]any) *APIError {
	if c.codec.ModelInFirstEvent() {
		if apiErr := c.openWith(ctx, events[0]); apiErr != nil {
			return apiErr
		}
		events = events[1:]
	} else if apiErr := c.connect(ctx); apiErr != nil {
		return apiErr
	}
	for _, ev := range events {
		out, apiErr := c.checkClient(ctx, ev)
		if apiErr != nil {
			return c.hangUpEarly(ctx, apiErr)
		}
		c.pass(ctx, out)
	}
	return nil
}

// hangUpEarly undoes a connection whose session could not be written.
func (c *voiceCall) hangUpEarly(ctx context.Context, apiErr *APIError) *APIError {
	if c.provider != nil {
		_ = c.provider.CloseNow()
	}
	c.leavePool()
	if err := c.s.Store.DropVoiceSession(context.WithoutCancel(ctx), c.session.ID); err != nil {
		c.s.Logger.WarnContext(ctx, "remove voice session", "error", err.Error())
	}
	c.session = nil
	return apiErr
}

// confirmPage asks again whether the person at the browser may still be here:
// signed in, active, allowed to use Chat and voice, and the model still among
// those offered ("" = not asked). The relay asks the rest (grant, team, rules,
// quotas, policies).
func (c *voiceCall) confirmPage(ctx context.Context, model string) (*voicePrincipal, error) {
	s := c.s
	look := ctx
	if c.chat == nil || !c.chat.spokeWithin(2*c.timing.check) {
		// The person says nothing: an open call, and a voice that talks to
		// nobody, do not keep a session from timing out.
		look = auth.WithBackground(ctx)
	}
	switch _, err := s.Sessions.Get(look, SessionFrom(c.r.Context()).ID); {
	case errors.Is(err, auth.ErrNoSession):
		return nil, newError(http.StatusUnauthorized, CodeAuthentication, "authentication_error", "You were signed out, so the call ended.")
	case err != nil:
		return nil, s.authBackendError(err)
	}
	user, err := s.Store.UserByID(ctx, c.event.UserID)
	switch {
	case errors.Is(err, store.ErrNotFound), err == nil && !user.IsActive:
		return nil, ErrUserDisabled()
	case err != nil:
		return nil, s.authBackendError(err)
	}
	if ok, why := s.chatAllowedFor(ctx, user); !ok {
		return nil, ErrForbidden(why)
	}
	cfg := s.chatAdmin(ctx)
	if !cfg.VoiceEnabled {
		return nil, errChatVoice("off")
	}
	switch {
	case c.pipe != nil:
		if now := cfg.StepsVoice(model); now == nil || now.Listen != c.pipe.steps.Listen || now.Speak != c.pipe.steps.Speak {
			return nil, ErrForbidden("Your administrator changed or removed this voice. Start a new call.")
		}
	case model == "":
	case subscription.IsPersonalModel(model):
		if err := s.chatModelAllowed(ctx, model); err != nil {
			return nil, err
		}
	case !chatVoiceModelOn(cfg, model):
		return nil, ErrForbidden("Your administrator no longer offers this voice model in Chat.")
	}
	return &voicePrincipal{user: user, token: c.who.Load().token}, nil
}

// chatVoiceChoices is what an administrator can choose from.
type chatVoiceChoices struct {
	Models []chatVoiceModel                 `json:"models"`
	Voices map[voice.Protocol][]voice.Voice `json:"voices"`
	// Listen and Speak are what a voice can be put together from.
	Listen []speechModel `json:"listen"`
	Speak  []speechModel `json:"speak"`
}

func (s *Server) chatVoiceChoices(ctx context.Context) chatVoiceChoices {
	out := chatVoiceChoices{Models: []chatVoiceModel{}, Voices: map[voice.Protocol][]voice.Voice{}}
	out.Listen, out.Speak = s.speechModels(ctx)
	add := func(name string, m *store.Model) {
		if m == nil || !relayable(m) || slices.ContainsFunc(out.Models, func(o chatVoiceModel) bool { return o.Name == name }) {
			return
		}
		kind, _ := voice.ForModel(m.Name)
		out.Models = append(out.Models, chatVoiceModel{Name: name, Label: name, Kind: kind})
		out.Voices[kind] = voice.Voices(kind)
	}
	models, err := s.Store.ListModels(ctx, store.ModelFilter{Status: store.ModelEnabled, Servable: true, Live: true})
	if err != nil {
		s.Logger.WarnContext(ctx, "list voice models", "error", err.Error())
		return out
	}
	for _, m := range models {
		add(m.PublicName(), m)
	}
	managed, err := s.Store.ListManagedModels(ctx, store.ManagedModelFilter{})
	if err != nil {
		s.Logger.WarnContext(ctx, "list voice models", "error", err.Error())
		return out
	}
	for _, mm := range managed {
		if resolved, err := s.cachedResolveModel(ctx, mm.Name); err == nil {
			add(mm.Name, resolved.Model)
		}
	}
	sortVoices(out.Models)
	return out
}
