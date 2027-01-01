package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// Read aloud with engines that want more, or give less, than others.

// Without a voice made of steps, an engine that wants a voice by name gets the
// first of its list. It is asked for the list once.
func TestReadAloudAsksForAVoiceTheEngineLists(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, "Rome is in Italy.", nil)
	g.admin(t, func(doc map[string]any) { doc["voice_steps"], doc["voice_model"] = []any{}, "" })
	g.grantTo(t, g.h.modelNamed(t, "speaker").ID, store.ModelKindModel, store.GranteeAllUsers, "")
	g.a.InvalidateConfigCache()
	g.e.set(func() { g.e.needsVoice, g.e.lists = true, 0 })
	for range 2 {
		if got := g.read(t, g.sess, conv, id, 0); !got.done || len(got.pcm) == 0 {
			t.Errorf("%d %v", got.status, got.err)
		}
	}
	g.e.mu.Lock()
	defer g.e.mu.Unlock()
	if !slices.Equal(g.e.voices, []string{"anna", "anna"}) || g.e.lists != 1 {
		t.Errorf("asked for the voices %q, and %d times for the list", g.e.voices, g.e.lists)
	}
}

// Groq wants a voice too, and has no list to ask for.
func TestSpeechVoicesOfGroq(t *testing.T) {
	g := newStepsRig(t, false)
	for name, want := range map[string]string{"canopylabs/orpheus-v1-english": "autumn", "canopylabs/orpheus-arabic-saudi": "abdullah"} {
		g.speaker(t, name, "openai_compatible", "https://api.groq.com/openai/v1", true)
		if got := g.a.spokenVoice(context.Background(), store.ChatVoiceSteps{Speak: name}); got != want {
			t.Errorf("%s is asked for the voice %q, want %q", name, got, want)
		}
	}
}

// A part the voice has no sound for is asked for once and told as such, so that
// the page can go on behind it.
func TestReadAloudTellsAPartWithoutSound(t *testing.T) {
	g := newStepsRig(t, false)
	conv, id := g.reply(t, g.sess, "你好你好你好。\n\nRome is in Italy.", nil)
	g.e.speak = func(w http.ResponseWriter, r *http.Request, text string) bool {
		return strings.Contains(text, "你") && emptySound(w, r)
	}
	for part, silent := range []bool{true, false} {
		rec := g.h.doAsSession(g.sess, http.MethodPost, speechPath(conv, id), map[string]any{"part": part})
		if got := readLines(t, rec); !got.done || got.err != nil || got.parts != 2 || strings.Contains(rec.Body.String(), `"silent":true`) != silent {
			t.Errorf("part %d: %.300s", part, rec.Body.String())
		}
	}
	if said := g.e.spoken(); len(said) != 2 {
		t.Errorf("asked for %q", said)
	}
	// A sample is all there is: no sound is an error.
	g.e.set(func() { g.e.speak = speaks(emptySound) })
	if got := g.sample(t, g.sess, g.ref, "ben"); got.done || got.err == nil {
		t.Errorf("a sample without sound: %d %v", got.status, got.err)
	}
}

// The parts are short enough for an engine that takes 200 letters, and for one
// that sends its speech in one piece: Chinese says more in as many letters.
func TestReadAloudPartsFitEveryEngine(t *testing.T) {
	for name, text := range map[string]string{
		"English":          strings.Repeat("Rome is the capital of Italy and the largest city of the country. ", 12),
		"long sentences":   strings.Repeat("Rome is the capital of Italy and it is the largest city of the whole country by far ", 12),
		"short, then long": strings.Repeat("Yes.\n\n"+strings.Repeat("Rome is the capital of Italy, ", 9)+"\n\n", 4),
		"Chinese":          strings.Repeat("罗马是意大利的首都，也是该国最大的城市。", 30),
		"Japanese":         strings.Repeat("ローマはイタリアの首都であり、国内最大の都市でもあります", 30),
		"Thai":             strings.Repeat("กรุงโรมเป็นเมืองหลวงของประเทศอิตาลี", 30),
	} {
		parts, letters := readAloudParts(text), 0
		for i, p := range parts {
			n := len([]rune(p))
			letters += len([]rune(strings.ReplaceAll(p, " ", "")))
			if n > 200 || (name == "Chinese" || name == "Japanese") && n > 70 {
				t.Errorf("%s: part %d has %d letters", name, i, n)
			}
		}
		if want := len([]rune(strings.Join(strings.Fields(text), ""))); letters < want {
			t.Errorf("%s: %d of %d letters are read", name, letters, want)
		}
	}
}
