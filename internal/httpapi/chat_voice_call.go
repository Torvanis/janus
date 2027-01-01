package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// chatVoice stands between a relay call and the browser of the person having
// it. The browser knows nothing of providers. It sends
//
//	binary                            its microphone, 24 kHz mono PCM16
//	{"type":"played","spans":[[from,to],...]}  what it played, in ms of the stream
//	{"type":"interrupted","at":ms}    the person began to talk over the voice
//	{"type":"end"}
//
// and gets
//
//	binary                            speech: its place in the stream (ms, uint32 LE), then PCM16
//	{"type":"ready", ...}             the voice listens
//	{"type":"caption","turn","who","text"}  words as they are said
//	{"type":"notice","text"}          something went wrong; the call goes on
//	{"type":"thinking","on"}          the chat model works on an answer
//	{"type":"message", ...}           a chat message was saved or began
//	{"type":"withdrawn","message_id"} a reply nobody heard is gone: the person went on with the question
//	{"type":"discard"}                drop speech not yet played
//	{"type":"ending","reason","code","message"}  why the call ends, unasked
//	{"type":"ended","reason","seconds","cost_usd"}  the last event
type chatVoice struct {
	s     *Server
	c     *voiceCall
	talk  voice.Dialogue
	start *chatVoiceStart
	// page is the browser's request: the chat's replies are made for it.
	page   *http.Request
	userID string
	// role is what Janus itself tells the voice to be, at the start of its
	// instructions: no check reads it.
	role string
	// fresh is set when the chat was empty before the call; it is then
	// named after what the person said first (titled, as saved: title).
	fresh  bool
	titled *spokenTurn
	title  string

	mu    sync.Mutex
	log   spokenLog
	ready bool
	work  *chatVoiceWork
	// leaf is the chat's last message as far as this call knows, last the
	// last one of this call.
	leaf, last string
	lastSpoken chatSpoken
	// cut is the last answer that was dropped (only the worker touches it).
	cut *chatVoiceWork
	// told is what of the call the child's administrators know already.
	told toldInCall
	// begins is set when a new answer starts: its speech stays behind text
	// of the one before that is still being checked.
	begins bool

	// do is what the call's worker does, one thing after another: every
	// write to the chat and to the voice model that may take a moment.
	do chan func(context.Context)
	// heardAt is when the browser last sent anything, as time since the call
	// started; hearing is set while that is dealt with (chat_voice_again.go).
	heardAt atomic.Int64
	hearing atomic.Bool
	// spokeAt is when the person last said words, as time since the call
	// started.
	spokeAt atomic.Int64

	leave chan struct{} // closed when the call is over
	left  chan struct{} // closed when the worker is done
}

// chatVoiceWork is an answer being prepared.
type chatVoiceWork struct {
	delegation voice.Delegation
	turn       *spokenTurn
	messageID  string
	live       *chatLiveRun
	dropped    bool // the person spoke again
}

// chatSpoken marks a message of a voice call (chat_message.spoken_enc).
type chatSpoken struct {
	// Voice is set on what the voice model said by itself.
	Voice bool `json:"voice,omitempty"`
	// Heard is what was played of an answer that the chat holds in full,
	// and Interrupted is set when the person cut the voice short.
	Heard       string `json:"heard,omitempty"`
	Interrupted bool   `json:"interrupted,omitempty"`
	// Dropped is set on an answer that was stopped because the person went
	// on speaking while it was being written.
	Dropped bool `json:"dropped,omitempty"`
	// Call is on the last message of a call: what the call was.
	Call *chatVoiceSummary `json:"call,omitempty"`
}

type chatVoiceSummary struct {
	Seconds float64 `json:"seconds"`
	CostUSD float64 `json:"cost_usd,omitempty"`
	Reason  string  `json:"reason"`
}

func (s *Server) chatEncodeSpoken(v chatSpoken) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	enc, err := s.chatEncrypt(string(raw))
	if err != nil {
		return ""
	}
	return enc
}

func (s *Server) chatDecodeSpoken(enc string) *chatSpoken {
	if enc == "" {
		return nil
	}
	var out chatSpoken
	if json.Unmarshal([]byte(s.chatDecrypt(enc)), &out) != nil {
		return nil
	}
	return &out
}

// chatDroppedNote follows a reply that Dropped marks. The usual note about a
// stopped reply tells the model to leave the question alone; here the person
// may well still want it answered.
const chatDroppedNote = "[Cut off here, because the person went on speaking. What they say next can add to their question, correct it or replace it. Answer all that they want by now.]"

// chatSpokenHistory tells a later turn's model what became of a spoken reply:
// the person may not have heard all of it.
func chatSpokenHistory(v *chatSpoken) string {
	switch {
	case v == nil || !v.Interrupted || v.Dropped:
		return ""
	case v.Heard != "":
		return "\n\n[This answer was spoken. The person interrupted after hearing: " + strings.TrimSpace(v.Heard) + "]"
	}
	return "\n\n[The person interrupted this spoken reply here.]"
}

// --- the session ------------------------------------------------------------------

const (
	chatVoiceHistoryTokens  = 5000
	chatVoiceMessageTokens  = 700
	chatVoiceHistoryLongest = 60
)

const chatVoiceTalkOnly = `You are the voice of Janus Chat, in a spoken conversation with one person. Speak their language. Be friendly, brief and natural.

You do the talking. Another assistant does the thinking: it knows this whole conversation, can search the web, make and read files and look into earlier chats, and it answers whenever you delegate.
- Greetings, thanks, small talk, and requests to repeat or reword what was just said: answer these yourself.
- Everything else: delegate. That includes every question of fact, advice, explanation, calculation, translation, text, picture or file, and anything about the person's own chats, files or work. Never answer these from your own knowledge, and never say you cannot do them.
- When an answer arrives, say what it says, faithfully and in natural speech. Names, numbers and dates stay exactly as they are. Add nothing of your own. Do not read out links, code, tables or symbols.
- When an answer is long, say its main points in at most three sentences and mention that all of it is in the chat.
- Text marked as the rest of an answer is for follow-up questions. Do not say it unasked.
- When the person speaks again while an answer is being prepared, that work stops. Delegate again if they still need an answer.`

// chatVoiceAsks is the same for voice models that ask with a function call.
const chatVoiceAsks = `You are the voice of Janus Chat, in a spoken conversation with one person. Speak their language. Be friendly, brief and natural.

You do the talking. Another assistant does the thinking: it knows this whole conversation, can search the web, make and read files and look into earlier chats. You reach it with the function ` + voice.AskTool + `.
- Greetings, thanks, small talk, and requests to repeat or reword what was just said: answer these yourself.
- Everything else: say a few words such as "Let me check" and call ` + voice.AskTool + `, once, with everything the person wants to know. That includes every question of fact, advice, explanation, calculation, translation, text, picture or file, and anything about the person's own chats, files or work. Never answer these from your own knowledge, and never say you cannot do them.
- When the answer arrives, say what it says, faithfully and in natural speech. Names, numbers and dates stay exactly as they are. Add nothing of your own: no comment, no offer, no question. Do not read out links, code, tables or symbols.
- An answer can be the beginning of a longer one, which the person can read in the chat. When they ask for more, call ` + voice.AskTool + ` again.
- If the person says before the answer arrives that they no longer want it, do not say it.`

// chatSpokenNote tells the chat model that its answer will be heard. It is
// what keeps long answers short aloud.
const chatSpokenNote = `This question was asked in a voice call, and a voice will say your answer.
- The question is a transcript. It can contain mistakes, unfinished phrases and later corrections: go by the latest meaning.
- Begin with one short paragraph of at most three sentences that answers the question completely, in plain spoken language: no headings, lists, links, code or symbols.
- When more is useful (details, steps, a table, code), write it after that paragraph. It is shown in the chat and not read out.`

// setup is the session: who the voice is and what was said before.
func (v *chatVoice) setup(ctx context.Context) (*voice.Setup, *APIError) {
	s := v.s
	conv, err := s.Store.ChatConversation(ctx, v.userID, v.start.ConversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNotFoundf("That chat")
		}
		return nil, s.lookupError(ctx, "chat", err)
	}
	msgs, err := s.Store.ListChatMessages(ctx, conv.ID)
	if err != nil {
		return nil, s.lookupError(ctx, "chat", err)
	}
	atts, err := s.chatAttachmentsByMessage(ctx, msgs)
	if err != nil {
		return nil, s.lookupError(ctx, "chat", err)
	}
	v.fresh, v.leaf = len(msgs) == 0 && conv.Title == "", conv.CurrentLeafID
	role := chatVoiceTalkOnly
	if v.talk.Asks() {
		role = chatVoiceAsks
	}
	own := s.chatSystemPrompt(v.page.WithContext(ctx), conv)
	if own != "" {
		role += "\n\nInstructions that apply to every answer:\n"
	}
	v.role = role
	return &voice.Setup{Model: v.c.modelName, Voice: v.start.Voice, Instructions: role + own, Transcriber: voiceTranscriber,
		History: s.chatVoiceHistory(msgs, atts, conv.CurrentLeafID)}, nil
}

// chatVoiceHistory is the end of the conversation, as much as a voice session
// takes: the newest messages, long ones cut.
func (s *Server) chatVoiceHistory(msgs []*store.ChatMessage, atts map[string][]*store.ChatAttachment, leaf string) []voice.Said {
	byID := map[string]*store.ChatMessage{}
	for _, m := range msgs {
		byID[m.ID] = m
	}
	var out []voice.Said
	room, refused := chatVoiceHistoryTokens, false
	for m := byID[leaf]; m != nil && len(out) < chatVoiceHistoryLongest; m = byID[m.ParentID] {
		caller := m.Role == store.ChatRoleUser
		if m.Status == store.ChatStatusBlocked {
			refused = true // the question goes with its answer
			continue
		}
		if caller && refused {
			refused = false
			continue
		}
		text := strings.TrimSpace(s.chatDecrypt(m.ContentEnc))
		if !caller {
			text += chatSpokenHistory(s.chatDecodeSpoken(m.SpokenEnc))
		}
		if pieces := speechPieces(text); speechTokens(text) > chatVoiceMessageTokens {
			text = pieces[0] + " […]"
		}
		var names []string
		for _, a := range atts[m.ID] {
			names = append(names, s.chatDecrypt(a.FilenameEnc))
		}
		if len(names) > 0 {
			text = strings.TrimSpace(text + "\n[Files: " + strings.Join(names, ", ") + "]")
		}
		if text == "" {
			continue
		}
		if room -= speechTokens(text); room < 0 {
			break
		}
		out = append(out, voice.Said{Caller: caller, Text: text})
	}
	slices.Reverse(out)
	return out
}

// --- from the browser -----------------------------------------------------------------

// maxMicrophone is the most speech one message may carry: two seconds.
const maxMicrophone = 2 * 48_000

// fromBrowser takes one message of the page.
func (v *chatVoice) fromBrowser(ctx context.Context, kind websocket.MessageType, raw []byte) {
	c := v.c
	v.hearing.Store(true)
	defer func() {
		v.heard()
		v.hearing.Store(false)
	}()
	if kind == websocket.MessageBinary {
		if len(raw) == 0 || len(raw)%2 != 0 || len(raw) > maxMicrophone || c.ended() {
			return
		}
		if c.pipe != nil {
			c.pipe.hear(raw)
			return
		}
		c.toProvider(ctx, v.talk.Hear(raw))
		return
	}
	var msg struct {
		Type  string     `json:"type"`
		Spans [][2]int64 `json:"spans"`
		At    int64      `json:"at"`
	}
	if len(raw) > 64<<10 || json.Unmarshal(raw, &msg) != nil {
		return
	}
	switch msg.Type {
	case "played":
		v.mu.Lock()
		for _, p := range msg.Spans {
			// Nothing is played that was not sent.
			v.log.played.add(p[0], min(p[1], v.log.streamed))
		}
		v.mu.Unlock()
	case "interrupted":
		v.talkedOver(msg.At)
	case "end":
		c.closing.Store(true)
		c.end(voiceEnd{reason: voiceCompleted})
		c.outbox.Cut() // what was not heard yet will not be
	}
}

// talkedOver notes that the person began to talk while the voice did.
func (v *chatVoice) talkedOver(at int64) {
	v.mu.Lock()
	t := v.log.lastOf(false)
	if t == nil || t.talkedOver > 0 || at <= 0 {
		v.mu.Unlock()
		return
	}
	t.talkedOver = at
	item, played := t.item, at-t.itemAt
	v.mu.Unlock()
	if item == "" || played <= 0 {
		return
	}
	if ev := v.talk.Heard(item, played); ev != nil {
		v.queue(func(ctx context.Context) { v.inject(ctx, ev) })
	}
}

// --- to the browser ----------------------------------------------------------------------

func (v *chatVoice) push(ctx context.Context, msg map[string]any, inLine bool) {
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	v.c.outbox.Push(ctx, voice.Event{Raw: raw, Ordered: inLine})
}

// frame says how a message goes out: speech is binary, and everything else
// is a JSON object.
func (v *chatVoice) frame(raw []byte) websocket.MessageType {
	if len(raw) > 0 && raw[0] == '{' {
		return websocket.MessageText
	}
	return websocket.MessageBinary
}

// speechFrame is one piece of speech and its place in the stream. A tag comes
// first, so it is never taken for JSON.
func speechFrame(at int64, pcm []byte) []byte {
	out := make([]byte, 8, 8+len(pcm))
	out[0] = 1
	binary.LittleEndian.PutUint32(out[4:], uint32(at)) //nolint:gosec // a call lasts hours, not weeks
	return append(out, pcm...)
}

// event turns one provider event into what the page gets. It runs between two
// pieces of audio, so everything slow goes to the worker.
func (v *chatVoice) event(ctx context.Context, ev voice.Event) {
	now := time.Now()
	if ev.Started {
		v.mu.Lock()
		first := !v.ready
		v.ready = true
		v.mu.Unlock()
		if first {
			v.push(ctx, map[string]any{"type": "ready", "voice_model": v.start.VoiceModel, "model": v.start.Model,
				"hears": v.c.pipe != nil, "chatgpt_plan": v.start.Kind == voice.ChatGPTLive, "conversation_id": v.start.ConversationID}, false)
		}
	}
	if ev.Interrupts {
		v.push(ctx, map[string]any{"type": "discard"}, false)
	}
	v.begins = v.begins || ev.Begins
	if ev.Speech != "" {
		if pcm, err := base64.StdEncoding.DecodeString(ev.Speech); err == nil && len(pcm) > 0 {
			v.mu.Lock()
			at := v.log.streamed
			v.log.streamed += int64(len(pcm) / 48)
			v.mu.Unlock()
			v.c.outbox.Push(ctx, voice.Event{Raw: speechFrame(at, pcm), Ordered: true, AudioMs: ev.AudioMs, Passes: !v.begins, Begins: v.begins})
			v.begins = false
		}
	}
	if ev.Utterance != "" {
		v.mu.Lock()
		v.log.utterance(ev.Utterance, now)
		v.mu.Unlock()
	}
	for _, t := range ev.Transcripts {
		v.words(ctx, t, ev, now)
	}
	if ev.Delegation != nil {
		v.asked(ctx, *ev.Delegation)
	}
	if ev.Type == "response.done" {
		v.queue(v.due) // what waited for the end of an answer
	}
	if ev.Type == "error" {
		v.s.Logger.WarnContext(ctx, "voice: the provider reported an error during a chat call", "code", providerErrorCode(ev.Raw), "request_id", v.c.event.RequestID)
	}
}

// providerErrorCode is the code of an error event. Its text stays out of the
// log: it can quote what was said.
func providerErrorCode(raw []byte) string {
	var ev struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &ev)
	return firstNonEmpty(ev.Error.Code, ev.Error.Type)
}

// words adds a piece of transcript to the call's log and shows it.
func (v *chatVoice) words(ctx context.Context, t voice.Transcript, ev voice.Event, now time.Time) {
	v.mu.Lock()
	turn := v.log.add(t, now)
	n, text := 0, ""
	if turn != nil && t.Text != "" {
		n, text = turn.n, turn.words[len(turn.words)-1].text
	}
	if turn != nil && t.Final && t.Speaker == voice.Model {
		turn.spread(t.Item, t.StartMs, t.EndMs)
	}
	if w := v.work; w != nil && !w.dropped && t.Speaker == voice.Caller && hasWords(t.Text) && t.StartMs > w.delegation.OffsetMs {
		w.dropped = true
		v.queue(func(ctx context.Context) { v.drop(ctx, w) })
	}
	v.mu.Unlock()
	if n == 0 {
		return
	}
	who := "voice"
	if t.Speaker == voice.Caller {
		who = "you"
		v.spoke(text)
	}
	// Words that a check has yet to clear wait like the event they came in.
	v.c.outbox.Push(ctx, voice.Event{Raw: voice.Encode(map[string]any{"type": "caption", "turn": n, "who": who, "text": text}), Ordered: ev.Ordered, Gate: ev.Gate})
}

// spoke notes that the person said something. Like typing, it keeps them signed
// in (confirmPage): noise without words, silence and the voice do not.
func (v *chatVoice) spoke(text string) {
	if hasWords(text) {
		v.spokeAt.Store(int64(time.Since(v.c.started)))
	}
}

// spokeWithin reports whether the person said something that recently.
func (v *chatVoice) spokeWithin(d time.Duration) bool {
	at := time.Duration(v.spokeAt.Load())
	return at > 0 && time.Since(v.c.started)-at <= d
}

// withoutVoice drops the voice's words from what is still on its way to the
// page.
func (v *chatVoice) withoutVoice(raw []byte) []byte {
	var msg struct {
		Type string `json:"type"`
		Who  string `json:"who"`
	}
	if v.frame(raw) == websocket.MessageText && json.Unmarshal(raw, &msg) == nil && msg.Type == "caption" && msg.Who == "voice" {
		return nil
	}
	return raw
}

// withheld tells the page that Child Safety stopped the answer being given.
// What was not heard of it is forgotten; the note stands in its place.
func (v *chatVoice) withheld(ctx context.Context, note string) {
	v.mu.Lock()
	v.log.forgetUnheard()
	v.log.n++
	n := v.log.n
	v.mu.Unlock()
	v.push(ctx, map[string]any{"type": "discard"}, false)
	v.push(ctx, map[string]any{"type": "caption", "turn": n, "who": "voice", "text": note}, false)
}

// --- answers --------------------------------------------------------------------------------

// asked is the voice model asking for an answer. It returns nil when there is
// nothing new to answer.
func (v *chatVoice) asked(ctx context.Context, d voice.Delegation) *chatVoiceWork {
	v.mu.Lock()
	defer v.mu.Unlock()
	var turn *spokenTurn
	if v.talk.Asks() {
		first := false
		if turn, first = v.log.askedBy(d, time.Now()); !first {
			v.askedAgain(ctx, d, turn)
			return nil
		}
	} else {
		turn = v.log.question()
	}
	if turn == nil {
		v.s.Logger.InfoContext(ctx, "voice: the same question was delegated again; ignored", "request_id", v.c.event.RequestID)
		return nil
	}
	w := &chatVoiceWork{delegation: d, turn: turn}
	before := v.work
	if before != nil && before.dropped {
		before = nil // its drop is already queued
	}
	if before != nil {
		before.dropped = true
	}
	v.work = w
	v.queue(func(ctx context.Context) {
		if before != nil {
			v.drop(ctx, before)
		}
		v.answer(ctx, w)
	})
	return w
}

// askedAgain answers a function call about something Janus was asked already.
// Each call has to be answered, but the model speaks about it at most once: it
// could go on asking for ever.
func (v *chatVoice) askedAgain(ctx context.Context, d voice.Delegation, turn *spokenTurn) {
	v.s.Logger.InfoContext(ctx, "voice: the same question was asked again", "request_id", v.c.event.RequestID)
	text, aloud := "This is being answered with your first call. Say nothing about it until that answer arrives.", false
	if v.work == nil {
		turn.again++
		text, aloud = "There is no other answer than the one you got. Tell the person in one short sentence what it was, or that the chat shows it.", turn.again == 1
	}
	v.queue(func(ctx context.Context) { v.inject(ctx, v.talk.Answer(d.ID, text, aloud)...) })
}

// transcriptOf waits a little for the words of a turn. The voice model hears
// speech, and can ask before it is written down. When nothing comes its own
// question is what was asked.
func (v *chatVoice) transcriptOf(ctx context.Context, w *chatVoiceWork) {
	for limit := time.Now().Add(transcriptLate); ; {
		v.mu.Lock()
		there := !w.turn.waiting && w.turn.said() > 0
		if !there && time.Now().After(limit) {
			w.turn.guess(w.delegation.Question)
			there = true
		}
		v.mu.Unlock()
		if there {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-v.leave:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// answer asks the person's chat model, as if the question had been typed.
func (v *chatVoice) answer(ctx context.Context, w *chatVoiceWork) {
	if v.isDropped(w) {
		return
	}
	v.push(ctx, map[string]any{"type": "thinking", "on": true}, false)
	if v.talk.Asks() {
		v.transcriptOf(ctx, w)
	}
	v.sync(ctx, false)
	reply, err := v.startReply(ctx, w.turn)
	if err != nil {
		v.s.Logger.WarnContext(ctx, "voice: the chat model could not be asked", "error", err.Error(), "request_id", v.c.event.RequestID)
		message := "Something went wrong."
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			message = apiErr.Message
		}
		if v.c.pipe != nil {
			v.c.pipe.excuse(ctx, w, "The answer could not be prepared. "+message)
		}
		v.say(ctx, w, "The answer could not be prepared. Tell the person why: "+message)
		v.done(ctx, w)
		return
	}
	v.mu.Lock()
	w.messageID, w.live = reply.msg.ID, reply.live
	w.turn.reply = reply.msg.ID
	v.last = reply.msg.ID
	v.lastSpoken = chatSpoken{}
	dropped, question := w.dropped, w.turn.id
	v.mu.Unlock()
	v.placeAnswer(ctx, question, reply.msg.ID)
	v.push(ctx, map[string]any{"type": "message", "message": reply.view, "run_id": reply.runID, "leaf": reply.msg.ID}, false)
	v.showTyped(ctx, reply.msg.ID, "")
	if dropped {
		reply.live.cancel()
		return
	}
	v.c.spawn(ctx, "chat answer", func() {
		if v.c.pipe != nil {
			v.c.pipe.follow(ctx, w)
			return
		}
		v.follow(ctx, w)
	})
}

func (v *chatVoice) startReply(ctx context.Context, turn *spokenTurn) (*chatReplyStart, error) {
	s := v.s
	who := v.c.who.Load()
	if err := s.chatModelAllowed(ctx, v.start.Model); err != nil {
		return nil, err
	}
	conv, err := s.Store.ChatConversation(ctx, v.userID, v.start.ConversationID)
	if err != nil {
		return nil, chatNotFound(err)
	}
	conv.ModelName, conv.TeamID = v.start.Model, v.start.TeamID
	msgs, err := s.Store.ListChatMessages(ctx, conv.ID)
	if err != nil {
		return nil, err
	}
	byID := map[string]*store.ChatMessage{}
	for _, m := range msgs {
		byID[m.ID] = m
	}
	if w := v.cut; w != nil {
		// Its end may not be saved yet, and the person heard or read it.
		if m := byID[w.messageID]; m != nil && m.Status == store.ChatStatusStreaming {
			text, _, _ := w.live.snapshot()
			if m.ContentEnc, err = s.chatEncrypt(text); err != nil {
				return nil, err
			}
		}
	}
	question := byID[turn.id]
	if question == nil {
		return nil, ErrInternal()
	}
	atts, err := s.chatAttachmentsByMessage(ctx, msgs)
	if err != nil {
		return nil, err
	}
	return s.chatStartReply(v.page.WithContext(ctx), who.user, who.token, conv, v.start.Model, turn.id, byID, atts, false,
		s.chatDecrypt(question.ContentEnc), "", &saidInCall{told: &v.told, turns: []int{turn.n}, call: v.c.event.ID, aloud: v.c.pipe != nil})
}

const chatVoiceRest = "The rest of that answer. The person can read it in the chat. Do not say it now; use it when they ask for more.\n\n"

// follow hands an answer to the voice as it is written: its first paragraph
// as soon as that is there (chatSpokenNote asks for one that can stand
// alone), the rest at the end, to be known rather than said.
func (v *chatVoice) follow(ctx context.Context, w *chatVoiceWork) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	// from is where the answer begins, and said how far the voice has it.
	from, said, used, spoke := 0, 0, 0, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-v.leave:
			return // the reply goes on by itself and is read in the chat
		case <-tick.C:
		}
		if v.isDropped(w) {
			return
		}
		v.c.touch() // a long answer is not an idle call
		text, _, status := w.live.snapshot()
		n, last, ours := w.live.toolsUsed()
		if n != used {
			// What was said before a tool was used is not the answer.
			// Tools and text can come in one burst: the tool says where
			// it was, not the moment it is seen here.
			used, from, spoke = n, last, false
		}
		from = min(from, len(text))
		if status == store.ChatStatusStreaming {
			if first, ok := firstParagraph(text[from:]); ok && !spoke {
				spoke = true
				from += strings.Index(text[from:], first) + len(first)
				said = from
				v.queue(func(ctx context.Context) { v.say(ctx, w, first) })
			}
			continue
		}
		rest := strings.TrimSpace(text[from:])
		if !spoke && rest == "" {
			// Nothing came after a tool that ran at the provider, so what
			// was written before it is the answer. (What a tool of Janus
			// made is in the chat.)
			begin := min(ours, len(text))
			spoke = said > begin
			rest = strings.TrimSpace(text[min(max(begin, said), len(text)):])
		}
		v.queue(func(ctx context.Context) {
			v.conclude(ctx, w, rest, status, spoke)
			v.done(ctx, w)
		})
		return
	}
}

// conclude says how an answer ended.
func (v *chatVoice) conclude(ctx context.Context, w *chatVoiceWork, rest, status string, spoke bool) {
	switch status {
	case store.ChatStatusComplete:
	case store.ChatStatusBlocked:
		if v.c.guard.covers() != nil {
			v.say(ctx, w, familyBlockedNotice)
			return
		}
		v.say(ctx, w, "Your organization's security policy does not allow this question or its answer. Tell the person that.")
		return
	case store.ChatStatusStopped:
		v.know(ctx, w, "The person stopped this answer. Do not go on with it.")
		return
	default:
		v.say(ctx, w, "The answer could not be finished. Tell the person that something went wrong, and that the chat shows the details.")
		return
	}
	if !spoke && rest == "" {
		v.say(ctx, w, "It is done. The result is in the chat.")
		return
	}
	if !spoke {
		aloud := rest
		if first, ok := firstParagraph(rest); ok {
			aloud = first
		}
		aloud = speechPieces(aloud)[0]
		v.say(ctx, w, aloud)
		rest = strings.TrimSpace(strings.TrimPrefix(rest, aloud))
	}
	if v.talk.Asks() {
		return // it asks again when the person wants more
	}
	known := 0
	for _, p := range speechPieces(rest) {
		if known++; known > 4 {
			break // the voice has the gist, the chat has the rest
		}
		v.know(ctx, w, chatVoiceRest+p)
	}
}

func (v *chatVoice) say(ctx context.Context, w *chatVoiceWork, text string) {
	if !v.isDropped(w) {
		v.inject(ctx, v.talk.Answer(w.delegation.ID, text, true)...)
	}
}

func (v *chatVoice) know(ctx context.Context, w *chatVoiceWork, text string) {
	v.inject(ctx, v.talk.Answer(w.delegation.ID, text, false)...)
}

// due sends the voice model what had to wait for its moment.
func (v *chatVoice) due(ctx context.Context) { v.inject(ctx, v.talk.Due()...) }

// drop stops work on an answer because the person spoke again.
func (v *chatVoice) drop(ctx context.Context, w *chatVoiceWork) {
	v.mu.Lock()
	live, reply := w.live, w.messageID
	w.turn.dropped = true
	if live != nil && v.last == reply {
		v.lastSpoken.Dropped = true
	}
	v.mu.Unlock()
	if live != nil {
		live.cancel()
		v.cut = w
		if err := v.s.Store.SetChatMessageSpoken(ctx, reply, v.s.chatEncodeSpoken(chatSpoken{Dropped: true})); err != nil {
			v.s.Logger.WarnContext(ctx, "voice: mark a dropped answer", "error", err.Error(), "message_id", reply)
		}
	}
	why := "The person spoke again, so work on this was stopped. If they still need an answer, delegate again."
	if v.talk.Asks() {
		why = "The person went on speaking, so this is answered together with what they said then. Say nothing about it now."
	}
	v.inject(ctx, v.talk.Drop(w.delegation.ID, why)...)
	v.done(ctx, w)
}

func (v *chatVoice) isDropped(w *chatVoiceWork) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return w.dropped
}

// done forgets finished work, unless newer work took its place.
func (v *chatVoice) done(ctx context.Context, w *chatVoiceWork) {
	v.mu.Lock()
	current := v.work == w
	if current {
		v.work = nil
	}
	v.mu.Unlock()
	if current {
		v.push(ctx, map[string]any{"type": "thinking", "on": false}, false)
	}
}

// inject sends the voice model events of Janus's own, under the checks that a
// caller's events pass.
func (v *chatVoice) inject(ctx context.Context, events ...map[string]any) {
	c := v.c
	for _, ev := range events {
		if ev == nil || c.ended() {
			return
		}
		out, apiErr := c.checkClient(ctx, ev)
		switch {
		case apiErr == nil:
			c.pass(ctx, out)
		case apiErr.Code == CodeSecurityBlocked:
			c.end(voiceEnd{reason: voiceSecurityBlocked, err: apiErr, code: websocket.StatusPolicyViolation})
		default:
			v.s.Logger.WarnContext(ctx, "voice: an update was not passed on", "code", apiErr.Code, "request_id", c.event.RequestID)
		}
	}
}

// --- the worker --------------------------------------------------------------------------------

func (v *chatVoice) queue(f func(context.Context)) {
	select {
	case v.do <- f:
	default:
		v.s.Logger.Warn("voice: too much is waiting in a chat call", "request_id", v.c.event.RequestID)
	}
}

// worker does what was queued and keeps the chat's messages up to date.
func (v *chatVoice) worker(ctx context.Context) {
	defer close(v.left)
	tick := time.NewTicker(v.c.timing.quiet / 2)
	defer tick.Stop()
	for {
		select {
		case <-v.leave:
			return
		case f := <-v.do:
			f(ctx)
		case <-tick.C:
			v.sync(ctx, false)
			v.due(ctx)
		}
	}
}

const (
	// callerQuiet and voiceQuiet are when a turn that nobody answered is
	// taken for finished. The voice's comes late enough for the browser to
	// have played it.
	callerQuiet = 1500 * time.Millisecond
	voiceQuiet  = 3 * time.Second
	// transcriptWait is how long a turn may hold up the ones after it.
	transcriptWait = 8 * time.Second
	// transcriptLate is how long a question waits for its transcript.
	transcriptLate = 3 * time.Second
)

// sync saves what was said as messages of the chat. Turns are saved in the
// order they were taken, each once it seems finished, and corrected when a
// late word or a playback report changes them. over saves everything.
func (v *chatVoice) sync(ctx context.Context, over bool) {
	type change struct {
		turn    *spokenTurn
		text    string
		spoken  chatSpoken
		answers string
		settled bool
	}
	now := time.Now()
	var changes []change
	v.mu.Lock()
	for i, t := range v.log.turns {
		later := i < len(v.log.turns)-1
		if t.indexed {
			continue
		}
		ch := change{turn: t, settled: over || i < len(v.log.turns)-4}
		if t.caller {
			if t.waiting && !over && now.Sub(t.began) < transcriptWait {
				break
			}
			ch.text = t.text()
			if t.id == "" && !later && t.asked == 0 && !over && now.Sub(t.last) < callerQuiet {
				break
			}
		} else {
			ch.text, ch.spoken.Interrupted = v.log.heard(t, later || over)
			if t.id == "" {
				ch.answers, ch.spoken.Dropped = v.log.answers(i)
			}
			if !later && !over && now.Sub(t.last) < voiceQuiet {
				break // still talking, or still being played
			}
			if ch.spoken.Voice = ch.answers == ""; !ch.spoken.Voice {
				ch.spoken.Heard = ch.text
			}
		}
		changes = append(changes, ch)
	}
	v.mu.Unlock()
	for _, ch := range changes {
		if ch.answers != "" {
			v.saveHeard(ctx, ch.turn, ch.answers, ch.spoken)
		} else if ch.text != "" {
			v.saveTurn(ctx, ch.turn, ch.text, ch.spoken)
		}
		if ch.settled {
			if ch.turn.id != "" {
				v.s.chatIndex(ctx, v.userID, v.start.ConversationID, ch.turn.id, ch.text)
			}
			v.mu.Lock()
			ch.turn.indexed = true
			v.mu.Unlock()
		}
	}
}

// saveHeard notes on an answer how much of it was heard. The answer itself
// stays whole: it was written in the chat, not only spoken.
func (v *chatVoice) saveHeard(ctx context.Context, t *spokenTurn, messageID string, spoken chatSpoken) {
	raw, _ := json.Marshal(spoken)
	if string(raw) == t.spoken {
		return
	}
	if err := v.s.Store.SetChatMessageSpoken(ctx, messageID, v.s.chatEncodeSpoken(spoken)); err != nil {
		v.s.Logger.WarnContext(ctx, "voice: save what was heard", "error", err.Error(), "message_id", messageID)
		return
	}
	t.spoken = string(raw)
	v.mu.Lock()
	if v.last == messageID {
		v.lastSpoken = spoken
	}
	v.mu.Unlock()
	v.push(ctx, map[string]any{"type": "spoken", "message_id": messageID, "spoken": spoken}, false)
}

// saveTurn writes one turn as a chat message.
func (v *chatVoice) saveTurn(ctx context.Context, t *spokenTurn, text string, spoken chatSpoken) {
	raw, _ := json.Marshal(spoken)
	if t.id != "" && t.content == text && t.spoken == string(raw) {
		return
	}
	s := v.s
	enc, err := s.chatEncrypt(text)
	if err != nil {
		s.Logger.ErrorContext(ctx, "encrypt chat message", "error", err.Error())
		return
	}
	v.mu.Lock()
	m := &store.ChatMessage{ID: t.id, ConversationID: v.start.ConversationID, Role: store.ChatRoleUser, ContentEnc: enc,
		TeamID: v.start.TeamID, Status: store.ChatStatusComplete, SpokenEnc: s.chatEncodeSpoken(spoken), CreatedAt: t.began.UTC()}
	before := v.leaf
	v.mu.Unlock()
	if !t.caller {
		m.Role, m.ModelName, m.ServedModel, m.RequestID = store.ChatRoleAssistant, v.start.name(), v.start.name(), v.c.event.RequestID
	}
	if t.id == "" {
		// Behind what was typed in another window meanwhile.
		err = s.Store.AddChatTurn(ctx, v.userID, before, m)
	} else if err = s.Store.UpdateChatMessage(ctx, m); err == nil {
		err = s.Store.SetChatMessageSpoken(ctx, m.ID, m.SpokenEnc)
	}
	if errors.Is(err, store.ErrNotFound) {
		v.chatGone()
		return
	}
	if err != nil {
		s.Logger.WarnContext(ctx, "voice: save what was said", "error", err.Error(), "conversation_id", v.start.ConversationID)
		return
	}
	first := t.id == ""
	if t.caller && v.fresh && v.titled == nil {
		v.titled = t
	}
	v.mu.Lock()
	t.id, t.content, t.spoken = m.ID, text, string(raw)
	if first {
		v.leaf, v.last = m.ID, m.ID
	}
	if v.last == m.ID {
		v.lastSpoken = spoken
	}
	leaf := v.leaf
	v.mu.Unlock()
	if first && m.ParentID != before {
		v.showTyped(ctx, before, m.ID)
	}
	if v.titled == t {
		v.saveTitle(ctx, chatTitle(text))
	}
	if first {
		// m is the row as written.
	} else if stored, err := s.Store.ChatMessage(ctx, m.ID); err == nil {
		m = stored
	}
	v.push(ctx, map[string]any{"type": "message", "message": s.chatView(m), "leaf": leaf, "title": v.title}, false)
}

// chatGone ends a call whose chat was deleted.
func (v *chatVoice) chatGone() {
	v.c.end(voiceEnd{reason: voiceCompleted, err: ErrNotFoundf("This chat"), code: websocket.StatusNormalClosure})
}

// placeAnswer puts an answer behind its question in the chat.
func (v *chatVoice) placeAnswer(ctx context.Context, question, answer string) {
	leaf, err := v.s.Store.PlaceChatAnswer(ctx, v.userID, v.start.ConversationID, question, answer)
	switch {
	case errors.Is(err, store.ErrNotFound):
		v.chatGone()
	case err != nil:
		v.s.Logger.WarnContext(ctx, "voice: save the chat's last message", "error", err.Error(), "conversation_id", v.start.ConversationID)
	}
	v.mu.Lock()
	v.leaf = leaf
	v.mu.Unlock()
}

// showTyped sends the page what was typed in another window: the messages of
// the chat's thread after from, up to and without until ("" = all of them).
// The page needs them to show the thread at all.
func (v *chatVoice) showTyped(ctx context.Context, from, until string) {
	s, id := v.s, v.start.ConversationID
	conv, err := s.Store.ChatConversation(ctx, v.userID, id)
	if err != nil {
		return // the chat is gone, which the next write finds
	}
	if conv.CurrentLeafID == from {
		return
	}
	msgs, err := s.Store.ListChatMessages(ctx, id)
	if err != nil {
		s.Logger.WarnContext(ctx, "voice: read what was typed", "error", err.Error(), "conversation_id", id)
		return
	}
	atts, err := s.chatAttachmentsByMessage(ctx, msgs)
	if err != nil {
		s.Logger.WarnContext(ctx, "voice: read what was typed", "error", err.Error(), "conversation_id", id)
		return
	}
	runs, err := s.Store.StreamingChatRuns(ctx, id)
	if err != nil {
		s.Logger.WarnContext(ctx, "voice: read what was typed", "error", err.Error(), "conversation_id", id)
	}
	thread := chatBranch(conv, msgs)
	begin := slices.IndexFunc(thread, func(m *store.ChatMessage) bool { return m.ID == from }) + 1
	if begin == 0 && from != "" {
		return // another branch is open there
	}
	for _, m := range thread[begin:] {
		if m.ID == until {
			return
		}
		msg := map[string]any{"type": "message", "message": s.chatViewWith(m, atts[m.ID]), "leaf": m.ID, "typed": true}
		if run := runs[m.ID]; run != "" {
			msg["run_id"] = run
		}
		v.push(ctx, msg, false)
	}
}

// saveTitle names a new chat, and corrects that when the first words were
// not complete yet. A name the person gave it meanwhile stays.
func (v *chatVoice) saveTitle(ctx context.Context, title string) {
	if title == v.title {
		return
	}
	ok, err := v.s.Store.SetChatConversationTitleIf(ctx, v.userID, v.start.ConversationID, v.title, title)
	if err != nil {
		v.s.Logger.WarnContext(ctx, "voice: name the chat", "error", err.Error(), "conversation_id", v.start.ConversationID)
		return
	}
	v.title = title
	if ok {
		v.s.chatIndexTitle(ctx, &store.ChatConversation{ID: v.start.ConversationID, UserID: v.userID, Title: title})
	}
}

// --- the end --------------------------------------------------------------------------------------

// finish saves the last words. The provider's session is already closed, so
// nothing more is coming.
func (v *chatVoice) finish(ctx context.Context) {
	close(v.leave)
	select {
	case <-v.left:
	case <-time.After(10 * time.Second):
		return // the database is stuck; the worker still has the chat
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	v.sync(wait, true)
	v.mu.Lock()
	last, spoken := v.last, v.lastSpoken
	v.mu.Unlock()
	if last == "" {
		v.dropEmpty(wait)
		return
	}
	if v.fresh && v.titled == nil {
		v.saveTitle(wait, "Voice call")
	}
	if id := v.saveRefusal(wait); id != "" {
		last, spoken = id, chatSpoken{Voice: true}
	}
	summary := v.summary(wait)
	spoken.Call = &summary
	if err := v.s.Store.SetChatMessageSpoken(wait, last, v.s.chatEncodeSpoken(spoken)); err != nil {
		v.s.Logger.WarnContext(ctx, "voice: save the call's summary", "error", err.Error(), "message_id", last)
	}
}

// saveRefusal shows in the chat why a check ended the call, as it does for a
// typed message. What was refused is then left out of what later replies are
// told, too. It returns the message it added, "" for none.
func (v *chatVoice) saveRefusal(ctx context.Context) string {
	s, why := v.s, v.c.why
	if why.err == nil || (why.reason != voiceSecurityBlocked && why.reason != voiceSupported) {
		return ""
	}
	v.mu.Lock()
	last := v.last
	v.mu.Unlock()
	m, err := s.Store.ChatMessage(ctx, last)
	if err != nil {
		s.Logger.WarnContext(ctx, "voice: save why a call was ended", "error", err.Error(), "message_id", last)
		return ""
	}
	if m.Role != store.ChatRoleUser {
		if why.err.Message == familyReplyStopNotice && m.Status == store.ChatStatusComplete {
			m.Status, m.ErrorCode, m.ErrorMessage = store.ChatStatusBlocked, why.err.Code, why.err.Message
			if err := s.Store.UpdateChatMessage(ctx, m); err != nil {
				s.Logger.WarnContext(ctx, "voice: save why a call was ended", "error", err.Error(), "message_id", last)
			}
		}
		return ""
	}
	enc, err := s.chatEncrypt("")
	if err != nil {
		return ""
	}
	note := &store.ChatMessage{ConversationID: m.ConversationID, ParentID: m.ID, Role: store.ChatRoleAssistant, ContentEnc: enc, TeamID: v.start.TeamID,
		ModelName: v.start.name(), ServedModel: v.start.name(), RequestID: v.c.event.RequestID,
		Status: store.ChatStatusBlocked, ErrorCode: why.err.Code, ErrorMessage: why.err.Message, CreatedAt: time.Now().UTC()}
	if err := s.Store.InsertChatMessage(ctx, note); err != nil {
		s.Logger.WarnContext(ctx, "voice: save why a call was ended", "error", err.Error(), "message_id", last)
		return ""
	}
	v.mu.Lock()
	v.last = note.ID
	v.mu.Unlock()
	v.placeAnswer(ctx, m.ID, note.ID)
	return note.ID
}

// dropEmpty removes a chat that was only made for a call in which nothing was
// said, nor typed.
func (v *chatVoice) dropEmpty(ctx context.Context) {
	if !v.fresh {
		return
	}
	if err := v.s.Store.DeleteUnusedChat(ctx, v.userID, v.start.ConversationID, v.sessionID()); err != nil {
		v.s.Logger.WarnContext(ctx, "voice: remove an empty chat", "error", err.Error())
	}
}

// sessionID is the record of the call, "" when it was never admitted.
func (v *chatVoice) sessionID() string {
	if v.c.session == nil {
		return ""
	}
	return v.c.session.ID
}

func (v *chatVoice) summary(ctx context.Context) chatVoiceSummary {
	c := v.c
	out := chatVoiceSummary{Seconds: time.Since(c.started).Round(time.Second).Seconds(), Reason: c.why.reason}
	if !v.s.Config.LocalOnly {
		out.CostUSD = usage.USD(c.meter.delta(ctx, c).CostNano)
		if c.pipe != nil {
			out.CostUSD = usage.USD(c.pipe.cost.Load())
		}
	}
	return out
}

// farewell is the last thing the page hears.
func (v *chatVoice) farewell(ctx context.Context) []byte {
	sum := v.summary(ctx)
	v.mu.Lock()
	last := v.last
	v.mu.Unlock()
	removed := v.fresh && last == ""
	if removed {
		unused, err := v.s.Store.ChatUnused(ctx, v.start.ConversationID, v.sessionID())
		removed = err == nil && unused
	}
	raw, _ := json.Marshal(map[string]any{"type": "ended", "reason": sum.Reason, "seconds": sum.Seconds, "cost_usd": sum.CostUSD,
		"message_id": last, "chat_removed": removed})
	return raw
}

// ending tells the page why the call is over, or never began.
func (v *chatVoice) ending(apiErr *APIError, reason string) []byte {
	raw, _ := json.Marshal(map[string]any{"type": "ending", "reason": reason, "code": apiErr.Code, "message": apiErr.Message})
	return raw
}
