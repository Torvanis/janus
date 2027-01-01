package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/secgw"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// What administrators set up, and people choose, about voices made of steps
// (chat_voice_pipe.go).

// chatVoiceSteps is the voice as the chat page needs it, nil when it cannot be
// used now, and then why: a model of it is gone or off, does not respond, or
// Child Safety keeps the person from one. The administrator's choice of the models is all the permission
// they need, as with the model that names chats.
func (s *Server) chatVoiceSteps(ctx context.Context, eng *secgw.Engine, userID string, v store.ChatVoiceSteps) (*chatVoiceModel, string) {
	for _, name := range []string{v.Listen, v.Speak} {
		if why := s.chatStepUsable(ctx, eng, userID, name); why != "" {
			return nil, why
		}
	}
	return &chatVoiceModel{Name: v.Ref(), Label: v.Name, Kind: voice.Steps, Voices: stepsVoices(v)}, ""
}

// stepsVoices are the voices to choose from, the default first.
func stepsVoices(v store.ChatVoiceSteps) []voice.Voice {
	out := []voice.Voice{}
	for _, id := range append([]string{v.Voice}, v.Voices...) {
		if id != "" && !slices.ContainsFunc(out, func(o voice.Voice) bool { return o.ID == id }) {
			out = append(out, voice.Voice{ID: id, Label: voiceLabel(id)})
		}
	}
	return out
}

// usualVoice is what is remembered of a speech model's list of voices.
type usualVoice struct {
	name string
	due  time.Time
}

// spokenVoice is the voice to ask a speech model for when the person chose
// none: the administrator's choice, else the first of the list, which is the
// one the pages name and play. Many engines refuse a request without one. ""
// is for a model that lists none and speaks with a default of its own.
func (s *Server) spokenVoice(ctx context.Context, v store.ChatVoiceSteps) string {
	if known := stepsVoices(v); len(known) > 0 {
		return known[0].ID
	}
	if had, ok := s.voice.usual.Load(v.Speak); ok && time.Now().Before(had.(usualVoice).due) {
		return had.(usualVoice).name
	}
	now := usualVoice{due: time.Now().Add(time.Minute)} // an engine that is starting
	if names := s.speechVoices(ctx, v.Speak); len(names) > 0 {
		now = usualVoice{name: names[0], due: time.Now().Add(5 * time.Minute)}
	}
	if ctx.Err() == nil {
		s.voice.usual.Store(v.Speak, now)
	}
	return now.name
}

// voiceLabel makes a provider's name of a voice readable: "alloy" and "ryan"
// are names, "af_heart" stays what it is.
func voiceLabel(id string) string {
	if strings.ToLower(id) != id || strings.ContainsAny(id, "_-./0123456789") {
		return id
	}
	return strings.ToUpper(id[:1]) + id[1:]
}

// knows reports whether the model has a voice by that name.
func (m *chatVoiceModel) knows(name string) bool {
	if m.Kind != voice.Steps {
		return voice.KnownVoice(m.Kind, name)
	}
	return slices.ContainsFunc(m.Voices, func(v voice.Voice) bool { return v.ID == name })
}

// speechModel is a model an administrator can build a voice with.
type speechModel struct {
	Name string `json:"name"`
	// Live says that a speech-to-text model takes speech while it is said.
	Live bool `json:"live"`
}

// speechModels are the enabled models that listen, and those that speak.
func (s *Server) speechModels(ctx context.Context) (listen, speak []speechModel) {
	listen, speak = []speechModel{}, []speechModel{}
	add := func(name string, m *store.Model) {
		if m == nil {
			return
		}
		if slices.Contains(m.Modalities, adapter.ModalitySTT) && !slices.ContainsFunc(listen, func(o speechModel) bool { return o.Name == name }) {
			live := false
			if up, err := s.cachedUpstreamByID(ctx, m.UpstreamID); err == nil && plainSpeech(m.AdapterType) {
				_, live = voice.DictationFor(up.BaseURL, m.Name)
			}
			listen = append(listen, speechModel{Name: name, Live: live})
		}
		if slices.Contains(m.Modalities, adapter.ModalityTTS) && !slices.ContainsFunc(speak, func(o speechModel) bool { return o.Name == name }) {
			speak = append(speak, speechModel{Name: name})
		}
	}
	models, err := s.Store.ListModels(ctx, store.ModelFilter{Status: store.ModelEnabled, Servable: true, Live: true})
	if err != nil {
		s.Logger.WarnContext(ctx, "list speech models", "error", err.Error())
		return listen, speak
	}
	for _, m := range models {
		add(m.PublicName(), m)
	}
	managed, err := s.Store.ListManagedModels(ctx, store.ManagedModelFilter{Kind: store.ManagedKindAlias})
	if err != nil {
		s.Logger.WarnContext(ctx, "list speech models", "error", err.Error())
		return listen, speak
	}
	for _, mm := range managed {
		if resolved, err := s.cachedResolveModel(ctx, mm.Name); err == nil {
			add(mm.Name, resolved.Model)
		}
	}
	return listen, speak
}

// openAISpeechVoices: https://developers.openai.com/api/docs/guides/text-to-speech.
var openAISpeechVoices = []string{"alloy", "ash", "ballad", "coral", "echo", "fable", "marin", "cedar", "nova", "onyx", "sage", "shimmer", "verse"}

// Groq's: https://console.groq.com/docs/text-to-speech/orpheus.
var (
	groqEnglishVoices = []string{"autumn", "diana", "hannah", "austin", "daniel", "troy"}
	groqArabicVoices  = []string{"abdullah", "fahad", "sultan", "lulwa", "noura", "aisha"}
)

// speechVoices are the voices a text-to-speech model offers. OpenAI and Groq
// have no list to ask for; engines people run themselves mostly do. Empty when nobody says:
// the administrator types the name then.
func (s *Server) speechVoices(ctx context.Context, name string) []string {
	resolved, err := s.cachedResolveModel(ctx, name)
	if err != nil || resolved.Model == nil {
		return nil
	}
	m := resolved.Model
	if m.AdapterType == "gemini" {
		return adapter.GeminiSpeechVoices()
	}
	up, err := s.cachedUpstreamByID(ctx, m.UpstreamID)
	if err != nil || !plainSpeech(m.AdapterType) {
		return nil
	}
	if strings.HasPrefix(m.Name, "gpt-") || strings.HasPrefix(m.Name, "tts-1") {
		if strings.HasPrefix(m.Name, "tts-1") {
			return []string{"alloy", "ash", "coral", "echo", "fable", "nova", "onyx", "sage", "shimmer"}
		}
		return openAISpeechVoices
	}
	if adapter.CapabilityProvider(up.AdapterType, up.BaseURL) == "groq" {
		if strings.Contains(m.Name, "arabic") {
			return groqArabicVoices
		}
		return groqEnglishVoices
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, adapter.JoinURL(up.BaseURL, "/v1/audio/voices")+"?"+url.Values{"model": {m.Name}}.Encode(), nil)
	if err != nil {
		return nil
	}
	if key, err := s.Cipher.Decrypt(up.EncryptedKey()); err == nil && key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := s.ownUpstreamClient(ctx, up.ID, up.BaseURL).Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	return readVoices(raw)
}

// readVoices reads a list of voices: {"voices": [...]} or {"data": [...]} or
// just the list, of names or of objects that have one.
func readVoices(raw []byte) (out []string) {
	var list []any
	if json.Unmarshal(raw, &list) != nil {
		var body map[string]any
		if json.Unmarshal(raw, &body) != nil {
			return nil
		}
		for _, key := range []string{"voices", "data"} {
			if l, ok := body[key].([]any); ok && len(list) == 0 {
				list = l
			}
		}
	}
	for _, v := range list {
		name, _ := v.(string)
		if o, ok := v.(map[string]any); ok {
			for _, key := range []string{"id", "voice_id", "voice", "name"} {
				if s, _ := o[key].(string); name == "" {
					name = s
				}
			}
		}
		if name = strings.TrimSpace(name); name != "" && len(name) <= 200 && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// handleAdminVoiceNames lists a text-to-speech model's voices for the
// administrator who builds a voice with it.
func (s *Server) handleAdminVoiceNames(w http.ResponseWriter, r *http.Request) {
	names := s.speechVoices(r.Context(), strings.TrimSpace(r.URL.Query().Get("model")))
	if names == nil {
		names = []string{}
	}
	WriteJSON(w, http.StatusOK, map[string]any{"voices": names})
}

// saveVoiceSteps completes voices an administrator saves: both models must
// exist and do what they were chosen for, and the voices people can choose
// from are asked of the speech model.
func (s *Server) saveVoiceSteps(ctx context.Context, before, next []store.ChatVoiceSteps) error {
	listen, speak := s.speechModels(ctx)
	is := func(list []speechModel, name string) bool {
		return slices.ContainsFunc(list, func(m speechModel) bool { return m.Name == strings.TrimSpace(name) })
	}
	for i := range next {
		v := &next[i]
		had := slices.IndexFunc(before, func(o store.ChatVoiceSteps) bool { return o.ID == v.ID && v.ID != "" })
		same := had >= 0 && before[had].Listen == v.Listen && before[had].Speak == v.Speak
		if !same { // one whose model is off today can still be saved as it is
			if v.Listen != "" && !is(listen, v.Listen) {
				return ErrInvalidRequest(v.Listen + " is not an enabled speech-to-text model.").WithParam("voice_steps")
			}
			if v.Speak != "" && !is(speak, v.Speak) {
				return ErrInvalidRequest(v.Speak + " is not an enabled text-to-speech model.").WithParam("voice_steps")
			}
		}
		v.Voices = nil
		if names := s.speechVoices(ctx, v.Speak); len(names) > 0 {
			v.Voices = names
		} else if same {
			v.Voices = before[had].Voices
		}
	}
	return nil
}

// checkedVoice is the name of a voice made of steps the person could use
// instead of a live one, "" for none.
func (c *voiceCall) checkedVoice(ctx context.Context, eng *secgw.Engine) string {
	if c.chat == nil {
		return ""
	}
	for _, v := range c.s.chatAdmin(ctx).VoiceSteps {
		if m, _ := c.s.chatVoiceSteps(ctx, eng, c.event.UserID, v); m != nil {
			return m.Label
		}
	}
	return ""
}

// sayStepsSample lets a person hear a voice made of steps, or an administrator
// one that is not saved yet: a short request to its speech model, theirs like
// any other. It answers as handleChatVoiceSample does.
func (s *Server) sayStepsSample(w http.ResponseWriter, r *http.Request, ref, speak, name string) {
	ctx := r.Context()
	user := UserFrom(ctx)
	eng, err := s.secgwEngine(ctx)
	if err != nil || childVoiceRefused(eng, user.ID) {
		WriteError(w, r, errChatVoice("child"))
		return
	}
	cfg := s.chatAdmin(ctx)
	steps, why := cfg.StepsVoice(ref), chatNoModel
	if steps != nil {
		var usable *chatVoiceModel
		if usable, why = s.chatVoiceSteps(ctx, eng, user.ID, *steps); usable == nil {
			steps = nil
		}
	}
	switch {
	case speak != "" && user.IsAdmin():
		if _, all := s.speechModels(ctx); !slices.ContainsFunc(all, func(m speechModel) bool { return m.Name == speak }) {
			WriteError(w, r, ErrInvalidRequest(speak+" is not an enabled text-to-speech model.").WithParam("speak"))
			return
		}
		steps = &store.ChatVoiceSteps{Speak: speak, Voice: name}
	case !cfg.VoiceEnabled:
		WriteError(w, r, errChatVoice("off"))
		return
	case steps == nil && why == chatNotResponding:
		WriteError(w, r, errChatVoice(why))
		return
	case steps == nil:
		WriteError(w, r, ErrInvalidRequest("This voice is not available. Pick another one from the list.").WithParam("voice_model"))
		return
	}
	if ok, resetAt := s.RateLimits.Allow("voice_sample|"+user.ID, voiceSamplesPerMinute, time.Now()); !ok {
		WriteError(w, r, ErrRateLimited("That is a lot of voice samples in a short time. Wait a moment and try again.").WithReset(resetAt))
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
	if name == "" {
		name = s.spokenVoice(ctx, *steps)
	}
	s.sendSpeech(w, r, s.speechPipe(r, "", token, voiceSampleClientApp, steps, name), voiceSampleText, nil)
}
