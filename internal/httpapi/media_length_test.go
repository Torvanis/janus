package httpapi

import (
	"context"
	"encoding/binary"
	"net/http"
	"testing"
)

// mp4OfSeconds is a minimal MP4 whose movie header says secs long.
func mp4OfSeconds(secs uint32) []byte {
	box := func(typ string, payload []byte) []byte {
		b := make([]byte, 8, 8+len(payload))
		binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
		copy(b[4:], typ)
		return append(b, payload...)
	}
	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)      // timescale
	binary.BigEndian.PutUint32(mvhd[16:], secs*1000) // duration
	out := box("ftyp", []byte("isom\x00\x00\x02\x00isomiso2mp41"))
	return append(out, box("moov", box("mvhd", mvhd))...)
}

// A fixed-length model (nothing asked, the engine gives no length) is
// billed for the length of the file it made, not $0. Live on dev a ComfyUI
// replay template completed unbilled before this.
func TestFixedLengthVideoIsBilledByTheFilesLength(t *testing.T) {
	h, engine := videoHarness(t)
	engine.fixedLength, engine.content = true, mp4OfSeconds(3)
	rec := h.do(http.MethodPost, "/v1/videos", map[string]any{"model": "wan-video", "prompt": "a cat surfing"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	engine.set("completed")
	if n := h.server.FollowMediaJobs(context.Background()); n != 1 {
		t.Fatalf("finished %d jobs, want 1", n)
	}
	evs := videoEvents(t, h)
	var billed int64
	for _, ev := range evs {
		billed += ev.CostNano
	}
	// $0.10 per second (videoHarness) × 3 s.
	if billed != 300_000_000 {
		t.Fatalf("billed %d nano-USD over %d events, want 300000000 (3 s)", billed, len(evs))
	}
}
