package voice

import (
	"time"
	"unicode"
	"unicode/utf8"
)

// Window is one speaker's words as they arrive, read for checking. Providers
// send fragments that can split a word, so text is given out only up to the
// last finished word, unless the utterance ended or the speaker paused.
type Window struct {
	text    []byte
	base    int // offset of text[0] in everything said
	checked int // offset up to which text was given out
	last    time.Time
}

const (
	windowKeep = 16 << 10
	// windowUnbroken is how much text without a word break is given out
	// anyway (languages written without spaces).
	windowUnbroken = 48
)

// Add appends a fragment.
func (w *Window) Add(s string, now time.Time) {
	if s == "" {
		return
	}
	w.text = append(w.text, s...)
	w.last = now
}

// Length is how much was said.
func (w *Window) Length() int { return w.base + len(w.text) }

// End closes the utterance.
func (w *Window) End() {
	if n := len(w.text); n > 0 && w.text[n-1] != '\n' {
		w.text = append(w.text, '\n')
	}
}

// Quiet reports that nothing was said for d but words are waiting.
func (w *Window) Quiet(now time.Time, d time.Duration) bool {
	return w.base+len(w.text) > w.checked && now.Sub(w.last) >= d
}

// Paused reports that nothing was said for d.
func (w *Window) Paused(now time.Time, d time.Duration) bool { return now.Sub(w.last) >= d }

// Next returns the text said so far (its recent part), where in it the part
// not given out before begins, and its offset in everything said. all gives
// out an unfinished word too. ok is false when there is nothing new.
func (w *Window) Next(all bool) (text string, from, base int, ok bool) {
	from = max(0, w.checked-w.base)
	end := len(w.text)
	if !all {
		if b := lastBreak(w.text, from); b > from || end-from < windowUnbroken {
			end = b
		}
	}
	if end <= from {
		return "", 0, 0, false
	}
	text, base = string(w.text[:end]), w.base
	w.checked = w.base + end
	w.trim()
	return text, from, base, true
}

// lastBreak is the end of the last finished word after from (from when the
// text there is one unfinished word).
func lastBreak(text []byte, from int) int {
	i := len(text)
	for i > from {
		r, n := utf8.DecodeLastRune(text[:i])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != utf8.RuneError {
			return i
		}
		i -= n
	}
	return from
}

// trim forgets text long since checked.
func (w *Window) trim() {
	drop := len(w.text) - windowKeep
	if drop <= 0 || w.base+drop >= w.checked {
		return
	}
	for drop < len(w.text) && !utf8.RuneStart(w.text[drop]) {
		drop++
	}
	w.text = append([]byte(nil), w.text[drop:]...)
	w.base += drop
}
