//go:build !fips

package chatgpt

import (
	"encoding/binary"
	"sync"
)

// microphone turns the caller's speech, which comes in pieces of any size at
// any pace, into one frame every 20 ms.
type microphone struct {
	mu      sync.Mutex
	waiting []int16 // 24 kHz mono
	flowing bool
	last    int16
}

const (
	frameSize = 480 // 20 ms at 24 kHz
	// cushion is what has to be there before speech flows again after a
	// gap, so that the next late piece does not cut a word.
	cushion = 3 * frameSize
	// late is how far behind speech may be before pauses are left out to
	// catch up: a connection that stalled would otherwise stay late.
	late = 10 * frameSize
	// longest is the most that waits (30 s); the oldest goes first.
	longest = 30 * 24_000
	// quiet is the peak below which a frame is a pause.
	quiet = 300
)

func (m *microphone) push(pcm []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i+1 < len(pcm); i += 2 {
		m.waiting = append(m.waiting, int16(binary.LittleEndian.Uint16(pcm[i:]))) //nolint:gosec // the bits of a sample
	}
	if over := len(m.waiting) - longest; over > 0 {
		m.waiting = append([]int16(nil), m.waiting[over:]...)
	}
}

// frame writes the next 20 ms to out as 48 kHz PCM16, silence when there is
// no speech.
func (m *microphone) frame(out []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.waiting) > late && pause(m.waiting[:frameSize]) {
		m.waiting = m.waiting[frameSize:]
	}
	if len(m.waiting) >= cushion {
		m.flowing = true
	}
	if len(m.waiting) < frameSize {
		m.flowing = false
	}
	for i := range frameSize {
		s := int16(0)
		if m.flowing {
			s = m.waiting[i]
		}
		between := int16((int(m.last) + int(s)) / 2)              //nolint:gosec // the mean of two samples
		binary.LittleEndian.PutUint16(out[4*i:], uint16(between)) //nolint:gosec // the bits of a sample
		binary.LittleEndian.PutUint16(out[4*i+2:], uint16(s))     //nolint:gosec // the bits of a sample
		m.last = s
	}
	if m.flowing {
		m.waiting = m.waiting[frameSize:]
	}
}

func pause(frame []int16) bool {
	for _, s := range frame {
		if s > quiet || s < -quiet {
			return false
		}
	}
	return true
}
