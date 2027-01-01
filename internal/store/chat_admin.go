package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Janus Chat administration.
//
// Instance-wide chat settings live in one system_setting row (SettingChat);
// the friendly name and description a model shows in the chat picker live
// ON THE GRANT (user ruling: "chat name and description become an optional
// setting in a grant"), so the same model can read "Fast & private" for one
// team and "Qwen 27B" for another, and reports keep the catalog name.

var chatAdminMigration = migration{name: "0062_chat_admin", stmt: []string{
	`ALTER TABLE model_grant ADD COLUMN chat_name TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE model_grant ADD COLUMN chat_description TEXT NOT NULL DEFAULT ''`,
}, down: []string{
	`ALTER TABLE model_grant DROP COLUMN chat_description`,
	`ALTER TABLE model_grant DROP COLUMN chat_name`,
}}

// SettingChat is the system_setting key for Janus Chat administration.
const SettingChat = "chat"

// Chat access modes.
const (
	ChatAccessEveryone   = "everyone"
	ChatAccessRestricted = "restricted"
)

// Chat model categories offered in the admin (free text is refused so the
// picker groups stay tidy; "" = uncategorized, shown under the default group).
var ChatCategories = []string{"general", "fast", "reasoning", "coding", "vision", "local", "creative"}

// Limits.
const (
	ChatGrantNameMax        = 60
	ChatGrantDescriptionMax = 200
	ChatStarterPromptsMax   = 8
	ChatStarterPromptMax    = 200
	ChatOrgInstructionsMax  = 8000
)

// ChatAccess restricts who may use Chat (Business). Everyone = every signed-in
// user; restricted = only the listed groups, teams and people.
type ChatAccess struct {
	Mode    string   `json:"mode"`
	Groups  []string `json:"groups"`
	Teams   []string `json:"teams"`
	Users   []string `json:"users"`
	Message string   `json:"message"`
}

// ChatModelSetting is how one model (by public name) appears in the picker.
type ChatModelSetting struct {
	Hidden      bool   `json:"hidden,omitempty"`
	Category    string `json:"category,omitempty"`
	Order       int    `json:"order,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	// LegacyImages, LegacyAudio and LegacyVideo are the old per-model
	// "Sees images / Hears sound / Sees video" answers (yes/no). Whether a
	// model takes images, sound or video now lives in the model's
	// capabilities (input.image / input.audio / input.video). These fields
	// are only read so a stored document from before that change can be
	// moved there once (Server.MigrateChatMediaSettings); Validate clears
	// them, so they are never stored again and a stale console sending
	// them is ignored.
	LegacyImages string `json:"images,omitempty"`
	LegacyAudio  string `json:"audio,omitempty"`
	LegacyVideo  string `json:"video,omitempty"`
}

// HasLegacyMedia reports whether the setting still carries an old
// per-model media answer.
func (m ChatModelSetting) HasLegacyMedia() bool {
	return m.LegacyImages != "" || m.LegacyAudio != "" || m.LegacyVideo != ""
}

// ChatAdminSettings is the instance-wide Chat configuration.
type ChatAdminSettings struct {
	// Enabled turns Chat on for the instance (on by default; migration
	// 0086_chat_generally_available turned it on once for every install
	// that had saved it off while Chat was a preview).
	Enabled bool       `json:"enabled"`
	Access  ChatAccess `json:"access"`
	// DefaultModel is the picker's starting model for someone who has not
	// chosen one yet (public model name).
	DefaultModel string `json:"default_model"`
	// TemporaryTTLHours is how long an idle temporary chat is kept.
	TemporaryTTLHours int  `json:"temporary_ttl_hours"`
	SharesEnabled     bool `json:"shares_enabled"`
	ExportEnabled     bool `json:"export_enabled"`
	// PersonalPlans lets people chat with their own connected vendor plans.
	PersonalPlans bool `json:"personal_plans"`
	// Features a person can use or set in Chat that an administrator can
	// turn off for everyone (all on by default). Off wins over the
	// person's own setting: the server refuses or ignores it and the chat
	// shows the switch turned off "by your administrator".
	//
	// TemporaryEnabled: temporary chats (never listed, deleted when idle).
	TemporaryEnabled bool `json:"temporary_enabled"`
	// AttachmentsEnabled: attaching files, pictures, sound and video.
	AttachmentsEnabled bool `json:"attachments_enabled"`
	// ResearchEnabled: deep research (many searches, a cited report).
	ResearchEnabled bool `json:"research_enabled"`
	// CompareEnabled: one message answered by two or three models.
	CompareEnabled bool `json:"compare_enabled"`
	// InstructionsEnabled: a person's own instructions (for every chat
	// and for one chat). Off: they are not sent and cannot be changed;
	// the organization's instructions still apply.
	InstructionsEnabled bool `json:"instructions_enabled"`
	// EffortEnabled: choosing a thinking effort. Off: every model thinks
	// at its own default.
	EffortEnabled bool `json:"effort_enabled"`
	// VoiceEnabled: spoken conversations in Chat. On by default, and still
	// off in effect until a voice model is enabled and granted.
	VoiceEnabled bool `json:"voice_enabled"`
	// VoiceModels are the voice models people may talk to in Chat, by
	// public name (empty = every voice model they are granted).
	VoiceModels []string `json:"voice_models"`
	// VoiceModel and VoiceName are what a person who chose nothing gets
	// ("" = the first one available, and the provider's own default).
	VoiceModel string `json:"voice_model"`
	VoiceName  string `json:"voice_name"`
	// VoiceSteps are the voices put together from a speech-to-text and a
	// text-to-speech model. People see them beside the voice models.
	VoiceSteps []ChatVoiceSteps `json:"voice_steps"`
	// WebPages is which web pages chat models may make Janus read
	// (read_page, deep research). A JANUS_WEB_* variable set when Janus
	// started wins over the matching field.
	WebPages ChatWebPages `json:"web_pages"`
	// OrgInstructions lead every chat's system message (before the user's).
	OrgInstructions string   `json:"org_instructions"`
	StarterPrompts  []string `json:"starter_prompts"`
	// ToolsOff lists Chat tools turned off for everyone (ChatTools; tools
	// are on by default).
	ToolsOff []string `json:"tools_off"`
	// ProviderSearch lets a model use the web search its own provider runs
	// (Grok, OpenAI, Claude, Gemini). Off: Search is used instead.
	ProviderSearch bool `json:"provider_search"`
	// Search is the web search Janus runs, for models whose provider has
	// none or may not use it. Off by default.
	Search ChatSearchSettings `json:"search"`
	// ImageModel is the model Chat makes images with when a chat model
	// calls create_image ("" = the first image model the person may use).
	// A personal plan's own image model is used first for plan chats.
	ImageModel string `json:"image_model"`
	// VideoModel / MusicModel: the models create_video / create_music
	// use ("" = the first one the person may use; a plan's own first).
	VideoModel string `json:"video_model"`
	MusicModel string `json:"music_model"`
	// TranscribeModel turns attached sound into text for chat models that
	// do not hear it; DescribeModel (a model that watches video) does the
	// same for videos. "" = the first one the person may use.
	TranscribeModel string `json:"transcribe_model"`
	DescribeModel   string `json:"describe_model"`
	// Naming is how chats get their titles: same_model (the model that
	// wrote the last reply; the default), model (NamingModel for every
	// chat) or off. "" follows JANUS_CHAT_AUTO_TITLE.
	Naming      string `json:"naming"`
	NamingModel string `json:"naming_model"`
	// Models curates the picker, keyed by public model name.
	Models    map[string]ChatModelSetting `json:"models"`
	UpdatedAt time.Time                   `json:"updated_at"`
	// stored is the row these settings were read from, "" when there is none.
	// See ReplaceChatAdminSettings.
	stored string
}

// Clone returns settings that share no list or map with c, so a request can be
// decoded over them while c still says what was stored.
func (c ChatAdminSettings) Clone() (ChatAdminSettings, error) {
	out := ChatAdminSettings{stored: c.stored}
	raw, err := json.Marshal(c)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

// DefaultChatAdminSettings is what an instance gets before an admin saves:
// exactly the behavior Chat had before administration existed.
func DefaultChatAdminSettings() ChatAdminSettings {
	return ChatAdminSettings{
		Enabled:             true,
		Access:              ChatAccess{Mode: ChatAccessEveryone, Groups: []string{}, Teams: []string{}, Users: []string{}},
		TemporaryTTLHours:   int(ChatTemporaryTTL / time.Hour),
		SharesEnabled:       true,
		ExportEnabled:       true,
		PersonalPlans:       true,
		TemporaryEnabled:    true,
		AttachmentsEnabled:  true,
		ResearchEnabled:     true,
		CompareEnabled:      true,
		InstructionsEnabled: true,
		EffortEnabled:       true,
		VoiceEnabled:        true,
		ProviderSearch:      true,
		VoiceModels:         []string{},
		VoiceSteps:          []ChatVoiceSteps{},
		WebPages:            ChatWebPages{}.normalized(),
		StarterPrompts:      []string{},
		ToolsOff:            []string{},
		Models:              map[string]ChatModelSetting{},
	}
}

// Validate normalizes and checks the settings.
func (c *ChatAdminSettings) Validate() error {
	switch c.Access.Mode {
	case "":
		c.Access.Mode = ChatAccessEveryone
	case ChatAccessEveryone, ChatAccessRestricted:
	default:
		return &ValidationError{Field: "access.mode", Message: "access must be everyone or restricted"}
	}
	c.ToolsOff = CleanChatTools(c.ToolsOff)
	c.WebPages = c.WebPages.normalized()
	c.ImageModel = strings.TrimSpace(c.ImageModel)
	c.VideoModel = strings.TrimSpace(c.VideoModel)
	c.MusicModel = strings.TrimSpace(c.MusicModel)
	c.TranscribeModel = strings.TrimSpace(c.TranscribeModel)
	c.DescribeModel = strings.TrimSpace(c.DescribeModel)
	c.NamingModel = strings.TrimSpace(c.NamingModel)
	c.VoiceModels = cleanIDs(c.VoiceModels)
	c.VoiceModel, c.VoiceName = strings.TrimSpace(c.VoiceModel), strings.TrimSpace(c.VoiceName)
	if err := c.validateVoiceSteps(); err != nil {
		return err
	}
	if IsChatVoiceSteps(c.VoiceModel) {
		if c.StepsVoice(c.VoiceModel) == nil {
			c.VoiceModel = "" // it was removed
		}
	} else if c.VoiceModel != "" && len(c.VoiceModels) > 0 && !contains(c.VoiceModels, c.VoiceModel) {
		return &ValidationError{Field: "voice_model", Message: "the default voice model must be one of the allowed voice models"}
	}
	if len(c.VoiceName) > 64 {
		return &ValidationError{Field: "voice_name", Message: "that voice name is too long"}
	}
	switch c.Naming = strings.TrimSpace(c.Naming); c.Naming {
	case "", ChatNamingSameModel, ChatNamingOff:
	case ChatNamingModel:
		if c.NamingModel == "" {
			return &ValidationError{Field: "naming_model", Message: "choose the model that names chats, or name them with each chat's own model"}
		}
	default:
		return &ValidationError{Field: "naming", Message: "naming must be same_model, model or off"}
	}
	if err := c.Search.normalize(); err != nil {
		return err
	}
	c.Access.Groups = cleanIDs(c.Access.Groups)
	c.Access.Teams = cleanIDs(c.Access.Teams)
	c.Access.Users = cleanIDs(c.Access.Users)
	c.Access.Message = strings.TrimSpace(c.Access.Message)
	if utf8.RuneCountInString(c.Access.Message) > 300 {
		return &ValidationError{Field: "access.message", Message: "the message for people without access is limited to 300 characters"}
	}
	if c.Access.Mode == ChatAccessRestricted && len(c.Access.Groups)+len(c.Access.Teams)+len(c.Access.Users) == 0 {
		return &ValidationError{Field: "access", Message: "choose at least one group, team or person, or allow everyone"}
	}
	if c.TemporaryTTLHours < 1 || c.TemporaryTTLHours > 24*30 {
		return &ValidationError{Field: "temporary_ttl_hours", Message: "temporary chats must be kept between 1 hour and 30 days"}
	}
	c.DefaultModel = strings.TrimSpace(c.DefaultModel)
	c.OrgInstructions = strings.TrimSpace(c.OrgInstructions)
	if utf8.RuneCountInString(c.OrgInstructions) > ChatOrgInstructionsMax {
		return &ValidationError{Field: "org_instructions", Message: fmt.Sprintf("instructions are limited to %d characters", ChatOrgInstructionsMax)}
	}
	prompts := make([]string, 0, len(c.StarterPrompts))
	for _, p := range c.StarterPrompts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if utf8.RuneCountInString(p) > ChatStarterPromptMax {
			return &ValidationError{Field: "starter_prompts", Message: fmt.Sprintf("each suggestion is limited to %d characters", ChatStarterPromptMax)}
		}
		prompts = append(prompts, p)
	}
	if len(prompts) > ChatStarterPromptsMax {
		return &ValidationError{Field: "starter_prompts", Message: fmt.Sprintf("at most %d suggestions", ChatStarterPromptsMax)}
	}
	c.StarterPrompts = prompts
	models := map[string]ChatModelSetting{}
	for name, m := range c.Models {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		m.Category = strings.ToLower(strings.TrimSpace(m.Category))
		if m.Category != "" && !contains(ChatCategories, m.Category) {
			return &ValidationError{Field: "models", Message: fmt.Sprintf("unknown category %q for %s", m.Category, name)}
		}
		// Media input is a model capability now; the old answers are
		// moved there at startup and never stored again.
		m.LegacyImages, m.LegacyAudio, m.LegacyVideo = "", "", ""
		if m.Order < 0 || m.Order > 999 {
			return &ValidationError{Field: "models", Message: "order must be between 0 and 999"}
		}
		if m == (ChatModelSetting{}) {
			continue
		}
		models[name] = m
	}
	c.Models = models
	return nil
}

func cleanIDs(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ChatAdminSettings reads the settings (defaults when never saved).
func (s *Store) ChatAdminSettings(ctx context.Context) (ChatAdminSettings, error) {
	raw, updated, err := s.systemSetting(ctx, SettingChat)
	if errors.Is(err, ErrNotFound) {
		return DefaultChatAdminSettings(), nil
	}
	if err != nil {
		return ChatAdminSettings{}, err
	}
	out := DefaultChatAdminSettings()
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return ChatAdminSettings{}, fmt.Errorf("decode %s setting: %w", SettingChat, err)
	}
	if out.Models == nil {
		out.Models = map[string]ChatModelSetting{}
	}
	if out.StarterPrompts == nil {
		out.StarterPrompts = []string{}
	}
	if out.Access.Mode == "" {
		out.Access.Mode = ChatAccessEveryone
	}
	for _, list := range []*[]string{&out.Access.Groups, &out.Access.Teams, &out.Access.Users} {
		if *list == nil {
			*list = []string{}
		}
	}
	out.WebPages = out.WebPages.normalized()
	out.UpdatedAt = updated
	out.stored = raw
	return out, nil
}

// encode validates the settings and returns them as they are stored.
func (c ChatAdminSettings) encode() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	c.UpdatedAt = time.Time{}
	encoded, err := json.Marshal(c)
	return string(encoded), err
}

// SetChatAdminSettings validates and stores the settings.
func (s *Store) SetChatAdminSettings(ctx context.Context, c ChatAdminSettings) error {
	encoded, err := c.encode()
	if err != nil {
		return err
	}
	return s.putSystemSetting(ctx, SettingChat, encoded)
}

// ReplaceChatAdminSettings stores next only while the settings are still those
// read as was. It reports false, and changes nothing, when somebody else saved
// in between: the caller reads them again and applies its change to those.
func (s *Store) ReplaceChatAdminSettings(ctx context.Context, was, next ChatAdminSettings) (bool, error) {
	encoded, err := next.encode()
	if err != nil {
		return false, err
	}
	now := FormatTime(nowUTC())
	var n int64
	if was.stored == "" {
		n, err = s.execCount(ctx, `INSERT INTO system_setting (key, value, updated_at) VALUES (?,?,?) ON CONFLICT (key) DO NOTHING`,
			SettingChat, encoded, now)
	} else {
		n, err = s.execCount(ctx, `UPDATE system_setting SET value = ?, updated_at = ? WHERE key = ? AND value = ?`,
			encoded, now, SettingChat, was.stored)
	}
	if err != nil {
		return false, fmt.Errorf("replace %s setting: %w", SettingChat, err)
	}
	return n > 0, nil
}

// SetGrantChatLabel sets (or clears, with "") a grant's chat name and
// description.
func (s *Store) SetGrantChatLabel(ctx context.Context, grantID, name, description string) (*Grant, error) {
	name = strings.TrimSpace(name)
	description = strings.TrimSpace(description)
	if len([]rune(name)) > ChatGrantNameMax {
		return nil, &ValidationError{Field: "chat_name", Message: fmt.Sprintf("a chat name is limited to %d characters", ChatGrantNameMax)}
	}
	if len([]rune(description)) > ChatGrantDescriptionMax {
		return nil, &ValidationError{Field: "chat_description", Message: fmt.Sprintf("a chat description is limited to %d characters", ChatGrantDescriptionMax)}
	}
	var id string
	if err := s.queryRow(ctx, `SELECT id FROM model_grant WHERE id = ?`, grantID).Scan(&id); err != nil {
		return nil, ErrNotFound
	}
	if err := s.exec(ctx, `UPDATE model_grant SET chat_name = ?, chat_description = ? WHERE id = ?`, name, description, grantID); err != nil {
		return nil, err
	}
	grants, err := s.ListGrants(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, g := range grants {
		if g.ID == grantID {
			return g, nil
		}
	}
	return nil, ErrNotFound
}

// ChatLabel is the picker label a grant gives a model.
type ChatLabel struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// ChatLabelsFor returns, per granted model id, the chat name/description of
// the MOST SPECIFIC grant that applies to the subject and carries one, in
// the same scope rules as GrantedIDsFor: in a team context the team grant
// beats all-teams; otherwise a direct grant beats a group grant beats
// all-users. Name and description resolve independently, so a group can
// name a model and the all-users grant still describe it.
func (s *Store) ChatLabelsFor(ctx context.Context, subject GrantSubject) (map[string]ChatLabel, error) {
	type tier struct {
		where string
		args  []any
	}
	var tiers []tier // most general first; later tiers override
	if subject.TeamID != "" {
		tiers = []tier{
			{`grantee_type = ?`, []any{GranteeAllTeams}},
			{`grantee_type = ? AND grantee_id = ?`, []any{GranteeTeam, subject.TeamID}},
		}
	} else if !subject.IsServiceToken() {
		tiers = []tier{{`grantee_type = ?`, []any{GranteeAllUsers}}}
		if len(subject.GroupIDs) > 0 {
			tiers = append(tiers, tier{`grantee_type = ? AND grantee_id IN (` + placeholders(len(subject.GroupIDs)) + `)`,
				append([]any{GranteeGroup}, toArgs(subject.GroupIDs)...)})
		}
		tiers = append(tiers, tier{`grantee_type = ? AND grantee_id = ?`, []any{GranteeUser, subject.UserID}})
	}
	out := map[string]ChatLabel{}
	for _, t := range tiers {
		rows, err := s.query(ctx, `SELECT model_id, chat_name, chat_description FROM model_grant WHERE (`+t.where+`) AND (chat_name <> '' OR chat_description <> '') ORDER BY created_at`, t.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, name, desc string
			if err := rows.Scan(&id, &name, &desc); err != nil {
				_ = rows.Close()
				return nil, err
			}
			l := out[id]
			if name != "" {
				l.Name = name
			}
			if desc != "" {
				l.Description = desc
			}
			out[id] = l
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ChatWebPages is the administrator's web page policy for Chat (Admin →
// Chat → Web pages): the same rules as the JANUS_WEB_* variables, as
// text. The zero value is the default: the public internet only, on
// ports 80, 443, 8080 and 8443. Entries are checked by the web reader
// (websearch.ValidatePageSettings) before they are saved; this only
// tidies them.
type ChatWebPages struct {
	AllowPrivate  bool     `json:"allow_private"`
	AllowNetworks []string `json:"allow_networks"`
	DenyNetworks  []string `json:"deny_networks"`
	AllowDomains  []string `json:"allow_domains"`
	DenyDomains   []string `json:"deny_domains"`
	// Ports replaces 80, 443, 8080 and 8443 when set.
	Ports     []string `json:"ports"`
	HTTPSOnly bool     `json:"https_only"`
	// TLSTrust: "" or system, custom, custom-only.
	TLSTrust string `json:"tls_trust"`
	// ProxyEnc is the web proxy URL (it may hold a password), as a Cipher
	// envelope; never sent to the console.
	ProxyEnc string `json:"proxy_enc,omitempty"`
}

func (w ChatWebPages) normalized() ChatWebPages {
	w.AllowNetworks = cleanIDs(w.AllowNetworks)
	w.DenyNetworks = cleanIDs(w.DenyNetworks)
	w.AllowDomains = cleanIDs(w.AllowDomains)
	w.DenyDomains = cleanIDs(w.DenyDomains)
	w.Ports = cleanIDs(w.Ports)
	w.TLSTrust = strings.ToLower(strings.TrimSpace(w.TLSTrust))
	if w.TLSTrust == "system" {
		w.TLSTrust = ""
	}
	return w
}
