package voice

import (
	"encoding/base64"
	"math"
	"strings"
	"unicode"
)

// Recital cuts one spoken sentence out of what a provider streams for
// Dialogue.Recite: without the silence before it, and ending with it.
type Recital struct {
	letters int // in the sentence
	said    int // letters transcribed so far
	// marked is set when the provider says itself where an answer ends.
	marked bool
	heard  bool
	part   []byte // less than a frame
	quiet  []byte // silence since the last sound
	still  int    // how much of it came after the last words
}

const (
	// reciteFrame is 20 ms of speech, the step in which silence is told
	// from sound, and recitePad the silence kept on both sides of it.
	reciteFrame = 960
	recitePad   = 5 * reciteFrame
	// quietLevel is the loudness (of 1) below which nothing is heard.
	quietLevel = 0.005
	// quietOver is how much silence ends the sentence once all its words
	// are transcribed, which happens before they are heard; quietStopped
	// ends it without them.
	quietOver    = 20 * reciteFrame
	quietStopped = 60 * reciteFrame
)

// NewRecital follows the reciting of text.
func NewRecital(text string) *Recital { return &Recital{letters: countLetters(text)} }

func countLetters(s string) (n int) {
	for _, r := range s {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n
}

// Add takes the next provider event. It returns the speech (24 kHz mono
// PCM16) that is to be heard now, and whether the sentence is over.
func (r *Recital) Add(ev Event) (pcm []byte, over bool) {
	r.marked = r.marked || ev.Begins
	for _, t := range ev.Transcripts {
		if t.Speaker == Model {
			r.said += countLetters(t.Text)
			r.still = 0 // they are yet to be heard
		}
	}
	if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(ev.Speech)); err == nil {
		r.part = append(r.part, raw...)
	}
	for len(r.part) >= reciteFrame {
		frame := r.part[:reciteFrame]
		r.part = r.part[reciteFrame:]
		if loudness(frame) <= quietLevel {
			r.quiet = append(r.quiet, frame...)
			r.still += reciteFrame
			if !r.heard && len(r.quiet) > recitePad {
				r.quiet = r.quiet[len(r.quiet)-recitePad:]
			}
			continue
		}
		r.heard = true
		pcm = append(append(pcm, r.quiet...), frame...)
		r.quiet, r.still = nil, 0
	}
	enough := quietStopped
	if r.said >= r.letters {
		enough = quietOver
	}
	switch {
	case ev.Type == "response.done" && !r.heard:
		return nil, true
	case ev.Type == "response.done", r.heard && !r.marked && r.still >= enough:
		return append(pcm, r.quiet[:min(len(r.quiet), recitePad)]...), true
	}
	return pcm, false
}

// Heard reports whether anything was said.
func (r *Recital) Heard() bool { return r.heard }

func loudness(pcm []byte) float64 {
	sum := 0.0
	for i := 0; i+1 < len(pcm); i += 2 {
		v := float64(int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8)) //nolint:gosec // the two halves of a sample
		sum += v * v
	}
	return math.Sqrt(sum/float64(len(pcm)/2)) / 32768
}
