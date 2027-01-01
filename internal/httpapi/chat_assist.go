package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/blobstore"
	"github.com/torvanis/janus/internal/safehttp"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
	"github.com/torvanis/janus/internal/websearch"
)

// Janus Chat assistant tools (round 10): function tools Janus itself runs
// for any chat model that can call functions —
//
//   - create_file: the model hands over a real file (stored on the reply)
//     instead of pasting hundreds of lines of code;
//   - create_video / create_music: media made with the chat's video/music
//     model through the gateway (each a normal metered request);
//   - remember / forget: the person's memory across chats;
//   - read_page: reads a web page (public web only): a link the person
//     gives, or a source the model found. Offered when the model's
//     provider does not read pages itself (Claude and Gemini do) or may not
//     for a child, and in deep research.
//
// They share one tool loop with the Janus-run web search and create_image
// (runChat): each round runs the calls the model made, appends the
// assistant tool-call turn and one tool result per call, and asks again,
// until the model answers or the round limit is reached.

// chatAssist is what a run may use besides the model's own tools.
type chatAssist struct {
	File       bool
	Memory     bool
	VideoModel string
	MusicModel string
	// ReadPage: Janus-run page reading (the "Read web pages" tool for
	// models whose provider does not read pages itself; deep research).
	ReadPage bool
	// Files: the files on this branch read_file may open (uploads and
	// files earlier replies made). read_file is offered when there are any.
	Files []*store.ChatAttachment
	// Ask: ask_user (not in Compare or deep research).
	Ask bool
	// History: search_chats / read_chat over the person's own earlier
	// chats (chat_history.go).
	History bool
}

// chatRunPlan is everything a reply run needs.
type chatRunPlan struct {
	Model, Effort string
	// Tools: provider-run tools, web_search (whoever runs it) and
	// create_image (chatToolsFor).
	Tools []string
	// ProviderSearch: the provider's own web search may be used.
	ProviderSearch bool
	ImageModel     string
	// Edit is the edit_image tool (nil = not offered).
	Edit     *chatEditPlan
	Assist   chatAssist
	Research bool
	History  []chatWireMessage
	// Window is the model's context window in tokens (0 = unknown).
	Window int64
	// Zone is where the person is (chatZone).
	Zone      *time.Location
	RequestID string
	// Question is the user's message (deep research names its report).
	Question string
}

func (p chatRunPlan) zone() *time.Location {
	if p.Zone == nil {
		return time.UTC
	}
	return p.Zone
}

const (
	// chatMaxToolRounds bounds Janus-run tool rounds per reply.
	chatMaxToolRounds = 8
	// Deep research searches and reads far more before it writes.
	chatResearchSearchRounds = 20
	chatResearchToolRounds   = 32
	// chatMaxFilesPerReply / chatMaxFileBytes bound create_file.
	chatMaxFilesPerReply = 10
	chatMaxFileBytes     = 2 << 20
	// chatMediaWait bounds a video job. Self-hosted engines on one GPU take
	// several minutes per clip at full size, more when jobs queue.
	chatMediaWait = 30 * time.Minute
	// chatMaxUnreadPolls is how many status checks in a row may fail (rate
	// limited, provider error, no connection) before a video job is given up.
	chatMaxUnreadPolls = 5
	chatMediaMaxBytes  = 64 << 20
	// chatMemoryPromptChars bounds the memories put in the system message.
	chatMemoryPromptChars = 8000
)

// chatToolsLimitNote ends the last allowed tool round's results.
const chatToolsLimitNote = "\n\n[That was the last tool call allowed for this reply. Answer the user now with what you have; do not call tools again.]"

// --- definitions -----------------------------------------------------------

func fnTool(name, description string, props map[string]any, required ...string) map[string]any {
	if required == nil {
		// Strict JSON Schema checkers (xAI) refuse "required": null.
		required = []string{}
	}
	return map[string]any{"type": "function", "function": map[string]any{
		"name": name, "description": description,
		"parameters": map[string]any{"type": "object", "properties": props, "required": required},
	}}
}

var chatFileToolDef = fnTool(store.ChatToolFile,
	"Give the user a file: a complete program, web page, game, document, data file (CSV, JSON) or anything they will save, open or run. "+
		"The file is shown to them as a card with Preview and Download, so do NOT also paste its contents in your reply — say briefly what it is and how to use it. "+
		"Use it for anything longer than a short snippet that the user wants as a file. Calling it again with the same filename replaces that file.",
	map[string]any{
		"filename": map[string]any{"type": "string", "description": "File name with an extension, e.g. tetris.html, report.md, data.csv. No folders."},
		"content":  map[string]any{"type": "string", "description": "The complete contents of the file (text)."},
	}, "filename", "content")

var chatRememberToolDef = fnTool("remember",
	"Save a lasting fact about the user to their memory, which you will see in later chats: their name, role, preferences, ongoing projects, how they like answers. "+
		"Use it when they tell you something worth keeping or ask you to remember something. Never save passwords, keys, one-off details, or sensitive personal data (health, finances, ID numbers) unless they ask you to.",
	map[string]any{"fact": map[string]any{"type": "string", "description": "One short fact, written about the user (e.g. \"Prefers metric units\")."}}, "fact")

var chatForgetToolDef = fnTool("forget",
	"Remove something from the user's memory when they ask you to forget it or it is no longer true.",
	map[string]any{"memory": map[string]any{"type": "string", "description": "The memory's id (shown in brackets in your saved memories) or its text."}}, "memory")

var chatVideoToolDef = fnTool(store.ChatToolVideo,
	"Make a short video from a detailed description. Use it when the user asks for a video, clip or animation. It takes a minute or more; the video is shown to the user when it is ready. Afterwards reply briefly about it.",
	map[string]any{
		"prompt":  map[string]any{"type": "string", "description": "A detailed description of the video: subject, action, setting, camera, style."},
		"seconds": map[string]any{"type": "integer", "description": "Length in seconds (optional). Some video models cap the length; the result says the real length."},
	}, "prompt")

var chatMusicToolDef = fnTool(store.ChatToolMusic,
	"Make a music clip from a description. Use it when the user asks for music, a song, a jingle or a soundtrack. The track is shown to the user with a player. Afterwards reply briefly about it.",
	map[string]any{"prompt": map[string]any{"type": "string", "description": "Genre, mood, instruments, tempo, and lyrics or \"instrumental\"."}}, "prompt")

const chatReadPageTool = "read_page"

var chatReadPageToolDef = fnTool(chatReadPageTool,
	"Open a web page (or PDF) on the public internet and read its text. Use it whenever the user gives a link or asks about a page, "+
		"and to read the most relevant search results instead of relying on snippets. Read the page before answering about it; never guess what a page says.",
	map[string]any{"url": map[string]any{"type": "string", "description": "The full http(s) address."}}, "url")

// chatResearchPrompt is added to the system message in deep research.
func chatResearchPrompt(readPage bool) string {
	read := ""
	if readPage {
		read = " Open and read the most relevant sources with read_page rather than relying on snippets."
	}
	return "Deep research mode. Investigate the question thoroughly before answering. " +
		"Break it into sub-questions, then search widely — many searches with different phrasings and angles (at least 6–10)." + read +
		" Cross-check important facts across independent sources and note where they disagree. " +
		"Then write a well-structured report in Markdown: a short summary first, then sections with headings, then a \"Sources\" list. " +
		"Cite sources inline as [n](url). Say clearly what you could not confirm. Do not ask the user questions; make reasonable assumptions and state them."
}

// --- the toolbox (one per run) ------------------------------------------------

type chatToolbox struct {
	s      *Server
	run    *store.ChatRun
	live   *chatLiveRun
	user   *store.User
	token  *store.Token
	plan   chatRunPlan
	search bool // Janus's web search may run
	// providerSearch: the web search of the model's provider may run.
	providerSearch bool
	image          bool // create_image offered
	maxSearch      int
	searches       int
	imagesMade     int
	// editDone: edit_image ran this reply (one round of pictures).
	editDone bool
	files    map[string]*store.ChatAttachment
	media    int
	// functionsOff: the model refused function tools (400): none sent.
	functionsOff bool
	// readerGiven: the gateway offered read_page in place of the provider's
	// page reader, which the reply was planned with.
	readerGiven bool
	// judge judges tool output before the model sees it (nil: nothing to).
	judge *chatToolJudge
	// asked: the model asked the user a question (ask_user); the reply
	// ends after this round.
	asked bool
	// hist: the earlier chats and files this reply found (handles).
	hist chatHistoryState
	// borrowed: pictures from earlier chats edit_image may use.
	borrowed map[string]bool
	// extra: messages sent after this round's tool results (pictures
	// opened from earlier chats, for a model that sees images).
	extra []chatWireMessage
}

func (b *chatToolbox) defs() []any {
	if b.functionsOff {
		return nil
	}
	var list []any
	if b.image {
		list = append(list, chatImageToolDef)
	}
	if b.plan.Edit != nil && len(b.plan.Edit.Refs.order) > 0 && !b.editDone {
		list = append(list, b.s.chatEditToolDef(b.plan.Edit, b.plan.Assist.History))
	}
	a := b.plan.Assist
	if a.File {
		list = append(list, chatFileToolDef)
	}
	if a.VideoModel != "" {
		list = append(list, chatVideoToolDef)
	}
	if a.MusicModel != "" {
		list = append(list, chatMusicToolDef)
	}
	if a.Memory {
		list = append(list, chatRememberToolDef, chatForgetToolDef)
	}
	if a.History {
		list = append(list, chatSearchChatsToolDef, chatReadChatToolDef, chatReadChatFileToolDef)
	}
	if a.ReadPage {
		list = append(list, chatReadPageToolDef)
	}
	if len(a.Files) > 0 {
		list = append(list, chatReadFileToolDef)
	}
	if a.Ask && !b.asked {
		list = append(list, chatAskToolDef)
	}
	return list
}

// searchTurn is who may search the web in the next request (the gateway adds
// the search once it knows which model serves). Once Janus has searched, the
// rest of the reply stays with Janus.
func (b *chatToolbox) searchTurn() *chatSearchTurn {
	return &chatSearchTurn{Provider: b.providerSearch && b.searches == 0, Janus: b.janusMaySearch(),
		KeepReader: b.plan.Research || chatHasLink(b.plan.Question), NoFunctions: b.functionsOff, chosen: b.live.extras.searchBy}
}

func (b *chatToolbox) janusMaySearch() bool {
	return b.search && !b.functionsOff && b.searches < b.maxSearch
}

// offersFunctions reports whether any Janus-run function tool is sent.
func (b *chatToolbox) offersFunctions() bool { return len(b.defs()) > 0 || b.janusMaySearch() }

// ours keeps the calls Janus runs (in order).
func (b *chatToolbox) ours(calls []chatToolCall) []chatToolCall {
	var out []chatToolCall
	for _, c := range calls {
		if b.handles(c.Name) {
			out = append(out, c)
		}
	}
	return out
}

func (b *chatToolbox) handles(name string) bool {
	a := b.plan.Assist
	switch name {
	case store.ChatToolImage:
		return b.image
	case chatEditImageTool:
		return b.plan.Edit != nil && len(b.plan.Edit.Refs.order) > 0
	case store.ChatToolWebSearch:
		return b.search
	case store.ChatToolFile:
		return a.File
	case store.ChatToolVideo:
		return a.VideoModel != ""
	case store.ChatToolMusic:
		return a.MusicModel != ""
	case "remember", "forget":
		return a.Memory
	case chatSearchChatsTool, chatReadChatTool, chatReadChatFileTool:
		return a.History
	case chatReadPageTool:
		return a.ReadPage || b.readerGiven
	case chatReadFileTool:
		return len(a.Files) > 0
	case store.ChatToolAsk:
		return a.Ask
	}
	return false
}

// round runs one round of calls and returns the assistant turn and the
// tool results, in call order.
func (b *chatToolbox) round(ctx context.Context, calls []chatToolCall) (chatWireMessage, []chatWireMessage) {
	turn := chatWireMessage{Role: "assistant", Content: ""}
	var results []chatWireMessage
	searched, imaged := false, false
	for _, c := range calls {
		if c.ID == "" {
			c.ID = "call_" + store.NewID()
		}
		turn.ToolCalls = append(turn.ToolCalls, map[string]any{"id": c.ID, "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": chatEchoArguments(c)}})
		var out string
		switch {
		case ctx.Err() != nil:
			out = "Stopped by the user."
		case c.Name == store.ChatToolWebSearch:
			searched = true
			q := chatSearchCallQuery(c.Arguments)
			out = b.judge.judge(ctx, "the search results for “"+q+"”", q, b.s.chatRunSearch(ctx, b.live, q, b.plan.zone()))
		case c.Name == store.ChatToolImage:
			imaged = true
			out = b.s.chatImageCall(ctx, b.run, b.live, b.user, b.token, b.plan.ImageModel, c, &b.imagesMade)
		case c.Name == chatEditImageTool:
			imaged = true
			out = b.editImage(ctx, c)
		case c.Name == store.ChatToolFile:
			out = b.createFile(ctx, c.Arguments)
		case c.Name == store.ChatToolVideo:
			out = b.createVideo(ctx, c.Arguments)
		case c.Name == store.ChatToolMusic:
			out = b.createMusic(ctx, c.Arguments)
		case c.Name == "remember":
			out = b.remember(ctx, c.Arguments)
		case c.Name == "forget":
			out = b.forget(ctx, c.Arguments)
		case c.Name == chatSearchChatsTool:
			out = b.searchChats(ctx, c.Arguments)
		case c.Name == chatReadChatTool:
			out = b.readChat(ctx, c.Arguments)
		case c.Name == chatReadChatFileTool:
			out = b.readChatFile(ctx, c.Arguments)
		case c.Name == chatReadPageTool:
			out = b.readPage(ctx, c.Arguments)
		case c.Name == chatReadFileTool:
			out = b.readFile(ctx, c.Arguments)
		case c.Name == store.ChatToolAsk:
			out = b.ask(c.Arguments, len(calls) == 1)
		}
		results = append(results, chatWireMessage{Role: "tool", ToolCallID: c.ID, Content: out})
	}
	if searched {
		b.searches++
		if b.searches == b.maxSearch && len(results) > 0 {
			// Last search round: the search tool is withdrawn from the
			// next request. Say so, or the model keeps reaching for it
			// and ends with no answer at all. (In the tool result: some
			// chat templates refuse a system message mid-conversation.)
			appendToolNote(&results[len(results)-1], chatSearchLimitNote)
		}
	}
	if imaged {
		// One round of pictures per reply; then the model finishes.
		b.image, b.editDone = false, true
	}
	// Pictures opened from earlier chats follow the tool results (a tool
	// result carries text only on most providers).
	results = append(results, b.extra...)
	b.extra = nil
	return turn, results
}

func appendToolNote(m *chatWireMessage, note string) {
	switch c := m.Content.(type) {
	case []chatPart:
		m.Content = append(c, chatPart{Type: "text", Text: note})
	default:
		text, _ := c.(string)
		m.Content = text + note
	}
}

func argString(args, key string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func argInt(args, key string) int {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case string:
		return atoiDefault(v, 0)
	}
	return 0
}

// --- create_file -----------------------------------------------------------------

var chatFileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._()-]{0,118}$`)

// chatFileExts are the text files create_file makes, with the type they
// are served as (always as a download; previews run sandboxed).
var chatFileExts = map[string]string{
	".html": "text/html", ".htm": "text/html", ".css": "text/css", ".js": "text/javascript", ".mjs": "text/javascript",
	".ts": "text/plain", ".tsx": "text/plain", ".jsx": "text/plain", ".json": "application/json", ".md": "text/markdown",
	".txt": "text/plain", ".csv": "text/csv", ".tsv": "text/tab-separated-values", ".xml": "application/xml", ".svg": "image/svg+xml",
	".yaml": "text/plain", ".yml": "text/plain", ".toml": "text/plain", ".ini": "text/plain", ".env": "text/plain",
	".py": "text/plain", ".go": "text/plain", ".rs": "text/plain", ".java": "text/plain", ".kt": "text/plain", ".c": "text/plain",
	".h": "text/plain", ".cpp": "text/plain", ".hpp": "text/plain", ".cs": "text/plain", ".rb": "text/plain", ".php": "text/plain",
	".swift": "text/plain", ".sh": "text/plain", ".ps1": "text/plain", ".bat": "text/plain", ".sql": "text/plain", ".lua": "text/plain",
	".r": "text/plain", ".dart": "text/plain", ".scala": "text/plain", ".vue": "text/plain", ".svelte": "text/plain", ".tex": "text/plain",
	".ipynb": "application/json", ".srt": "text/plain", ".vtt": "text/vtt", ".ics": "text/calendar", ".log": "text/plain",
}

// chatFileMIME is the type of a file create_file may make ("" = refused).
func chatFileMIME(name string) string {
	if n := strings.ToLower(name); n == "dockerfile" || n == "makefile" {
		return "text/plain"
	}
	return chatFileExts[strings.ToLower(path.Ext(name))]
}

func (b *chatToolbox) createFile(ctx context.Context, args string) string {
	var in struct {
		Filename string `json:"filename"`
		Content  string `json:"content"`
	}
	if json.Unmarshal([]byte(args), &in) != nil {
		return "The file was not saved: the call's arguments were not valid JSON. Try again with filename and content."
	}
	name := strings.TrimSpace(path.Base(strings.ReplaceAll(in.Filename, "\\", "/")))
	b.live.extras.addActivity(chatActivity{Type: store.ChatToolFile, Status: "searching", Query: name})
	end := func(failed, msg string) string {
		chatToolEnd(ctx, b.live, chatActivity{Type: store.ChatToolFile, Query: name, Size: int64(len(in.Content))}, failed)
		return msg
	}
	done := func(msg string) string { return end("", msg) }
	mime := chatFileMIME(name)
	switch {
	case !chatFileNameRe.MatchString(name):
		return end("the file name was not usable", "The file was not saved: use a simple file name with an extension, like game.html or notes.md.")
	case mime == "":
		return end("that kind of file can't be made", fmt.Sprintf("The file was not saved: %s files are not supported. Text files are (code, HTML, Markdown, CSV, JSON, SVG and similar).", path.Ext(name)))
	case in.Content == "":
		return end("the file was empty", "The file was not saved: it was empty.")
	case len(in.Content) > chatMaxFileBytes:
		return end("the file is larger than 2 MB", "The file was not saved: it is larger than 2 MB.")
	case !utf8.ValidString(in.Content):
		return end("only text files can be made", "The file was not saved: only text files can be made.")
	}
	if b.files == nil {
		b.files = map[string]*store.ChatAttachment{}
	}
	prev := b.files[strings.ToLower(name)]
	if prev == nil && len(b.files) >= chatMaxFilesPerReply {
		return end("a reply can make at most 10 files", "The file was not saved: a reply can make at most 10 files.")
	}
	a, err := b.s.chatStoreMedia(ctx, b.user.ID, b.run.ConversationID, b.live.msg.ID, name, store.ChatAttachmentFile, mime, []byte(in.Content))
	if err != nil {
		b.s.Logger.Warn("chat create_file: store", "error", err.Error())
		return end("it could not be saved to file storage", "The file could not be saved to file storage. Tell the user.")
	}
	if prev != nil {
		b.s.chatDropAttachment(ctx, prev)
	}
	b.files[strings.ToLower(name)] = a
	return done(fmt.Sprintf("Saved %s (%s). It is shown to the user as a file card with Preview and Download; do not repeat its contents. Reply briefly: what it is and how to use it.",
		name, humanBytes(int64(len(in.Content)))))
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// chatStoreMedia stores bytes made for a reply as an attachment on it.
func (s *Server) chatStoreMedia(ctx context.Context, userID, conversationID, messageID, filename, kind, mime string, data []byte) (*store.ChatAttachment, error) {
	st, err := s.blobs().Active(ctx)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > s.blobs().MaxObjectBytes() {
		return nil, errors.New("larger than file storage allows")
	}
	id := store.NewID()
	sum := sha256.Sum256(data)
	a := &store.ChatAttachment{ID: id, UserID: userID, ConversationID: conversationID, MessageID: messageID,
		Kind: kind, MIME: mime, SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Status: store.ChatAttachmentReady}
	if a.FilenameEnc, err = s.chatEncrypt(filename); err != nil {
		return nil, err
	}
	key := chatAttachmentKey(userID, id, "original")
	if err := st.Put(ctx, key, data, mime); err != nil {
		return nil, err
	}
	a.StorageRef = blobstore.Ref(st.Kind(), key)
	if err := s.chatKeepMade(ctx, a); err != nil {
		return nil, err
	}
	return a, nil
}

// chatKeepMade records a file made for a reply, whose object is stored. A
// chat deleted while the file was being made keeps nothing: the check comes
// after the row is written, so a delete either sees the row (and removes the
// file) or is seen here.
func (s *Server) chatKeepMade(ctx context.Context, a *store.ChatAttachment) error {
	if err := s.Store.InsertChatAttachment(ctx, a); err != nil {
		_ = s.chatDeleteBlobs(ctx, a.StorageRef)
		return err
	}
	if _, err := s.Store.ChatConversation(context.WithoutCancel(ctx), a.UserID, a.ConversationID); errors.Is(err, store.ErrNotFound) {
		if err := s.chatDeleteAttachments(ctx, []*store.ChatAttachment{a}); err != nil {
			s.Logger.Warn("chat: remove a file made for a deleted chat", "error", err.Error(), "attachment_id", a.ID)
		}
		return errors.New("the chat was deleted")
	}
	return nil
}

// chatDropAttachment removes a file a reply replaced.
func (s *Server) chatDropAttachment(ctx context.Context, a *store.ChatAttachment) {
	if err := s.chatDeleteAttachments(ctx, []*store.ChatAttachment{a}); err != nil {
		s.Logger.Warn("chat: drop replaced file", "error", err.Error())
	}
}

// --- memory --------------------------------------------------------------------

func (b *chatToolbox) remember(ctx context.Context, args string) string {
	fact := argString(args, "fact")
	fail := func(reason, msg string) string {
		chatToolEnd(ctx, b.live, chatActivity{Type: "remember", Query: fact}, reason)
		return msg
	}
	if fact == "" {
		return fail("there was nothing to save", "Nothing was saved: the call had no fact.")
	}
	fact = truncateRunes(fact, store.ChatMaxMemoryChars)
	enc, err := b.s.chatEncrypt(fact)
	if err != nil {
		return fail("it could not be saved", "The memory could not be saved.")
	}
	m := &store.ChatMemory{UserID: b.user.ID, ContentEnc: enc, SourceConversationID: b.run.ConversationID}
	switch err := b.s.Store.InsertChatMemory(ctx, m); {
	case errors.Is(err, store.ErrChatMemoryFull):
		return fail("the memory is full", "The memory is full (200 memories). Tell the user they can remove old ones in Settings → Memory.")
	case err != nil:
		return fail("it could not be saved", "The memory could not be saved.")
	}
	b.live.extras.addActivity(chatActivity{Type: "remember", Status: "done", Query: fact})
	return "Saved to the user's memory. Mention it in a few words only if it helps."
}

func (b *chatToolbox) forget(ctx context.Context, args string) string {
	want := strings.ToLower(strings.Trim(argString(args, "memory"), "[] "))
	fail := func(reason, msg string) string {
		chatToolEnd(ctx, b.live, chatActivity{Type: "forget", Query: want}, reason)
		return msg
	}
	if want == "" {
		return fail("it did not say which memory", "Nothing was removed: say which memory.")
	}
	mems, err := b.s.Store.ChatMemories(ctx, b.user.ID)
	if err != nil {
		return fail("the memory could not be read", "The memory could not be read.")
	}
	for _, m := range mems {
		text := b.s.chatDecrypt(m.ContentEnc)
		if strings.HasPrefix(m.ID, want) || strings.ToLower(text) == want || (len(want) > 12 && strings.Contains(strings.ToLower(text), want)) {
			if err := b.s.Store.DeleteChatMemory(ctx, b.user.ID, m.ID); err != nil {
				return fail("it could not be removed", "The memory could not be removed.")
			}
			b.live.extras.addActivity(chatActivity{Type: "forget", Status: "done", Query: text})
			return "Removed from the user's memory: " + text
		}
	}
	return fail("no saved memory matched", "No saved memory matched that. Nothing was removed.")
}

// chatMemoryPrompt is the system-message block of a person's memories
// ("" = none or memory off for this chat).
func (s *Server) chatMemoryPrompt(ctx context.Context, userID string) string {
	mems, err := s.Store.ChatMemories(ctx, userID)
	if err != nil || len(mems) == 0 {
		return ""
	}
	var lines []string
	used := 0
	for i := len(mems) - 1; i >= 0; i-- { // newest first within the budget
		text := strings.ReplaceAll(s.chatDecrypt(mems[i].ContentEnc), "\n", " ")
		line := fmt.Sprintf("- [%s] %s", mems[i].ID[:8], text)
		if used+len(line) > chatMemoryPromptChars {
			break
		}
		used += len(line)
		lines = append(lines, line)
	}
	slices.Reverse(lines)
	return "What you remember about this person from earlier chats (use it when it helps; do not recite it; to change one, forget it by id and remember the new version):\n" +
		strings.Join(lines, "\n")
}

// --- media models ------------------------------------------------------------------

// chatMediaModels lists the video or music models this person can use now:
// their plan's first (video only), then granted ones.
func (s *Server) chatMediaModels(ctx context.Context, user *store.User, kind string) []string {
	// A child whose age range may not make videos (or music) has none.
	child := s.childProfileFor(ctx, user)
	mediaKind := familyMediaVideo
	if kind == store.ChatToolMusic {
		mediaKind = familyMediaMusic
	}
	if child != nil && (!familyMediaAllowed(child, mediaKind) || (mediaKind == familyMediaVideo && !s.childVideoReady(ctx))) {
		return nil
	}
	return offerNames(s.chatUsable(ctx, user), func(o chatOffer) bool { return offerMakes(o, kind) })
}

// chatMediaModelFor picks the video/music model for a chat: the plan's own
// when the chat runs on that plan, then the admin's default, then the first.
func (s *Server) chatMediaModelFor(ctx context.Context, user *store.User, chatModel, kind string) string {
	avail := s.chatMediaModels(ctx, user, kind)
	if len(avail) == 0 {
		return ""
	}
	// The person's own choice (chat tray → Models), when still available.
	if mine := s.chatUserModel(ctx, user.ID, kind); mine != "" && slices.Contains(avail, mine) {
		return mine
	}
	if provider, _, ok := subscription.ParseModel(chatModel); ok {
		for _, m := range avail {
			if p, _, ok := subscription.ParseModel(m); ok && p == provider {
				return m
			}
		}
	}
	def := s.chatAdmin(ctx).VideoModel
	if kind == store.ChatToolMusic {
		def = s.chatAdmin(ctx).MusicModel
	}
	if def != "" && slices.Contains(avail, def) {
		return def
	}
	for _, m := range avail {
		if !subscription.IsPersonalModel(m) {
			return m
		}
	}
	return avail[0]
}

// chatAssistFor decides the assistant tools of a run: everything the
// administrator and the person (prefs, their settings for every chat)
// left on.
func (s *Server) chatAssistFor(ctx context.Context, user *store.User, c *store.ChatConversation, prefs chatPrefs, model string, research bool) chatAssist {
	adminOff := s.chatAdmin(ctx).ToolsOff
	return s.chatAssistWith(ctx, user, c, model, research, func(id string) bool {
		return slices.Contains(adminOff, id) || slices.Contains(prefs.ToolsOff, id)
	})
}

// chatAssistWith is chatAssistFor with the tools off decided by off.
func (s *Server) chatAssistWith(ctx context.Context, user *store.User, c *store.ChatConversation, model string, research bool, off func(string) bool) chatAssist {
	var a chatAssist
	a.File = !off(store.ChatToolFile)
	a.Memory = !off(store.ChatToolMemory) && (c == nil || !c.Temporary)
	if !off(store.ChatToolVideo) {
		a.VideoModel = s.chatMediaModelFor(ctx, user, model, store.ChatToolVideo)
	}
	if !off(store.ChatToolMusic) {
		a.MusicModel = s.chatMediaModelFor(ctx, user, model, store.ChatToolMusic)
	}
	// Read web pages: the provider's own reader where it has one (Claude,
	// Gemini: a hosted tool), Janus's for every other model, and for a child
	// whose provider may not read pages. Deep research always reads its
	// sources.
	a.ReadPage = (research || !off(store.ChatToolWebFetch)) &&
		(!s.chatModelTools(ctx, model)[store.ChatToolWebFetch] || s.chatSearchMustBeRead(ctx, user))
	a.Ask = !research && !off(store.ChatToolAsk)
	// Search past chats: the person's own history, on by default. A
	// temporary chat may search the others (it is never indexed itself).
	a.History = !off(store.ChatToolHistory)
	return a
}

// --- proxied media calls -----------------------------------------------------------

// chatProxyCall is an in-process gateway request of any method/path.
func chatProxyCall(ctx context.Context, user *store.User, token *store.Token, requestID, method, p string, payload []byte, hdr map[string]string) (*http.Request, error) {
	var body io.Reader = http.NoBody
	if payload != nil {
		body = strings.NewReader(string(payload))
	}
	req, err := http.NewRequestWithContext(ctx, method, p, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = int64(len(payload))
	}
	req.Header.Set("X-Janus-Agent", chatMediaClientApp)
	req.Header.Set("User-Agent", "Janus Chat")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rctx := context.WithValue(req.Context(), ctxRequestID, requestID)
	rctx = context.WithValue(rctx, ctxUser, user)
	rctx = context.WithValue(rctx, ctxToken, token)
	return stampChatOrigin(req.WithContext(rctx), requestID), nil
}

func (b *chatToolbox) call(ctx context.Context, method, p string, payload []byte, hdr map[string]string) *chatSink {
	sink, _ := b.callTracked(ctx, method, p, payload, hdr)
	return sink
}

// callTracked is call that also returns the call's chatCall (nil when it
// could not be started).
func (b *chatToolbox) callTracked(ctx context.Context, method, p string, payload []byte, hdr map[string]string) (*chatSink, *chatCall) {
	req, err := chatProxyCall(ctx, b.user, b.token, store.NewID(), method, p, payload, hdr)
	if err != nil {
		return &chatSink{errCd: "chat.internal", errMsg: "the request could not be started"}, nil
	}
	sink := &chatSink{header: http.Header{}, live: &chatLiveRun{}}
	b.s.chatDriveProxy(b.live, sink, req, RequestIDFrom(req.Context()))
	sink.finishRaw()
	return sink, chatCallFrom(req.Context())
}

func sinkFailed(k *chatSink) string {
	if k.errCd != "" || k.status >= 400 || k.status == 0 {
		return firstNonEmpty(k.errMsg, fmt.Sprintf("the model answered %d", k.status))
	}
	return ""
}

// keepAlive heartbeats the run while it waits between media polls (the
// reaper would otherwise take a quiet run for a dead one) and stops it
// when the user asked.
func (b *chatToolbox) keepAlive() {
	bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stop, err := b.s.Store.KeepChatRunAlive(bg, b.run.ID)
	if err != nil {
		b.s.Logger.Warn("chat media wait: heartbeat", "run", b.run.ID, "error", err.Error())
		return
	}
	if stop {
		b.live.cancel()
	}
}

func (b *chatToolbox) wait(ctx context.Context, d time.Duration) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		b.keepAlive()
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(2*time.Second, time.Until(end))):
		}
	}
	return ctx.Err() == nil
}

// videoFlavor: xAI's job API (/v1/videos/generations, poll by request id,
// a URL when done) or OpenAI's, which Google's Veo endpoint also speaks
// (/v1/videos, poll status, /content).
func (s *Server) videoIsXAI(ctx context.Context, model string) bool {
	if provider, _, ok := subscription.ParseModel(model); ok {
		return provider == "xai"
	}
	resolved, err := s.cachedResolveModel(ctx, model)
	if err != nil || resolved.Model == nil {
		return false
	}
	up, err := s.cachedUpstreamByID(ctx, resolved.Model.UpstreamID)
	if err != nil || up == nil {
		return false
	}
	u, err := url.Parse(up.BaseURL)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), "x.ai")
}

// videoIsSelfHosted: the video model runs on a self-hosted OpenAI-compatible
// engine (the engines Janus runs media jobs for), not a cloud provider.
func (s *Server) videoIsSelfHosted(ctx context.Context, model string) bool {
	if _, _, ok := subscription.ParseModel(model); ok {
		return false
	}
	resolved, err := s.cachedResolveModel(ctx, model)
	if err != nil || resolved.Model == nil {
		return false
	}
	up, err := s.cachedUpstreamByID(ctx, resolved.Model.UpstreamID)
	if err != nil || up == nil {
		return false
	}
	return selfHostedJobAdapters[up.AdapterType] && adapter.MetadataProvider(up.AdapterType, up.BaseURL) == ""
}

// chatVideoMadeNote tells the model what was made, with the real length read
// from the file, so it never promises a length the engine did not deliver.
func chatVideoMadeNote(model string, asked int, data []byte) string {
	msg := fmt.Sprintf("Created the video with %s; it is shown to the user with a player above your reply.", model)
	d, ok := store.MP4Duration(data)
	if !ok {
		return msg
	}
	secs := d.Seconds()
	msg = fmt.Sprintf("Created a %.1f-second video with %s; it is shown to the user with a player above your reply.", secs, model)
	if asked > 0 && math.Abs(secs-float64(asked)) >= 1 {
		msg += fmt.Sprintf(" It is %.1f seconds long, not the %d seconds asked for: this model limits the length. Tell the user the real length.", secs, asked)
	}
	return msg
}

func (b *chatToolbox) createVideo(ctx context.Context, args string) string {
	prompt := argString(args, "prompt")
	model := b.plan.Assist.VideoModel
	end := func(failed, msg string) string {
		chatToolEnd(ctx, b.live, chatActivity{Type: store.ChatToolVideo, Query: prompt}, failed)
		return msg
	}
	done := func(msg string) string { return end("", msg) }
	if prompt == "" {
		return end("no description was given", "No video was made: the call had no prompt.")
	}
	if b.media >= 2 {
		return end("a reply can make at most two videos or tracks", "No video was made: a reply can make at most two videos or tracks.")
	}
	b.media++
	b.live.extras.addActivity(chatActivity{Type: store.ChatToolVideo, Status: "searching", Query: prompt})
	data, job, err := b.makeVideo(ctx, model, prompt, argInt(args, "seconds"))
	if err != nil {
		if ctx.Err() != nil {
			return end("stopped", "Stopped by the user.")
		}
		var qe chatQuotaError
		if errors.As(err, &qe) {
			note, _ := chatQuotaNote(CodeQuotaExceeded, qe.msg, "video")
			return end("a usage limit was reached", note)
		}
		return end(chatPlainReason(err.Error(), "the video model failed"), "The video could not be made: "+err.Error()+". Tell the user.")
	}
	n := len(b.files) + b.media
	if _, err := b.s.chatStoreMedia(ctx, b.user.ID, b.run.ConversationID, b.live.msg.ID, fmt.Sprintf("video-%d.mp4", n), store.ChatAttachmentVideo, "video/mp4", data); err != nil {
		b.s.Logger.Warn("chat create_video: store", "error", err.Error())
		return end("it could not be saved", "The video was made but could not be saved. Tell the user.")
	}
	if _, err := b.s.Store.MediaJobByID(ctx, job); err == nil {
		// Janus ran the job and keeps its file for the API. The chat has
		// its own copy now, which goes when the chat does.
		b.cancelVideo(ctx, job, map[string]string{"X-Janus-Model": model})
	}
	return done(chatVideoMadeNote(model, argInt(args, "seconds"), data))
}

// makeVideo returns the video and the id of the job that made it.
func (b *chatToolbox) makeVideo(ctx context.Context, model, prompt string, seconds int) ([]byte, string, error) {
	hdr := map[string]string{"X-Janus-Model": model}
	xai := b.s.videoIsXAI(ctx, model)
	body := map[string]any{"model": model, "prompt": prompt}
	createPath := "/v1/videos"
	// A self-hosted engine (vLLM-Omni and the like) takes the length as
	// OpenAI's "seconds" (a string) and turns it into frames. Cloud
	// providers keep their own defaults: each allows only a few lengths.
	if !xai && seconds > 0 && b.s.videoIsSelfHosted(ctx, model) {
		body["seconds"] = strconv.Itoa(min(max(seconds, 1), 20))
	}
	if xai {
		createPath = "/v1/videos/generations"
		if seconds < 1 || seconds > 15 {
			seconds = 6
		}
		body["duration"] = seconds
	}
	payload, _ := json.Marshal(body)
	k := b.call(ctx, http.MethodPost, createPath, payload, nil)
	if msg := sinkFailed(k); msg != "" {
		if k.errCd == CodeQuotaExceeded {
			return nil, "", chatQuotaError{msg: k.errMsg}
		}
		return nil, "", errors.New(msg)
	}
	var job struct {
		ID        string `json:"id"`
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(k.raw.Bytes(), &job)
	id := firstNonEmpty(job.RequestID, job.ID)
	if id == "" {
		return nil, "", errors.New("the video model did not start a job")
	}
	// Leaving while the job runs (stopped, out of time, its status cannot
	// be read): cancel it at the engine (a self-hosted engine's job through
	// Janus's media jobs; a provider's where it allows), so nothing keeps
	// working, or billing, for a video that is never delivered.
	over := false
	defer func() {
		if !over || ctx.Err() != nil {
			b.cancelVideo(ctx, id, hdr)
		}
	}()
	// Poll soon, then every 8 s: short clips are often ready in seconds.
	deadline := time.Now().Add(chatMediaWait)
	unread := 0 // status checks in a row that failed for a passing reason
	for every := time.Second; time.Now().Before(deadline); every = min(every*2, 8*time.Second) {
		if !b.wait(ctx, every) {
			return nil, "", ctx.Err()
		}
		k := b.call(ctx, http.MethodGet, "/v1/videos/"+url.PathEscape(id), nil, hdr)
		if k.status != http.StatusOK && k.status != http.StatusAccepted {
			// One bad answer says nothing about the job, which goes on.
			passing := k.status == 0 || k.status == http.StatusTooManyRequests || k.status >= 500
			if unread++; passing && unread < chatMaxUnreadPolls {
				continue
			}
			return nil, "", errors.New("checking the job failed: " + firstNonEmpty(k.errMsg, fmt.Sprint(k.status)))
		}
		unread = 0
		var st struct {
			Status string `json:"status"`
			Error  any    `json:"error"`
			Video  struct {
				URL string `json:"url"`
			} `json:"video"`
		}
		_ = json.Unmarshal(k.raw.Bytes(), &st)
		switch strings.ToLower(st.Status) {
		case "failed", "expired", "cancelled", "error":
			over = true
			if e, ok := st.Error.(map[string]any); ok && e["code"] == CodeSecurityBlocked {
				// The video check withheld it (video_safety.go).
				msg, _ := e["message"].(string)
				return nil, "", errors.New("it was withheld by the video safety check: " + firstNonEmpty(msg, "it matched the content policy for videos"))
			}
			return nil, "", fmt.Errorf("the video job %s", strings.ToLower(st.Status))
		}
		if st.Video.URL != "" {
			over = true
			data, err := b.s.chatFetchMedia(ctx, st.Video.URL)
			return data, id, err
		}
		if strings.EqualFold(st.Status, "completed") || strings.EqualFold(st.Status, "succeeded") {
			over = true
			c := b.call(ctx, http.MethodGet, "/v1/videos/"+url.PathEscape(id)+"/content", nil, hdr)
			if msg := sinkFailed(c); msg != "" {
				return nil, "", errors.New("download failed: " + msg)
			}
			data := c.raw.Bytes()
			if len(data) < 12 || string(data[4:8]) != "ftyp" {
				return nil, "", errors.New("the download was not a video")
			}
			return slices.Clone(data), id, nil
		}
	}
	return nil, "", fmt.Errorf("it took longer than %d minutes", int(chatMediaWait/time.Minute))
}

// cancelVideo asks the gateway to cancel a video job (DELETE /v1/videos/{id}).
func (b *chatToolbox) cancelVideo(ctx context.Context, id string, hdr map[string]string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	k, call := b.callTracked(cctx, http.MethodDelete, "/v1/videos/"+url.PathEscape(id), nil, hdr)
	// A cancel is not metered: do not make the reply's footer wait for a
	// usage row that never comes (once, whichever path answered it).
	call.uncount()
	if msg := sinkFailed(k); msg != "" {
		b.s.Logger.Warn("chat create_video: cancel an abandoned job", "job", id, "error", msg)
	}
}

// chatFetchMedia downloads a provider-hosted result once (https only,
// bounded). xAI's file host refuses requests without a browser agent.
func (s *Server) chatFetchMedia(ctx context.Context, rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("the video address is not https")
	}
	fctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(fctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Janus Chat)")
	resp, err := s.upstreamHTTPClient(ctx).Do(req)
	if err != nil {
		return nil, safehttp.WithoutURL(err) // the link can be signed
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the video download answered %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, chatMediaMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > chatMediaMaxBytes {
		return nil, errors.New("the video is too large")
	}
	return data, nil
}

func (b *chatToolbox) createMusic(ctx context.Context, args string) string {
	prompt := argString(args, "prompt")
	model := b.plan.Assist.MusicModel
	end := func(failed, msg string) string {
		chatToolEnd(ctx, b.live, chatActivity{Type: store.ChatToolMusic, Query: prompt}, failed)
		return msg
	}
	done := func(msg string) string { return end("", msg) }
	if prompt == "" {
		return end("no description was given", "No music was made: the call had no prompt.")
	}
	if b.media >= 2 {
		return end("a reply can make at most two videos or tracks", "No music was made: a reply can make at most two videos or tracks.")
	}
	b.media++
	b.live.extras.addActivity(chatActivity{Type: store.ChatToolMusic, Status: "searching", Query: prompt})
	payload, _ := json.Marshal(map[string]any{"model": model, "stream": false,
		"messages": []any{map[string]any{"role": "user", "content": prompt}}})
	k := b.call(ctx, http.MethodPost, "/v1/chat/completions", payload, nil)
	if ctx.Err() != nil {
		return end("stopped", "Stopped by the user.")
	}
	if note, ok := chatQuotaNote(k.errCd, k.errMsg, "music"); ok {
		return end("a usage limit was reached", note)
	}
	if msg := sinkFailed(k); msg != "" {
		return end(chatPlainReason(msg, "the music model failed"), "The music could not be made: "+msg+". Tell the user.")
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
				Audio   struct {
					Data   string `json:"data"`
					Format string `json:"format"`
				} `json:"audio"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(k.raw.Bytes(), &resp) != nil || len(resp.Choices) == 0 || resp.Choices[0].Message.Audio.Data == "" {
		if len(resp.Choices) > 0 {
			if blocked := musicBlockReason(resp.Choices[0].Message.Refusal, resp.Choices[0].FinishReason); blocked != "" {
				// The provider's filter refused the prompt (usually a real
				// artist or song named in it): say which filter and why, and
				// let the model reword and try again.
				return end(blocked+". Describe the style without naming a real artist or song.",
					"No music was made: "+blocked+". This usually means the prompt names a real artist, band or song. "+
						"Rewrite the prompt to describe the style instead (genre, era, tempo, instruments, voice, mood) without naming any real artist or song, "+
						"and call create_music again; if it is refused again, tell the user why.")
			}
		}
		return end("the music model sent no track", "The music model finished without a track. Tell the user.")
	}
	msg := resp.Choices[0].Message
	data, err := base64.StdEncoding.DecodeString(msg.Audio.Data)
	if err != nil || len(data) == 0 {
		return end("the track could not be read", "The music model sent a track Janus could not read. Tell the user.")
	}
	ext, mime := ".mp3", "audio/mpeg"
	if strings.EqualFold(msg.Audio.Format, "wav") {
		ext, mime = ".wav", "audio/wav"
	}
	n := len(b.files) + b.media
	if _, err := b.s.chatStoreMedia(ctx, b.user.ID, b.run.ConversationID, b.live.msg.ID, fmt.Sprintf("music-%d%s", n, ext), store.ChatAttachmentAudio, mime, data); err != nil {
		b.s.Logger.Warn("chat create_music: store", "error", err.Error())
		return end("it could not be saved", "The track was made but could not be saved. Tell the user.")
	}
	out := fmt.Sprintf("Created the track with %s; it is shown to the user with a player above your reply.", model)
	if lyrics := strings.TrimSpace(msg.Content); lyrics != "" && lyrics != "<instrumental>" {
		out += " The music model's lyrics and structure: " + clipText(lyrics, 2000)
	} else {
		out += " It is instrumental."
	}
	return done(out)
}

// musicBlockReason is the sentence saying a provider's content filter
// refused a music prompt: the reply's refusal (Janus's Gemini adapter
// writes "Google's content filter blocked this prompt (PROHIBITED_CONTENT)")
// or a finish reason "content_filter", which Google's OpenAI-compatible
// endpoint sends as "content_filter: PROHIBITED_CONTENT". "" when the reply
// was not filtered: a reply the provider gave up on ("length") says why in the
// refusal too, but no filter stopped it.
func musicBlockReason(refusal, finish string) string {
	if r := strings.TrimSuffix(strings.TrimSpace(refusal), "."); r != "" && finish != "length" {
		return r
	}
	f := strings.TrimSpace(finish)
	if !strings.HasPrefix(strings.ToLower(f), "content_filter") {
		return ""
	}
	if _, why, ok := strings.Cut(f, ":"); ok && strings.TrimSpace(why) != "" {
		return "The provider's content filter blocked this prompt (" + strings.TrimSpace(why) + ")"
	}
	return "The provider's content filter blocked this prompt"
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// --- read_page -------------------------------------------------------

// chatFetchPage reads a page for read_page (a seam for tests, which cannot
// serve a public address).
var chatFetchPage = websearch.FetchPage

func (b *chatToolbox) readPage(ctx context.Context, args string) string {
	raw := argString(args, "url")
	b.live.extras.addActivity(chatActivity{Type: store.ChatToolWebFetch, Status: "searching", Query: raw})
	page, err := chatFetchPage(ctx, raw)
	if err != nil {
		chatToolEnd(ctx, b.live, chatActivity{Type: store.ChatToolWebFetch, Query: raw}, chatPlainReason(err.Error(), "the page could not be read"))
		if ctx.Err() != nil {
			return "Stopped by the user."
		}
		return "The page could not be read: " + err.Error() + ". Try another source."
	}
	b.live.extras.addActivity(chatActivity{Type: store.ChatToolWebFetch, Status: chatActivityDone, Query: raw})
	b.live.extras.addSource(page.URL, page.Title)
	return b.judge.judge(ctx, "the page at "+page.URL, page.URL, websearch.FormatPageForModel(page))
}

// --- deep research report ----------------------------------------------------------------

var chatSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

var chatGenericHeading = map[string]bool{"summary": true, "executive summary": true, "overview": true, "introduction": true,
	"tl;dr": true, "tldr": true, "answer": true, "short answer": true, "key findings": true, "report": true, "research report": true}

// chatSaveResearchReport keeps a finished report as a Markdown file on the
// reply, so it can be downloaded.
func (s *Server) chatSaveResearchReport(ctx context.Context, user *store.User, run *store.ChatRun, live *chatLiveRun, question, report string) {
	if e := live.extras.snapshot(); e != nil && (chatCiteMark.MatchString(report) || !chatHasLink(report)) {
		// The numbers need their list. A report whose model wrote its own
		// links has them where they belong.
		report = strings.TrimSpace(strings.TrimRight(report, "\n") + "\n\n" + chatSourcesMarkdown(e.Sources))
	}
	// Named from the report's title (its first heading) unless that is a
	// generic section name ("Summary", "Overview"…); then from the question.
	title := question
	for _, line := range strings.Split(report, "\n") {
		if t := strings.TrimSpace(strings.TrimLeft(line, "# ")); strings.HasPrefix(line, "#") && t != "" {
			if !chatGenericHeading[strings.ToLower(strings.Trim(t, "*:. "))] {
				title = t
			}
			break
		}
	}
	slug := strings.Trim(chatSlugRe.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(slug) > 60 {
		slug = strings.Trim(slug[:60], "-")
	}
	if slug == "" {
		slug = "research"
	}
	if _, err := s.chatStoreMedia(ctx, user.ID, run.ConversationID, live.msg.ID, "research-"+slug+".md", store.ChatAttachmentFile, "text/markdown", []byte(report)); err != nil {
		s.Logger.Warn("chat research: save report", "error", err.Error())
	}
}
