package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// fakeGeminiSpeech answers like Google's API: speech exists only on the
// native methods (the OpenAI-compatible path is an HTML 404), the key goes
// in x-goog-api-key, and the answer is JSON with base64 sound: PCM, or MP3
// when a 3.8 model is asked for it (the older ones refuse).
type fakeGeminiSpeech struct {
	mu     sync.Mutex
	bodies []string
}

var fakeSpeechPCM = bytes.Repeat([]byte{0x10, 0x00, 0xf0, 0xff}, 12000) // one second

// fakeSpeechMP3 is as long as 40 frames of 1152 samples at 44.1 kHz.
var fakeSpeechMP3 = mp3Of(40)

const fakeSpeechMP3Seconds = 1.04

func (f *fakeGeminiSpeech) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.bodies = append(f.bodies, string(body))
	f.mu.Unlock()
	old := strings.HasPrefix(r.URL.Path, "/v1beta/models/gemini-2.5-flash-preview-tts:")
	if !old && !strings.HasPrefix(r.URL.Path, "/v1beta/models/gemini-3.8-flash-tts:") || r.Header.Get("x-goog-api-key") != "gk" {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<!DOCTYPE html><title>Error 404 (Not Found)!!1</title>"))
		return
	}
	stream := strings.HasSuffix(r.URL.Path, ":streamGenerateContent")
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	write := func(payload string) {
		if stream {
			payload = "data: " + payload + "\r\n\r\n"
		}
		_, _ = w.Write([]byte(payload))
	}
	const used = `"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":25,"totalTokenCount":35,"promptTokensDetails":[{"modality":"TEXT","tokenCount":10}],"candidatesTokensDetails":[{"modality":"AUDIO","tokenCount":25}]}`
	sound, mime := fakeSpeechPCM, "audio/l16; rate=24000; channels=1"
	if strings.Contains(string(body), `"responseFormat":{"audio":{"mimeType":"AUDIO_MP3"}}`) {
		sound, mime = fakeSpeechMP3, "audio/mp3; rate=44100; channels=1"
	}
	if strings.Contains(string(body), "mislabeled") {
		mime = "audio/mp3; rate=44100; channels=1"
		sound = fakeSpeechPCM
	}
	part := func(b []byte) string {
		return `{"inlineData":{"mimeType":"` + mime + `","data":"` + base64.StdEncoding.EncodeToString(b) + `"}}`
	}
	switch {
	case old && strings.Contains(string(body), "responseFormat"):
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Audio MIME type AUDIO_MP3 is not supported for models/gemini-2.5-flash-preview-tts","status":"INVALID_ARGUMENT"}}`))
	case strings.Contains(string(body), "unspeakable"):
		write(`{"candidates":[{"finishReason":"OTHER","index":0}],"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`)
	case strings.Contains(string(body), "forbidden"):
		write(`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":3,"totalTokenCount":3}}`)
	case stream:
		half := len(sound) / 2 // in the middle of an MP3 frame, as Google cuts it
		for i, b := range [][]byte{sound[:half], sound[half:]} {
			write(`{"candidates":[{"content":{"parts":[` + part(b) + `],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":12}}`)
			if i == 0 && strings.Contains(string(body), "cut short") {
				return
			}
			if i == 0 && strings.Contains(string(body), "overloaded") {
				write(`{"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}`)
				return
			}
		}
		write(`{"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"finishReason":"STOP","index":0}],` + used + `}`)
	default:
		write(`{"candidates":[{"content":{"parts":[` + part(sound) + `],"role":"model"},"finishReason":"STOP","index":0}],` + used + `}`)
	}
}

func (f *fakeGeminiSpeech) last(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		t.Fatal("the upstream was not called")
	}
	return f.bodies[len(f.bodies)-1]
}

func (f *fakeGeminiSpeech) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

// geminiSpeechHarness adds a Gemini upstream with a granted speech model:
// $0.50 per million text tokens in, $9 per million audio tokens out.
func geminiSpeechHarness(t *testing.T) (*harness, *fakeGeminiSpeech, *store.Model) {
	t.Helper()
	h, fake := newHarness(t), &fakeGeminiSpeech{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	up, err := h.store.CreateUpstream(ctx, "gemini-speech-fake", "gemini", srv.URL+"/v1beta/openai", "", "")
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := h.server.Cipher.Encrypt("gk")
	if err := h.store.UpdateUpstream(ctx, up.ID, srv.URL+"/v1beta/openai", true, enc, ""); err != nil {
		t.Fatal(err)
	}
	return h, fake, grantSpeechModel(t, h, up.ID, "gemini-3.8-flash-tts")
}

// grantSpeechModel adds a priced, enabled speech model everyone may use.
func grantSpeechModel(t *testing.T, h *harness, upstreamID, name string) *store.Model {
	t.Helper()
	ctx := context.Background()
	if _, err := h.store.UpsertDiscoveredModel(ctx, upstreamID, name, []string{"tts"}); err != nil {
		t.Fatal(err)
	}
	m, err := h.store.ModelByUpstreamAndName(ctx, upstreamID, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelRates(ctx, m.ID, store.RateCard{RateInNano: usage.NanoPerUSD / 2, RateOutNano: 9 * usage.NanoPerUSD, EffectiveFrom: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	return m
}

func speechBody(kv ...string) map[string]any {
	b := map[string]any{"model": "gemini-3.8-flash-tts", "input": "The purple elephant.", "voice": "alloy"}
	for i := 0; i+1 < len(kv); i += 2 {
		b[kv[i]] = kv[i+1]
	}
	return b
}

// speechCostNano is 10 text tokens in and 25 audio tokens out.
const speechCostNano = (10*usage.NanoPerUSD/2 + 25*9*usage.NanoPerUSD) / 1_000_000

func wantSpeechUsage(t *testing.T, e *store.UsageEvent) {
	t.Helper()
	if e.HTTPStatus != http.StatusOK || e.TokensIn != 10 || e.TokensOut != 25 || e.CostNano != speechCostNano ||
		e.AccountingMode != usage.AccountingUpstream || e.Modality != "tts" || e.ErrorCode != "" {
		t.Fatalf("usage row: status %d in %d out %d cost %d (want %d) mode %s modality %s error %q", e.HTTPStatus, e.TokensIn, e.TokensOut, e.CostNano, int64(speechCostNano), e.AccountingMode, e.Modality, e.ErrorCode)
	}
}

func TestProxyGeminiSpeech(t *testing.T) {
	h, fake, m := geminiSpeechHarness(t)

	rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("instructions", "Whisper.", "response_format", "wav"))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/wav" {
		t.Fatalf("speech: %d %v %.200s", rec.Code, rec.Header(), rec.Body.String())
	}
	if got := rec.Body.Bytes(); string(got[:4]) != "RIFF" || !bytes.Equal(got[44:], fakeSpeechPCM) || audioSeconds(got) != 1 {
		t.Fatalf("wav: %d bytes, %.2f s", len(got), audioSeconds(got))
	}
	if sent := fake.last(t); !strings.Contains(sent, `"voiceName":"Kore"`) || !strings.Contains(sent, `"style":"Whisper."`) || !strings.Contains(sent, `"text":"The purple elephant."`) {
		t.Fatalf("sent %s", sent)
	}
	e := h.waitForUsageEvents(1)[0]
	wantSpeechUsage(t, e)
	if e.ModelID != m.ID {
		t.Fatalf("model %s", e.ModelID)
	}

	rec = h.do(http.MethodPost, "/v1/audio/speech", speechBody("response_format", "pcm"))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/pcm" || !bytes.Equal(rec.Body.Bytes(), fakeSpeechPCM) {
		t.Fatalf("pcm: %d %s %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	// A stray "stream": true still gets the audio.
	body := speechBody("response_format", "wav")
	body["stream"] = true
	rec = h.do(http.MethodPost, "/v1/audio/speech", body)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/wav" || audioSeconds(rec.Body.Bytes()) != 1 {
		t.Fatalf("stream:true: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestProxyGeminiSpeechEvents(t *testing.T) {
	h, _, _ := geminiSpeechHarness(t)
	rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("stream_format", "sse", "response_format", "pcm"))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("sse: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	var audio []byte
	var last map[string]any
	for _, f := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
		last = nil
		if err := json.Unmarshal([]byte(strings.TrimPrefix(f, "data: ")), &last); err != nil {
			t.Fatalf("frame %.100q: %v", f, err)
		}
		if a, ok := last["audio"].(string); ok && last["type"] == "speech.audio.delta" {
			d, _ := base64.StdEncoding.DecodeString(a)
			audio = append(audio, d...)
		}
	}
	u, _ := last["usage"].(map[string]any)
	if !bytes.Equal(audio, fakeSpeechPCM) || last["type"] != "speech.audio.done" || u["input_tokens"] != 10.0 || u["output_tokens"] != 25.0 {
		t.Fatalf("events: %d bytes of audio, last %v", len(audio), last)
	}
	e := h.waitForUsageEvents(1)[0]
	wantSpeechUsage(t, e)
	if !e.Streaming {
		t.Fatal("not recorded as streamed")
	}

	// A refusal inside the stream is an error event with Google's reason,
	// and an error in the log.
	rec = h.do(http.MethodPost, "/v1/audio/speech", speechBody("stream_format", "sse", "input", "forbidden"))
	if s := rec.Body.String(); !strings.Contains(s, `"error"`) || !strings.Contains(s, "PROHIBITED_CONTENT") || strings.Contains(s, "speech.audio.done") {
		t.Fatalf("refused stream: %s", s)
	}
	failed := 0
	for _, e := range h.waitForUsageEvents(2) {
		if e.ErrorCode == CodeInvalidRequest {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("%d rows with an error, want 1", failed)
	}
}

func TestProxyGeminiSpeechRefusals(t *testing.T) {
	h, fake, _ := geminiSpeechHarness(t)
	type reply struct {
		Error struct{ Message, Code, Param string }
	}
	post := func(kv ...string) (int, reply) {
		t.Helper()
		rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody(kv...))
		var r reply
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("%v: %d %s %.200s", kv, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
		return rec.Code, r
	}
	if code, r := post("response_format", "opus"); code != http.StatusBadRequest || r.Error.Param != "response_format" || !strings.Contains(r.Error.Message, "mp3, wav or pcm") {
		t.Fatalf("opus: %d %+v", code, r)
	}
	if n := fake.calls(); n != 0 {
		t.Fatalf("a refused format reached the provider (%d calls)", n)
	}
	if code, r := post("input", "unspeakable"); code != http.StatusBadGateway || !strings.Contains(r.Error.Message, "OTHER") {
		t.Fatalf("no audio: %d %+v", code, r)
	}
	if code, r := post("input", "forbidden"); code != http.StatusBadRequest || !strings.Contains(r.Error.Message, "PROHIBITED_CONTENT") {
		t.Fatalf("refused prompt: %d %+v", code, r)
	}
	// The log has the status the caller got, and the prompt tokens Google
	// counted.
	got := map[int]int64{}
	for _, e := range h.waitForUsageEvents(3) {
		if e.ErrorCode == "" || e.TokensOut != 0 {
			t.Errorf("row: status %d error %q out %d", e.HTTPStatus, e.ErrorCode, e.TokensOut)
		}
		got[e.HTTPStatus] += e.TokensIn
	}
	if len(got) != 2 || got[http.StatusBadGateway] != 2 || got[http.StatusBadRequest] != 3 {
		t.Errorf("statuses and prompt tokens %v", got)
	}
}

// More audio than the gateway buffers is an error, not the provider's JSON.
func TestProxyGeminiSpeechTooLarge(t *testing.T) {
	h, _, _ := geminiSpeechHarness(t)
	h.server.Config.MaxResponseBytes = 1000
	rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody())
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), CodeResponseTooLarge) || strings.Contains(rec.Body.String(), "inlineData") {
		t.Fatalf("%d %.200s", rec.Code, rec.Body.String())
	}
}

// An administrator moves clients off a retired OpenAI model by pointing a
// managed model at Gemini speech; the name is theirs to choose.
func TestProxyGeminiSpeechManagedModel(t *testing.T) {
	h, fake, m := geminiSpeechHarness(t)
	ctx := context.Background()
	mm, err := h.store.CreateManagedModel(ctx, "gpt-4o-mini-tts", "", m.ID, h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, mm.ID, store.ModelKindManaged, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("model", "gpt-4o-mini-tts", "voice", "coral"))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/mpeg" || !bytes.Equal(rec.Body.Bytes(), fakeSpeechMP3) {
		t.Fatalf("managed: %d %.200s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(fake.last(t), `"voiceName":"Sulafat"`) {
		t.Fatalf("sent %s", fake.last(t))
	}
	e := h.waitForUsageEvents(1)[0]
	wantSpeechUsage(t, e)
	if e.RequestedModelName != "gpt-4o-mini-tts" || e.ModelID != m.ID {
		t.Fatalf("requested %q served %q", e.RequestedModelName, e.ModelID)
	}
}

// The Security Gateway reads the text to speak and the instructions before
// they are translated: a redaction reaches the provider, a block stops it.
func TestProxyGeminiSpeechIsInspected(t *testing.T) {
	policy := func(h *harness, mode string) {
		h.secgwPolicy(t, store.SecgwPolicy{Name: "secrets", Enabled: true, Checks: []store.SecgwCheck{{Kind: store.SecgwCheckSecrets, Enabled: true, Mode: mode}}})
	}
	h, fake, _ := geminiSpeechHarness(t)
	policy(h, store.SecgwModeRedact)
	rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("input", "The key is "+testAWSKey+" today.", "instructions", "Spell "+testAWSKey+" slowly."))
	if rec.Code != http.StatusOK || rec.Header().Get(headerRedactions) != "2" {
		t.Fatalf("redact: %d redactions %q", rec.Code, rec.Header().Get(headerRedactions))
	}
	if sent := fake.last(t); strings.Contains(sent, testAWSKey) || strings.Count(sent, "[REDACTED:") != 2 {
		t.Fatalf("sent %s", sent)
	}

	h, fake, _ = geminiSpeechHarness(t)
	policy(h, store.SecgwModeBlock)
	if rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("input", "The key is "+testAWSKey)); rec.Code != http.StatusForbidden || fake.calls() != 0 {
		t.Fatalf("block: %d, %d provider calls", rec.Code, fake.calls())
	}
}

// openAISDKSpeech is the body openai-python sends for
// audio.speech.create(model=…, voice=…, input=…): no response_format.
func openAISDKSpeech(model string) map[string]any {
	return map[string]any{"input": "The purple elephant.", "model": model, "voice": "alloy"}
}

// An OpenAI client plays the answer as mp3, OpenAI's default: Google's own
// MP3 where the model makes it, WAV (and typed so) where it does not.
func TestProxyGeminiSpeechDefaultFormat(t *testing.T) {
	h, fake, m := geminiSpeechHarness(t)
	grantSpeechModel(t, h, m.UpstreamID, "gemini-2.5-flash-preview-tts")

	for i, body := range []map[string]any{openAISDKSpeech("gemini-3.8-flash-tts"), speechBody("response_format", "mp3")} {
		rec := h.do(http.MethodPost, "/v1/audio/speech", body)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/mpeg" || !bytes.Equal(rec.Body.Bytes(), fakeSpeechMP3) {
			t.Fatalf("3.8 %v: %d %s %.200q", body, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
		for _, e := range h.waitForUsageEvents(i + 1) {
			wantSpeechUsage(t, e)
			if e.MediaSeconds != fakeSpeechMP3Seconds {
				t.Fatalf("mp3 counted as %v s, want %v", e.MediaSeconds, fakeSpeechMP3Seconds)
			}
		}
	}

	rec := h.do(http.MethodPost, "/v1/audio/speech", openAISDKSpeech("gemini-2.5-flash-preview-tts"))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/wav" || audioSeconds(rec.Body.Bytes()) != 1 {
		t.Fatalf("2.5: %d %s %.200q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	calls := fake.calls()
	rec = h.do(http.MethodPost, "/v1/audio/speech", speechBody("model", "gemini-2.5-flash-preview-tts", "response_format", "mp3"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "as wav or pcm, not mp3") || fake.calls() != calls {
		t.Fatalf("2.5 mp3: %d %s, %d provider calls", rec.Code, rec.Body.String(), fake.calls()-calls)
	}

	// Sound marked as mp3 that is not never reaches the player.
	rec = h.do(http.MethodPost, "/v1/audio/speech", speechBody("input", "mislabeled"))
	if rec.Code != http.StatusBadGateway || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("mislabeled: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

// The sound-minutes quotas count the real length of a reply, not the guess
// from its text (20 characters, 2 s).
func TestProxyGeminiSpeechSoundSeconds(t *testing.T) {
	for _, c := range []struct {
		format, stream string
		want           float64
	}{
		{"pcm", "audio", 1}, {"wav", "audio", 1}, {"mp3", "audio", fakeSpeechMP3Seconds},
		{"pcm", "sse", 1}, {"wav", "sse", 1}, {"mp3", "sse", 1}, // 25 audio tokens
	} {
		h, _, _ := geminiSpeechHarness(t)
		if rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("response_format", c.format, "stream_format", c.stream)); rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d", c.format, c.stream, rec.Code)
		}
		if e := h.waitForUsageEvents(1)[0]; e.MediaKind != store.MediaKindSound || e.MediaCount != 1 || e.MediaSeconds != c.want {
			t.Errorf("%s %s: %s %d, %v s, want %v", c.format, c.stream, e.MediaKind, e.MediaCount, e.MediaSeconds, c.want)
		}
	}
}

// A stream Google closes early is a failure in the request log, although it
// reported tokens; the client is told once.
func TestProxyGeminiSpeechStreamInterrupted(t *testing.T) {
	for _, c := range []struct{ input, format, told string }{
		{"cut short", "mp3", CodeUpstreamInterrupted},
		{"cut short", "pcm", CodeUpstreamInterrupted},
		{"overloaded", "mp3", "The model is overloaded."}, // Google's own error
	} {
		h, _, _ := geminiSpeechHarness(t)
		rec := h.do(http.MethodPost, "/v1/audio/speech", speechBody("stream_format", "sse", "input", c.input, "response_format", c.format))
		s := rec.Body.String()
		if rec.Code != http.StatusOK || strings.Count(s, "speech.audio.delta") != 1 || strings.Count(s, `"error"`) != 1 || !strings.Contains(s, c.told) || strings.Contains(s, "speech.audio.done") {
			t.Fatalf("%s %s: %d, events %.300s", c.input, c.format, rec.Code, s[max(0, len(s)-300):])
		}
		e := h.waitForUsageEvents(1)[0]
		if e.ErrorCode != CodeUpstreamInterrupted || e.TokensIn != 10 || e.TokensOut != 12 || e.CostNano == 0 {
			t.Errorf("%s %s: error %q in %d out %d cost %d", c.input, c.format, e.ErrorCode, e.TokensIn, e.TokensOut, e.CostNano)
		}
	}
	// One that ends as it should is not.
	h, _, _ := geminiSpeechHarness(t)
	h.do(http.MethodPost, "/v1/audio/speech", speechBody("stream_format", "sse"))
	wantSpeechUsage(t, h.waitForUsageEvents(1)[0])
}
