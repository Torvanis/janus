package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// Janus Chat — Phase 0 spike.
//
// The browser never holds an API credential. It talks to /api/v1/chat with
// its session; the server runs each generation through the SAME proxy
// pipeline API clients use (handleProxy, in process), as the user, with a
// hidden per-(user, team) chat token so grants, quotas, the Security
// Gateway, routing, fallbacks, personal subscriptions and metering all
// apply unchanged and the request log shows client_app=janus-chat.
//
// A generation is a server-owned run: it does not stop when the tab closes.
// The owning pod flushes the partial reply to the database and heart-beats
// the run; any replica serves the event stream from the database, and a run
// whose owner dies is reaped as interrupted.

const (
	chatClientApp = "janus-chat"
	// chatMaxCompare is how many models one message can be compared across.
	chatMaxCompare      = 3
	chatFlushEvery      = 500 * time.Millisecond
	chatRunStaleAfter   = 30 * time.Second
	chatReapEvery       = 15 * time.Second
	chatLocalPollEvery  = 80 * time.Millisecond
	chatRemotePollEvery = 400 * time.Millisecond
	// chatStopPollEvery is how often the replica that owns live runs checks
	// whether a stop was asked for on another replica (the stop flag in the
	// database). Independent of token flow and of the tools a run is in.
	chatStopPollEvery    = 250 * time.Millisecond
	chatMaxMessageChars  = 200_000
	chatUsageWaitTimeout = 5 * time.Second
)

// chatRuntime is the per-process run registry.
type chatRuntime struct {
	mu   sync.Mutex
	runs map[string]*chatLiveRun
	once sync.Once
	host string
	// watching: the stop watcher runs (only while there are live runs).
	watching bool
	// making: files whose transcript or description is being made (onlyOne).
	making map[string]chan struct{}
	// searchRefused: models whose provider refused to search the web for
	// them, and when (chat_provider_search.go).
	searchRefused sync.Map
	// searchEffort: thinking efforts with which a provider refused to search
	// for a model, and the one to send instead.
	searchEffort sync.Map
}

// onlyOne waits until nobody else on this replica works on key, then holds
// it until done is called; false when ctx ended first.
func (rt *chatRuntime) onlyOne(ctx context.Context, key string) (done func(), ok bool) {
	for {
		rt.mu.Lock()
		busy := rt.making[key]
		if busy == nil {
			ch := make(chan struct{})
			rt.making[key] = ch
			rt.mu.Unlock()
			return func() {
				rt.mu.Lock()
				delete(rt.making, key)
				rt.mu.Unlock()
				close(ch)
			}, true
		}
		rt.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, false
		}
	}
}

type chatLiveRun struct {
	mu        sync.Mutex
	content   strings.Builder
	reasoning strings.Builder
	// extras collects the provider's search activity and cited sources.
	extras chatExtras
	status string
	cancel context.CancelFunc
	msg    *store.ChatMessage
	userID string
	// shutdown: this replica is stopping and ended the reply.
	shutdown bool
	// withdrawn is set when the reply is removed from the chat: a voice call
	// stopped it before anything of it was heard.
	withdrawn bool
}

// stoppedStatus is the final status of a reply whose work was cancelled:
// stopped by the person, or interrupted by this replica's shutdown.
func (r *chatLiveRun) stoppedStatus() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.shutdown {
		return store.ChatStatusStopped
	}
	r.msg.ErrorCode, r.msg.ErrorMessage = store.ChatInterruptedCode, store.ChatInterruptedMessage
	return store.ChatStatusInterrupted
}

func (r *chatLiveRun) withdraw() {
	r.mu.Lock()
	r.withdrawn = true
	r.mu.Unlock()
	r.cancel()
}

func (r *chatLiveRun) isWithdrawn() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.withdrawn
}

func (r *chatLiveRun) snapshot() (content, reasoning, status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.content.String(), r.reasoning.String(), r.status
}

// toolsUsed counts the tools the reply used so far, without those a provider
// reports afterwards: they say nothing about where in the text they ran. last
// is how much text there was when the last of them began, and ours the same
// for the last one that Janus ran.
func (r *chatLiveRun) toolsUsed() (n, last, ours int) {
	r.extras.mu.Lock()
	defer r.extras.mu.Unlock()
	return len(r.extras.Activity) - r.extras.late, r.extras.lastAt, r.extras.oursAt
}

// wrote tells the tools how much text there is now. r.mu is held.
func (r *chatLiveRun) wrote() {
	r.extras.mu.Lock()
	defer r.extras.mu.Unlock()
	n := r.content.Len()
	r.extras.written, r.extras.lastAt, r.extras.oursAt = n, min(n, r.extras.lastAt), min(n, r.extras.oursAt)
}

func (s *Server) chatRT() *chatRuntime {
	s.chatOnce.Do(func() {
		host, _ := os.Hostname()
		s.chat = &chatRuntime{runs: map[string]*chatLiveRun{}, making: map[string]chan struct{}{}, host: host}
	})
	return s.chat
}

// chatRunsLeft counts the replies this replica is still writing.
func (s *Server) chatRunsLeft() int {
	rt := s.chatRT()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.runs)
}

// WaitChatReplies waits until this replica writes no Chat reply any more or
// ctx ends, and returns how many are left. A reply is not a request: it goes on
// when its page is closed or follows it through another replica, so
// http.Server.Shutdown does not wait for it.
func (s *Server) WaitChatReplies(ctx context.Context) int {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		n := s.chatRunsLeft()
		if n == 0 {
			return 0
		}
		select {
		case <-ctx.Done():
			return n
		case <-tick.C:
		}
	}
}

// FinishChatReplies lets the Chat replies being written finish until ctx ends
// and then ends the rest. Each of those keeps its text and is marked
// interrupted; WaitChatReplies waits for that.
func (s *Server) FinishChatReplies(ctx context.Context) {
	left := s.WaitChatReplies(ctx)
	if left == 0 {
		return
	}
	s.Logger.Warn("shutdown grace period ended with chat replies still being written; ending them", "replies", left)
	rt := s.chatRT()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, live := range rt.runs {
		live.mu.Lock()
		live.shutdown = true
		live.mu.Unlock()
		live.cancel()
	}
}

func (s *Server) mountChatRoutes(pr chi.Router) {
	pr.Route("/chat", func(cr chi.Router) {
		cr.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if SessionFrom(r.Context()) == nil {
					WriteError(w, r, ErrForbidden("Janus Chat is used from the web app; API clients call /v1/chat/completions directly."))
					return
				}
				if ok, why := s.chatAllowedFor(r.Context(), UserFrom(r.Context())); !ok &&
					!(s.chatAdmin(r.Context()).Enabled && chatShareRouteOpen(r)) {
					WriteError(w, r, ErrForbidden(why))
					return
				}
				s.startChatReaper()
				next.ServeHTTP(w, r)
			})
		})
		cr.Get("/catalog", s.handleChatCatalog)
		cr.Get("/search", s.handleChatSearch)
		cr.Get("/settings", s.handleChatSettingsGet)
		cr.Get("/memory", s.handleChatMemoryList)
		cr.Put("/memory", s.handleChatMemorySettings)
		cr.Post("/memory", s.handleChatMemoryCreate)
		cr.Delete("/memory", s.handleChatMemoryDeleteAll)
		cr.Patch("/memory/{id}", s.handleChatMemoryUpdate)
		cr.Delete("/memory/{id}", s.handleChatMemoryDelete)
		cr.Put("/settings", s.handleChatSettingsPut)
		cr.Get("/prompts", s.handleChatPromptList)
		cr.Post("/prompts", s.handleChatPromptCreate)
		cr.Patch("/prompts/{id}", s.handleChatPromptUpdate)
		cr.Delete("/prompts/{id}", s.handleChatPromptDelete)
		cr.Get("/conversations", s.handleChatList)
		cr.Post("/conversations", s.handleChatCreate)
		cr.Get("/conversations/{id}", s.handleChatGet)
		cr.Patch("/conversations/{id}", s.handleChatUpdate)
		cr.Delete("/conversations/{id}", s.handleChatDelete)
		cr.Get("/conversations/{id}/export", s.handleChatExport)
		cr.Get("/conversations/{id}/shares", s.handleChatShareList)
		cr.Post("/conversations/{id}/shares", s.handleChatShareCreate)
		cr.Delete("/conversations/{id}/shares/{share}", s.handleChatShareRevoke)
		cr.Get("/shared/{share}", s.handleChatShareGet)
		cr.Post("/conversations/{id}/messages", s.handleChatSend)
		cr.Post("/conversations/{id}/messages/{message}/speech", s.handleChatReadAloud)
		cr.Get("/runs/{id}/events", s.handleChatEvents)
		cr.Post("/voice/tickets", s.handleChatVoiceTicket)
		cr.Get("/voice/call", s.handleChatVoiceCall)
		cr.Post("/voice/sample", s.handleChatVoiceSample)
		cr.Post("/attachments", s.handleChatUpload)
		cr.Get("/attachments/{id}/content", s.handleChatAttachmentContent)
		cr.Delete("/attachments/{id}", s.handleChatAttachmentDelete)
		cr.Post("/runs/{id}/stop", s.handleChatStop)
	})
}

func (s *Server) startChatReaper() {
	rt := s.chatRT()
	rt.once.Do(func() {
		go func() {
			t, begun := time.NewTicker(chatReapEvery), time.Now()
			defer t.Stop()
			for range t.C {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if n, err := s.Store.ReapChatRuns(ctx, time.Now().Add(-chatRunStaleAfter)); err != nil {
					s.Logger.Warn("reap chat runs", "error", err.Error())
				} else if n > 0 {
					s.Logger.Info("reaped interrupted chat runs", "count", n)
				}
				cancel()
				// Uploads that were never sent are purged after a day.
				ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
				s.chatSweepAttachments(ctx)
				cancel()
				// Temporary chats go once idle for a day.
				ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
				s.chatSweepTemporary(ctx, time.Now())
				cancel()
				// The search service is tried when that is due.
				ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
				s.chatCheckSearch(ctx, time.Since(begun))
				cancel()
				// Chats that went quiet get their name.
				s.chatSweepNaming(time.Now())
			}
		}()
	})
}

// --- wire shapes -------------------------------------------------------------

type chatMessageView struct {
	ID                 string  `json:"id"`
	ParentID           string  `json:"parent_id"`
	Role               string  `json:"role"`
	Content            string  `json:"content"`
	Reasoning          string  `json:"reasoning,omitempty"`
	Model              string  `json:"model,omitempty"`
	ServedModel        string  `json:"served_model,omitempty"`
	TeamID             string  `json:"team_id"`
	RequestID          string  `json:"request_id,omitempty"`
	Status             string  `json:"status"`
	ErrorCode          string  `json:"error_code,omitempty"`
	ErrorMessage       string  `json:"error_message,omitempty"`
	ContextDropped     int     `json:"context_dropped"`
	TokensIn           int64   `json:"tokens_in"`
	TokensOut          int64   `json:"tokens_out"`
	TokensCached       int64   `json:"tokens_cached"`
	CostUSD            float64 `json:"cost_usd"`
	TokensOutPerSecond float64 `json:"tokens_out_per_second"`
	LatencyMs          int     `json:"latency_ms"`
	TTFBMs             int     `json:"ttfb_ms"`
	CreatedAt          string  `json:"created_at"`
	// Attachments are the files sent with a user message.
	Attachments []chatAttachmentView `json:"attachments,omitempty"`
	// Notes (assistant replies) come from the request log: how the reply
	// was routed and what the Security Gateway did. Omitted when nothing
	// noteworthy happened.
	Notes *chatReplyNotes `json:"notes,omitempty"`
	// Activity and Sources: what the provider searched and the pages it
	// cited (replies that used a search tool).
	Activity []chatActivity `json:"activity,omitempty"`
	Sources  []chatSource   `json:"sources,omitempty"`
	// Question: the model asked the person this (ask_user).
	Question *chatQuestion `json:"question,omitempty"`
	// SearchSuggestions is Google's HTML for an answer it grounded.
	SearchSuggestions string `json:"search_suggestions,omitempty"`
	// CompareGroup is shared by replies made side by side (Compare).
	CompareGroup string `json:"compare_group,omitempty"`
	// Spoken marks a message of a voice call.
	Spoken *chatSpoken `json:"spoken,omitempty"`
}

// chatReplyNotes is the request-log context shown under a reply.
type chatReplyNotes struct {
	RequestedModel      string `json:"requested_model,omitempty"`
	RouteReason         string `json:"route_reason,omitempty"`
	FallbackReason      string `json:"fallback_reason,omitempty"`
	ReasoningAdjustment string `json:"reasoning_adjustment,omitempty"`
	SecgwAction         string `json:"secgw_action,omitempty"`
	SecgwViolations     int    `json:"secgw_violations,omitempty"`
}

func chatNotesFrom(n store.ChatRequestNote) *chatReplyNotes {
	out := &chatReplyNotes{RouteReason: n.RouteReason, FallbackReason: n.FallbackReason, ReasoningAdjustment: n.ReasoningAdjustment}
	if n.RequestedModel != "" && n.ServedModel != "" && n.RequestedModel != n.ServedModel {
		out.RequestedModel = n.RequestedModel
	}
	// "checked" (inspected, clean) is not news to the reader.
	if n.SecgwAction != "" && n.SecgwAction != store.SecgwActionChecked && n.SecgwAction != store.SecgwActionPartlyChecked {
		out.SecgwAction, out.SecgwViolations = n.SecgwAction, n.SecgwViolations
	}
	if *out == (chatReplyNotes{}) {
		return nil
	}
	return out
}

// chatAttachNotes fills Notes on assistant views from the request log.
func (s *Server) chatAttachNotes(ctx context.Context, views []chatMessageView) {
	var ids []string
	for _, v := range views {
		if v.Role == store.ChatRoleAssistant && v.RequestID != "" && v.Status != store.ChatStatusStreaming {
			ids = append(ids, v.RequestID)
		}
	}
	if len(ids) == 0 {
		return
	}
	notes, err := s.Store.ChatRequestNotes(ctx, ids)
	if err != nil {
		s.Logger.Warn("chat request notes", "error", err.Error())
		return
	}
	for i := range views {
		if n, ok := notes[views[i].RequestID]; ok && views[i].Role == store.ChatRoleAssistant {
			views[i].Notes = chatNotesFrom(n)
		}
	}
}

func (s *Server) chatView(m *store.ChatMessage) chatMessageView {
	v := chatMessageView{
		ID: m.ID, ParentID: m.ParentID, Role: m.Role,
		Content: s.chatDecrypt(m.ContentEnc), Reasoning: s.chatDecrypt(m.ReasoningEnc),
		Model: m.ModelName, ServedModel: m.ServedModel, TeamID: m.TeamID, RequestID: m.RequestID,
		Status: m.Status, ErrorCode: m.ErrorCode, ErrorMessage: m.ErrorMessage, ContextDropped: m.ContextDropped,
		TokensIn: m.TokensIn, TokensOut: m.TokensOut, TokensCached: m.TokensCached,
		CostUSD: usage.USD(m.CostNano), TokensOutPerSecond: m.TokensOutPerSecond,
		LatencyMs: m.LatencyMs, TTFBMs: m.TTFBMs, CreatedAt: store.FormatTime(m.CreatedAt),
	}
	if e := s.chatDecodeExtras(m.ExtrasEnc); e != nil {
		v.Activity, v.Sources, v.Question, v.SearchSuggestions = e.Activity, e.Sources, e.Question, e.SearchSuggestions
	}
	v.Spoken = s.chatDecodeSpoken(m.SpokenEnc)
	return v
}

// chatViewWith is chatView plus the message's attachments.
func (s *Server) chatViewWith(m *store.ChatMessage, atts []*store.ChatAttachment) chatMessageView {
	v := s.chatView(m)
	for _, a := range atts {
		v.Attachments = append(v.Attachments, s.chatAttachmentView(a))
	}
	return v
}

func (s *Server) chatEncrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	return s.Cipher.Encrypt(plain)
}

func (s *Server) chatDecrypt(env string) string {
	if env == "" {
		return ""
	}
	out, err := s.Cipher.Decrypt(env)
	if err != nil {
		return ""
	}
	return out
}

// --- conversations -----------------------------------------------------------

func (s *Server) handleChatList(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	list, err := s.Store.ListChatConversations(r.Context(), user.ID, 200)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	views := make([]chatConversationView, 0, len(list))
	for _, c := range list {
		views = append(views, s.chatConvView(c))
	}
	WriteJSON(w, http.StatusOK, map[string]any{"conversations": views})
}

type chatConversationBody struct {
	Title  *string `json:"title"`
	Model  *string `json:"model"`
	LeafID *string `json:"current_leaf_id"`
	Pinned *bool   `json:"pinned"`
	// Instructions apply to this conversation only (after the user's own).
	Instructions *string `json:"instructions"`
	// Temporary is set at creation only: never listed, never searchable,
	// removed once idle for a day.
	Temporary *bool `json:"temporary"`
	// ReasoningEffort, ToolsOff and ImageModel are the person's settings
	// for EVERY chat now (PUT /api/v1/chat/settings). Sent here they still
	// change those settings, so an older client keeps working.
	ReasoningEffort *string   `json:"reasoning_effort"`
	ToolsOff        *[]string `json:"tools_off"`
	ImageModel      *string   `json:"image_model"`
}

// applyChatConversationBody copies the editable settings onto c, and the
// lasting ones (thinking effort, tool switches, image model) onto the
// person's own settings.
func (s *Server) applyChatConversationBody(ctx context.Context, c *store.ChatConversation, body chatConversationBody) *APIError {
	if body.Pinned != nil {
		c.Pinned = *body.Pinned && !c.Temporary
	}
	if body.ToolsOff != nil || body.ReasoningEffort != nil || body.ImageModel != nil {
		st, err := s.Store.ChatUserSettings(ctx, c.UserID)
		if err != nil {
			return ErrInternal()
		}
		memBefore := st.MemoryOff
		if _, apiErr := s.applyChatPrefs(ctx, st, body.ToolsOff, body.ReasoningEffort, body.ImageModel); apiErr != nil {
			return apiErr
		}
		if err := s.saveChatPrefs(ctx, st, st.MemoryOff != memBefore); err != nil {
			return ErrInternal()
		}
	}
	if body.Instructions != nil {
		v := strings.TrimSpace(*body.Instructions)
		if utf8.RuneCountInString(v) > chatMaxInstructionChars {
			return ErrInvalidRequest("Instructions can be at most 8,000 characters").WithParam("instructions")
		}
		if v != "" && v != strings.TrimSpace(s.chatDecrypt(c.InstructionsEnc)) && !s.chatAdmin(ctx).InstructionsEnabled {
			return chatTurnedOff("Your own instructions").WithParam("instructions")
		}
		enc, err := s.chatEncrypt(v)
		if err != nil {
			return ErrInternal()
		}
		c.InstructionsEnc = enc
	}
	return nil
}

func (s *Server) handleChatCreate(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	var body chatConversationBody
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	c := &store.ChatConversation{UserID: user.ID}
	if body.Model != nil {
		c.ModelName = strings.TrimSpace(*body.Model)
	}
	if body.Title != nil {
		c.Title = strings.TrimSpace(*body.Title)
	}
	c.Temporary = body.Temporary != nil && *body.Temporary
	if c.Temporary && !s.chatAdmin(r.Context()).TemporaryEnabled {
		WriteError(w, r, chatTurnedOff("Temporary chats").WithParam("temporary"))
		return
	}
	if c.Title != "" {
		c.TitleNamedAt = store.FormatTime(time.Now().UTC())
	}
	if apiErr := s.applyChatConversationBody(r.Context(), c, body); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	team, err := s.chatBillingTeam(r.Context(), user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	c.TeamID = team
	if err := s.Store.CreateChatConversation(r.Context(), c); err != nil {
		WriteError(w, r, err)
		return
	}
	if c.Title != "" {
		s.chatIndexTitle(r.Context(), c)
	}
	WriteJSON(w, http.StatusCreated, s.chatConvView(c))
}

// chatBillingTeam is who pays for a chat message: the "Working under"
// selection at the top of the app (the session's active team, "" =
// personal), read at send time. The model picker reads /api/v1/models,
// which resolves grants for the same selection, so what is offered is
// exactly what the send may use.
func (s *Server) chatBillingTeam(ctx context.Context, user *store.User) (string, error) {
	team, err := s.selectedTeamID(ctx, user)
	if err != nil {
		return "", err
	}
	if team != "" {
		if err := s.Store.ValidateTeamMember(ctx, team, user.ID); err != nil {
			return "", teamContextError(err)
		}
	}
	return team, nil
}

func (s *Server) handleChatGet(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	c, err := s.Store.ChatConversation(r.Context(), user.ID, chi.URLParam(r, "id"))
	if err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	msgs, err := s.Store.ListChatMessages(r.Context(), c.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	atts, err := s.chatAttachmentsByMessage(r.Context(), msgs)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	groups, err := s.Store.ChatCompareGroups(r.Context(), c.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	views := make([]chatMessageView, 0, len(msgs))
	for _, m := range msgs {
		v := s.chatViewWith(m, atts[m.ID])
		v.CompareGroup = groups[m.ID]
		views = append(views, v)
	}
	s.chatAttachNotes(r.Context(), views)
	runs, err := s.Store.StreamingChatRuns(r.Context(), c.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"conversation": s.chatConvView(c), "messages": views, "runs": runs})
}

func chatNotFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFoundf("conversation")
	}
	return err
}

func (s *Server) handleChatUpdate(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	c, err := s.Store.ChatConversation(r.Context(), user.ID, chi.URLParam(r, "id"))
	if err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	var body chatConversationBody
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	oldTitle := c.Title
	if apiErr := s.applyChatConversationBody(r.Context(), c, body); apiErr != nil {
		WriteError(w, r, apiErr)
		return
	}
	// Only what was asked for is written: a message sent at the same moment
	// has moved the chat on since c was read.
	var patch store.ChatConversationPatch
	if body.Title != nil {
		title := strings.TrimSpace(*body.Title)
		patch.Title = &title
	}
	if body.Model != nil {
		model := strings.TrimSpace(*body.Model)
		patch.ModelName = &model
	}
	patch.CurrentLeafID = body.LeafID
	if body.Pinned != nil {
		patch.Pinned = &c.Pinned
	}
	if body.Instructions != nil {
		patch.InstructionsEnc = &c.InstructionsEnc
	}
	err = s.Store.PatchChatConversation(r.Context(), user.ID, c.ID, patch)
	if err == nil {
		c, err = s.Store.ChatConversation(r.Context(), user.ID, c.ID)
	}
	if err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	if patch.Title != nil && *patch.Title != oldTitle && c.Title == *patch.Title {
		s.chatIndexTitle(r.Context(), c)
		// A person named it: automatic naming leaves it alone.
		_ = s.Store.MarkChatNamed(r.Context(), user.ID, c.ID)
	}
	WriteJSON(w, http.StatusOK, s.chatConvView(c))
}

func (s *Server) handleChatDelete(w http.ResponseWriter, r *http.Request) {
	user := UserFrom(r.Context())
	id := chi.URLParam(r, "id")
	if err := s.Store.DeleteChatConversation(r.Context(), user.ID, id); err != nil {
		WriteError(w, r, err)
		return
	}
	s.chatStopHere(user.ID, id)
	// Its share links end with it.
	if err := s.Store.RevokeChatSharesForConversation(r.Context(), user.ID, id); err != nil {
		s.Logger.Warn("revoke chat shares", "error", err.Error(), "conversation_id", id)
	}
	// The conversation is gone for the user either way. Its files are
	// listed after the delete, so one a reply stored just before is among
	// them; what cannot be removed now, a later sweep removes. (A temporary
	// chat goes for good with the next sweep: chatSweepTemporary.)
	atts, err := s.Store.ChatAttachmentsForConversation(r.Context(), user.ID, id)
	if err == nil {
		err = s.chatDeleteAttachments(r.Context(), atts)
	}
	if err != nil {
		s.Logger.Warn("delete the files of a deleted chat", "error", err.Error(), "conversation_id", id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// chatStopHere stops the replies this replica is writing in a conversation
// that was deleted (other replicas see the stop asked for in the database).
func (s *Server) chatStopHere(userID, conversationID string) {
	rt := s.chatRT()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, live := range rt.runs {
		if live.msg.ConversationID == conversationID && live.userID == userID {
			live.cancel()
		}
	}
}

// --- send --------------------------------------------------------------------

type chatSendBody struct {
	Content string `json:"content"`
	// ParentID is the message the new user message answers; "" = the
	// conversation's current leaf. Editing a message = sending with that
	// message's parent, which forks a sibling branch.
	ParentID *string `json:"parent_id"`
	// Regenerate re-answers ParentID (a user message) without adding a new
	// user message.
	Regenerate bool   `json:"regenerate"`
	Model      string `json:"model"`
	// AttachmentIDs are uploads (POST /chat/attachments) to send with the
	// new user message; at most ten.
	AttachmentIDs []string `json:"attachment_ids"`
	// CompareModels: up to two more models answer the same message, side
	// by side (sibling replies sharing a compare group).
	CompareModels []string `json:"compare_models"`
	// Research runs deep research: many searches and page reads, then a
	// cited report (also saved as a Markdown file on the reply).
	Research bool `json:"research"`
}

func (s *Server) handleChatSend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFrom(ctx)
	c, err := s.Store.ChatConversation(ctx, user.ID, chi.URLParam(r, "id"))
	if err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	var body chatSendBody
	if err := decodeJSON(r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	if !body.Regenerate && strings.TrimSpace(body.Content) == "" && len(body.AttachmentIDs) == 0 {
		WriteError(w, r, ErrInvalidRequest("Type a message first."))
		return
	}
	admin := s.chatAdmin(ctx)
	switch {
	case len(body.AttachmentIDs) > 0 && !admin.AttachmentsEnabled:
		WriteError(w, r, chatTurnedOff("Attaching files").WithParam("attachment_ids"))
		return
	case body.Research && !admin.ResearchEnabled:
		WriteError(w, r, chatTurnedOff("Deep research").WithParam("research"))
		return
	case len(body.CompareModels) > 0 && !admin.CompareEnabled:
		WriteError(w, r, chatTurnedOff("Compare").WithParam("compare_models"))
		return
	}
	if body.Regenerate && len(body.AttachmentIDs) > 0 {
		WriteError(w, r, ErrInvalidRequest("Regenerate reuses the files already sent; attach new files to a new message."))
		return
	}
	if m := strings.TrimSpace(body.Model); m != "" && s.chatImageModel(ctx, m) && len(body.AttachmentIDs) > 0 {
		WriteError(w, r, ErrInvalidRequest("Image models make a new image from your description; attached files cannot be edited yet. Remove the files, or pick a chat model."))
		return
	}
	newAtts, err := s.chatResolveAttachments(ctx, user.ID, c.ID, body.AttachmentIDs)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if len(body.Content) > chatMaxMessageChars {
		WriteError(w, r, ErrInvalidRequest("That message is too long to send."))
		return
	}
	if m := strings.TrimSpace(body.Model); m != "" {
		c.ModelName = m
	}
	if c.ModelName == "" {
		WriteError(w, r, ErrInvalidRequest("Pick a model first."))
		return
	}
	if err := s.chatModelAllowed(ctx, c.ModelName); err != nil {
		WriteError(w, r, err)
		return
	}
	var compare []string
	for _, m := range body.CompareModels {
		if m = strings.TrimSpace(m); m != "" && m != c.ModelName && !slices.Contains(compare, m) {
			compare = append(compare, m)
		}
	}
	if len(compare) > chatMaxCompare-1 {
		WriteError(w, r, ErrInvalidRequest("Compare up to three models at a time.").WithParam("compare_models"))
		return
	}
	if len(compare) > 0 && body.Research {
		WriteError(w, r, ErrInvalidRequest("Deep research runs on one model at a time. Turn off Compare, or deep research.").WithParam("research"))
		return
	}
	for _, m := range append([]string{c.ModelName}, compare...) {
		if len(compare) > 0 && s.chatImageModel(ctx, m) {
			WriteError(w, r, ErrInvalidRequest("Image models cannot be compared; pick chat models.").WithParam("compare_models"))
			return
		}
	}
	for _, m := range compare {
		if err := s.chatModelAllowed(ctx, m); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	for _, m := range append([]string{c.ModelName}, compare...) {
		if err := s.chatModelAnswers(ctx, user, m, "the message was not sent"); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	if body.Research && s.chatImageModel(ctx, c.ModelName) {
		WriteError(w, r, ErrInvalidRequest("Deep research needs a chat model.").WithParam("research"))
		return
	}
	if body.Research && !s.chatCanSearch(ctx, user, c.ModelName) {
		WriteError(w, r, errChatResearch(c.ModelName, s.chatNoSearch(ctx, []string{c.ModelName})))
		return
	}
	team, err := s.chatBillingTeam(ctx, user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	c.TeamID = team

	parent := c.CurrentLeafID
	if body.ParentID != nil {
		parent = *body.ParentID
	}
	all, err := s.Store.ListChatMessages(ctx, c.ID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	byID := map[string]*store.ChatMessage{}
	for _, m := range all {
		byID[m.ID] = m
	}
	if parent != "" && byID[parent] == nil {
		WriteError(w, r, ErrInvalidRequest("That message is not part of this conversation."))
		return
	}

	userMsgID := parent
	if !body.Regenerate {
		enc, err := s.chatEncrypt(body.Content)
		if err != nil {
			WriteError(w, r, err)
			return
		}
		um := &store.ChatMessage{ConversationID: c.ID, ParentID: parent, Role: store.ChatRoleUser, ContentEnc: enc,
			TeamID: c.TeamID, Status: store.ChatStatusComplete}
		if err := s.Store.InsertChatMessage(ctx, um); err != nil {
			WriteError(w, r, err)
			return
		}
		byID[um.ID] = um
		userMsgID = um.ID
		if len(newAtts) > 0 {
			if newAtts, err = s.chatBindAttachments(ctx, user.ID, c.ID, um.ID, newAtts); err != nil {
				WriteError(w, r, err)
				return
			}
		}
		s.chatIndex(ctx, user.ID, c.ID, um.ID, body.Content+s.chatAttachmentSearchText(ctx, newAtts))
	} else if userMsgID == "" || byID[userMsgID].Role != store.ChatRoleUser {
		WriteError(w, r, ErrInvalidRequest("Regenerate needs the user message to answer."))
		return
	}

	branchAtts, err := s.chatAttachmentsByMessage(ctx, all)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !body.Regenerate {
		branchAtts[userMsgID] = newAtts
	}
	token, err := s.Store.ChatToken(ctx, user.ID, c.TeamID)
	if err != nil {
		WriteError(w, r, teamContextError(err))
		return
	}
	question := s.chatDecrypt(byID[userMsgID].ContentEnc)
	group := ""
	if len(compare) > 0 {
		group = store.NewID()
	}
	first, err := s.chatStartReply(r, user, token, c, c.ModelName, userMsgID, byID, branchAtts, body.Research, question, group, nil)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	c.CurrentLeafID = first.msg.ID
	newTitle := c.Title == ""
	if newTitle {
		t := question
		if strings.TrimSpace(t) == "" && len(branchAtts[userMsgID]) > 0 {
			t = s.chatDecrypt(branchAtts[userMsgID][0].FilenameEnc)
		}
		c.Title = chatTitle(t)
	}
	sentTitle := c.Title
	if body.ParentID == nil && !body.Regenerate {
		byID[userMsgID].ParentID, err = s.Store.UpdateChatAfterTyping(ctx, c, parent, userMsgID)
	} else {
		err = s.Store.UpdateChatAfterSend(ctx, c)
	}
	if err == nil {
		// What the page gets back includes a rename or a pin made meanwhile.
		c, err = s.Store.ChatConversation(ctx, user.ID, c.ID)
	}
	if errors.Is(err, store.ErrNotFound) {
		// Deleted while the message was being sent: the delete did not see
		// this reply yet, so stop it here.
		s.chatStopHere(user.ID, first.msg.ConversationID)
	}
	if err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	if newTitle && c.Title == sentTitle {
		s.chatIndexTitle(ctx, c)
	}
	// Compare: the same message answered by each other model, side by
	// side (sibling replies sharing a compare group).
	var others []map[string]any
	for _, m := range compare {
		rep, err := s.chatStartReply(r, user, token, c, m, userMsgID, byID, branchAtts, false, question, group, nil)
		if err != nil {
			s.Logger.Warn("chat compare: start reply", "model", m, "error", err.Error())
			continue
		}
		others = append(others, map[string]any{"run_id": rep.runID, "assistant_message": rep.view, "warnings": rep.warnings})
	}

	userView := s.chatViewWith(byID[userMsgID], branchAtts[userMsgID])
	out := map[string]any{
		"run_id": first.runID, "user_message": userView, "assistant_message": first.view, "conversation": s.chatConvView(c),
		"warnings": first.warnings,
	}
	if len(others) > 0 {
		out["compare"] = others
	}
	WriteJSON(w, http.StatusAccepted, out)
}

// chatReplyStart is one reply that was started.
type chatReplyStart struct {
	runID    string
	msg      *store.ChatMessage
	view     chatMessageView
	warnings []string
	live     *chatLiveRun
}

// chatStartReply builds the request for one model answering userMsgID and
// starts its run (server-owned, detached from the request). spoken is
// set when a voice will say the answer, and names what was asked in the call.
func (s *Server) chatStartReply(r *http.Request, user *store.User, token *store.Token, c *store.ChatConversation, model, userMsgID string,
	byID map[string]*store.ChatMessage, branchAtts map[string][]*store.ChatAttachment, research bool, question, group string, spoken *saidInCall) (*chatReplyStart, error) {
	ctx := r.Context()
	// Fit the branch into the model's context window: the oldest turns go
	// first, the new question always stays. The count is shown in the thread.
	build := &chatHistoryBuild{s: s, vision: s.chatVision(ctx, user, model), model: model, user: user}
	var tools []string
	var imageModel string
	var assist chatAssist
	var edit *chatEditPlan
	var provider bool
	// The person's settings for every chat: tool switches, thinking.
	prefs := s.chatPrefsFor(ctx, user.ID)
	if research {
		prefs = s.chatResearchPrefs(ctx, user, model, prefs)
	}
	imageRun := s.chatImageModel(ctx, model)
	if !imageRun {
		once := withLookups(ctx)
		provider = s.chatProviderSearch(ctx, user, prefs)
		tools = chatWithoutUnread(s.chatToolsFor(once, prefs.ToolsOff, provider, model), s.chatSearchMustBeRead(ctx, user))
		if slices.Contains(tools, store.ChatToolImage) {
			if imageModel = s.chatImageModelFor(once, user, c); imageModel == "" {
				tools = slices.DeleteFunc(tools, func(t string) bool { return t == store.ChatToolImage })
			}
		}
		assist = s.chatAssistFor(once, user, c, prefs, model, research)
		if group != "" || spoken != nil {
			// Compare: several models would each stop to ask. In a voice
			// call the model asks aloud.
			assist.Ask = false
		}
		// Editing pictures: the branch's pictures get handles the model
		// sees (only then; a chat with no edit model keeps its history).
		if edit = s.chatEditPlanFor(once, user, c, tools, byID, branchAtts, userMsgID); edit != nil && len(edit.Refs.order) > 0 {
			build.refs = edit.Refs
		}
	}
	wire := s.chatHistory(ctx, build, byID, branchAtts, userMsgID)
	sys := s.chatSystemPrompt(r, c)
	if edit != nil && len(edit.Refs.order) == 0 {
		// edit_image is offered only once there is a picture; say so, or
		// the model tells the person it cannot edit pictures at all.
		sys = strings.TrimSpace(sys + "\n\n" + chatEditLaterNote)
	}
	if assist.Memory {
		if mem := s.chatMemoryPrompt(ctx, user.ID); mem != "" {
			sys = strings.TrimSpace(sys + "\n\n" + mem)
		}
	}
	// (Janus's own page reader needs no note: its tool description says
	// when to use it, and a chat with no other tools keeps its prompt.)
	if note := chatToolsNote(s.chatSureTools(ctx, model, tools)); note != "" {
		// Tell the model it can search here, so it does instead of
		// answering "I have no live data".
		sys = strings.TrimSpace(sys + "\n\n" + note)
	}
	if research {
		sys = strings.TrimSpace(sys + "\n\n" + chatResearchPrompt(assist.ReadPage))
	}
	if spoken != nil {
		sys = strings.TrimSpace(sys + "\n\n" + spoken.note())
	}
	if !imageRun {
		sys = strings.TrimSpace(sys + "\n\n" + chatToday(r, time.Now())) // last: it changes every day
	}
	if sys != "" {
		wire = append([]chatWireMessage{{Role: "system", Content: sys}}, wire...)
	}
	window := s.chatContextWindow(ctx, model)
	history, dropped := trimChatHistory(wire, window)
	build.inlineImages(ctx, history)
	if !imageRun {
		assist.Files = chatReadableFiles(build.files)
	}

	requestID := store.NewID()
	am := &store.ChatMessage{ConversationID: c.ID, ParentID: userMsgID, Role: store.ChatRoleAssistant,
		ModelName: model, TeamID: c.TeamID, RequestID: requestID, Status: store.ChatStatusStreaming, ContextDropped: dropped}
	if err := s.Store.InsertChatMessage(ctx, am); err != nil {
		return nil, err
	}
	if group != "" {
		if err := s.Store.SetChatMessageCompareGroup(ctx, am.ID, group); err != nil {
			return nil, err
		}
	}
	run := &store.ChatRun{MessageID: am.ID, ConversationID: c.ID, UserID: user.ID, Owner: s.chatRT().host, Status: store.ChatStatusStreaming}
	if err := s.Store.InsertChatRun(ctx, run); err != nil {
		return nil, err
	}
	// Every call this reply makes carries the browser's address and
	// headers, the conversation (auto-routing stickiness) and this
	// message (the footer sums them; only the first counts as a request).
	origin := s.chatOriginFor(r, c.ID, am.ID, requestID)
	if origin.said = spoken; spoken != nil {
		origin.voiceCallID = spoken.call
	}
	runCtx, cancel := context.WithCancel(withChatOrigin(context.WithoutCancel(ctx), origin))
	live := &chatLiveRun{status: store.ChatStatusStreaming, cancel: cancel, msg: am, userID: user.ID}
	// The reply view is taken before the run goroutine starts: the run
	// writes am's error fields when it fails, and a fast failure would race
	// a view taken afterwards.
	view := s.chatView(am)
	rt := s.chatRT()
	rt.mu.Lock()
	rt.runs[run.ID] = live
	rt.mu.Unlock()
	s.chatWatchStops()
	if imageRun {
		// An image model answers the message itself (no history: image
		// endpoints take one description).
		go s.runChatImage(runCtx, run, live, user, token, model, question, requestID)
	} else {
		go s.runChat(runCtx, run, live, user, token, chatRunPlan{Model: model, Effort: prefs.Effort, Tools: tools, ProviderSearch: provider,
			ImageModel: imageModel, Edit: edit, Assist: assist, Research: research, History: history, Window: window, Zone: chatZone(r), RequestID: requestID, Question: question})
	}
	view.CompareGroup = group
	warnings := build.warnings
	if warnings == nil {
		warnings = []string{}
	}
	return &chatReplyStart{runID: run.ID, msg: am, view: view, warnings: warnings, live: live}, nil
}

func chatTitle(first string) string {
	t := strings.Join(strings.Fields(first), " ")
	if r := []rune(t); len(r) > 60 {
		t = string(r[:60]) + "…"
	}
	if t == "" {
		t = "New chat"
	}
	return t
}

// chatHistory walks from leaf to root and returns the OpenAI messages in
// order. User messages with files become content-part arrays (see
// chatHistoryBuild.message); images are inlined after trimming.
func (s *Server) chatHistory(ctx context.Context, build *chatHistoryBuild, byID map[string]*store.ChatMessage,
	atts map[string][]*store.ChatAttachment, leaf string) []chatWireMessage {
	var chain []*store.ChatMessage
	for id := leaf; id != ""; {
		m := byID[id]
		if m == nil {
			break
		}
		chain = append(chain, m)
		id = m.ParentID
	}
	out := make([]chatWireMessage, 0, len(chain))
	for i := len(chain) - 1; i >= 0; i-- {
		m := chain[i]
		if m.Role == store.ChatRoleUser && i > 0 && chain[i-1].Role == store.ChatRoleAssistant && chain[i-1].Status == store.ChatStatusBlocked {
			// A message whose reply was blocked is not context either:
			// resending it would have it judged (and refused) again as
			// part of every later turn, and the user could never move on.
			continue
		}
		text := s.chatDecrypt(m.ContentEnc)
		if m.Role == store.ChatRoleAssistant {
			text = chatForModel(text)
			spoken := s.chatDecodeSpoken(m.SpokenEnc)
			if spoken != nil && spoken.Dropped && len(atts[m.ID]) == 0 {
				if strings.TrimSpace(text) != "" {
					out = append(out, chatWireMessage{Role: m.Role, Content: text + "\n\n" + chatDroppedNote})
				}
				continue
			}
			if text != "" {
				text += chatSpokenHistory(spoken)
			}
		}
		build.files = append(build.files, atts[m.ID]...)
		cutShort := m.Role == store.ChatRoleAssistant && m.Status == store.ChatStatusInterrupted
		if m.Role == store.ChatRoleAssistant && (m.Status == store.ChatStatusComplete || m.Status == store.ChatStatusStopped || cutShort) && len(atts[m.ID]) > 0 {
			// What an earlier reply made: its text, then each file by
			// its real kind. Text files it handed over come back in full
			// (up to a budget) so the model can review or change them;
			// larger ones, and images and media, are named, and
			// read_file opens them. (Files made before a stop stay.)
			g := build.generated(ctx, m, text, atts[m.ID])
			if m.Status == store.ChatStatusStopped {
				appendToolNote(&g, "\n\n"+s.chatStoppedNote(m, true))
			}
			if cutShort {
				appendToolNote(&g, "\n\n"+chatCutShortNote)
			}
			out = append(out, g)
			continue
		}
		if m.Role == store.ChatRoleAssistant && m.Status == store.ChatStatusStopped {
			// A reply the user stopped stays in the context with a note,
			// so the model knows the person cut it short (and does not
			// pick it up again unasked). One stopped before any text is
			// kept too: dropping it made the model answer the stopped
			// question again as if nothing had happened.
			if strings.TrimSpace(text) == "" {
				out = append(out, chatWireMessage{Role: m.Role, Content: s.chatStoppedNote(m, false)})
			} else {
				out = append(out, chatWireMessage{Role: m.Role, Content: text + "\n\n" + s.chatStoppedNote(m, true)})
			}
			continue
		}
		if cutShort && strings.TrimSpace(text) != "" {
			// Janus stopped while it was written. The person sees the text,
			// so the model has it too.
			out = append(out, chatWireMessage{Role: m.Role, Content: text + "\n\n" + chatCutShortNote})
			continue
		}
		if m.Role == store.ChatRoleAssistant && m.Status == store.ChatStatusComplete {
			if e := s.chatDecodeExtras(m.ExtrasEnc); e != nil && e.Question != nil {
				// The model asked the user something: keep the question
				// (and its choices) so the next message reads as the answer.
				out = append(out, chatWireMessage{Role: m.Role, Content: strings.TrimSpace(text + "\n\n" + chatQuestionNote(e.Question))})
				continue
			}
		}
		if m.Role == store.ChatRoleAssistant && (m.Status != store.ChatStatusComplete && m.Status != store.ChatStatusStopped || text == "") {
			continue // failed/empty replies are not context
		}
		if m.Role == store.ChatRoleUser {
			out = append(out, build.message(ctx, m.Role, text, atts[m.ID]))
			continue
		}
		out = append(out, chatWireMessage{Role: m.Role, Content: text})
	}
	return out
}

// chatCutShortNote ends the text of a reply that Janus could not finish
// (store.ChatStatusInterrupted), as a later turn's model reads it.
const chatCutShortNote = "[This reply was cut short here: the server that was writing it stopped. The user did not stop it, and sees it marked as interrupted. If they ask you to go on, continue from where it ends.]"

// chatStoppedNote is how a later turn's model learns that the user stopped
// a reply: after its partial text (answered), or as the whole turn when it
// had written nothing. It names the tool that was running, if any.
func (s *Server) chatStoppedNote(m *store.ChatMessage, answered bool) string {
	while := ""
	if e := s.chatDecodeExtras(m.ExtrasEnc); e != nil {
		for _, a := range e.Activity {
			if a.Status == chatActivityStopped || a.Status == "searching" {
				while = chatStoppedWhile(a.Type)
			}
		}
	}
	if while != "" {
		while = ", while it was " + while
	}
	if answered {
		return "[The user stopped this reply before it finished" + while + ". Do not continue or repeat it unless they ask.]"
	}
	return "(The user stopped this reply before it answered" + while + ". Do not answer that message now unless they ask again; respond to what they say next.)"
}

// chatStoppedWhile names what a tool was doing, for chatStoppedNote.
func chatStoppedWhile(tool string) string {
	switch tool {
	case store.ChatToolImage:
		return "making a picture"
	case chatEditImageTool:
		return "editing a picture"
	case store.ChatToolVideo:
		return "making a video"
	case "watch":
		return "watching a video"
	case store.ChatToolMusic:
		return "making music"
	case store.ChatToolWebSearch, "x_search":
		return "searching the web"
	case store.ChatToolWebFetch:
		return "reading a web page"
	case store.ChatToolFile:
		return "writing a file"
	case chatReadFileTool:
		return "reading a file"
	case chatSearchChatsTool, chatReadChatTool, chatReadChatFileTool:
		return "looking through earlier chats"
	case "transcribe":
		return "transcribing a recording"
	case "code_execution":
		return "running code"
	}
	return "using a tool"
}

// --- the run -----------------------------------------------------------------

// chatSink is the in-process ResponseWriter handed to handleProxy. It parses
// the OpenAI SSE stream (or a buffered JSON/error reply) into the live run.
type chatSink struct {
	header http.Header
	status int
	buf    bytes.Buffer
	raw    bytes.Buffer // non-SSE body (errors, buffered replies)
	sse    bool
	live   *chatLiveRun
	errMsg string
	errCd  string
	// calls are the function tool calls the model made (by stream index).
	calls []chatToolCall
	// refusal is what the provider wrote in place of an answer, or after the
	// part of one it let through.
	refusal strings.Builder
}

// chatToolCall is one function call the chat model asked Janus to run.
type chatToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// toolCall accumulates one streamed tool_call delta.
func (k *chatSink) toolCall(index int, id, name, args string) {
	for len(k.calls) <= index {
		k.calls = append(k.calls, chatToolCall{})
	}
	c := &k.calls[index]
	if id != "" {
		c.ID = id
	}
	if name != "" {
		c.Name = name
	}
	c.Arguments += args
}

func (k *chatSink) Header() http.Header { return k.header }
func (k *chatSink) WriteHeader(code int) {
	if k.status == 0 {
		k.status = code
		k.sse = strings.Contains(k.header.Get("Content-Type"), "event-stream")
	}
}
func (k *chatSink) Flush() {}
func (k *chatSink) Write(p []byte) (int, error) {
	if k.status == 0 {
		k.WriteHeader(http.StatusOK)
	}
	if !k.sse && k.raw.Len() == 0 && k.status < 400 && bytes.HasPrefix(bytes.TrimLeft(p, " \r\n"), []byte("data:")) {
		// An event stream under the wrong Content-Type (an upstream that
		// labels SSE text/plain): read it as the stream it is, or the
		// reply is dropped and the user sees an empty answer.
		k.sse = true
	}
	if !k.sse {
		k.raw.Write(p)
		return len(p), nil
	}
	k.buf.Write(p)
	for {
		line, err := k.buf.ReadBytes('\n')
		if err != nil {
			// incomplete line: put it back
			rest := append(line, k.buf.Bytes()...)
			k.buf.Reset()
			k.buf.Write(rest)
			break
		}
		k.line(bytes.TrimSpace(line))
	}
	return len(p), nil
}

func (k *chatSink) line(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	data := bytes.TrimSpace(line[5:])
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return
	}
	var frame struct {
		Choices []struct {
			Delta struct {
				Content          string          `json:"content"`
				Refusal          string          `json:"refusal"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"`
				Activity         json.RawMessage `json:"janus_activity"`
				Annotations      json.RawMessage `json:"annotations"`
				ToolCalls        []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Error *APIError `json:"error"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return
	}
	if frame.Error != nil {
		k.errCd, k.errMsg = frame.Error.Code, frame.Error.Message
		return
	}
	for _, ch := range frame.Choices {
		k.live.extras.feed(ch.Delta.Activity, ch.Delta.Annotations)
		for _, tc := range ch.Delta.ToolCalls {
			if tc.Index >= 0 && tc.Index < 16 {
				k.toolCall(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
			}
		}
	}
	k.live.mu.Lock()
	for _, ch := range frame.Choices {
		k.live.content.WriteString(ch.Delta.Content)
		k.refusal.WriteString(ch.Delta.Refusal)
		k.live.reasoning.WriteString(ch.Delta.ReasoningContent)
		k.live.reasoning.WriteString(ch.Delta.Reasoning)
	}
	k.live.wrote()
	k.live.mu.Unlock()
}

// finishRaw interprets a non-streaming reply: an error envelope, or (from a
// model/adapter that ignored stream=true) a complete chat.completion.
func (k *chatSink) finishRaw() {
	if k.raw.Len() == 0 {
		return
	}
	var body struct {
		Error   *APIError `json:"error"`
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				Refusal          string `json:"refusal"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(k.raw.Bytes(), &body) != nil {
		if k.status >= 400 {
			k.errCd, k.errMsg = "upstream.error", firstNonEmpty(upstreamErrorText(k.raw.Bytes()), strings.TrimSpace(k.raw.String()))
		}
		return
	}
	if body.Error != nil {
		k.errCd, k.errMsg = body.Error.Code, body.Error.Message
		return
	}
	k.live.mu.Lock()
	for _, ch := range body.Choices {
		k.live.content.WriteString(ch.Message.Content)
		k.refusal.WriteString(ch.Message.Refusal)
		k.live.reasoning.WriteString(ch.Message.ReasoningContent)
	}
	k.live.wrote()
	k.live.mu.Unlock()
	for _, ch := range body.Choices {
		for i, tc := range ch.Message.ToolCalls {
			k.toolCall(i, tc.ID, tc.Function.Name, tc.Function.Arguments)
		}
	}
}

// toolsRefused reports a request refused for the function tools in it.
func (k *chatSink) toolsRefused() bool {
	return (k.status == http.StatusBadRequest || k.status == http.StatusUnprocessableEntity) && strings.Contains(strings.ToLower(k.errMsg), "tool")
}

// searchRefused reports that the provider does not search the web for this
// request: for the model at all, or with the thinking effort when there is no
// higher one to try (chat_provider_search.go).
func (k *chatSink) searchRefused() bool {
	_, effort := chatSearchEffortRefused(k.errMsg)
	return k.errCd == chatSearchRefusedCode || k.status == http.StatusBadRequest && effort
}

// finishRefusal puts a refusal into the reply: as its text, or below the text
// that came before it.
func (k *chatSink) finishRefusal() {
	text := strings.TrimSpace(k.refusal.String())
	if text == "" || k.errCd != "" {
		return
	}
	if last, _ := utf8.DecodeLastRuneInString(text); unicode.IsLetter(last) || unicode.IsDigit(last) || last == ')' {
		text += "."
	}
	k.live.mu.Lock()
	defer k.live.mu.Unlock()
	if said := k.live.content.String(); strings.TrimSpace(said) != "" && !strings.HasSuffix(said, "\n\n") {
		text = "\n\n" + text
	}
	k.live.content.WriteString(text)
	k.live.wrote()
}

// chatKeepAlive heartbeats a run until the returned function is called, so
// the reaper on any replica knows it is alive whatever it is doing: waiting
// for a model, reading slow pages, searching, or having tool output checked.
// A stop asked for on another replica cancels it.
func (s *Server) chatKeepAlive(run *store.ChatRun, live *chatLiveRun) (stop func()) {
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(chatFlushEvery)
		defer tick.Stop()
		for seq := int64(1); ; seq++ {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			asked, err := s.Store.HeartbeatChatRun(bg, run.ID, seq)
			cancel()
			if err == nil && asked {
				live.cancel()
			}
		}
	}()
	return func() { close(done) }
}

func (s *Server) runChat(ctx context.Context, run *store.ChatRun, live *chatLiveRun, user *store.User, token *store.Token, plan chatRunPlan) {
	model, effort, tools, history, requestID := plan.Model, plan.Effort, plan.Tools, plan.History, plan.RequestID
	defer s.chatKeepAlive(run, live)()
	rt := s.chatRT()
	defer func() {
		rt.mu.Lock()
		delete(rt.runs, run.ID)
		rt.mu.Unlock()
		live.cancel()
	}()
	// Who searches the web is settled for each request, by the model that
	// serves it (chat_provider_search.go).
	searches := slices.Contains(tools, store.ChatToolWebSearch)
	janusSearch := searches && s.chatSearchReady(ctx)
	var hosted []string
	for _, t := range tools {
		if t == store.ChatToolImage || t == store.ChatToolWebSearch {
			continue
		}
		hosted = append(hosted, t)
	}
	box := &chatToolbox{s: s, run: run, live: live, user: user, token: token, plan: plan, search: janusSearch, providerSearch: searches && plan.ProviderSearch,
		image: plan.ImageModel != "" && slices.Contains(tools, store.ChatToolImage), maxSearch: chatMaxSearchRounds, borrowed: map[string]bool{},
		// A model known to take no function tools is not offered Janus's
		// (the 400 retry below stays as the fallback for unknown ones).
		functionsOff: s.chatModelRefusesTools(ctx, user, model)}
	box.judge = s.chatToolJudgeFor(context.WithValue(ctx, ctxToken, token), user, plan, live)
	// Sound and video this model cannot take become text first.
	box.convertMedia(ctx, history)
	judgedMedia := box.judge.judgeMediaText(ctx, history)
	maxRounds := chatMaxToolRounds
	if plan.Research {
		box.maxSearch, maxRounds = chatResearchSearchRounds, chatResearchToolRounds
	}
	toolRound := false
	toolList := func() []any { return append(chatToolsBody(hosted), box.defs()...) }
	// firstID is the reply's first call that a provider took, and answerID the
	// last one made, which writes the answer.
	firstID, answerID := requestID, requestID
	// All requests of the reply go where its first one went, unless that
	// stops serving. Who searches is asked again for each of them, because
	// it depends on the model that serves.
	steps := withReplyRoute(chatToolOutputJudged(ctx, judgedMedia))
	var turn *chatSearchTurn
	send := func(messages []chatWireMessage, id string) (*chatSink, bool) {
		body := map[string]any{
			"model": model, "messages": messages, "stream": true,
			"stream_options": map[string]any{"include_usage": true},
		}
		if effort != "" {
			// The proxy fits this to what the model takes (strips or
			// clamps it) and records any change on the request log.
			body["reasoning_effort"] = effort
		}
		if list := toolList(); len(list) > 0 {
			// Provider-run tools make the proxy serve the request through
			// the provider's Responses API, which searches and cites.
			body["tools"] = list
		}
		payload, _ := json.Marshal(body)
		// Tool output was judged above when each tool made it.
		// The reply's first call (and a no-tools retry, which is the
		// answer) is janus-chat; later rounds name themselves.
		agent := chatClientApp
		if id != requestID && toolRound {
			agent = chatToolClientApp
			if plan.Research {
				agent = chatResearchClientApp
			}
		}
		turn = box.searchTurn()
		live.beginCall()
		req, err := chatProxyRequest(withChatSearchTurn(steps, turn), user, token, id, agent, payload)
		if err != nil {
			s.chatFail(run, live, "chat.internal", "The reply could not be started.")
			return nil, false
		}
		sink := &chatSink{header: http.Header{}, live: live}
		answerID = id
		s.chatDriveProxy(live, sink, req, id)
		sink.finishRaw()
		sink.finishRefusal()
		if turn.readerGiven() && !plan.Assist.ReadPage {
			// The administrator, or a child's age range, no longer allows
			// the provider's page reader. Janus reads instead, and what it
			// reads is checked by the rules of now; a child's call is not
			// run without them.
			judge := s.chatToolJudgeFor(context.WithValue(ctx, ctxToken, token), user, plan, live)
			if judge != nil || !s.childSearchMustBeRead(ctx, user) {
				box.judge, box.readerGiven = judge, true
			}
		}
		if turn.wasRedacted() {
			live.extras.dropPlaces()
		}
		if by, key := turn.who(); by != "" && by != chatSearchByJanus && chatSearchWasRefused(sink.status, sink.errMsg) {
			s.noteSearchRefused(key)
			sink.errCd, sink.errMsg = chatSearchRefusedCode, chatSearchRefusedMessage(by)
		}
		return sink, true
	}
	// request is send, and once more when the provider refuses to search and
	// Janus may. The provider did nothing for the refused one, and nothing of
	// it was shown or billed. The rest of the reply stays with Janus.
	request := func(messages []chatWireMessage, id string) (*chatSink, bool) {
		sink, ok := send(messages, id)
		if !ok || ctx.Err() != nil || !turn.janusInstead() || !sink.searchRefused() {
			return sink, ok
		}
		by, _ := turn.who()
		box.providerSearch = false
		live.extras.searchInstead(by)
		again := store.NewID()
		next, ok := send(messages, again)
		if ok && next.toolsRefused() && sink.errCd == chatSearchRefusedCode {
			return sink, true // it takes no function tools: Janus cannot search either
		}
		if id == firstID {
			firstID = again
			if box.judge != nil {
				// What Janus finds now belongs to the request that answers.
				box.judge.plan.RequestID = again
			}
		}
		return next, ok
	}
	sink, ok := request(history, requestID)
	if !ok {
		return
	}
	if sink.errCd != chatSearchRefusedCode && box.offersFunctions() && sink.toolsRefused() {
		// A model that takes no function tools: answer without Janus's
		// tools rather than fail the message.
		live.mu.Lock()
		live.content.Reset()
		live.reasoning.Reset()
		live.wrote()
		live.mu.Unlock()
		box.functionsOff = true
		if plan.Research {
			// Only the provider can search then, whatever the person prefers.
			box.providerSearch = searches && s.chatProviderSearch(ctx, user, chatPrefs{})
		}
		if sink, ok = request(history, store.NewID()); !ok {
			return
		}
	}
	// Janus-run tools: answer each call the model made, then ask again (at
	// most maxRounds rounds; the last round's results say to answer).
	convo := chatRounds{msgs: slices.Clone(history), base: len(history)}
	// fit makes the next request fit the model's context window: what the
	// tools returned was not there when the conversation was trimmed.
	fit := func(budget int64) {
		convo.tools = chatJSONTokens(toolList())
		var withdraw func() int64
		if box.offersFunctions() {
			withdraw = func() int64 {
				box.functionsOff = true
				return chatJSONTokens(toolList())
			}
		}
		live.msg.ContextDropped += convo.fit(budget, withdraw)
	}
	budget, limited := chatContextBudget(plan.Window), plan.Window > 0
	said := 0 // how much of the reply earlier rounds already carry
	for rounds := 0; ctx.Err() == nil && sink.errCd == "" && rounds < maxRounds; {
		calls := box.ours(sink.calls)
		if len(calls) == 0 {
			break
		}
		rounds++
		turn, results := box.round(ctx, calls)
		if rounds == maxRounds && len(results) > 0 {
			appendToolNote(&results[len(results)-1], chatToolsLimitNote)
			box.functionsOff = true
		}
		live.mu.Lock()
		if text := live.content.String()[said:]; text != "" {
			turn.Content = text
			if plan.Research {
				// Deep research: what the model says between rounds ("let
				// me check…") is progress, not the report. Keep it with the
				// thinking; the reply is the final report only.
				live.reasoning.WriteString(strings.TrimSpace(text) + "\n\n")
				live.content.Reset()
				live.extras.dropPlaces()
			} else if !strings.HasSuffix(text, "\n\n") {
				live.content.WriteString("\n\n")
			}
		}
		said = live.content.Len()
		live.wrote()
		live.mu.Unlock()
		convo.msgs = append(append(convo.msgs, turn), results...)
		if box.asked {
			// The model asked the user something: the reply ends with
			// the question card; their answer is the next message.
			break
		}
		toolRound = true
		if limited {
			fit(budget)
		}
		more, ok2 := request(convo.msgs, store.NewID())
		for try := 0; ok2 && ctx.Err() == nil && try < chatRefitTries && chatTooLong(more); try++ {
			// Still too long (tokens are estimated, and the window may be
			// unknown): the person gets an answer from less, not an error.
			before := convo.tokens()
			budget, limited = before*2/3, true
			if fit(budget); convo.tokens() >= before {
				break
			}
			more, ok2 = request(convo.msgs, store.NewID())
		}
		if !ok2 {
			return
		}
		sink = more
	}

	status := store.ChatStatusComplete
	switch {
	case ctx.Err() != nil:
		status = live.stoppedStatus()
	case sink.errCd == CodeSecurityBlocked:
		// A policy refused the message or stopped the reply: a clear,
		// calm terminal state with the gateway's notice, never "error".
		status = store.ChatStatusBlocked
	case sink.errCd != "" || sink.status >= 400:
		status = store.ChatStatusError
	}
	if status == store.ChatStatusComplete {
		// A "successful" reply with no text at all is a failure the user
		// would otherwise only see as silence: name it. (A reply that only
		// made images has its pictures; that is an answer.)
		if c, r, _ := live.snapshot(); strings.TrimSpace(c) == "" && strings.TrimSpace(r) == "" && !live.madeSomething() && !box.asked {
			status = store.ChatStatusError
			sink.errCd = "upstream.empty_reply"
			sink.errMsg = "The model finished without sending any text. Try again, or pick another model."
			s.Logger.Warn("chat reply was empty", "request_id", requestID, "model", model, "upstream_status", sink.status,
				"content_type", sink.header.Get("Content-Type"))
		}
	}
	live.mu.Lock()
	live.status = status
	live.mu.Unlock()
	content, reasoning, _ := live.snapshot()
	cited := live.extras.cite(content) // once: it uses up the places
	m := live.msg
	if status == store.ChatStatusBlocked {
		m.ErrorCode, m.ErrorMessage = sink.errCd, sink.errMsg
	}
	if status == store.ChatStatusError {
		m.ErrorCode, m.ErrorMessage = sink.errCd, sink.errMsg
		if m.ErrorMessage == "" {
			m.ErrorMessage = "The model did not answer."
		}
		s.pending.Add(1)
		go func(code, msg string) {
			defer s.pending.Done()
			s.alertChatFailure(model, code, msg)
		}(m.ErrorCode, m.ErrorMessage)
	}
	if status == store.ChatStatusStopped || status == store.ChatStatusInterrupted {
		// A stop shows at once on every replica (the reply's row and the
		// run): the usage of what was generated before it is attached
		// below, which can take a few seconds.
		s.chatPersist(live, cited, reasoning, status)
		s.chatFinishRun(run.ID, status)
	}
	m.RequestID = firstID
	s.chatAttachUsage(ctx, m, firstID, answerID)
	s.chatPersist(live, cited, reasoning, status)
	s.chatFinishRun(run.ID, status)
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Only finished replies are searchable; streaming flushes never index.
	if (status == store.ChatStatusComplete || status == store.ChatStatusStopped) && !live.isWithdrawn() {
		s.chatIndex(bg, user.ID, run.ConversationID, m.ID, content)
	}
	refused := sink.refusal.Len() > 0 && strings.HasPrefix(strings.TrimSpace(content), strings.TrimSpace(sink.refusal.String()))
	if status == store.ChatStatusComplete && plan.Research && strings.TrimSpace(content) != "" && !refused {
		s.chatSaveResearchReport(bg, user, run, live, plan.Question, cited)
	}
	if status == store.ChatStatusComplete {
		s.chatMaybeAutoTitle(chatOriginFrom(ctx), run, user)
	}
}

// chatDriveProxy runs the in-process proxy call for a run and flushes the
// partial reply while it works (chatKeepAlive keeps the run itself alive).
func (s *Server) chatDriveProxy(live *chatLiveRun, sink *chatSink, req *http.Request, requestID string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				s.Logger.Error("chat run panicked", "panic", p, "request_id", requestID)
			}
		}()
		s.handleProxy(sink, req)
	}()
	tick := time.NewTicker(chatFlushEvery)
	defer tick.Stop()
	var lastLen int
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			content, reasoning, _ := live.snapshot()
			if n := len(content) + len(reasoning); n != lastLen {
				lastLen = n
				s.chatPersist(live, content, reasoning, store.ChatStatusStreaming)
			}
		}
	}
}

// chatAttachUsage copies the metering the proxy wrote (asynchronously) for
// this reply onto the message, so the footer shows what the request log and
// quotas recorded: tokens and cost are the sum over every call the reply
// made (tool and research rounds, retries, images, video, music, media
// conversion); the served model and latency are the first call's. The speed is
// that of answerID, the last call, which wrote the answer: the first may only
// have asked for a tool.
func (s *Server) chatAttachUsage(ctx context.Context, m *store.ChatMessage, requestID, answerID string) {
	want := 1
	if o := chatOriginFrom(ctx); o != nil {
		want = max(int(o.calls.Load()), 1)
	}
	deadline := time.Now().Add(chatUsageWaitTimeout)
	var first *store.UsageEvent
	var tot store.ChatUsageTotals
	for {
		bg, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if first == nil {
			if e, err := s.Store.UsageEventByRequestID(bg, requestID); err == nil {
				first = e
			}
		}
		if t, err := s.Store.ChatMessageUsage(bg, m.ID); err == nil {
			tot = t
		}
		cancel()
		if first != nil && tot.Events >= want || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if first == nil {
		s.Logger.Warn("chat message has no usage event yet", "request_id", requestID)
		return
	}
	m.TokensIn, m.TokensOut, m.TokensCached, m.CostNano = first.TokensIn, first.TokensOut, first.TokensCached, first.CostNano
	if tot.Events > 0 {
		m.TokensIn, m.TokensOut, m.TokensCached, m.CostNano = tot.TokensIn, tot.TokensOut, tot.TokensCached, tot.CostNano
	}
	m.TokensOutPerSecond, m.LatencyMs, m.TTFBMs = first.TokensOutPerSecond, first.LatencyMs, first.TTFBMs
	if answerID != "" && answerID != requestID {
		bg, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if e, err := s.Store.UsageEventByRequestID(bg, answerID); err == nil {
			m.TokensOutPerSecond = e.TokensOutPerSecond
		}
		cancel()
	}
	m.ServedModel = first.ModelName
	if m.ErrorCode == "" && first.ErrorCode != "" && store.IsErrorStatus(first.HTTPStatus) {
		m.ErrorCode = first.ErrorCode
	}
}

func (s *Server) chatPersist(live *chatLiveRun, content, reasoning, status string) {
	m := live.msg
	var err error
	if m.ContentEnc, err = s.chatEncrypt(content); err != nil {
		s.Logger.Error("encrypt chat message", "error", err.Error())
		return
	}
	if m.ReasoningEnc, err = s.chatEncrypt(reasoning); err != nil {
		s.Logger.Error("encrypt chat reasoning", "error", err.Error())
		return
	}
	m.Status = status
	if enc := s.chatEncodeExtras(&live.extras); enc != "" {
		m.ExtrasEnc = enc
	}
	if status != store.ChatStatusStreaming {
		// The reply's final state is retried until it lands (a flush
		// is not: the next one, or this, supersedes it).
		s.chatFinalWrite("reply", m.ID, func(ctx context.Context, st chatFinalStore) error {
			return st.FinishChatMessage(ctx, m)
		})
		return
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Store.UpdateChatMessage(bg, m); err != nil {
		s.Logger.Warn("persist chat message", "error", err.Error(), "message_id", m.ID)
	}
}

// chatFinishRun records a run's terminal status, retried like the reply's.
func (s *Server) chatFinishRun(runID, status string) {
	s.chatFinalWrite("run", runID, func(ctx context.Context, st chatFinalStore) error {
		return st.FinishChatRun(ctx, runID, status)
	})
}

// A reply's final writes (its stopped, complete, blocked or error state, on
// the message and on the run) must not be lost to one slow commit: a SQLite
// writer stalled on fsync can hold a write past its timeout, and a dropped
// "stopped" left the reply streaming until the reaper called it
// interrupted. Each attempt gets chatFinalWriteTimeout on a fresh context
// (the run's own is cancelled by a stop); failed attempts are retried with
// backoff for up to chatFinalWriteBudget. The store's Finish* writes are
// idempotent and conditional, so a retry after an attempt that committed
// anyway changes nothing, and a late one cannot revive a deleted reply or
// overwrite a different final state.
const (
	chatFinalWriteTimeout = 5 * time.Second
	chatFinalWriteBudget  = 30 * time.Second
	chatFinalWriteBackoff = 250 * time.Millisecond
	chatFinalWriteMaxWait = 4 * time.Second
)

// chatFinalStore is where a reply's final writes go: the store, or a test's
// wrapper around it.
type chatFinalStore interface {
	FinishChatMessage(ctx context.Context, m *store.ChatMessage) error
	FinishChatRun(ctx context.Context, id, status string) error
}

// chatFinalWrites is how a reply's final writes are made; the zero value
// means the store with the chatFinalWrite* timings.
type chatFinalWrites struct {
	store            chatFinalStore
	attempt, budget  time.Duration
	backoff, maxWait time.Duration
}

func (s *Server) chatFinalWriter() chatFinalWrites {
	fw := s.chatFinal
	if fw.store == nil {
		fw.store = s.Store
	}
	if fw.attempt <= 0 {
		fw.attempt = chatFinalWriteTimeout
	}
	if fw.budget <= 0 {
		fw.budget = chatFinalWriteBudget
	}
	if fw.backoff <= 0 {
		fw.backoff = chatFinalWriteBackoff
	}
	if fw.maxWait <= 0 {
		fw.maxWait = chatFinalWriteMaxWait
	}
	return fw
}

// chatFinalWrite runs write until it succeeds or the budget is spent,
// logging each failed attempt, and reports whether it landed. It runs on the
// reply's goroutine, after the response was sent, so the retries keep the
// final writes in order (the stopped state, then its usage); shutdown's
// Drain waits for one in progress.
func (s *Server) chatFinalWrite(what, id string, write func(context.Context, chatFinalStore) error) bool {
	fw := s.chatFinalWriter()
	s.pending.Add(1)
	defer s.pending.Done()
	start, wait := time.Now(), fw.backoff
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), fw.attempt)
		err := write(ctx, fw.store)
		cancel()
		if err == nil {
			if attempt > 1 {
				s.Logger.Info("chat final write landed after retrying", "what", what, "id", id, "attempts", attempt)
			}
			return true
		}
		s.Logger.Warn("chat final write failed", "what", what, "id", id, "attempt", attempt, "error", err.Error())
		if time.Since(start)+wait > fw.budget {
			s.Logger.Error("chat final write gave up", "what", what, "id", id, "attempts", attempt,
				"elapsed", time.Since(start).Round(time.Millisecond).String(), "error", err.Error())
			return false
		}
		time.Sleep(wait)
		wait = min(wait*2, fw.maxWait)
	}
}

func (s *Server) chatFail(run *store.ChatRun, live *chatLiveRun, code, msg string) {
	live.msg.ErrorCode, live.msg.ErrorMessage = code, msg
	s.chatPersist(live, "", "", store.ChatStatusError)
	s.chatFinishRun(run.ID, store.ChatStatusError)
}

// --- events ------------------------------------------------------------------

// handleChatEvents streams a run as SSE: "delta" frames carry appended text
// with UTF-8 byte offsets (content_to is what to send back as content_from
// on reconnect, so a resume never repeats or skips text), then one "done" frame with
// the final message. It works on any replica: the owning pod reads the live
// buffer, every other pod reads the flushed copy from the database.
func (s *Server) handleChatEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFrom(ctx)
	run, err := s.Store.ChatRun(ctx, user.ID, chi.URLParam(r, "id"))
	if err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	var sentC, sentR int
	if v := r.URL.Query().Get("content_from"); v != "" {
		sentC = atoiDefault(v, 0)
	}
	if v := r.URL.Query().Get("reasoning_from"); v != "" {
		sentR = atoiDefault(v, 0)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	send := func(event string, v any) bool {
		b, _ := json.Marshal(v)
		if _, err := w.Write([]byte("event: " + event + "\ndata: " + string(b) + "\n\n")); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	rt := s.chatRT()
	keepalive := time.Now()
	var sentExtras string
	for {
		rt.mu.Lock()
		live := rt.runs[run.ID]
		rt.mu.Unlock()
		// Searches in progress and sources found so far, as they change
		// (from the live run on this replica, the flushed row otherwise).
		var extras *chatExtras
		if live != nil {
			extras = live.extras.snapshot()
		}
		var content, reasoning, status string
		poll := chatRemotePollEvery
		if live != nil {
			content, reasoning, status = live.snapshot()
			poll = chatLocalPollEvery
		} else {
			m, err := s.Store.ChatMessage(ctx, run.MessageID)
			if err != nil {
				return
			}
			content, reasoning, status = s.chatDecrypt(m.ContentEnc), s.chatDecrypt(m.ReasoningEnc), m.Status
			extras = s.chatDecodeExtras(m.ExtrasEnc)
		}
		if extras != nil {
			if b, _ := json.Marshal(extras); string(b) != sentExtras {
				sentExtras = string(b)
				if !send("activity", extras) {
					return
				}
				keepalive = time.Now()
			}
		}
		if live == nil && status != store.ChatStatusStreaming && chatCiteMark.MatchString(content) {
			// The finished answer got its source numbers in places that
			// were sent before; "done" brings it whole.
			sentC = max(sentC, len(content))
		}
		if len(content) > sentC || len(reasoning) > sentR {
			d := map[string]any{}
			if len(content) > sentC {
				d["content"], d["content_from"], d["content_to"] = content[sentC:], sentC, len(content)
				sentC = len(content)
			}
			if len(reasoning) > sentR {
				d["reasoning"], d["reasoning_from"], d["reasoning_to"] = reasoning[sentR:], sentR, len(reasoning)
				sentR = len(reasoning)
			}
			if !send("delta", d) {
				return
			}
			keepalive = time.Now()
		}
		if status != store.ChatStatusStreaming && (live == nil || status != "") {
			// The owning pod sets live.status before its final write;
			// read the persisted row so "done" carries the usage.
			if live != nil {
				time.Sleep(chatLocalPollEvery)
				rt.mu.Lock()
				still := rt.runs[run.ID] != nil
				rt.mu.Unlock()
				if still {
					continue
				}
			}
			m, err := s.Store.ChatMessage(ctx, run.MessageID)
			if err != nil {
				return
			}
			atts, _ := s.Store.ChatAttachmentsForMessages(ctx, []string{m.ID})
			done := []chatMessageView{s.chatViewWith(m, atts)}
			// A reply made side by side keeps its group, or the page drops
			// it out of the comparison the moment it finishes.
			if groups, err := s.Store.ChatCompareGroups(ctx, m.ConversationID); err == nil {
				done[0].CompareGroup = groups[m.ID]
			}
			s.chatAttachNotes(r.Context(), done)
			send("done", done[0])
			return
		}
		if time.Since(keepalive) > 15*time.Second {
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			keepalive = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(poll):
		}
	}
}

// chatWatchStops makes sure this replica watches its live runs for a stop
// asked on any replica. Stop requests land on whichever pod the load
// balancer picks; the owning pod sees the flag within chatStopPollEvery
// whatever the run is doing (waiting for a first token, streaming, or
// inside a slow tool that makes no gateway call), and cancels the run's
// context, which closes the upstream request. The watcher ends when the
// replica has no live runs.
func (s *Server) chatWatchStops() {
	rt := s.chatRT()
	rt.mu.Lock()
	if rt.watching {
		rt.mu.Unlock()
		return
	}
	rt.watching = true
	rt.mu.Unlock()
	go func() {
		tick := time.NewTicker(chatStopPollEvery)
		defer tick.Stop()
		for range tick.C {
			rt.mu.Lock()
			if len(rt.runs) == 0 {
				rt.watching = false
				rt.mu.Unlock()
				return
			}
			ids := make([]string, 0, len(rt.runs))
			for id := range rt.runs {
				ids = append(ids, id)
			}
			rt.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			stop, err := s.Store.ChatRunsToStop(ctx, ids)
			cancel()
			if err != nil {
				continue
			}
			rt.mu.Lock()
			for _, id := range stop {
				if live := rt.runs[id]; live != nil {
					live.cancel()
				}
			}
			rt.mu.Unlock()
		}
	}()
}

func (s *Server) handleChatStop(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFrom(ctx)
	id := chi.URLParam(r, "id")
	if _, err := s.Store.ChatRun(ctx, user.ID, id); err != nil {
		WriteError(w, r, chatNotFound(err))
		return
	}
	if err := s.Store.RequestChatRunCancel(ctx, user.ID, id); err != nil {
		WriteError(w, r, err)
		return
	}
	rt := s.chatRT()
	rt.mu.Lock()
	if live := rt.runs[id]; live != nil {
		live.cancel()
	}
	rt.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
}

func atoiDefault(s string, d int) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return d
		}
		n = n*10 + int(c-'0')
		if n > 1<<30 {
			return d
		}
	}
	return n
}
