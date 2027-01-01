package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/license"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/websearch"
)

// Janus Chat administration (Admin → Chat) and the per-user gate.
//
// Editions (user ruling): Chat administration is Community; restricting WHO
// may use Chat (groups / teams / people) is Business. It is gated on the
// EDITION (like performance mode), not on a new key feature, so every
// existing Business key carries it without reissuing. An expired or missing
// Business key never locks people out: a saved restriction simply stops
// applying (fail open to "everyone"), matching the "expiry never disrupts
// work" rule — turning Chat OFF for the instance is always honored.

// chatSettingsCache keeps one read of the admin settings per few seconds:
// every chat request consults them.
type chatSettingsCache struct {
	at  time.Time
	val store.ChatAdminSettings
}

const chatSettingsTTL = 5 * time.Second

func (s *Server) chatAdmin(ctx context.Context) store.ChatAdminSettings {
	s.chatAdminMu.Lock()
	c := s.chatAdminCache
	s.chatAdminMu.Unlock()
	if c != nil && time.Since(c.at) < chatSettingsTTL {
		return c.val
	}
	v, err := s.Store.ChatAdminSettings(ctx)
	if err != nil {
		s.Logger.WarnContext(ctx, "read chat settings", "error", err.Error())
		if c != nil {
			return c.val
		}
		return store.DefaultChatAdminSettings()
	}
	// Web page rules apply on every replica as it reads fresh settings.
	s.applyWebPages(ctx, v.WebPages)
	s.chatAdminMu.Lock()
	s.chatAdminCache = &chatSettingsCache{at: time.Now(), val: v}
	s.chatAdminMu.Unlock()
	return v
}

func (s *Server) invalidateChatAdmin() {
	s.chatAdminMu.Lock()
	s.chatAdminCache = nil
	s.chatAdminMu.Unlock()
}

// chatAccessLicensed reports whether the edition includes Chat access
// restrictions (Business or above, even past its grace period). It gates
// SAVING a new or changed restriction only: a saved restriction always
// applies, so neither expiry nor a downgrade opens Chat to everyone.
func (s *Server) chatAccessLicensed() bool {
	st := s.licenseState()
	return st.Edition == license.EditionBusiness || st.Edition == license.EditionEnterprise
}

// chatAllowedFor reports whether user may use Chat, and the message to show
// when not. Admins always may (they configure it).
func (s *Server) chatAllowedFor(ctx context.Context, user *store.User) (bool, string) {
	if user == nil {
		return false, ""
	}
	cfg := s.chatAdmin(ctx)
	if !cfg.Enabled {
		return false, "Janus Chat is turned off for this instance."
	}
	if cfg.Access.Mode != store.ChatAccessRestricted || user.IsAdmin() {
		return true, ""
	}
	msg := cfg.Access.Message
	if msg == "" {
		msg = "Janus Chat isn't available to your account. Ask an administrator for access."
	}
	if slices.Contains(cfg.Access.Users, user.ID) {
		return true, ""
	}
	if len(cfg.Access.Groups) > 0 {
		groups, err := s.Store.GroupIDsForUser(ctx, user.ID)
		if err == nil {
			for _, g := range groups {
				if slices.Contains(cfg.Access.Groups, g) {
					return true, ""
				}
			}
		}
	}
	for _, team := range cfg.Access.Teams {
		if s.Store.ValidateTeamMember(ctx, team, user.ID) == nil {
			return true, ""
		}
	}
	return false, msg
}

// chatOrgInstructions leads every chat's system message.
func (s *Server) chatOrgInstructions(ctx context.Context) string {
	return strings.TrimSpace(s.chatAdmin(ctx).OrgInstructions)
}

// chatTemporaryTTL is the admin-set lifetime of an idle temporary chat.
func (s *Server) chatTemporaryTTL(ctx context.Context) time.Duration {
	h := s.chatAdmin(ctx).TemporaryTTLHours
	if h <= 0 {
		return store.ChatTemporaryTTL
	}
	return time.Duration(h) * time.Hour
}

// chatModelAllowed refuses models the admin hid from Chat, and personal
// plans when the admin turned them off for Chat.
func (s *Server) chatModelAllowed(ctx context.Context, model string) error {
	cfg := s.chatAdmin(ctx)
	if subscription.IsPersonalModel(model) {
		if !cfg.PersonalPlans {
			return ErrForbidden("Personal plans are turned off for Janus Chat on this instance; pick one of the organization's models.")
		}
		return nil
	}
	if cfg.Models[model].Hidden {
		return ErrForbidden("That model isn't offered in Janus Chat; pick another one.")
	}
	return nil
}

// --- Picker metadata (GET /api/v1/chat/catalog) ---------------------------

type chatCatalogModel struct {
	Name        string `json:"name"`
	ChatName    string `json:"chat_name,omitempty"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
	Order       int    `json:"order,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	// Tools are the Chat tools this model's provider runs, and Assist the
	// Janus-run tools it may call (create_file, create_video, memory…).
	// Both include tools the administrator turned off for everyone (the
	// catalog's admin_off; the chat shows them switched off with the
	// reason) and ignore the person's own switches (their settings).
	Tools  []string `json:"tools,omitempty"`
	Assist []string `json:"assist,omitempty"`
	// SearchBy names the providers whose own web search a chat with this
	// model could use ("Grok"); empty when it is not allowed or none has one.
	SearchBy []string `json:"search_by,omitempty"`
	// NotResponding: its provider fails check after check. The picker shows
	// the model and does not let anyone choose it.
	NotResponding bool `json:"not_responding,omitempty"`
	// Research: deep research works with it (it can search the web), and
	// Sound: it hears attached sound itself.
	Research bool `json:"research,omitempty"`
	Sound    bool `json:"sound,omitempty"`
}

// handleChatCatalog returns what the picker needs beyond /api/v1/models:
// per-model chat names/descriptions (from the grants that apply in the
// current "Working under" context), categories, order, recommendations,
// hidden models, the default, starter prompts and which features are on.
func (s *Server) handleChatCatalog(w http.ResponseWriter, r *http.Request) {
	// Every feature below asks which models the person may use: read them once.
	ctx := withLookups(r.Context())
	user := UserFrom(ctx)
	cfg := s.chatAdmin(ctx)
	groupIDs, teamIDs, err := s.principalContext(ctx, user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	subject := store.GrantSubject{UserID: user.ID, GroupIDs: groupIDs}
	if len(teamIDs) > 0 {
		subject.TeamID = teamIDs[0]
	}
	labels, err := s.Store.ChatLabelsFor(ctx, subject)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	catalog, err := s.grantedCatalog(ctx, user, nil)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	models := []chatCatalogModel{}
	hidden := []string{}
	offers := s.chatOffers(ctx, user)
	down, usable := map[string]bool{}, map[string]bool{}
	for _, o := range offers {
		down[o.Name], usable[o.Name] = !o.Responding, o.Responding
	}
	// A default this person cannot use now is passed over. The setting stays,
	// so it is the default again once it can be used.
	usual := func(name string) string {
		if !usable[name] {
			return ""
		}
		return name
	}
	// create_image is listed only when this person has an image model.
	imageModels := s.chatImageModels(ctx, user)
	hasImage := len(imageModels) > 0
	// What each model could use with nothing turned off: the tray lists
	// it and shows the administrator's and the person's switches on it.
	none := func(string) bool { return false }
	providerSearch, unread := s.chatProviderSearch(ctx, user, chatPrefs{}), s.chatSearchMustBeRead(ctx, user)
	// searchBy names the providers that could search for a model.
	searchBy := func(name string) []string {
		if !providerSearch || s.chatImageModel(ctx, name) || chatPlanImageModel(name) {
			return nil
		}
		by, _ := s.chatSearchers(ctx, name)
		return by
	}
	assist := s.chatAssistWith(ctx, user, nil, "", false, none)
	hasVideo, hasMusic := len(s.chatMediaModels(ctx, user, store.ChatToolVideo)) > 0, len(s.chatMediaModels(ctx, user, store.ChatToolMusic)) > 0
	toolsFor := func(name string) []string {
		t := chatWithoutUnread(s.chatToolsWith(ctx, name, providerSearch, none), unread)
		if !hasImage || s.chatImageModel(ctx, name) || chatPlanImageModel(name) {
			t = slices.DeleteFunc(t, func(id string) bool { return id == store.ChatToolImage })
		}
		// A model known to take no function tools is sent none of
		// Janus's (runChat's functionsOff): only its provider's own stay.
		if s.chatModelRefusesTools(ctx, user, name) {
			janusSearch := s.chatOnlyJanusSearches(ctx, name, providerSearch)
			t = slices.DeleteFunc(t, func(id string) bool {
				return id == store.ChatToolImage || (id == store.ChatToolWebSearch && janusSearch)
			})
		}
		return t
	}
	// assistFor: the Janus-run assistant tools a chat model may call
	// (files, video, music, memory), listed apart from the provider's own.
	assistFor := func(name string) []string {
		if s.chatImageModel(ctx, name) || chatPlanImageModel(name) || s.chatModelRefusesTools(ctx, user, name) {
			return nil
		}
		var t []string
		if assist.File {
			t = append(t, store.ChatToolFile)
		}
		if hasVideo {
			t = append(t, store.ChatToolVideo)
		}
		if hasMusic {
			t = append(t, store.ChatToolMusic)
		}
		if assist.Memory {
			t = append(t, store.ChatToolMemory)
		}
		if assist.History {
			t = append(t, store.ChatToolHistory)
		}
		// Janus reads pages for models whose provider does not, or may not.
		if assist.ReadPage && (unread || !s.chatModelTools(ctx, name)[store.ChatToolWebFetch]) {
			t = append(t, store.ChatToolWebFetch)
		}
		if assist.Ask {
			t = append(t, store.ChatToolAsk)
		}
		return t
	}
	// Child Safety: models that make what this child's age range may not
	// (pictures, music) are hidden, like an administrator's hidden model.
	child := s.childProfileFor(ctx, user)
	childOff := func(name string) bool {
		if child == nil {
			return false
		}
		if !familyMediaAllowed(child, familyMediaImage) && (s.chatImageModel(ctx, name) || chatPlanImageModel(name)) {
			return true
		}
		return !familyMediaAllowed(child, familyMediaMusic) && adapter.MusicModel(name)
	}
	add := func(id, name string) {
		set := cfg.Models[name]
		if set.Hidden || childOff(name) {
			hidden = append(hidden, name)
			return
		}
		l := labels[id]
		models = append(models, chatCatalogModel{Name: name, ChatName: l.Name, Description: l.Description,
			Category: set.Category, Order: set.Order, Recommended: set.Recommended, Tools: toolsFor(name), Assist: assistFor(name), SearchBy: searchBy(name),
			NotResponding: down[name], Research: s.chatCanSearch(ctx, user, name), Sound: s.chatTakes(ctx, user, name, store.ChatAttachmentAudio)})
	}
	for _, m := range catalog.Models {
		add(m.ID, m.PublicName())
	}
	for _, mm := range catalog.Managed {
		add(mm.ID, mm.Name)
	}
	// The caller's personal plan models: tools only (no admin curation).
	if cfg.PersonalPlans {
		if plans, err := s.personalModelNames(ctx, user); err == nil {
			for _, name := range plans {
				if t, a := toolsFor(name), assistFor(name); len(t) > 0 || len(a) > 0 {
					models = append(models, chatCatalogModel{Name: name, Tools: t, Assist: a, SearchBy: searchBy(name), Research: s.chatCanSearch(ctx, user, name),
						Sound: s.chatTakes(ctx, user, name, store.ChatAttachmentAudio)})
				}
			}
		}
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"models":          models,
		"hidden":          hidden,
		"default_model":   usual(cfg.DefaultModel),
		"starter_prompts": cfg.StarterPrompts,
		"categories":      store.ChatCategories,
		"tools":           chatToolCatalog,
		// The image models create_image can use for this person (their
		// plan's first, then granted), and the admin's default.
		"image_models":        imageModels,
		"default_image_model": usual(cfg.ImageModel),
		// Video and music models create_video / create_music can use.
		"video_models": s.chatMediaModels(ctx, user, store.ChatToolVideo),
		"music_models": s.chatMediaModels(ctx, user, store.ChatToolMusic),
		"features": map[string]bool{
			"shares":         cfg.SharesEnabled,
			"export":         cfg.ExportEnabled,
			"personal_plans": cfg.PersonalPlans,
			"temporary":      cfg.TemporaryEnabled,
			"attachments":    cfg.AttachmentsEnabled,
			"research":       cfg.ResearchEnabled,
			"compare":        cfg.CompareEnabled,
			"instructions":   cfg.InstructionsEnabled,
			"effort":         cfg.EffortEnabled,
			// Models may use their provider's own web search.
			"provider_search": providerSearch,
			"janus_search":    s.chatSearchReady(ctx),
		},
		// What nothing can serve for this person now, and why: the page does
		// not show it. (Features turned off are in features and admin_off.)
		"unavailable": s.chatUnavailable(ctx, user, offers),
		// Tools the administrator turned off for everyone: shown in the
		// chat as switched off "by your administrator", never offered.
		"admin_off": cfg.ToolsOff,
		// How long an idle temporary chat is kept (the toggle says so).
		"temporary_ttl_hours": cfg.TemporaryTTLHours,
		// The media tools Child Safety keeps from this person (image,
		// video, music, transcription), so Chat can say why they are gone.
		"child_media_off": s.childMediaOffListNow(ctx, child),
		"voice":           s.chatVoiceFor(ctx, user, labels),
		"read_aloud":      s.chatReaderView(ctx, user),
	})
}

// --- Admin endpoints ------------------------------------------------------

type chatAdminView struct {
	store.ChatAdminSettings
	// AccessLicensed is false on Community: a restriction can be drafted
	// but is not saved/applied.
	AccessLicensed bool `json:"access_licensed"`
	// SearchKeysSet reports which search services have a stored key (the
	// keys themselves are never sent). Read-only.
	SearchKeysSet map[string]bool `json:"search_keys_set"`
	// WebPagePolicy is what read_page may open right now: web_pages with
	// every JANUS_WEB_* variable set at startup winning. Read-only.
	WebPagePolicy map[string]any `json:"web_page_policy"`
	// WebPageLocks names, per web_pages field, the JANUS_WEB_* variable
	// that was set when Janus started and so wins over it. Read-only.
	WebPageLocks map[string]string `json:"web_page_locks"`
	// WebPageProxy is the saved web proxy without its password. Read-only.
	WebPageProxy string `json:"web_page_proxy"`
	// SearchKey sets (non-empty) the API key of search.provider on PUT;
	// SearchKeyClear removes it. Write-only.
	SearchKey      string `json:"search_key,omitempty"`
	SearchKeyClear bool   `json:"search_key_clear,omitempty"`
	// WebProxy sets (non-empty) the web proxy URL on PUT; WebProxyClear
	// removes it. Write-only (it may hold a password).
	WebProxy      string `json:"web_proxy,omitempty"`
	WebProxyClear bool   `json:"web_proxy_clear,omitempty"`
	// VoiceChoices are the voice models Chat could offer and the voices of
	// each kind. Read-only.
	VoiceChoices chatVoiceChoices `json:"voice_choices"`
	// Base, on PUT, holds what the fields being changed were when the client
	// read them. If one is different by now, somebody else changed it: the
	// answer is 409 and nothing is saved. Write-only.
	Base map[string]any `json:"base,omitempty"`
}

// chatAdminBaseByEntry are the settings compared with Base one entry at a time:
// two administrators can change different models, or different rules.
var chatAdminBaseByEntry = map[string]bool{"models": true, "web_pages": true}

// changedSince is the first field that is not what base says it was, "" when
// all of them are. A field or entry that was not there is null in base.
func (v chatAdminView) changedSince(base map[string]any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var now map[string]any
	if err := json.Unmarshal(raw, &now); err != nil {
		return "", err
	}
	for _, field := range slices.Sorted(maps.Keys(base)) {
		was, entries := base[field].(map[string]any)
		if !entries || !chatAdminBaseByEntry[field] {
			if !reflect.DeepEqual(base[field], now[field]) {
				return field, nil
			}
			continue
		}
		is, _ := now[field].(map[string]any)
		for name := range was {
			if !reflect.DeepEqual(was[name], is[name]) {
				return field, nil
			}
		}
	}
	return "", nil
}

// adminChatView is the settings as the console sees them: keys hidden.
func (s *Server) adminChatView(cfg store.ChatAdminSettings) chatAdminView {
	set := map[string]bool{}
	for _, p := range store.SearchProviders {
		if store.SearchProviderNeedsKey(p) {
			set[p] = cfg.Search.KeySet(p)
		}
	}
	cfg.Search.Keys = nil
	// Show the rules in use: the saved ones, applied here too so a save
	// answers with its own effect.
	s.applyWebPages(context.Background(), cfg.WebPages)
	proxy := ""
	if cfg.WebPages.ProxyEnc != "" {
		proxy = redactProxy(s.chatDecrypt(cfg.WebPages.ProxyEnc))
	}
	cfg.WebPages.ProxyEnc = ""
	// An unset naming choice shows what applies (JANUS_CHAT_AUTO_TITLE).
	if cfg.Naming == "" {
		cfg.Naming = store.ChatNamingSameModel
		if !s.chatAutoTitleEnabled() {
			cfg.Naming = store.ChatNamingOff
		}
	}
	return chatAdminView{ChatAdminSettings: cfg, AccessLicensed: s.chatAccessLicensed(), SearchKeysSet: set,
		WebPagePolicy: websearch.CurrentPagePolicy().Summary(), WebPageLocks: websearch.PageLocks(), WebPageProxy: proxy, VoiceChoices: s.chatVoiceChoices(context.Background())}
}

func (s *Server) handleAdminChatGet(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.Store.ChatAdminSettings(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, s.adminChatView(cfg))
}

func (s *Server) handleAdminChatPut(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		WriteError(w, r, ErrInvalidRequest("The request body could not be read."))
		return
	}
	// Somebody else may save between the reading and the writing: the change is
	// then applied to what they saved.
	for range 5 {
		r.Body = io.NopCloser(bytes.NewReader(body))
		if s.putAdminChat(w, r) {
			return
		}
	}
	WriteError(w, r, ErrConflict("The Chat settings are being changed by somebody else. Try again."))
}

// putAdminChat applies a PUT to the settings as they are now. It reports false,
// and has answered nothing, when they changed while it did.
func (s *Server) putAdminChat(w http.ResponseWriter, r *http.Request) (answered bool) {
	answered = true
	ctx := r.Context()
	before, err := s.Store.ChatAdminSettings(ctx)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// Accept exactly what GET returns (its read-only fields are ignored), so
	// a client can edit and send the document back.
	// Decoded over a copy: before must go on saying what was stored.
	edited, err := before.Clone()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	view := chatAdminView{ChatAdminSettings: edited}
	view.VoiceSteps = nil // left out means unchanged
	if err := decodeJSON(r, &view); err != nil {
		WriteError(w, r, err)
		return
	}
	if len(view.Base) > 0 {
		field, err := s.adminChatView(before).changedSince(view.Base)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		if field != "" {
			WriteError(w, r, ErrConflict("Somebody else changed these settings after you opened them. Nothing was saved.").WithParam(field))
			return
		}
	}
	next := view.ChatAdminSettings
	if next.VoiceSteps == nil {
		next.VoiceSteps = before.VoiceSteps
	} else if err := s.saveVoiceSteps(ctx, before.VoiceSteps, next.VoiceSteps); err != nil {
		WriteError(w, r, err)
		return
	}
	// Which address the deployment applied is Janus's own record, not an
	// editable setting (see ApplyDeploymentChatSearch).
	next.Search.Deployed = before.Search.Deployed
	// Search keys: never round-tripped. Keep the stored ones; apply a new
	// or cleared key for the selected provider.
	next.Search.Keys = map[string]string{}
	for k, v := range before.Search.Keys {
		next.Search.Keys[k] = v
	}
	if p := strings.TrimSpace(strings.ToLower(next.Search.Provider)); p != "" {
		switch key := strings.TrimSpace(view.SearchKey); {
		case view.SearchKeyClear:
			delete(next.Search.Keys, p)
		case key != "":
			if len(key) > 512 {
				WriteError(w, r, ErrInvalidRequest("That API key is too long.").WithParam("search_key"))
				return
			}
			enc, err := s.Cipher.Encrypt(key)
			if err != nil {
				WriteError(w, r, err)
				return
			}
			next.Search.Keys[p] = enc
		}
	}
	// Restricting who may use Chat is Business. Saving any OTHER setting on
	// Community (or an expired key) keeps whatever restriction is stored.
	if next.Access.Mode == store.ChatAccessRestricted && !accessEqual(before.Access, next.Access) {
		if !s.chatAccessLicensed() {
			WriteError(w, r, ErrFeatureNotLicensed("chat_access"))
			return
		}
		if st := s.licenseState(); st.Restricted() {
			// Past the grace period a saved restriction keeps applying,
			// but a new or changed one waits for a renewed key.
			WriteError(w, r, s.licenseRequired(st, "Chat access rule"))
			return
		}
	}
	if err := s.validateChatAccessTargets(ctx, next.Access); err != nil {
		WriteError(w, r, err)
		return
	}
	// Web pages: the proxy is never round-tripped (it may hold a
	// password); the rules are checked exactly as the reader will apply
	// them, with the JANUS_WEB_* variables winning.
	next.WebPages.ProxyEnc = before.WebPages.ProxyEnc
	switch proxy := strings.TrimSpace(view.WebProxy); {
	case view.WebProxyClear:
		next.WebPages.ProxyEnc = ""
	case proxy != "":
		if len(proxy) > 2048 {
			WriteError(w, r, ErrInvalidRequest("That proxy address is too long.").WithParam("web_proxy"))
			return
		}
		enc, err := s.Cipher.Encrypt(proxy)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		next.WebPages.ProxyEnc = enc
	}
	if err := websearch.ValidatePageSettings(s.webPageSettings(next.WebPages)); err != nil {
		WriteError(w, r, ErrInvalidRequest(err.Error()).WithParam("web_pages"))
		return
	}
	ok, err := s.Store.ReplaceChatAdminSettings(ctx, before, next)
	if err != nil {
		writeValidation(w, r, err)
		return
	}
	if !ok {
		return false
	}
	s.invalidateChatAdmin()
	saved, _ := s.Store.ChatAdminSettings(ctx)
	// The audit trail records that a key changed, never the key (even
	// encrypted).
	s.audit(r, "chat_settings_updated", "chat_settings", store.SettingChat, auditChatSettings(before), auditChatSettings(saved))
	WriteJSON(w, http.StatusOK, s.adminChatView(saved))
	return
}

// auditChatSettings is the settings with each search key replaced by
// "set" / absent.
func auditChatSettings(c store.ChatAdminSettings) store.ChatAdminSettings {
	keys := map[string]string{}
	for k, v := range c.Search.Keys {
		if v != "" {
			keys[k] = "set (fingerprint " + keyFingerprint(v) + ")"
		}
	}
	c.Search.Keys = keys
	if c.WebPages.ProxyEnc != "" {
		c.WebPages.ProxyEnc = "set (fingerprint " + keyFingerprint(c.WebPages.ProxyEnc) + ")"
	}
	return c
}

// webPageSettings is the stored web page rules as the reader takes them
// (the proxy decrypted).
func (s *Server) webPageSettings(w store.ChatWebPages) websearch.PageSettings {
	proxy := ""
	if w.ProxyEnc != "" {
		proxy = s.chatDecrypt(w.ProxyEnc)
	}
	return websearch.PageSettings{AllowPrivate: w.AllowPrivate, AllowNetworks: w.AllowNetworks, DenyNetworks: w.DenyNetworks,
		AllowDomains: w.AllowDomains, DenyDomains: w.DenyDomains, Ports: w.Ports, HTTPSOnly: w.HTTPSOnly, Proxy: proxy, TLSTrust: w.TLSTrust}
}

// applyWebPages installs the stored web page rules when they changed
// (every replica, each time it reads fresh settings). A rule the reader
// refuses keeps the policy in use and is logged; saving checks first, so
// that only happens when a JANUS_WEB_* variable changed under it.
func (s *Server) applyWebPages(ctx context.Context, w store.ChatWebPages) {
	if err := websearch.ApplyPageSettings(s.webPageSettings(w)); err != nil {
		s.Logger.WarnContext(ctx, "chat web page settings not applied; the previous rules stay in use", "error", err.Error())
	}
}

// redactProxy hides a password in a proxy URL.
func redactProxy(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(saved)"
	}
	u.User = nil
	return u.String()
}

// keyFingerprint distinguishes key changes in the audit log without
// revealing anything about the key.
func keyFingerprint(enc string) string {
	sum := sha256.Sum256([]byte(enc))
	return hex.EncodeToString(sum[:4])
}

func accessEqual(a, b store.ChatAccess) bool {
	return a.Mode == b.Mode && slices.Equal(a.Groups, b.Groups) && slices.Equal(a.Teams, b.Teams) && slices.Equal(a.Users, b.Users)
}

func (s *Server) validateChatAccessTargets(ctx context.Context, a store.ChatAccess) error {
	check := func(kind, granteeType string, ids []string) error {
		for _, id := range ids {
			ok, err := s.Store.GranteeExists(ctx, granteeType, strings.TrimSpace(id))
			if err != nil {
				return err
			}
			if !ok {
				return ErrInvalidRequest("That " + kind + " no longer exists; remove it from Chat access.").WithParam("access")
			}
		}
		return nil
	}
	if err := check("group", store.GranteeGroup, a.Groups); err != nil {
		return err
	}
	if err := check("team", store.GranteeTeam, a.Teams); err != nil {
		return err
	}
	return check("person", store.GranteeUser, a.Users)
}

// handleAdminGrantChatLabel sets a grant's chat name/description.
func (s *Server) handleAdminGrantChatLabel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body struct {
		ChatName        string `json:"chat_name"`
		ChatDescription string `json:"chat_description"`
	}
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	id := chi.URLParam(r, "id")
	g, err := s.Store.SetGrantChatLabel(ctx, id, body.ChatName, body.ChatDescription)
	if err == store.ErrNotFound {
		WriteError(w, r, ErrNotFoundf("That grant"))
		return
	}
	if err != nil {
		writeValidation(w, r, err)
		return
	}
	s.audit(r, "grant_chat_label_updated", "grant", id, nil, map[string]string{"chat_name": g.ChatName, "chat_description": g.ChatDescription})
	WriteJSON(w, http.StatusOK, map[string]any{"grant": g})
}
