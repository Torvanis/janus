package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/voice"
)

// Voice in Chat while a troubleshooting session records requests and answers.

// record starts a troubleshooting session that keeps bodies.
func (g *stepsRig) record(t *testing.T) {
	t.Helper()
	cfg := store.TroubleshootingConfig{Retention: store.TroubleshootingRetention{MaxCount: 100}, CaptureRequestBody: true, CaptureResponseBody: true}
	if err := cfg.Validate(false); err != nil {
		t.Fatal(err)
	}
	if _, err := g.h.store.CreateTroubleshootingSession(context.Background(), cfg, time.Now().UTC().Add(time.Hour), "admin"); err != nil {
		t.Fatal(err)
	}
	g.a.InvalidateConfigCache()
}

// recorded waits for n recordings of an endpoint and returns their bodies.
func (g *stepsRig) recorded(t *testing.T, path string, n int) (bodies [][2]string) {
	t.Helper()
	ctx := context.Background()
	pipeWait(t, "the recordings of "+path, func() bool {
		all, _, err := g.h.store.ListTroubleshootingCaptures(ctx, store.TroubleshootingCaptureFilter{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		bodies = nil
		for _, c := range all {
			if c.EndpointPath != path {
				continue
			}
			full, err := g.h.store.TroubleshootingCaptureByEvent(ctx, c.UsageEventID)
			if err != nil {
				t.Fatal(err)
			}
			req, resp, err := g.a.recorder().Bodies(ctx, full)
			if err != nil {
				t.Fatal(err)
			}
			bodies = append(bodies, [2]string{string(req), string(resp)})
		}
		return len(bodies) >= n
	})
	return bodies
}

// "Transcripts are saved, audio never": the recording keeps the words of calls,
// samples and Read aloud, says that sound was left out, and has none of it. What
// a client sends to the API itself is recorded as it is.
func TestVoiceSoundIsLeftOutOfRecordings(t *testing.T) {
	g := newStepsRig(t, false)
	g.record(t)
	g.h.streamFrames = answerFrames("Rome is in Italy.")
	g.e.texts = []string{"Where is Rome?"}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "speech", func() bool { return p.heard() > 0 })
	p.hangUp()
	if got := g.sample(t, g.sess, g.ref, "ben"); !got.done {
		t.Fatalf("sample: %v", got.err)
	}
	conv, id := g.reply(t, g.sess, "Paris is in France.", nil)
	if got := g.read(t, g.sess, conv, id, 0); !got.done {
		t.Fatalf("Read aloud: %v", got.err)
	}
	const left = "The sound was left out of this recording"
	for _, b := range g.recorded(t, "/v1/audio/transcriptions", 1) {
		if !strings.Contains(b[0], left) || strings.Contains(b[0], "RIFF") || len(b[0]) > 300 || !strings.Contains(b[1], "Where is Rome?") {
			t.Errorf("a clip: %d bytes of request %.200q, answer %.200q", len(b[0]), b[0], b[1])
		}
	}
	words := ""
	for _, b := range g.recorded(t, "/v1/audio/speech", 3) {
		words += b[0]
		if !strings.Contains(b[1], left) || strings.Contains(b[1], "RIFF") || len(b[1]) > 300 {
			t.Errorf("speech: %d bytes of answer %.200q", len(b[1]), b[1])
		}
	}
	for _, want := range []string{"Rome is in Italy.", "Paris is in France.", voiceSampleText} {
		if !strings.Contains(words, want) {
			t.Errorf("the text %q is missing in %q", want, words)
		}
	}
	// An error of the engine is what such a session is for.
	g.e.set(func() { g.e.speak = speaks(failsWith(http.StatusConflict)) })
	g.read(t, g.sess, conv, id, 0)
	if all := g.recorded(t, "/v1/audio/speech", 4); !slices.ContainsFunc(all, func(b [2]string) bool { return strings.Contains(b[1], `"error"`) }) {
		t.Errorf("the engine's error was left out: %.300q", all)
	}
	// A client's own request.
	g.e.set(func() { g.e.speak = nil })
	g.grantTo(t, g.h.modelNamed(t, "speaker").ID, store.ModelKindModel, store.GranteeAllUsers, "")
	g.a.InvalidateConfigCache()
	if rec := g.h.do(http.MethodPost, "/v1/audio/speech", map[string]any{"model": "speaker", "input": "Hi", "voice": "anna"}); rec.Code != http.StatusOK {
		t.Fatalf("speech by the API: %d %s", rec.Code, rec.Body.String())
	}
	if all := g.recorded(t, "/v1/audio/speech", 5); !slices.ContainsFunc(all, func(b [2]string) bool { return strings.HasPrefix(b[1], "RIFF") }) {
		t.Error("a direct request to the API is not recorded as it was")
	}
}

// A sentence that breaks off is told while a session records, too.
func TestVoiceStepsSayWhenSpeechBreaksOffWhileRecorded(t *testing.T) {
	g := newStepsRig(t, false)
	g.record(t)
	g.h.streamFrames = answerFrames("Rome is in Italy. It is an old city.")
	g.e.texts = []string{"Where is Rome?"}
	g.e.speak = func(w http.ResponseWriter, _ *http.Request, text string) bool {
		if text != "Rome is in Italy." {
			return false
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(voice.WAV(bytes.Repeat([]byte{8}, 48*400))[:44+48*20])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "the next sentence", func() bool { return strings.HasSuffix(p.caption("voice"), "It is an old city.") })
	p.hangUp()
	n := p.events("notice")
	if len(n) != 1 {
		t.Fatalf("told %v", n)
	}
	if text, _ := n[0]["text"].(string); !strings.Contains(text, "Part of this answer could not be read aloud") {
		t.Errorf("told %q", text)
	}
}
