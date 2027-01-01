package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
	"github.com/torvanis/janus/internal/voice"
)

// fakeSpeech is an engine that writes speech down, clip by clip and live, and
// one that speaks.
type fakeSpeech struct {
	srv *httptest.Server
	mu  sync.Mutex

	texts   []string // what the next clips and utterances say
	clips   []time.Duration
	lives   []time.Duration
	cut     []time.Duration // utterances whose end was not asked for
	said    []string        // text it was asked to say
	saidAt  []time.Time
	formats []string
	voices  []string // the voices it was asked for
	lists   int      // how often it was asked for all it has
	sockets int      // how often it was asked to listen live
	stopped int      // requests for speech that were given up

	hear  func(w http.ResponseWriter, r *http.Request) bool // true: answered
	speak func(w http.ResponseWriter, r *http.Request, text string) bool
	// live is what the socket does: "" works, "refuse" answers 404, "drop"
	// hangs up before the first words, "mute" listens and writes nothing.
	live string
	late time.Duration // how far behind the socket's words are
	// needsVoice: a request for speech without a voice is refused, as OpenAI
	// and Speaches do.
	needsVoice bool
	hold       chan struct{} // speech waits here after its first part
}

func newFakeSpeech(t *testing.T) *fakeSpeech {
	f := &fakeSpeech{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/audio/transcriptions", f.transcribe)
	mux.HandleFunc("GET /v1/realtime", f.listen)
	mux.HandleFunc("POST /v1/audio/speech", f.say)
	mux.HandleFunc("GET /v1/audio/voices", func(w http.ResponseWriter, _ *http.Request) {
		f.set(func() { f.lists++ })
		_, _ = io.WriteString(w, `{"voices":["anna","ben"]}`)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSpeech) next() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.texts) == 0 {
		return ""
	}
	s := f.texts[0]
	f.texts = f.texts[1:]
	return s
}

func (f *fakeSpeech) transcribe(w http.ResponseWriter, r *http.Request) {
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	raw, _ := io.ReadAll(file)
	f.mu.Lock()
	f.clips = append(f.clips, pcmLength(raw[44:]))
	hear := f.hear
	f.mu.Unlock()
	if hear != nil && hear(w, r) {
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"text": f.next()})
}

// listen speaks vLLM's dialect.
func (f *fakeSpeech) listen(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	how, late := f.live, f.late
	f.sockets++
	f.mu.Unlock()
	if how == "refuse" {
		http.NotFound(w, r)
		return
	}
	ws, err := voice.Accept(w, r)
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	ctx := context.Background()
	send := func(ev map[string]any) { _ = ws.Write(ctx, websocket.MessageText, voice.Encode(ev)) }
	send(map[string]any{"type": "session.created"})
	if late > 0 {
		now, line := send, make(chan func(), 1000)
		defer close(line)
		go func() {
			for f := range line {
				f()
			}
		}()
		send = func(ev map[string]any) {
			due := time.Now().Add(late)
			line <- func() { time.Sleep(time.Until(due)); now(ev) }
		}
	}
	for how == "mute" {
		if _, _, err := ws.Read(ctx); err != nil {
			return
		}
	}
	// What was written, what is known of the words being said, and how much
	// speech came in all and since the last pause.
	written, words, all, heard, ended := "", "", 0, 0, false
	defer func() {
		if !ended {
			f.mu.Lock()
			f.cut = append(f.cut, time.Duration(all/32)*time.Millisecond)
			f.mu.Unlock()
		}
	}()
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			return
		}
		ev, _ := voice.Decode(raw)
		final, _ := ev["final"].(bool)
		b, _ := base64.StdEncoding.DecodeString(voice.Str(ev, "audio"))
		switch {
		case len(b) > 25_000: // the silence that asks for the last words
			_, more, _ := strings.Cut(words, " ")
			written, words, heard = strings.TrimSpace(written+" "+words), "", 0
			send(map[string]any{"type": "transcription.delta", "delta": strings.TrimRight(" "+more, " ")})
		case len(b) > 0:
			all += len(b)
			if heard += len(b); heard-len(b) <= 16000 && heard > 16000 {
				if how == "drop" {
					return
				}
				words = f.next()
				first, _, _ := strings.Cut(words, " ")
				if written != "" {
					first = " " + first
				}
				send(map[string]any{"type": "transcription.delta", "delta": first})
			}
		case final:
			ended = true
			f.mu.Lock()
			f.lives = append(f.lives, time.Duration(all/32)*time.Millisecond)
			f.mu.Unlock()
			send(map[string]any{"type": "transcription.done", "text": strings.TrimSpace(written + " " + words), "usage": map[string]any{"prompt_tokens": 9, "completion_tokens": 4}})
		}
	}
}

func (f *fakeSpeech) say(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Input  string `json:"input"`
		Format string `json:"response_format"`
		Voice  string `json:"voice"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.said, f.saidAt = append(f.said, body.Input), append(f.saidAt, time.Now())
	f.formats = append(f.formats, body.Format)
	f.voices = append(f.voices, body.Voice)
	speak, hold, refuses := f.speak, f.hold, f.needsVoice && body.Voice == ""
	f.mu.Unlock()
	if refuses {
		http.Error(w, `{"detail":[{"type":"missing","loc":["body","voice"],"msg":"Field required"}]}`, http.StatusUnprocessableEntity)
		return
	}
	if speak != nil && speak(w, r, body.Input) {
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	sound := voice.WAV(bytes.Repeat([]byte{8}, 48*20*len([]rune(body.Input)))) // 20 ms a letter
	half := len(sound) / 4 * 2
	_, _ = w.Write(sound[:half])
	w.(http.Flusher).Flush()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			f.mu.Lock()
			f.stopped++
			f.mu.Unlock()
			return
		}
	}
	_, _ = w.Write(sound[half:])
}

func (f *fakeSpeech) spoken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.said)
}

func (f *fakeSpeech) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// stepsRig is a voiceRig with a voice made of steps as the default.
type stepsRig struct {
	*voiceRig
	e    *fakeSpeech
	sess *auth.Session
	ref  string
	// pace is how often the page sends 40 ms of its microphone: every 10 ms,
	// so that tests are fast, unless it says otherwise.
	pace time.Duration
}

// newStepsRig sets the voice up as an administrator does. Nobody is granted
// its models.
func newStepsRig(t *testing.T, live bool) *stepsRig {
	t.Helper()
	g := &stepsRig{voiceRig: newVoiceRig(t), e: newFakeSpeech(t)}
	ctx := context.Background()
	// Administrators write an address with or without the version.
	base, kind := g.e.srv.URL, "vlm" // vLLM has a type of its own
	if !live {
		base, kind = base+"/v1", "openai_compatible"
	}
	up, err := g.h.store.CreateUpstream(ctx, "speech-engines", kind, base, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for name, kind := range map[string]string{"listener": "stt", "speaker": "tts"} {
		if _, err := g.h.store.UpsertDiscoveredModel(ctx, up.ID, name, []string{kind}); err != nil {
			t.Fatal(err)
		}
		m := g.h.modelNamed(t, name)
		price, line := int64(6_000_000), usage.LineAudioMinute
		if kind == "tts" {
			price, line = 15_000_000_000, usage.LineCharacters
		}
		if err := g.h.store.PatchModel(ctx, m.ID, store.ModelPatch{EffectiveFrom: time.Now().UTC().Add(-time.Hour), Overrides: map[string]*int64{line: &price}}); err != nil {
			t.Fatal(err)
		}
		if err := g.h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
			t.Fatal(err)
		}
	}
	patience := pipePatience{listen: 6 * time.Second, dictate: 6 * time.Second, speak: 6 * time.Second, rejoin: 30 * time.Second}
	g.a.voice.patience, g.b.voice.patience = &patience, &patience
	g.sess = adminSession(t, g.h)
	mode := store.ChatVoiceLiveOff
	if live {
		mode = store.ChatVoiceLiveOn
	}
	doc := g.admin(t, func(doc map[string]any) {
		doc["voice_steps"] = []map[string]any{{"name": "Our own voice", "listen": "listener", "speak": "speaker", "voice": "anna", "live": mode}}
	})
	g.ref = "steps:" + doc["voice_steps"].([]any)[0].(map[string]any)["id"].(string)
	g.admin(t, func(doc map[string]any) { doc["voice_model"] = g.ref })
	return g
}

func (g *stepsRig) admin(t *testing.T, change func(map[string]any)) map[string]any {
	t.Helper()
	var doc map[string]any
	decodeInto(t, g.h.doAsSession(g.sess, http.MethodGet, "/api/v1/admin/chat", nil), &doc)
	change(doc)
	rec := g.h.doAsSession(g.sess, http.MethodPut, "/api/v1/admin/chat", doc)
	if rec.Code != http.StatusOK {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	var saved map[string]any
	decodeInto(t, rec, &saved)
	time.Sleep(30 * time.Millisecond)
	return saved
}

// stepsPage is a browser with a microphone that is never off.
type stepsPage struct {
	*voicePage
	mu    sync.Mutex
	queue []byte
	pace  time.Duration
}

func (g *stepsRig) call(t *testing.T, base string, sess *auth.Session) *stepsPage {
	t.Helper()
	conv := g.chat(t, sess, "test-model")
	code, tk := g.ticket(t, sess, conv, testOrigin)
	if code != http.StatusCreated {
		t.Fatalf("ticket: %d %v", code, tk)
	}
	v, _, err := g.dialPage(t, base, sess, tk["ticket"].(string), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	v.conv = conv
	v.wait("ready")
	p := &stepsPage{voicePage: v, pace: g.pace}
	go p.microphone()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		for _, ev := range v.got {
			t.Logf("page: %.300v", ev)
		}
		t.Logf("said %q, live %v, clips %v", g.e.spoken(), g.e.lives, g.e.clips)
	})
	return p
}

// replying waits until the chat model was asked.
func (p *stepsPage) replying() {
	p.t.Helper()
	pipeWait(p.t, "a reply to begin", func() bool {
		return slices.ContainsFunc(p.events("message"), func(ev map[string]any) bool { return ev["run_id"] != nil && ev["run_id"] != "" })
	})
}

func (p *stepsPage) microphone() {
	tick := time.NewTicker(cmp.Or(p.pace, 10*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-p.over:
			return
		case <-tick.C:
		}
		chunk := make([]byte, 1920)
		p.mu.Lock()
		n := copy(chunk, p.queue)
		p.queue = p.queue[n:]
		p.mu.Unlock()
		if p.ws.Write(context.Background(), websocket.MessageBinary, chunk) != nil {
			return
		}
	}
}

// voiceSound is a sound with a pitch, as voices have.
func voiceSound(d time.Duration) []byte {
	out := make([]byte, 0, pcmBytes(d))
	for i := range pcmBytes(d) / 2 {
		at, v := float64(i)/voice.Rate, 0.0
		for h := 1.0; h <= 12; h++ {
			v += math.Sin(2*math.Pi*130*h*at) / h
		}
		s := int16(v * 4000 * (0.35 + 0.65*math.Abs(math.Sin(9.4*at))))
		out = append(out, byte(s), byte(s>>8))
	}
	return out
}

// talk says something that takes d, then is quiet.
func (p *stepsPage) talk(d time.Duration) { p.sound(voiceSound(d)) }

func (p *stepsPage) sound(pcm []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queue = append(p.queue, pcm...)
}

// heard is where the stream of speech has got to, in ms.
func (p *stepsPage) heard() int64 {
	p.speechMu.Lock()
	defer p.speechMu.Unlock()
	if len(p.speech) == 0 {
		return 0
	}
	last := p.speech[len(p.speech)-1]
	return last[0] + last[1]
}

func (p *stepsPage) caption(who string) string {
	text := ""
	for _, ev := range p.events("caption") {
		if ev["who"] == who {
			text, _ = ev["text"].(string)
		}
	}
	return text
}

// rows are the call's rows in the request log, by client app.
func (g *stepsRig) rows(t *testing.T, want int) map[string][]*store.UsageEvent {
	t.Helper()
	call := g.row(t)
	var out map[string][]*store.UsageEvent
	pipeWait(t, "the call's rows", func() bool {
		events, _, err := g.h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 100, IncludeInternal: true, VoiceCallID: call.ID})
		if err != nil {
			t.Fatal(err)
		}
		out = map[string][]*store.UsageEvent{}
		for _, e := range events {
			out[e.ClientApp] = append(out[e.ClientApp], e)
		}
		return len(events) >= want
	})
	return out
}

func costOf(rows []*store.UsageEvent) (nano int64) {
	for _, r := range rows {
		nano += r.CostNano
	}
	return nano
}

// pipeWait is voiceWait with patience for a busy machine: one answer here is
// many requests, each with writes to the disk.
func pipeWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (p *stepsPage) wait(kind string) map[string]any {
	p.t.Helper()
	pipeWait(p.t, "event "+kind, func() bool { return len(p.events(kind)) > 0 })
	return p.events(kind)[0]
}
