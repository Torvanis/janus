package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// testWAV is a PCM WAV file of the given length (16 kHz, mono, 16-bit).
func testWAV(seconds float64) []byte {
	const rate, bytesPerSample = 16000, 2
	data := int(seconds * rate * bytesPerSample)
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + data))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1))
	w(uint16(1))
	w(uint32(rate))
	w(uint32(rate * bytesPerSample))
	w(uint16(bytesPerSample))
	w(uint16(16))
	b.WriteString("data")
	w(uint32(data))
	b.Write(make([]byte, data))
	return b.Bytes()
}

// multipartBody builds a form with text fields and at most one file.
func mediaForm(t *testing.T, fields map[string]string, fileField, fileName string, file []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if fileField != "" {
		fw, err := mw.CreateFormFile(fileField, fileName)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write(file)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), buf.Bytes()
}

func TestMeasureMultipartRequests(t *testing.T) {
	ct, video := mediaForm(t, map[string]string{"model": "wan", "prompt": "a fox", "seconds": "5", "size": "832x480"}, "input_reference", "ref.png", []byte("\x89PNG binary"))
	m, status, _ := measureRequest("POST", "/v1/videos", ct, video, "")
	if status || m == nil || m.Base != usage.LineVideoSecond || m.Quantity != 5 || m.Attrs["resolution"] != "480p" || m.Source != usage.MeasureRequest {
		t.Errorf("multipart video: %+v", m)
	}
	ct, frames := mediaForm(t, map[string]string{"model": "wan", "prompt": "a fox", "num_frames": "81", "fps": "16"}, "", "", nil)
	if m, _, _ := measureRequest("POST", "/v1/videos", ct, frames, ""); m == nil || m.Quantity != 5.063 {
		t.Errorf("frames at a frame rate: %+v", m)
	}
	if m, _, _ := measureRequest("POST", "/v1/videos", "application/json", []byte(`{"num_frames":33,"fps":"8"}`), ""); m == nil || m.Quantity != 4.125 {
		t.Errorf("JSON frames: %+v", m)
	}
	ct, edit := mediaForm(t, map[string]string{"model": "qwen-image-edit", "prompt": "add a hat", "n": "2", "size": "1024x1024"}, "image", "cat.png", []byte("\x89PNG"))
	if m, _, _ := measureRequest("POST", "/v1/images/edits", ct, edit, ""); m == nil || m.Quantity != 2 || m.Attrs["size"] != "1024x1024" || m.Source != usage.MeasureRequest {
		t.Errorf("image edit: %+v", m)
	}
	ct, stt := mediaForm(t, map[string]string{"model": "whisper"}, "file", "a.wav", testWAV(90))
	if m, _, _ := measureRequest("POST", "/v1/audio/transcriptions", ct, stt, ""); m == nil || m.Base != usage.LineAudioMinute || m.Quantity != 1.5 {
		t.Errorf("WAV upload: %+v", m)
	}
	ct, mp3 := mediaForm(t, map[string]string{"model": "whisper"}, "file", "a.mp3", []byte("ID3\x03 not a wav"))
	if m, _, _ := measureRequest("POST", "/v1/audio/transcriptions", ct, mp3, ""); m != nil {
		t.Errorf("an mp3 is not measured from the request: %+v", m)
	}
}

func TestRefineFromResponse(t *testing.T) {
	// A self-hosted video job without a length: the provider's job says.
	m := refineFromResponse(nil, "POST", "/v1/videos", []byte(`{"id":"video_1","object":"video","status":"queued","seconds":"4","size":"1280x720"}`))
	if m == nil || m.Base != usage.LineVideoSecond || m.Quantity != 4 || m.Attrs["resolution"] != "720p" || m.Source != usage.MeasureResponse {
		t.Errorf("video job: %+v", m)
	}
	// What the caller asked for stands.
	asked := &usage.UnitUse{Base: usage.LineVideoSecond, Quantity: 8, Source: usage.MeasureRequest}
	if m := refineFromResponse(asked, "POST", "/v1/videos", []byte(`{"seconds":"4"}`)); m.Quantity != 8 {
		t.Errorf("request length replaced: %+v", m)
	}
	// A status poll is never measured.
	if m := refineFromResponse(nil, "GET", "/v1/videos/video_1", []byte(`{"seconds":"4"}`)); m != nil {
		t.Errorf("poll measured: %+v", m)
	}
	// Speech to text: usage.seconds, else verbose_json duration.
	if m := refineFromResponse(nil, "POST", "/v1/audio/transcriptions", []byte(`{"text":"hi","usage":{"type":"duration","seconds":30}}`)); m == nil || m.Base != usage.LineAudioMinute || m.Quantity != 0.5 {
		t.Errorf("usage seconds: %+v", m)
	}
	if m := refineFromResponse(nil, "POST", "/v1/audio/translations", []byte(`{"task":"translate","duration":120.0,"text":"hi"}`)); m == nil || m.Quantity != 2 {
		t.Errorf("verbose_json duration: %+v", m)
	}
	if m := refineFromResponse(nil, "POST", "/v1/audio/transcriptions", []byte(`{"text":"hi"}`)); m != nil {
		t.Errorf("nothing said: %+v", m)
	}
}

// Self-hosted media through an openai_compatible upstream, priced with the
// same price lines as any model: a multipart video job without a length
// (vLLM-Omni) is measured from the job the engine returns, frame counts
// become seconds, image edits count the images returned, and speech to text
// is billed per minute of audio from the reply or the WAV upload.
func TestSelfHostedMediaIsMeasuredAndPriced(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	admin := adminSession(t, h)

	var mu sync.Mutex
	var gotVideo map[string]string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/videos":
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotVideo = map[string]string{"prompt": r.FormValue("prompt"), "model": r.FormValue("model")}
			mu.Unlock()
			secs := r.FormValue("seconds")
			if secs == "" {
				secs = "4" // the engine's own default
			}
			_, _ = io.WriteString(w, `{"id":"video_abc","object":"video","status":"queued","seconds":"`+secs+`","size":"1280x720"}`)
		case "/v1/images/edits":
			_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"aGk="},{"b64_json":"aGk="},{"b64_json":"aGk="}]}`)
		case "/v1/audio/transcriptions":
			if r.FormValue("response_format") == "verbose_json" {
				_, _ = io.WriteString(w, `{"task":"transcribe","language":"en","duration":45.0,"text":"hello"}`)
				return
			}
			if r.FormValue("response_format") == "json" {
				// vLLM / NVIDIA Speech NIM: usage in seconds of audio.
				_, _ = io.WriteString(w, `{"text":"hello","usage":{"type":"duration","seconds":60}}`)
				return
			}
			_, _ = io.WriteString(w, `{"text":"hello"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(up.Close)
	if err := h.store.UpdateUpstream(ctx, h.model.UpstreamID, up.URL, true, "", ""); err != nil {
		t.Fatal(err)
	}

	seen := 0
	next := func(path string, fields map[string]string, fileField, fileName string, file []byte) *store.UsageEvent {
		t.Helper()
		ct, body := mediaForm(t, fields, fileField, fileName, file)
		rec := h.doRaw(http.MethodPost, path, ct, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		seen++
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			evs, total, _ := h.store.ListRequests(ctx, store.RequestFilter{Limit: 1})
			if total >= seen && len(evs) == 1 {
				return evs[0]
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("no usage row for %s", path)
		return nil
	}

	// Unpriced: measured, never "free" and never an unmetered gap.
	ev := next("/v1/videos", map[string]string{"model": "test-model", "prompt": "a fox in snow"}, "input_reference", "ref.png", []byte("\x89PNG\r\n\x1a\nbinary"))
	if ev.AccountingMode != usage.AccountingMeasuredUnpriced || ev.BilledUnit != "video_second" || ev.BilledQuantity != 4 {
		t.Fatalf("unpriced video: %s %s %v", ev.AccountingMode, ev.BilledUnit, ev.BilledQuantity)
	}
	mu.Lock()
	if gotVideo["prompt"] != "a fox in snow" || gotVideo["model"] != "test-model" {
		t.Errorf("the form reached the engine as: %v", gotVideo)
	}
	mu.Unlock()

	rec := h.doAsSession(admin, http.MethodPatch, "/api/v1/admin/models/"+h.model.ID, map[string]any{"price_lines": map[string]any{
		"price_video_second_nanousd": 0.05,
		"price_image_nanousd":        0.01,
		"price_audio_minute_nanousd": 0.006,
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("lines: %d %s", rec.Code, rec.Body.String())
	}
	h.server.InvalidateConfigCache()

	ev = next("/v1/videos", map[string]string{"model": "test-model", "prompt": "a fox"}, "", "", nil)
	if ev.AccountingMode != usage.AccountingMeasured || ev.BilledQuantity != 4 || ev.CostNano != 200_000_000 {
		t.Errorf("video job length from the engine: %s %v cost %d", ev.AccountingMode, ev.BilledQuantity, ev.CostNano)
	}
	ev = next("/v1/videos", map[string]string{"model": "test-model", "prompt": "a fox", "num_frames": "121", "fps": "24"}, "", "", nil)
	if ev.BilledQuantity != 5.042 || ev.CostNano != 252_100_000 {
		t.Errorf("frames: %v cost %d", ev.BilledQuantity, ev.CostNano)
	}
	ev = next("/v1/images/edits", map[string]string{"model": "test-model", "prompt": "add a hat", "n": "1"}, "image", "cat.png", []byte("\x89PNG"))
	if ev.AccountingMode != usage.AccountingMeasured || ev.BilledUnit != "image" || ev.BilledQuantity != 3 || ev.CostNano != 30_000_000 {
		t.Errorf("image edit: %s %s %v cost %d", ev.AccountingMode, ev.BilledUnit, ev.BilledQuantity, ev.CostNano)
	}
	// The line per minute is the whole price: the transcript's tokens, which
	// Janus only estimates here, are not billed beside it at the token rates
	// the test model has.
	ev = next("/v1/audio/transcriptions", map[string]string{"model": "test-model", "response_format": "verbose_json"}, "file", "a.mp3", []byte("ID3 mp3 bytes"))
	if ev.BilledUnit != "audio_minute" || ev.BilledQuantity != 0.75 || ev.CostNano != 4_500_000 || ev.BilledLine != "price_audio_minute_nanousd" {
		t.Errorf("STT verbose_json: %s %v cost %d line %q", ev.BilledUnit, ev.BilledQuantity, ev.CostNano, ev.BilledLine)
	}
	ev = next("/v1/audio/transcriptions", map[string]string{"model": "test-model"}, "file", "a.wav", testWAV(120))
	if ev.BilledUnit != "audio_minute" || ev.BilledQuantity != 2 || ev.CostNano != 12_000_000 || ev.TokensIn != 0 {
		t.Errorf("STT WAV upload: %s %v cost %d in %d", ev.BilledUnit, ev.BilledQuantity, ev.CostNano, ev.TokensIn)
	}
	// Seconds reported as usage: the per-minute line prices the audio and
	// the seconds are not priced a second time at the input token rate.
	ev = next("/v1/audio/transcriptions", map[string]string{"model": "test-model", "response_format": "json"}, "file", "a.ogg", []byte("OggS"))
	if ev.AccountingMode != usage.AccountingUpstream || ev.BilledQuantity != 1 || ev.CostNano != 6_000_000 || ev.TokensIn != 60 {
		t.Errorf("STT usage seconds: %s %v cost %d in %d", ev.AccountingMode, ev.BilledQuantity, ev.CostNano, ev.TokensIn)
	}
	if strings.Contains(ev.AccountingMode, "unmetered") {
		t.Errorf("STT: %s", ev.AccountingMode)
	}
}
