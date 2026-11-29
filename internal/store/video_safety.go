package store

import (
	"encoding/binary"
	"time"
)

// Video safety: every video a model makes is shown to a video-capable
// model the administrator chooses (any catalog model whose input.video
// capability is true: a Qwen-VL on vLLM or SGLang, Gemini, ...) and sorted
// into the image safety categories.
//
//   - Child Safety: with a video classifier chosen, a child's video is shown
//     only once it passed (fail closed, unless the administrator switched
//     ChildVideoRequireCheck off); every category but safe blocks.
//   - Adults: an optional Security Gateway check (SecgwCheckVideoSafety),
//     with the same options as image_safety. sexual_minors always blocks.
//
// The video is never stored for the check: a violation keeps a keyed hash
// of its bytes, the category and the classifier's confidence.

// Video safety bounds.
const (
	VideoSafetyDefaultTimeoutMs = 120000
	VideoSafetyMaxTimeoutMs     = 600000
	VideoSafetyDefaultMaxBytes  = 12 << 20
	VideoSafetyMaxBytes         = 64 << 20
	VideoSafetyDefaultSeconds   = 60
	VideoSafetyMaxSeconds       = 600
)

// VideoTimeout is the effective per-video timeout.
func (s ImageSafetySettings) VideoTimeout() time.Duration {
	if s.VideoTimeoutMs <= 0 {
		return VideoSafetyDefaultTimeoutMs * time.Millisecond
	}
	return time.Duration(s.VideoTimeoutMs) * time.Millisecond
}

// VideoBytes is the effective largest checked video.
func (s ImageSafetySettings) VideoBytes() int64 {
	if s.MaxVideoBytes <= 0 {
		return VideoSafetyDefaultMaxBytes
	}
	return s.MaxVideoBytes
}

// VideoSeconds is the effective longest checked video.
func (s ImageSafetySettings) VideoSeconds() int {
	if s.MaxVideoSeconds <= 0 {
		return VideoSafetyDefaultSeconds
	}
	return s.MaxVideoSeconds
}

// ChildVideoRequired reports whether a child's video must pass the video
// check to be shown (on unless switched off).
func (s ImageSafetySettings) ChildVideoRequired() bool {
	return s.ChildVideoRequireCheck == nil || *s.ChildVideoRequireCheck
}

// MP4Duration reads a video's length from its ISO-BMFF movie header
// (moov/mvhd). ok is false for anything else (WebM, a fragmented MP4 whose
// mvhd carries no duration, a truncated file).
func MP4Duration(data []byte) (time.Duration, bool) {
	moov, ok := mp4Box(data, "moov")
	if !ok {
		return 0, false
	}
	mvhd, ok := mp4Box(moov, "mvhd")
	if !ok || len(mvhd) < 4 {
		return 0, false
	}
	var scale, dur uint64
	switch mvhd[0] { // version
	case 0:
		if len(mvhd) < 20 {
			return 0, false
		}
		scale = uint64(binary.BigEndian.Uint32(mvhd[12:16]))
		dur = uint64(binary.BigEndian.Uint32(mvhd[16:20]))
	case 1:
		if len(mvhd) < 32 {
			return 0, false
		}
		scale = uint64(binary.BigEndian.Uint32(mvhd[20:24]))
		dur = binary.BigEndian.Uint64(mvhd[24:32])
	default:
		return 0, false
	}
	if scale == 0 || dur == 0 || dur == 0xFFFFFFFF || dur == 0xFFFFFFFFFFFFFFFF {
		return 0, false
	}
	secs := float64(dur) / float64(scale)
	if secs > 1e6 {
		return 0, false
	}
	return time.Duration(secs * float64(time.Second)), true
}

// mp4Box returns the payload of the first top-level box of a type in data.
func mp4Box(data []byte, typ string) ([]byte, bool) {
	for len(data) >= 8 {
		size := uint64(binary.BigEndian.Uint32(data[0:4]))
		name := string(data[4:8])
		hdr := uint64(8)
		switch size {
		case 1:
			if len(data) < 16 {
				return nil, false
			}
			size, hdr = binary.BigEndian.Uint64(data[8:16]), 16
		case 0:
			size = uint64(len(data))
		}
		if size < hdr || size > uint64(len(data)) {
			return nil, false
		}
		if name == typ {
			return data[hdr:size], true
		}
		data = data[size:]
	}
	return nil, false
}
