package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/voice"
)

// Read aloud: a finished reply, read by a speech model at the press of a
// button (owner's wish of 2026-12-31).
//
// The page names a reply of the person's own chat, never a text, and asks for
// it part by part: the next one while the last one is playing. So the first
// words are heard soon, a long reply is not made in advance, and nothing more
// is made once the person stops. Each part is one request to the speech model
// through the gateway, as a sentence of a voice call is (chat_voice_speak.go):
// quotas, security checks, metering and the request log apply. The sound goes
// to the page as it is made and is kept nowhere.

const (
	// readAloudClientApp names it in the request log.
	readAloudClientApp = store.ChatReadAloudClientApp
	// readAloudPerMinute is per person, on all replicas together. A part is
	// some ten seconds of speech, so nobody who listens comes near it.
	readAloudPerMinute = 60
	// readAloudPart is how many letters (voice.Length) the parts have at most.
	// Groq's Orpheus takes 200, and an engine that sends its speech in one
	// piece must make it within speechSlow.
	readAloudPart = 200
)

// --- which voice -----------------------------------------------------------------

// chatReader is what reads replies aloud for a person.
type chatReader struct {
	// Name is the voice as people know it, and Voice how it sounds: "" when
	// only the engine can say (spokenVoice).
	Name  string
	Voice string
	// Chosen says that it is the voice the person picked for calls.
	Chosen bool
	// Ahead is how many parts the page asks for at once: two of a model that
	// sends its speech only when all of it is made.
	Ahead int
	steps store.ChatVoiceSteps
	// granted: the person may use the model by themselves. A voice made of
	// steps needs no grant, as in calls: the administrator chose its models
	// for everyone.
	granted bool
}

// chatReaderView is Read aloud as the chat page needs it (part of the catalog).
type chatReaderView struct {
	Available bool `json:"available"`
	// Reason says why not, as chatVoiceView does.
	Reason string `json:"reason,omitempty"`
	Name   string `json:"name,omitempty"`
	Voice  string `json:"voice,omitempty"`
	Chosen bool   `json:"chosen,omitempty"`
	Ahead  int    `json:"ahead,omitempty"`
}

func (s *Server) chatReaderView(ctx context.Context, user *store.User) chatReaderView {
	r, why := s.chatReaderFor(ctx, user)
	if r == nil {
		return chatReaderView{Reason: why}
	}
	view := chatReaderView{Available: true, Name: r.Name, Chosen: r.Chosen, Ahead: r.Ahead}
	if r.Voice != "" {
		view.Voice = voiceLabel(r.Voice)
	}
	return view
}

// Where a speech model runs, best first: nobody is made to pay for a provider
// while a model of the organization's own can do it.
const (
	speaksHere    = iota // at an address inside the network
	speaksOutside        // at an address Janus does not know
	speaksCloud          // at a provider that charges for it, or on a plan
	speaksEnding         // and that is about to be turned off
)

// chatReaderFor picks who reads aloud: the person's own voice for calls when it
// is made of steps, else the first voice made of steps, else the first speech
// model they may use, each time the ones that run here first. A live voice
// cannot be trusted to say a text word for word and is never used. nil comes
// with the reason (errReadAloud).
func (s *Server) chatReaderFor(ctx context.Context, user *store.User) (*chatReader, string) {
	cfg := s.chatAdmin(ctx)
	if !cfg.VoiceEnabled {
		return nil, "off"
	}
	eng, err := s.secgwEngine(ctx)
	if err != nil || childVoiceRefused(eng, user.ID) {
		return nil, "child"
	}
	var mine store.ChatUserSetting
	if set, err := s.Store.ChatUserSettings(ctx, user.ID); err != nil {
		s.Logger.WarnContext(ctx, "read aloud: read the person's voice", "error", err.Error())
	} else if set != nil {
		mine = *set
	}
	type candidate struct {
		chatReader
		at int
	}
	var all []candidate
	why := chatNoModel
	for _, v := range cfg.VoiceSteps {
		if reason := s.chatStepUsable(ctx, eng, user.ID, v.Speak); reason != "" {
			if reason == chatNotResponding {
				why = reason
			}
			continue
		}
		at, ahead, _ := s.speaksAt(ctx, v.Speak)
		r := chatReader{Name: v.Name, Ahead: ahead, steps: v}
		if known := stepsVoices(v); len(known) > 0 {
			r.Voice = known[0].ID
		}
		if v.Ref() == mine.VoiceModel {
			// Their own choice, wherever it runs.
			if r.Chosen = true; slices.ContainsFunc(stepsVoices(v), func(o voice.Voice) bool { return o.ID == mine.VoiceName }) {
				r.Voice = mine.VoiceName
			}
			return &r, ""
		}
		all = append(all, candidate{r, at})
	}
	offers := s.chatOffers(ctx, user)
	for _, o := range offers {
		if !offerSpeaks(o) {
			continue
		}
		if !o.Responding {
			why = chatNotResponding
			continue
		}
		at, ahead, usual := s.speaksAt(ctx, o.Name)
		all = append(all, candidate{chatReader{Name: o.Name, Voice: usual, Ahead: ahead, granted: true, steps: store.ChatVoiceSteps{Speak: o.Name}}, at})
	}
	if len(all) == 0 {
		return nil, why
	}
	first := slices.MinFunc(all, func(a, b candidate) int { return cmp.Compare(a.at, b.at) })
	return &first.chatReader, ""
}

// speaksAt says where a speech model runs (the worst place, when several may
// serve the name), how many parts of a text to ask it for at once, and the
// voice to ask it for when nobody chose one, where that is known without
// asking the engine (spokenVoice does).
func (s *Server) speaksAt(ctx context.Context, name string) (at, ahead int, usual string) {
	if subscription.IsPersonalModel(name) {
		return speaksCloud, 2, ""
	}
	ahead = 1
	for _, m := range s.chatServing(ctx, name) {
		up, err := s.cachedUpstreamByID(ctx, m.UpstreamID)
		if err != nil || up == nil {
			continue
		}
		if !plainSpeech(up.AdapterType) {
			ahead = 2
		}
		if adapter.MetadataProvider(up.AdapterType, up.BaseURL) == "openai" {
			usual = openAISpeechVoices[0]
		}
		at = max(at, speechPlace(up.AdapterType, up.BaseURL, m.Name))
	}
	return at, ahead, usual
}

func speechPlace(adapterType, baseURL, model string) int {
	switch {
	case adapter.MetadataProvider(adapterType, baseURL) == "openai" && (strings.HasPrefix(model, "tts-1") || strings.HasPrefix(model, "gpt-4o-mini-tts")):
		return speaksEnding // OpenAI turns them off on 2027-01-06
	case !plainSpeech(adapterType) || adapter.CapabilityProvider(adapterType, baseURL) != "":
		return speaksCloud
	case insideAddress(baseURL):
		return speaksHere
	}
	return speaksOutside
}

// insideAddress reports an address that only works inside a network: a private
// one, or a name without a public ending.
func insideAddress(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	return !strings.Contains(host, ".") || slices.ContainsFunc([]string{".svc", ".cluster.local", ".local", ".internal", ".lan", ".home", ".localhost", ".home.arpa"},
		func(end string) bool { return strings.HasSuffix(host, end) })
}

func errReadAloud(reason string) *APIError {
	switch reason {
	case "off":
		return chatTurnedOff("Read aloud")
	case "child":
		return errFamily(familyVoiceNotice)
	case chatNotResponding:
		return newError(http.StatusServiceUnavailable, CodeUpstreamDown, "server_error",
			"Nothing can be read aloud at the moment: the speech model is not responding. Try again later.")
	}
	return ErrForbidden("No speech model is available to you. An administrator can turn one on.")
}

// --- what is read ----------------------------------------------------------------

// readAloudParts cuts a reply into what is asked of the speech model at a
// time: the first sentence alone, so that it is heard soon, then a few
// together, which sound better that way.
func readAloudParts(text string) []string {
	cut := voice.Sentences{Pauses: true}
	var out []string
	for i, piece := range append(cut.Add(text), cut.End()...) {
		last := len(out) - 1
		if i >= 2 {
			if both := out[last] + " " + piece; voice.Length(both) <= readAloudPart {
				out[last] = both
				continue
			}
		}
		out = append(out, piece)
	}
	return out
}

// readableReply is the text of a reply that can be read aloud, or why not.
func (s *Server) readableReply(ctx context.Context, user *store.User, conversation, message string) (string, error) {
	if _, err := s.Store.ChatConversation(ctx, user.ID, conversation); err != nil {
		return "", chatNotFound(err)
	}
	m, err := s.Store.ChatMessage(ctx, message)
	if err == nil && m.ConversationID != conversation {
		err = store.ErrNotFound
	}
	if err != nil {
		return "", chatNotFound(err)
	}
	spoken := s.chatDecodeSpoken(m.SpokenEnc)
	switch {
	case m.Role != store.ChatRoleAssistant:
		return "", ErrInvalidRequest("Only replies can be read aloud.")
	case m.Status == store.ChatStatusStreaming:
		return "", ErrInvalidRequest("This reply is still being written. Wait until it is finished.")
	case m.Status != store.ChatStatusComplete && m.Status != store.ChatStatusStopped:
		return "", ErrInvalidRequest("This reply cannot be read aloud: it was not finished.")
	case spoken != nil && (spoken.Voice || spoken.Heard != ""):
		return "", ErrInvalidRequest("This reply was already spoken in a voice call.")
	}
	return s.chatDecrypt(m.ContentEnc), nil
}

// handleChatReadAloud reads one part of a reply aloud. It answers as
// handleChatVoiceSample does, one JSON object a line. The first one says how
// many parts there are, so that the page can ask for the next one early.
func (s *Server) handleChatReadAloud(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Part int `json:"part"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	ctx := withLookups(r.Context())
	user, conversation, message := UserFrom(ctx), chi.URLParam(r, "id"), chi.URLParam(r, "message")
	text, err := s.readableReply(ctx, user, conversation, message)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	reader, why := s.chatReaderFor(ctx, user)
	if reader == nil {
		WriteError(w, r, errReadAloud(why))
		return
	}
	parts := readAloudParts(text)
	switch {
	case len(parts) == 0:
		WriteError(w, r, ErrInvalidRequest("There is nothing to read aloud in this reply. Code, tables, formulas and web addresses are left out."))
		return
	case body.Part < 0 || body.Part >= len(parts):
		WriteError(w, r, ErrInvalidRequest("This reply has no such part.").WithParam("part"))
		return
	}
	if ok, resetAt := s.RateLimits.Allow("read_aloud|"+user.ID, readAloudPerMinute, time.Now()); !ok {
		WriteError(w, r, ErrRateLimited("That is a lot of reading aloud in a short time. Wait a moment and try again.").WithReset(resetAt))
		return
	}
	team, err := s.chatBillingTeam(ctx, user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	token, err := s.Store.ChatToken(ctx, user.ID, team)
	if err != nil {
		WriteError(w, r, teamContextError(err))
		return
	}
	if reader.Voice == "" {
		reader.Voice = s.spokenVoice(ctx, reader.steps)
	}
	p := s.speechPipe(r, conversation, token, readAloudClientApp, &reader.steps, reader.Voice)
	p.granted = reader.granted
	p.origin.messageID = message
	s.sendSpeech(w, r, p, parts[body.Part], map[string]any{"parts": len(parts)})
}

// --- speech without a call -------------------------------------------------------

// speechPipe is a chatPipe that only speaks: for a sample of a voice, or a
// reply that is read aloud.
func (s *Server) speechPipe(r *http.Request, conversation string, token *store.Token, app string, steps *store.ChatVoiceSteps, name string) *chatPipe {
	c := s.voiceCallFromPage(r, voice.Steps, conversation, token, app)
	c.event.ID = "" // its requests belong to no call
	p := newChatPipe(&chatVoice{s: s, c: c, page: r, start: &chatVoiceStart{ConversationID: conversation, Kind: voice.Steps, Steps: steps, Voice: name}})
	p.app = app
	return p
}

// sendSpeech has p say text and passes the speech on as it is made, one JSON
// object a line: first (at once, when there is one), the speech, and done at
// the end. What goes wrong before the first line is a normal error.
func (s *Server) sendSpeech(w http.ResponseWriter, r *http.Request, p *chatPipe, text string, first map[string]any) {
	flush, lines, begun := http.NewResponseController(w), json.NewEncoder(w), false
	send := func(line map[string]any) {
		if !begun {
			begun = true
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
		}
		_ = lines.Encode(line)
		_ = flush.Flush()
	}
	if first != nil {
		send(first)
	}
	silent, apiErr := p.synthesize(r.Context(), text, func(pcm []byte) { send(map[string]any{"pcm": pcm}) })
	switch {
	case apiErr == nil:
		_ = lines.Encode(map[string]any{"done": true})
	case silent && first != nil:
		// A part the voice has no sound for. The page decides whether that is
		// all of the reply, or one to skip.
		_ = lines.Encode(map[string]any{"done": true, "silent": true})
	case !begun:
		WriteError(w, r, apiErr)
	default:
		_ = lines.Encode(map[string]any{"error": apiErr})
	}
}

// chatStepUsable says why a model of a voice made of steps cannot be used now,
// "" when it can.
func (s *Server) chatStepUsable(ctx context.Context, eng *secgw.Engine, userID, name string) string {
	resolved, err := s.cachedResolveModel(ctx, name)
	if err != nil || resolved.Model == nil {
		return chatNoModel
	}
	id := managedID(resolved)
	if m := resolved.Model; familyModelBlocked(eng, userID, name, id, m.ID, m.PublicName(), m.Name) {
		return chatNoModel
	}
	if s.modelsDown(ctx)[cmp.Or(id, resolved.Model.ID)] {
		return chatNotResponding
	}
	return ""
}
