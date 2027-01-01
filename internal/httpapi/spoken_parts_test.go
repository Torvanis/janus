package httpapi

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// priceSpeaker gives the speech model these price lines and no others.
func (g *stepsRig) priceSpeaker(t *testing.T, lines map[string]any) {
	t.Helper()
	all := map[string]any{usage.LineCharacters: nil}
	for k, v := range lines {
		all[k] = v
	}
	patchModel(t, g.h, g.h.modelNamed(t, "speaker").ID, map[string]any{"price_lines": all})
	g.a.InvalidateConfigCache()
	g.b.InvalidateConfigCache()
}

func (g *stepsRig) used(t *testing.T, metric string) int64 {
	t.Helper()
	_ = g.a.Drain(context.Background())
	n, err := g.h.store.SumMetricSince(context.Background(), "user", g.h.user.ID, "", metric, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A reply that is read aloud, a voice sample and the sentences of a voice call
// are no sound clips that somebody made. A client's own request for speech is.
func TestSpokenPartsUseUpNoSoundClips(t *testing.T) {
	g := newStepsRig(t, false)
	text := strings.Repeat("Rome is the capital of Italy and the largest city of the country. ", 40)
	conv, id := g.reply(t, g.sess, text, nil)
	g.quota(t, store.MetricSoundCount, 1)
	speech := func() int {
		return g.h.do(http.MethodPost, "/v1/audio/speech", map[string]any{"model": "speaker", "input": "Hello there.", "voice": "anna"}).Code
	}
	parts := readAloudParts(text)
	if len(parts) < 5 {
		t.Fatalf("%d parts", len(parts))
	}
	for part := range parts {
		if got := g.read(t, g.sess, conv, id, part); !got.done {
			t.Fatalf("part %d of %d: %v", part, len(parts), got.err)
		}
	}
	if got := g.sample(t, g.sess, g.ref, ""); !got.done {
		t.Fatalf("sample: %v", got.err)
	}
	g.h.streamFrames = answerFrames("Rome is in Italy. It is old.")
	g.e.texts = []string{"Where is Rome?"}
	p := g.call(t, g.urlA, g.sess)
	p.talk(1200 * time.Millisecond)
	pipeWait(t, "speech", func() bool { return p.heard() > 200 })
	p.hangUp()
	if n, minutes := g.used(t, store.MetricSoundCount), g.used(t, store.MetricSoundMinutes); n != 0 || minutes == 0 {
		t.Errorf("%d clips and %d s of sound used, want no clip and the time", n, minutes)
	}
	// The one clip is still there, for a client, and then it is used up. What
	// is read aloud goes on.
	g.grantTo(t, g.h.modelNamed(t, "speaker").ID, store.ModelKindModel, store.GranteeAllUsers, "")
	g.a.InvalidateConfigCache()
	if code := speech(); code != http.StatusOK {
		t.Fatalf("a client's clip: %d", code)
	}
	if n := g.used(t, store.MetricSoundCount); n != 1 {
		t.Errorf("a client's clip counts as %d", n)
	}
	if code := speech(); code != http.StatusTooManyRequests {
		t.Errorf("the second clip of one: %d", code)
	}
	if got := g.read(t, g.sess, conv, id, 0); !got.done {
		t.Errorf("no clips left, and reading aloud stops: %v", got.err)
	}
}

// Every part costs what the speech model's card says, whatever its unit.
func TestSpokenPartsArePricedByTheSpeechModel(t *testing.T) {
	const text = "Rome is the capital of Italy. " // 20 ms of sound a letter
	for name, c := range map[string]struct {
		lines map[string]any
		cost  func(letters int) float64 // nano-dollars of a part
		line  string
	}{
		"characters":             {map[string]any{usage.LineCharacters: 15}, func(n int) float64 { return float64(n) * 15_000 }, usage.LineCharacters},
		"minutes":                {map[string]any{usage.LineAudioMinute: 0.6}, func(n int) float64 { return float64(n) * 200_000 }, usage.LineAudioMinute},
		"seconds":                {map[string]any{usage.LineAudioSecond: 0.01}, func(n int) float64 { return float64(n) * 200_000 }, usage.LineAudioSecond},
		"requests":               {map[string]any{usage.LineRequest: 0.01}, func(int) float64 { return float64(perRequest) }, usage.LineRequest},
		"characters and request": {map[string]any{usage.LineCharacters: 15, usage.LineRequest: 0.01}, func(n int) float64 { return float64(n)*15_000 + float64(perRequest) }, usage.LineCharacters},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStepsRig(t, false)
			g.priceSpeaker(t, c.lines)
			reply := strings.Repeat(text, 20)
			conv, id := g.reply(t, g.sess, reply, nil)
			for part := range 2 {
				if got := g.read(t, g.sess, conv, id, part); !got.done {
					t.Fatalf("part %d: %v", part, got.err)
				}
			}
			var want, got float64
			for _, said := range g.e.spoken() {
				want += c.cost(len([]rune(said)))
			}
			for _, e := range g.h.waitForUsageEvents(2) {
				got += float64(e.CostNano)
				if e.BilledLine != c.line {
					t.Errorf("billed by %q (%s)", e.BilledLine, e.AccountingMode)
				}
			}
			if math.Abs(got-want) > 10 {
				t.Errorf("billed %.0f, want %.0f", got, want)
			}
			// A budget that is used up stops the next part.
			g.quota(t, store.MetricSoundCostUSD, int64(want)+1)
			if got := g.read(t, g.sess, conv, id, 2); got.done || got.err == nil {
				t.Errorf("read on beyond the budget: %d", got.status)
			}
		})
	}
	t.Run("a limit on minutes", func(t *testing.T) {
		g := newStepsRig(t, false)
		conv, id := g.reply(t, g.sess, strings.Repeat(text, 40), nil)
		if got := g.read(t, g.sess, conv, id, 0); !got.done {
			t.Fatal(got.err)
		}
		g.quota(t, store.MetricSoundMinutes, g.used(t, store.MetricSoundMinutes))
		if got := g.read(t, g.sess, conv, id, 1); got.done || got.err == nil {
			t.Errorf("read on beyond the minutes: %d", got.status)
		}
	})
}
