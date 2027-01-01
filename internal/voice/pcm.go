package voice

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/hajimehoshi/go-mp3"
)

// Rate is what calls sound in: 24 kHz mono PCM16.
const Rate = 24000

// ErrNoSound is an answer without any sound in it.
var ErrNoSound = errors.New("the answer holds no sound")

// SpeechReader reads the answer of a text-to-speech model as 24 kHz mono
// PCM16, while it still comes. Models answer in the format they like, whatever
// was asked for, so the bytes decide: a WAV or MP3 says what it is and in
// which rate; anything else is taken for bare PCM16 of the rate the headers
// name, 24 kHz when they name none.
func SpeechReader(body io.Reader, header http.Header) (io.Reader, error) {
	br := bufio.NewReaderSize(body, 32<<10)
	head, err := br.Peek(12)
	if len(head) < 2 {
		if err == nil || errors.Is(err, io.EOF) {
			err = ErrNoSound
		}
		return nil, err
	}
	switch {
	case string(head[:min(4, len(head))]) == "RIFF":
		return wavReader(br)
	case bytes.HasPrefix(head, []byte("ID3")), head[0] == 0xFF && head[1]&0xE6 == 0xE2 && !strings.Contains(header.Get("Content-Type"), "pcm"):
		d, err := mp3.NewDecoder(br)
		if err != nil {
			return nil, fmt.Errorf("read MP3: %w", err)
		}
		return toCallRate(d, d.SampleRate(), 2, 16, false) // the decoder always gives two channels
	case bytes.HasPrefix(head, []byte("OggS")), bytes.HasPrefix(head, []byte("fLaC")), len(head) >= 8 && string(head[4:8]) == "ftyp", head[0] == 0xFF && head[1]&0xF6 == 0xF0:
		return nil, errors.New("the answer is in a sound format Janus cannot play in a call; WAV, PCM and MP3 work")
	case head[0] == '{', bytes.HasPrefix(bytes.ToLower(head), []byte("<!doc")), bytes.HasPrefix(bytes.ToLower(head), []byte("<html")):
		return nil, errors.New("the answer is text, not sound")
	}
	rate, channels := rawFormat(header)
	return toCallRate(br, rate, channels, 16, false)
}

// rawFormat reads the rate of bare PCM from the answer's headers.
func rawFormat(h http.Header) (rate, channels int) {
	rate, channels = Rate, 1
	_, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
	set := func(to *int, limit int, values ...string) {
		for _, v := range values {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 && n <= limit {
				*to = n
			}
		}
	}
	set(&rate, 192000, params["rate"], h.Get("X-Sample-Rate"), h.Get("X-Audio-Sample-Rate"))
	set(&channels, 8, params["channels"], h.Get("X-Audio-Channels"))
	return max(rate, 4000), channels
}

// wavReader reads a WAV. Streamed ones do not know their length yet, so the
// lengths in it are not trusted: the sound goes on until the answer ends, or
// until the end of a length that is a real one.
func wavReader(r io.Reader) (io.Reader, error) {
	head := make([]byte, 12)
	if _, err := io.ReadFull(r, head); err != nil || string(head[8:12]) != "WAVE" {
		return nil, errors.New("the answer is not a readable WAV")
	}
	rate, channels, bits, float := 0, 0, 0, false
	for {
		chunk := make([]byte, 8)
		if _, err := io.ReadFull(r, chunk); err != nil {
			return nil, ErrNoSound
		}
		size := binary.LittleEndian.Uint32(chunk[4:])
		if string(chunk[:4]) == "data" {
			break
		}
		if size > 1<<20 {
			return nil, errors.New("the answer is not a readable WAV")
		}
		body := make([]byte, size+size%2)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, ErrNoSound
		}
		if string(chunk[:4]) == "fmt " && size >= 16 {
			kind := binary.LittleEndian.Uint16(body)
			if kind == 0xFFFE && size >= 26 {
				kind = binary.LittleEndian.Uint16(body[24:]) // extensible
			}
			float = kind == 3
			if kind != 1 && kind != 3 {
				return nil, errors.New("the answer is a compressed WAV, which Janus cannot play in a call")
			}
			channels = int(binary.LittleEndian.Uint16(body[2:]))
			rate = int(binary.LittleEndian.Uint32(body[4:]))
			bits = int(binary.LittleEndian.Uint16(body[14:]))
		}
		if string(chunk[:4]) == "data" {
			break
		}
	}
	return toCallRate(r, rate, channels, bits, float)
}

// toCallRate converts samples to what calls sound in.
func toCallRate(r io.Reader, rate, channels, bits int, float bool) (io.Reader, error) {
	ok := bits == 16 || bits == 24 || bits == 32 || (bits == 8 && !float)
	if rate < 4000 || rate > 192000 || channels < 1 || channels > 8 || !ok || (float && bits != 32) {
		//lint:ignore ST1005 the text starts with the product name
		return nil, fmt.Errorf("Janus cannot play this sound in a call (%d Hz, %d channels, %d bits)", rate, channels, bits) //nolint:staticcheck // shown to people
	}
	if rate == Rate && channels == 1 && bits == 16 && !float {
		return &evenReader{r: r}, nil
	}
	return &converter{r: r, channels: channels, bytes: bits / 8, float: float, to: NewResampler(rate, Rate)}, nil
}

// evenReader never cuts a sample in two.
type evenReader struct {
	r    io.Reader
	half []byte
}

func (e *evenReader) Read(p []byte) (int, error) {
	if len(p) < 2 {
		return 0, io.ErrShortBuffer
	}
	n := copy(p, e.half)
	e.half = nil
	for {
		m, err := e.r.Read(p[n : len(p)/2*2])
		n += m
		if n >= 2 || err != nil {
			if n%2 == 1 {
				n--
				e.half = []byte{p[n]}
			}
			return n, err
		}
	}
}

type converter struct {
	r        io.Reader
	channels int
	bytes    int
	float    bool
	to       *Resampler
	in       []byte
	out      []byte
	over     bool
}

func (c *converter) Read(p []byte) (int, error) {
	for len(c.out) == 0 {
		if c.over {
			return 0, io.EOF
		}
		buf := make([]byte, 8<<10)
		n, err := c.r.Read(buf)
		c.in = append(c.in, buf[:n]...)
		frame := c.bytes * c.channels
		whole := len(c.in) / frame * frame
		mono := make([]float64, 0, whole/frame)
		for i := 0; i < whole; i += frame {
			sum := 0.0
			for ch := range c.channels {
				sum += c.sample(c.in[i+ch*c.bytes:])
			}
			mono = append(mono, sum/float64(c.channels))
		}
		c.in = append([]byte(nil), c.in[whole:]...)
		c.out = toPCM(c.to.Add(mono))
		switch {
		case errors.Is(err, io.EOF):
			c.out = append(c.out, toPCM(c.to.End())...)
			c.over = true
		case err != nil:
			return 0, err
		}
	}
	n := copy(p[:len(p)/2*2], c.out)
	c.out = c.out[n:]
	return n, nil
}

func (c *converter) sample(b []byte) float64 {
	switch {
	case c.float:
		v := float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
		if math.IsNaN(v) {
			return 0
		}
		return v
	case c.bytes == 1:
		return (float64(b[0]) - 128) / 128
	case c.bytes == 2:
		return float64(int16(binary.LittleEndian.Uint16(b))) / (1 << 15) //nolint:gosec // two's complement
	case c.bytes == 3:
		return float64(int32(uint32(b[0])<<8|uint32(b[1])<<16|uint32(b[2])<<24)) / (1 << 31) //nolint:gosec // two's complement
	}
	return float64(int32(binary.LittleEndian.Uint32(b))) / (1 << 31) //nolint:gosec // two's complement
}

func toPCM(x []float64) []byte {
	out := make([]byte, 0, 2*len(x))
	for _, v := range x {
		v = math.Round(max(-1, min(1, v)) * 32767)
		out = binary.LittleEndian.AppendUint16(out, uint16(int16(v))) //nolint:gosec // in range
	}
	return out
}

func fromPCM(b []byte) []float64 {
	out := make([]float64, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		out = append(out, float64(int16(binary.LittleEndian.Uint16(b[i:])))/32768) //nolint:gosec // two's complement
	}
	return out
}

// Resampler changes the rate of sound that comes in pieces: a windowed sinc,
// which also takes out what the lower rate cannot hold.
type Resampler struct {
	from, to int
	cut      float64 // of the source's own limit
	half     int     // how many samples to each side count
	x        []float64
	start    int64 // the place of x[0] in all that came
	next     int64 // the output sample to make next
}

// NewResampler converts from one rate to another.
func NewResampler(from, to int) *Resampler {
	cut := min(1, float64(to)/float64(from))
	half := int(math.Ceil(16 / cut))
	// Silence before the beginning, so that the first sample has two sides.
	return &Resampler{from: from, to: to, cut: cut * 0.96, half: half, x: make([]float64, half), start: -int64(half)}
}

// Add converts more sound.
func (r *Resampler) Add(x []float64) []float64 {
	if r.from == r.to {
		return x
	}
	r.x = append(r.x, x...)
	var out []float64
	for {
		at := float64(r.next) * float64(r.from) / float64(r.to)
		mid := int64(math.Floor(at))
		if mid+int64(r.half) >= r.start+int64(len(r.x)) {
			break
		}
		sum := 0.0
		for i := mid - int64(r.half) + 1; i <= mid+int64(r.half); i++ {
			if i < r.start {
				continue
			}
			sum += r.x[i-r.start] * r.weight(at-float64(i))
		}
		out = append(out, sum)
		r.next++
	}
	keep := int64(math.Floor(float64(r.next)*float64(r.from)/float64(r.to))) - int64(r.half)
	if drop := keep - r.start; drop > 0 {
		drop = min(drop, int64(len(r.x)))
		r.x = append([]float64(nil), r.x[drop:]...)
		r.start += drop
	}
	return out
}

// End converts what still waited for the sound after it.
func (r *Resampler) End() []float64 {
	if r.from == r.to {
		return nil
	}
	return r.Add(make([]float64, r.half))
}

func (r *Resampler) weight(d float64) float64 {
	h := float64(r.half)
	if math.Abs(d) >= h {
		return 0
	}
	w := 0.5 + 0.5*math.Cos(math.Pi*d/h)
	if d == 0 {
		return r.cut
	}
	a := math.Pi * d
	return math.Sin(a*r.cut) / a * w
}

// Lead drops the silence speech begins with, all but a moment of it: some
// models send half a second, which the person would wait for.
type Lead struct{ begun bool }

const (
	leadLoud = 160     // of 32767
	leadKeep = 50 * 48 // ms
	leadUnit = 5 * 48  // ms
)

// Cut takes a piece of speech and returns what is left of it.
func (l *Lead) Cut(pcm []byte) []byte {
	if l.begun {
		return pcm
	}
	for i := 0; i+1 < len(pcm); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm[i:])); v > leadLoud || v < -leadLoud { //nolint:gosec // two's complement
			l.begun = true
			return pcm[max(0, i-leadKeep)/leadUnit*leadUnit:]
		}
	}
	return nil
}

// WAV is a clip of call sound as a file.
func WAV(pcm []byte) []byte {
	out := make([]byte, 0, 44+len(pcm))
	le := binary.LittleEndian
	out = append(out, "RIFF"...)
	out = le.AppendUint32(out, uint32(36+len(pcm))) //nolint:gosec // a clip is minutes long
	out = append(out, "WAVEfmt "...)
	out = le.AppendUint32(out, 16)
	out = le.AppendUint16(out, 1)
	out = le.AppendUint16(out, 1)
	out = le.AppendUint32(out, Rate)
	out = le.AppendUint32(out, Rate*2)
	out = le.AppendUint16(out, 2)
	out = le.AppendUint16(out, 16)
	out = append(out, "data"...)
	out = le.AppendUint32(out, uint32(len(pcm))) //nolint:gosec // see above
	return append(out, pcm...)
}
