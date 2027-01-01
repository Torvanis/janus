package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Dictation is one utterance being written down while it is said, by a model
// that takes speech as it comes. A socket serves one utterance. Adding a
// provider means another dialect.
type Dictation struct {
	ws      *websocket.Conn
	dialect dialect
	cancel  context.CancelFunc
	ctx     context.Context

	mu   sync.Mutex // one write at a time, in order
	sent time.Duration
	// settle runs out when the model has written all it heard before Flush,
	// for a dialect that does not say so.
	settle chan struct{}
	over   chan Dictated // the end, when the provider will not say it
}

// Dictated is what became of an utterance so far.
type Dictated struct {
	// Text is all of it, not only what is new.
	Text string
	// Settled says that Text holds all that was sent before the last Flush.
	Settled bool
	// Done marks the final text.
	Done bool
	// Err ends it without one.
	Err error
	// The provider's own counts, when it reports any.
	TokensIn, TokensOut int64
	Seconds             float64
}

// DictationKind names how a provider wants to be sent speech.
type DictationKind string

// Kinds.
const (
	// DictationOpenAI is OpenAI's transcription session.
	DictationOpenAI DictationKind = "openai"
	// DictationVLLM is vLLM's realtime endpoint. Several event names are
	// OpenAI's and mean something else.
	DictationVLLM DictationKind = "vllm"
)

// DictationFor says how a speech-to-text model takes live speech, by the
// address of its provider and its name there. live is false for a model that
// is known, or looks, to take whole clips only.
func DictationFor(baseURL, native string) (kind DictationKind, live bool) {
	n := strings.ToLower(native[strings.LastIndex(native, "/")+1:])
	u, _ := url.Parse(baseURL)
	if strings.HasPrefix(n, "gpt-") || (u != nil && (strings.HasSuffix(u.Hostname(), "openai.com") || strings.HasSuffix(u.Hostname(), "openai.azure.com"))) {
		return DictationOpenAI, strings.Contains(n, "live-transcribe") || strings.Contains(n, "realtime-whisper")
	}
	return DictationVLLM, strings.Contains(n, "realtime") || strings.Contains(n, "streaming")
}

type dialect interface {
	// path is the endpoint, with its version.
	path(model string) string
	open(model string) []map[string]any
	audio(pcm []byte) []byte
	// flush makes the model write down all it has heard, without ending the
	// utterance. tells is false when it does not say that it has.
	flush() (raw []byte, tells bool)
	// finish ends the utterance. It returns nil when nothing is left to be
	// asked for; over is then set when no answer is outstanding either.
	finish() (ev map[string]any, over *Dictated)
	// read takes one event; ok is false for one that says nothing.
	read(raw []byte) (d Dictated, ok bool)
}

// Dictate opens a socket for one utterance. tell gets the text as it grows
// and is called from one goroutine, last with Done or Err.
func Dictate(ctx context.Context, kind DictationKind, client *http.Client, join func(path string) string, header http.Header, model string, tell func(Dictated)) (*Dictation, error) {
	d := &Dictation{dialect: &vllmDialect{rate: NewResampler(Rate, 16000)}, settle: make(chan struct{}, 1), over: make(chan Dictated, 1)}
	if kind == DictationOpenAI {
		d.dialect = &openAIDialect{}
	}
	ws, resp, err := Dial(ctx, client, join(d.dialect.path(model)), header)
	if err != nil {
		if resp != nil {
			return nil, &DictationRefused{Status: resp.StatusCode}
		}
		return nil, err
	}
	d.ws = ws
	d.ctx, d.cancel = context.WithCancel(context.WithoutCancel(ctx))
	for _, ev := range d.dialect.open(model) {
		if err := d.write(Encode(ev)); err != nil {
			d.Close()
			return nil, err
		}
	}
	go d.listen(tell)
	return d, nil
}

// DictationRefused is a provider that does not open the socket.
type DictationRefused struct{ Status int }

func (e *DictationRefused) Error() string {
	return "the provider refused live transcription (HTTP " + http.StatusText(e.Status) + ")"
}

func (d *Dictation) write(raw []byte) error {
	wait, cancel := context.WithTimeout(d.ctx, 10*time.Second)
	defer cancel()
	return d.ws.Write(wait, websocket.MessageText, raw)
}

// Hear sends more of the utterance, 24 kHz mono PCM16.
func (d *Dictation) Hear(pcm []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	raw := d.dialect.audio(pcm)
	if raw == nil {
		return nil
	}
	d.sent += time.Duration(len(pcm)/2) * time.Second / Rate
	return d.write(raw)
}

// Flush asks for the text of all that was sent so far. The speaker paused and
// may go on: the utterance stays open, and more can be sent to Hear.
func (d *Dictation) Flush() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	raw, tells := d.dialect.flush()
	if err := d.write(raw); err != nil {
		return err
	}
	if !tells {
		select {
		case d.settle <- struct{}{}:
		default:
		}
	}
	return nil
}

// Finish says that the utterance is over; the final text follows.
func (d *Dictation) Finish() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ev, over := d.dialect.finish()
	if over != nil {
		select {
		case d.over <- *over:
		default:
		}
	}
	if ev == nil {
		return nil
	}
	return d.write(Encode(ev))
}

// Sent is how much speech went to the provider.
func (d *Dictation) Sent() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sent
}

// Close lets go of the socket; nothing more is told.
func (d *Dictation) Close() {
	d.cancel()
	_ = d.ws.CloseNow()
}

// A model that was flushed writes what is left of its text in one go. It has
// when nothing came for settledAfter, or settledSoon behind the end of a
// sentence, or nothing at all for settledAnyway.
const (
	settledAfter  = 90 * time.Millisecond
	settledSoon   = 40 * time.Millisecond
	settledAnyway = 500 * time.Millisecond
)

func (d *Dictation) listen(tell func(Dictated)) {
	type event struct {
		raw []byte
		err error
	}
	events := make(chan event)
	go func() {
		for {
			_, raw, err := d.ws.Read(d.ctx)
			select {
			case events <- event{raw, err}:
			case <-d.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	settled := time.NewTimer(time.Hour)
	defer settled.Stop()
	settling, more := false, false // more: text came since
	var last Dictated
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-d.settle:
			settling, more = true, false
			settled.Reset(settledAnyway)
		case end := <-d.over:
			tell(end)
			d.Close()
			return
		case <-settled.C:
			if settling {
				settling = false
				tell(Dictated{Text: last.Text, Settled: true})
			}
		case ev := <-events:
			if ev.err != nil {
				if d.ctx.Err() == nil {
					tell(Dictated{Err: errors.New("the connection to the speech-to-text model was lost")})
				}
				return
			}
			got, ok := d.dialect.read(ev.raw)
			if ok {
				last, more = got, true
			}
			switch ends := more && EndsMarked(last.Text); {
			case !settling:
			case !ends:
				settled.Reset(settledAfter) // an empty piece is a sign of work, too
			case ok:
				settled.Reset(settledSoon)
			}
			if !ok {
				continue
			}
			tell(got)
			if got.Done || got.Err != nil {
				d.Close()
				return
			}
		}
	}
}

// --- OpenAI ---------------------------------------------------------------------

// openAIDialect: https://developers.openai.com/api/docs/guides/realtime-transcription.
// The model is named in the session, not in the address, and Janus says when
// the utterance ends. Every commit makes an item with a transcript of its own.
type openAIDialect struct {
	mu        sync.Mutex // Flush and Finish come from another goroutine than read
	items     []openAIItem
	pending   int  // commits without an answer yet
	fresh     bool // sound was sent since the last one
	finishing bool
	used      Dictated
}

type openAIItem struct{ id, text string }

func (o *openAIDialect) path(string) string { return "/v1/realtime?intent=transcription" }

func (o *openAIDialect) open(model string) []map[string]any {
	return []map[string]any{{"type": "session.update", "session": map[string]any{"type": "transcription", "audio": map[string]any{"input": map[string]any{
		"format": map[string]any{"type": "audio/pcm", "rate": Rate}, "transcription": map[string]any{"model": model}, "turn_detection": nil}}}}}
}

func (o *openAIDialect) audio(pcm []byte) []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.fresh = true
	return speech("input_audio_buffer.append", pcm)
}

// commit asks for the text of the sound so far. o.mu is held.
func (o *openAIDialect) commit() map[string]any {
	o.pending++
	o.fresh = false
	return map[string]any{"type": "input_audio_buffer.commit"}
}

func (o *openAIDialect) flush() ([]byte, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return Encode(o.commit()), true
}

// finish does not commit nothing: OpenAI answers that with an error, seconds
// later.
func (o *openAIDialect) finish() (map[string]any, *Dictated) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.finishing = true
	switch {
	case o.fresh:
		return o.commit(), nil
	case o.pending > 0:
		return nil, nil
	}
	end := o.used
	end.Text, end.Done = o.text(), true
	return nil, &end
}

// item is the transcript of one commit. o.mu is held.
func (o *openAIDialect) item(id string) *openAIItem {
	for i := range o.items {
		if o.items[i].id == id {
			return &o.items[i]
		}
	}
	o.items = append(o.items, openAIItem{id: id})
	return &o.items[len(o.items)-1]
}

// answered is what is known once a commit has its answer. o.mu is held.
func (o *openAIDialect) answered() Dictated {
	o.pending = max(0, o.pending-1)
	out := o.used
	out.Text, out.Settled, out.Done = o.text(), o.pending == 0, o.pending == 0 && o.finishing
	return out
}

func (o *openAIDialect) text() string {
	var all []string
	for _, i := range o.items {
		if t := strings.TrimSpace(i.text); t != "" {
			all = append(all, t)
		}
	}
	return strings.Join(all, " ")
}

func (o *openAIDialect) read(raw []byte) (Dictated, bool) {
	var ev struct {
		Type       string `json:"type"`
		Item       string `json:"item_id"`
		Delta      string `json:"delta"`
		Transcript string `json:"transcript"`
		Usage      struct {
			Seconds   float64 `json:"seconds"`
			TokensIn  int64   `json:"input_tokens"`
			TokensOut int64   `json:"output_tokens"`
		} `json:"usage"`
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return Dictated{}, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch ev.Type {
	case "conversation.item.input_audio_transcription.delta":
		o.item(ev.Item).text += ev.Delta
		return Dictated{Text: o.text()}, ev.Delta != ""
	case "conversation.item.input_audio_transcription.completed":
		o.item(ev.Item).text = ev.Transcript
		o.used.Seconds += ev.Usage.Seconds
		o.used.TokensIn += ev.Usage.TokensIn
		o.used.TokensOut += ev.Usage.TokensOut
		return o.answered(), true
	case "conversation.item.input_audio_transcription.failed", "error":
		if ev.Error.Code == "input_audio_buffer_commit_empty" {
			return o.answered(), true
		}
		return Dictated{Err: &DictationFailed{Code: firstOf(ev.Error.Code, ev.Error.Type)}}, true
	}
	return Dictated{}, false
}

// DictationFailed is an error the provider reported. Its own words are left
// out: they can quote what was said, or a key.
type DictationFailed struct{ Code string }

func (e *DictationFailed) Error() string {
	return "the speech-to-text model reported an error (" + firstOf(e.Code, "no code") + ")"
}

func firstOf(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// --- vLLM -----------------------------------------------------------------------

// vllmDialect: the realtime endpoint of vLLM. The first commit starts the
// transcription and the one marked final ends the utterance; sound is 16 kHz.
type vllmDialect struct {
	text string
	rate *Resampler
}

func (v *vllmDialect) path(string) string { return "/v1/realtime" }

func (v *vllmDialect) open(model string) []map[string]any {
	return []map[string]any{{"type": "session.update", "model": model}, {"type": "input_audio_buffer.commit"}}
}

func (v *vllmDialect) audio(pcm []byte) []byte {
	out := toPCM(v.rate.Add(fromPCM(pcm)))
	if len(out) == 0 {
		return nil // it refuses an empty one
	}
	return []byte(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(out) + `"}`)
}

// vllmFlush is the silence that follows speech at once instead of in its own
// time. Voxtral writes about half a second behind the sound, so without it the
// last words wait for the end of the utterance; with it they are there in a
// tenth of a second, and the utterance goes on.
const vllmFlush = 1200 * time.Millisecond

func (v *vllmDialect) flush() ([]byte, bool) {
	return v.audio(make([]byte, int(vllmFlush*Rate/time.Second)*2)), false
}

func (v *vllmDialect) finish() (map[string]any, *Dictated) {
	return map[string]any{"type": "input_audio_buffer.commit", "final": true}, nil
}

func (v *vllmDialect) read(raw []byte) (Dictated, bool) {
	var ev struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
		Text  string `json:"text"`
		Code  string `json:"code"`
		Usage struct {
			TokensIn  int64 `json:"prompt_tokens"`
			TokensOut int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return Dictated{}, false
	}
	switch ev.Type {
	case "transcription.delta":
		v.text += ev.Delta
		return Dictated{Text: v.text}, ev.Delta != ""
	case "transcription.done":
		return Dictated{Text: ev.Text, Done: true, TokensIn: ev.Usage.TokensIn, TokensOut: ev.Usage.TokensOut}, true
	case "error":
		return Dictated{Err: &DictationFailed{Code: ev.Code}}, true
	}
	return Dictated{}, false
}
