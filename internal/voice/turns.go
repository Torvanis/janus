package voice

import (
	"math"
	"time"
)

// Turns finds speech in a caller's microphone: when somebody begins to talk
// and how long they have been quiet since. It is arithmetic on the samples,
// without a model or a native library.
//
// A frame counts as speech when it is clearly louder than the room, and speech
// only begins with voiced sound: a voice repeats itself 70 to 400 times a
// second, which a fan, a keyboard or a door does not. The room's own loudness
// is the quietest moment of the last seconds, because even fast speech pauses
// between words. Somebody else in the room is told from the person by being
// much less loud; a second person at the same distance is speech to it.
type Turns struct {
	rest  []byte // of a frame
	hp    float64
	prev  float64
	lp    [2]float64
	past  []float64 // the last 40 ms at 8 kHz, to look for a voice in
	lows  []float64 // the quietest frame of each past half second
	low   float64
	count int

	frames   int64 // heard so far
	recent   uint32
	near     float64 // dB: how loud the person is
	voicedAt int64   // the last frame with a voice in it
	loudAt   int64   // the last frame of speech
	soundAt  int64   // the last frame louder than the room
	burstAt  int64   // the first of the ones close to it
	talking  bool
	voiced   int
}

const (
	turnFrame = 20 * time.Millisecond
	// frameBytes is one frame of 24 kHz mono PCM16.
	frameBytes = 960
	// PreRoll is how much before the first sure sign of speech belongs to
	// it: many words begin with a consonant that has no voice.
	PreRoll = 300 * time.Millisecond
	// LongestLead is the most that can belong to speech before it was sure.
	LongestLead = 1500 * time.Millisecond
	// turnGap is the silence that parts a sound from the speech after it.
	// "Stop, please": the pause after the first word is part of it.
	turnGap = 400 * time.Millisecond
	// turnHang is how long after the last loud frame speech still goes on:
	// the closing of a "p" or "t" is silent.
	turnHang = 200 * time.Millisecond

	quietest = -58.0 // dB of full scale: nothing below it is sound
	// faint is what speech has at least to begin: browsers bring the person
	// at the microphone to about -20 dB. distant is how far below the
	// person others are who talk in the same room, and fading how much of
	// the memory of the person's loudness goes in a second.
	faint      = -50.0
	distant    = 22.0
	fading     = 0.15
	louder     = 9.0 // dB over the room to begin
	stillLoud  = 6.0 // dB over the room to go on
	voicedness = 0.6 // of 1, how much a frame repeats itself
)

// Moment is what one frame changed.
type Moment int

// Moments.
const (
	Nothing Moment = iota
	// Began: somebody is talking.
	Began
	// Paused: they stopped, a moment ago.
	Paused
)

// Hear takes microphone sound, 24 kHz mono PCM16, and calls at for every
// moment in it.
func (t *Turns) Hear(pcm []byte, at func(Moment)) {
	t.rest = append(t.rest, pcm...)
	for len(t.rest) >= frameBytes {
		m := t.frame(t.rest[:frameBytes])
		t.rest = t.rest[frameBytes:]
		if m != Nothing {
			at(m)
		}
	}
	t.rest = append([]byte(nil), t.rest...)
}

// Talking reports whether somebody is.
func (t *Turns) Talking() bool { return t.talking }

// Quiet is how long nobody has talked.
func (t *Turns) Quiet() time.Duration {
	if t.talking && t.frames-t.loudAt <= 1 {
		return 0
	}
	return time.Duration(t.frames-t.loudAt) * turnFrame
}

// Voiced is how much of what was said since Began had a voice in it.
func (t *Turns) Voiced() time.Duration { return time.Duration(t.voiced) * turnFrame }

// Heard is how much sound was looked at.
func (t *Turns) Heard() time.Duration { return time.Duration(t.frames) * turnFrame }

// Lead is how much of the sound before now belongs to speech that just began.
// A short first word ("Stop") has too little voice to be sure of; it is the
// next one that tells.
func (t *Turns) Lead() time.Duration {
	return min(LongestLead, max(PreRoll, time.Duration(t.frames-t.burstAt)*turnFrame+PreRoll/2))
}

func (t *Turns) frame(b []byte) Moment {
	t.frames++
	// The rumble below a voice is taken out, and three samples made one:
	// what is left up to 4 kHz is where voices are.
	sum, n := 0.0, 0
	low := make([]float64, 0, frameBytes/6)
	acc := 0.0
	for i := 0; i+1 < len(b); i += 2 {
		x := float64(int16(uint16(b[i])|uint16(b[i+1])<<8)) / 32768 //nolint:gosec // two's complement
		t.hp = 0.965 * (t.hp + x - t.prev)
		t.prev = x
		acc += t.hp
		if n++; n%3 == 0 {
			y := acc / 3
			sum += y * y
			// The pitch shows best without the overtones that make vowels.
			t.lp[0] += 0.45 * (y - t.lp[0])
			t.lp[1] += 0.45 * (t.lp[0] - t.lp[1])
			low = append(low, t.lp[1])
			acc = 0
		}
	}
	db := -100.0
	if sum > 0 {
		db = 10 * math.Log10(sum/float64(len(low)))
	}
	t.past = append(t.past, low...)
	if old := len(t.past) - 320; old > 0 {
		t.past = append([]float64(nil), t.past[old:]...)
	}
	room := t.room(db)
	loud := db > quietest && db > room+louder
	if t.near == 0 {
		t.near = faint
	}
	t.near = max(faint, t.near-fading*turnFrame.Seconds())
	voiced := loud && periodic(t.past) >= voicedness
	mine := db > faint && db > t.near-distant
	if db > quietest && db > room+stillLoud {
		if t.frames-t.soundAt > int64(turnGap/turnFrame) || t.burstAt == 0 {
			t.burstAt = t.frames
		}
		t.soundAt = t.frames
	}
	if voiced {
		t.voicedAt = t.frames
	}
	t.recent = t.recent<<1 | bit(voiced && (t.talking || mine))

	if !t.talking {
		const need, of = 4, 10 // 80 ms of the last 200: "Stop!" has no more
		if ones(t.recent, of) < need {
			return Nothing
		}
		t.talking, t.loudAt, t.voiced = true, t.frames, need
		return Began
	}
	if voiced {
		t.voiced++
		if db > t.near {
			t.near += 0.3 * (db - t.near)
		}
	}
	// Sound without a voice belongs to speech only near one that has it.
	if mine && db > room+stillLoud && t.frames-t.voicedAt <= int64(turnHang/turnFrame) {
		t.loudAt = t.frames
	}
	if t.frames-t.loudAt >= int64(turnHang/turnFrame) {
		t.talking, t.recent = false, 0
		return Paused
	}
	return Nothing
}

// room is how loud it is when nobody talks: the quietest frame of about the
// last four seconds.
func (t *Turns) room(db float64) float64 {
	db = max(db, -80)
	if t.count == 0 {
		t.low = db
	}
	t.low = min(t.low, db)
	if t.count++; t.count >= 25 {
		t.lows = append(t.lows, t.low)
		if len(t.lows) > 8 {
			t.lows = t.lows[1:]
		}
		t.count = 0
	}
	low := t.low
	for _, l := range t.lows {
		low = min(low, l)
	}
	// Speech from the very first moment on has shown no quiet yet. The first
	// two seconds may hold nothing else.
	if len(t.lows) < 4 {
		low = min(low, -50)
	}
	return low
}

// periodic is how well 40 ms of 8 kHz sound match themselves a moment later,
// for the moments a human voice repeats in (70 to 400 Hz).
func periodic(x []float64) float64 {
	if len(x) < 320 {
		return 0
	}
	const span = 200
	best := 0.0
	var e0 float64
	for _, v := range x[:span] {
		e0 += v * v
	}
	for lag := 20; lag <= 114; lag++ {
		var c, e float64
		for i, v := range x[:span] {
			w := x[i+lag]
			c += v * w
			e += w * w
		}
		if c > 0 && e0 > 0 && e > 0 {
			best = max(best, c/math.Sqrt(e0*e))
		}
	}
	return best
}

func bit(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

func ones(bits uint32, of int) (n int) {
	for i := range of {
		n += int(bits >> i & 1)
	}
	return n
}
