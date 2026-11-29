package store

import (
	"encoding/binary"
	"testing"
	"time"
)

func mp4Box4(typ string, payload []byte) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
	copy(b[4:], typ)
	return append(b, payload...)
}

func TestMP4Duration(t *testing.T) {
	v0 := make([]byte, 100)
	binary.BigEndian.PutUint32(v0[12:], 600)
	binary.BigEndian.PutUint32(v0[16:], 3000) // 5 s
	clip := append(mp4Box4("ftyp", []byte("isom0000")), mp4Box4("moov", append(mp4Box4("trak", nil), mp4Box4("mvhd", v0)...))...)
	// mvhd is not first in moov: found by walking siblings.
	if d, ok := MP4Duration(clip); !ok || d != 5*time.Second {
		t.Fatalf("v0 = %v %v", d, ok)
	}
	v1 := make([]byte, 112)
	v1[0] = 1
	binary.BigEndian.PutUint32(v1[20:], 1000)
	binary.BigEndian.PutUint64(v1[24:], 12500)
	if d, ok := MP4Duration(mp4Box4("moov", mp4Box4("mvhd", v1))); !ok || d != 12500*time.Millisecond {
		t.Fatalf("v1 = %v %v", d, ok)
	}
	for name, bad := range map[string][]byte{
		"webm":      {0x1A, 0x45, 0xDF, 0xA3, 0, 0, 0, 0},
		"truncated": clip[:30],
		"no moov":   mp4Box4("ftyp", []byte("isom")),
		"zero dur":  mp4Box4("moov", mp4Box4("mvhd", make([]byte, 100))),
	} {
		if _, ok := MP4Duration(bad); ok {
			t.Fatalf("%s read a duration", name)
		}
	}
}

func TestVideoSafetySettingsBounds(t *testing.T) {
	var s ImageSafetySettings
	if s.VideoTimeout() != 120*time.Second || s.VideoBytes() != 12<<20 || s.VideoSeconds() != 60 || !s.ChildVideoRequired() {
		t.Fatalf("defaults: %v %v %v %v", s.VideoTimeout(), s.VideoBytes(), s.VideoSeconds(), s.ChildVideoRequired())
	}
	off := false
	s = ImageSafetySettings{VideoClassifierModelID: " m ", VideoTimeoutMs: 300000, MaxVideoBytes: 20 << 20, MaxVideoSeconds: 120, ChildVideoRequireCheck: &off}
	if err := s.Normalize(); err != nil || s.VideoClassifierModelID != "m" || s.ChildVideoRequired() {
		t.Fatalf("valid: %v %+v", err, s)
	}
	for _, bad := range []ImageSafetySettings{{VideoTimeoutMs: 700000}, {MaxVideoBytes: 100}, {MaxVideoBytes: 1 << 30}, {MaxVideoSeconds: 601}} {
		if err := bad.Normalize(); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}
