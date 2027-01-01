package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/store"
)

// Janus Chat settings: per-conversation (pin, instructions, temporary)
// and the user's own preferences for every chat (instructions, default
// and media models, tool switches, thinking effort, memory). Instructions
// become the leading system message of every request; trimming never
// drops them.

// chatMaxInstructionChars bounds both instruction fields.
const chatMaxInstructionChars = 8000

// chatConversationView is a conversation as the API shows it: the stored
// fields plus the decrypted instructions.
type chatConversationView struct {
	*store.ChatConversation
	Instructions string `json:"instructions"`
}

func (s *Server) chatConvView(c *store.ChatConversation) chatConversationView {
	return chatConversationView{ChatConversation: c, Instructions: s.chatDecrypt(c.InstructionsEnc)}
}

func validChatEffort(v string) bool { return slices.Contains(store.ChatReasoningEfforts, v) }

// chatSystemPrompt is what goes first in a request: the organization's
// instructions (Admin → Chat), the user's own, then the conversation's.
// Empty = no system message.
func (s *Server) chatSystemPrompt(r *http.Request, c *store.ChatConversation) string {
	var parts []string
	// The organization's instructions lead, then the user's, then the chat's.
	if v := s.chatOrgInstructions(r.Context()); v != "" {
		parts = append(parts, v)
	}
	// An administrator who turned personal instructions off: only the
	// organization's are sent (the stored ones are kept, unused).
	if !s.chatAdmin(r.Context()).InstructionsEnabled {
		return strings.Join(parts, "\n\n")
	}
	if st, err := s.Store.ChatUserSettings(r.Context(), c.UserID); err == nil {
		if v := strings.TrimSpace(s.chatDecrypt(st.InstructionsEnc)); v != "" {
			parts = append(parts, v)
		}
	}
	if v := strings.TrimSpace(s.chatDecrypt(c.InstructionsEnc)); v != "" {
		parts = append(parts, v)
	}
	return strings.Join(parts, "\n\n")
}

type chatSettingsBody struct {
	Instructions *string `json:"instructions"`
	DefaultModel *string `json:"default_model"`
	ImageModel   *string `json:"image_model"`
	VideoModel   *string `json:"video_model"`
	MusicModel   *string `json:"music_model"`
	// ToolsOff: the tools turned off for every chat (memory included:
	// it is the same switch as PUT /chat/memory).
	ToolsOff *[]string `json:"tools_off"`
	// ReasoningEffort: thinking effort for every chat ("" = default).
	ReasoningEffort *string `json:"reasoning_effort"`
	// ProviderSearch: let a model use its provider's own web search (on
	// unless turned off; the administrator can turn it off for everyone,
	// and Child Safety for an age range).
	ProviderSearch *bool `json:"provider_search"`
	// VoiceModel and VoiceName: who answers in a voice call ("" = the
	// organization's default).
	VoiceModel *string `json:"voice_model"`
	VoiceName  *string `json:"voice_name"`
	// VoicePause: how long a pause in a call may be before the answer
	// comes ("" = normal, short, long).
	VoicePause *string `json:"voice_pause"`
}

// chatSettingsView: the person's chat preferences, used in every chat
// (new and existing, temporary ones too). image/video/music_model are
// their own models for those functions ("" = automatic) when still
// available to them; tools_off and reasoning_effort are the chat tray's
// tool switches and the thinking setting.
type chatSettingsView struct {
	Instructions    string   `json:"instructions"`
	DefaultModel    string   `json:"default_model"`
	ImageModel      string   `json:"image_model"`
	VideoModel      string   `json:"video_model"`
	MusicModel      string   `json:"music_model"`
	ToolsOff        []string `json:"tools_off"`
	ReasoningEffort string   `json:"reasoning_effort"`
	ProviderSearch  bool     `json:"provider_search"`
	VoiceModel      string   `json:"voice_model"`
	VoiceName       string   `json:"voice_name"`
	VoicePause      string   `json:"voice_pause"`
}

func (s *Server) chatSettingsView(st *store.ChatUserSetting) chatSettingsView {
	return chatSettingsView{Instructions: s.chatDecrypt(st.InstructionsEnc), DefaultModel: st.DefaultModel,
		ImageModel: st.ImageModel, VideoModel: st.VideoModel, MusicModel: st.MusicModel,
		ToolsOff: chatUserToolsOff(st), ReasoningEffort: st.ReasoningEffort, ProviderSearch: !st.ProviderSearchOff,
		VoiceModel: st.VoiceModel, VoiceName: st.VoiceName, VoicePause: st.VoicePause}
}

// chatUserToolsOff is every tool the person turned off, memory included.
func chatUserToolsOff(st *store.ChatUserSetting) []string {
	off := slices.Clone(st.ToolsOff)
	if off == nil {
		off = []string{}
	}
	if st.MemoryOff && !slices.Contains(off, store.ChatToolMemory) {
		off = append(off, store.ChatToolMemory)
	}
	return store.CleanChatTools(off)
}

// chatPrefs is the person's lasting chat settings as a run applies them
// (the administrator's switches already applied to Effort).
type chatPrefs struct {
	ToolsOff []string
	Effort   string
	// ProviderSearchOff: the person wants Janus to search, not the
	// model's provider.
	ProviderSearchOff bool
}

func (s *Server) chatPrefsFor(ctx context.Context, userID string) chatPrefs {
	st, err := s.Store.ChatUserSettings(ctx, userID)
	if err != nil {
		s.Logger.WarnContext(ctx, "read chat settings for a reply", "error", err.Error())
		return chatPrefs{}
	}
	p := chatPrefs{ToolsOff: chatUserToolsOff(st), Effort: st.ReasoningEffort, ProviderSearchOff: st.ProviderSearchOff}
	if !s.chatAdmin(ctx).EffortEnabled {
		p.Effort = ""
	}
	return p
}

// chatTurnedOff is the answer to a request for something the
// administrator turned off for everyone.
func chatTurnedOff(what string) *APIError {
	return ErrForbidden(what + " is turned off by your administrator.")
}

// applyChatPrefs copies the lasting settings in a request (tools_off,
// reasoning_effort, image_model) onto st, refusing what the administrator
// turned off. changed reports whether anything was given.
func (s *Server) applyChatPrefs(ctx context.Context, st *store.ChatUserSetting, toolsOff *[]string, effort, imageModel *string) (bool, *APIError) {
	changed := false
	if effort != nil {
		v := strings.ToLower(strings.TrimSpace(*effort))
		if !validChatEffort(v) {
			return false, ErrInvalidRequest("Thinking effort must be none, minimal, low, medium, high, xhigh, max, or empty for the model's default").WithParam("reasoning_effort")
		}
		if v != st.ReasoningEffort && v != "" && !s.chatAdmin(ctx).EffortEnabled {
			return false, chatTurnedOff("Choosing the thinking effort").WithParam("reasoning_effort")
		}
		st.ReasoningEffort, changed = v, true
	}
	if toolsOff != nil {
		for _, id := range *toolsOff {
			if !store.ValidChatTool(id) {
				return false, ErrInvalidRequest("Unknown tool " + strconv.Quote(id) + ".").WithParam("tools_off")
			}
		}
		off := store.CleanChatTools(*toolsOff)
		st.MemoryOff = slices.Contains(off, store.ChatToolMemory)
		st.ToolsOff, changed = off, true
	}
	if imageModel != nil {
		v := strings.TrimSpace(*imageModel)
		if len(v) > 200 {
			return false, ErrInvalidRequest("That model name is too long.").WithParam("image_model")
		}
		st.ImageModel, changed = v, true
	}
	return changed, nil
}

// saveChatPrefs stores the settings, memory switch included.
func (s *Server) saveChatPrefs(ctx context.Context, st *store.ChatUserSetting, memoryChanged bool) error {
	if err := s.Store.SaveChatUserSettings(ctx, st); err != nil {
		return err
	}
	if memoryChanged {
		return s.Store.SetChatMemoryOff(ctx, st.UserID, st.MemoryOff)
	}
	return nil
}

// chatUserModel is the person's own model for a function (store.ChatTool*:
// image, video, music), "" when automatic or unreadable.
func (s *Server) chatUserModel(ctx context.Context, userID, kind string) string {
	st, err := s.Store.ChatUserSettings(ctx, userID)
	if err != nil {
		return ""
	}
	switch kind {
	case store.ChatToolImage:
		return st.ImageModel
	case store.ChatToolVideo:
		return st.VideoModel
	case store.ChatToolMusic:
		return st.MusicModel
	}
	return ""
}

func (s *Server) handleChatSettingsGet(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	st, err := s.Store.ChatUserSettings(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, s.chatSettingsView(st))
}

func (s *Server) handleChatSettingsPut(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	var body chatSettingsBody
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	st, err := s.Store.ChatUserSettings(r.Context(), user.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Instructions != nil {
		v := strings.TrimSpace(*body.Instructions)
		if utf8.RuneCountInString(v) > chatMaxInstructionChars {
			WriteError(w, r, ErrInvalidRequest("Instructions can be at most 8,000 characters").WithParam("instructions"))
			return
		}
		if v != "" && v != strings.TrimSpace(s.chatDecrypt(st.InstructionsEnc)) && !s.chatAdmin(r.Context()).InstructionsEnabled {
			WriteError(w, r, chatTurnedOff("Your own instructions").WithParam("instructions"))
			return
		}
		if st.InstructionsEnc, err = s.chatEncrypt(v); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if body.DefaultModel != nil {
		st.DefaultModel = strings.TrimSpace(*body.DefaultModel)
	}
	for _, f := range []struct {
		in    *string
		out   *string
		param string
	}{{body.VideoModel, &st.VideoModel, "video_model"}, {body.MusicModel, &st.MusicModel, "music_model"},
		{body.VoiceModel, &st.VoiceModel, "voice_model"}, {body.VoiceName, &st.VoiceName, "voice_name"}} {
		if f.in == nil {
			continue
		}
		v := strings.TrimSpace(*f.in)
		if len(v) > 200 {
			WriteError(w, r, ErrInvalidRequest("That model name is too long.").WithParam(f.param))
			return
		}
		*f.out = v
	}
	if p := body.VoicePause; p != nil {
		if !slices.Contains(store.ChatVoicePauses, *p) {
			WriteError(w, r, ErrInvalidRequest("The pause is short, long, or empty for normal.").WithParam("voice_pause"))
			return
		}
		st.VoicePause = *p
	}
	if body.ProviderSearch != nil {
		if *body.ProviderSearch && st.ProviderSearchOff && s.chatSearchMustBeRead(r.Context(), user) {
			WriteError(w, r, chatTurnedOff("The provider's own web search").WithParam("provider_search"))
			return
		}
		st.ProviderSearchOff = !*body.ProviderSearch
	}
	memBefore := st.MemoryOff
	if _, apiErr := s.applyChatPrefs(r.Context(), st, body.ToolsOff, body.ReasoningEffort, body.ImageModel); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	if err := s.saveChatPrefs(r.Context(), st, st.MemoryOff != memBefore); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, s.chatSettingsView(st))
}

// chatSweepTemporary purges temporary conversations idle since before
// now-ChatTemporaryTTL, and those their owner deleted (files first, then
// rows). Returns how many went.
func (s *Server) chatSweepTemporary(ctx context.Context, now time.Time) int {
	stale, err := s.Store.StaleTemporaryChats(ctx, now.Add(-s.chatTemporaryTTL(ctx)), chatSweepBatch)
	if err != nil {
		s.Logger.Warn("sweep temporary chats", "error", err.Error())
		return 0
	}
	n := 0
	for _, c := range stale {
		if err := s.chatPurge(ctx, c); err != nil {
			s.Logger.Warn("purge temporary chat", "error", err.Error(), "conversation_id", c.ID)
			continue
		}
		n++
	}
	if n > 0 {
		s.Logger.Info("purged temporary chats", "count", n)
	}
	return n
}
