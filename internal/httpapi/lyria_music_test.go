package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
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

// fakeLyria is Google's Generative Language API as Lyria answers it
// (measured live, 2026-12): the native generateContent returns the lyrics
// as a text part and the track as inlineData audio/mpeg; a prompt naming a
// real artist is refused with promptFeedback.blockReason and no candidates;
// the OpenAI-compatible endpoint refuses every Lyria prompt with 400
// "Unhandled generated data mime type: audio/mpeg".
type fakeLyria struct {
	*httptest.Server
	mu    sync.Mutex
	mode  string        // "ok", "block", "error"
	delay time.Duration // silence before the first byte (a track being made)
	paths []string
	keys  []string
}

const lyriaLyrics = "[[A0]]\n[[B1]] Reindeer flying through the night"

func newFakeLyria(t *testing.T) *fakeLyria {
	t.Helper()
	f := &fakeLyria{mode: "ok"}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.keys = append(f.keys, r.Header.Get("x-goog-api-key"))
		mode, delay := f.mode, f.delay
		f.mu.Unlock()
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/v1beta/openai/") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`[{"error":{"code":400,"message":"Unhandled generated data mime type: audio/mpeg","status":"INVALID_ARGUMENT"}}]`))
			return
		}
		if !strings.HasSuffix(r.URL.Path, ":generateContent") {
			http.NotFound(w, r)
			return
		}
		switch mode {
		case "block":
			_, _ = w.Write([]byte(`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":27,"totalTokenCount":27},"modelVersion":"lyria-3.5"}`))
		case "error":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("{\n  \"error\": {\n    \"code\": 400,\n    \"message\": \"Request contains an invalid argument.\",\n    \"status\": \"INVALID_ARGUMENT\"\n  }\n}\n"))
		default:
			lyrics, _ := json.Marshal(lyriaLyrics)
			_, _ = fmt.Fprintf(w, `{"candidates":[{"content":{"parts":[{"text":%s},{"inlineData":{"mimeType":"audio/mpeg","data":%q},"thoughtSignature":"c2ln"}],"role":"model"},"finishReason":"STOP","index":0}],`+
				`"usageMetadata":{"promptTokenCount":32,"totalTokenCount":32},"modelVersion":"lyria-3.5"}`, lyrics, base64Std(mp3Of(100)))
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeLyria) set(mode string) {
	f.mu.Lock()
	f.mode = mode
	f.mu.Unlock()
}

func (f *fakeLyria) last() (path, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) == 0 {
		return "", ""
	}
	return f.paths[len(f.paths)-1], f.keys[len(f.keys)-1]
}

// lyriaUpstream adds a Gemini upstream (OpenAI-compatible base, as Google
// documents it and prod has it) with lyria-3.5 enabled, unpriced (Google
// sells Lyria per song) and granted to everyone.
func lyriaUpstream(t *testing.T, h *harness) *fakeLyria {
	t.Helper()
	ctx := context.Background()
	f := newFakeLyria(t)
	enc, err := h.server.Cipher.Encrypt("google-key")
	if err != nil {
		t.Fatal(err)
	}
	up, err := h.store.CreateUpstream(ctx, "google-lyria", "gemini", f.URL+"/v1beta/openai", enc, "goog…")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertDiscoveredModel(ctx, up.ID, "lyria-3.5", []string{"audio"}); err != nil {
		t.Fatal(err)
	}
	m, err := h.store.ModelByUpstreamAndName(ctx, up.ID, "lyria-3.5")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelRates(ctx, m.ID, store.RateCard{EffectiveFrom: time.Now().UTC().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetModelStatus(ctx, m.ID, store.ModelEnabled); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.CreateGrant(ctx, m.ID, store.ModelKindModel, store.GranteeAllUsers, ""); err != nil {
		t.Fatal(err)
	}
	h.server.InvalidateConfigCache()
	return f
}

func lyriaEvent(t *testing.T, h *harness, n int) *store.UsageEvent {
	t.Helper()
	for _, e := range h.waitForUsageEvents(n) {
		if e.ModelName == "lyria-3.5" {
			return e
		}
	}
	t.Fatal("no lyria-3.5 usage event")
	return nil
}

// A Lyria request on /v1/chat/completions goes to Google's native
// generateContent with the upstream's key, comes back in the OpenAI shape
// (message.audio mp3 + the lyrics as content), and is metered as one song
// of its real length — measured and unpriced, never a silent $0 "reported
// by the provider" (Lyria's usage carries the prompt's tokens only).
func TestLyriaMusicNativeTrackMeteredPerSong(t *testing.T) {
	h := newHarness(t)
	f := lyriaUpstream(t, h)
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "lyria-3.5", "stream": false,
		"messages": []any{map[string]any{"role": "user", "content": "Upbeat Christmas Eurodance about reindeer"}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %.400s", rec.Code, rec.Body.String())
	}
	if path, key := f.last(); path != "/v1beta/models/lyria-3.5:generateContent" || key != "google-key" {
		t.Fatalf("upstream call = %s (key %q), want the native generateContent with the upstream key", path, key)
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Audio   struct{ Data, Format string }
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Choices) != 1 {
		t.Fatalf("reply %.300s %v", rec.Body.String(), err)
	}
	c := resp.Choices[0]
	if c.Message.Audio.Data != base64Std(mp3Of(100)) || c.Message.Audio.Format != "mp3" || c.Message.Content != lyriaLyrics || c.FinishReason != "stop" {
		t.Fatalf("message = %q format %q finish %q (audio %d chars)", c.Message.Content, c.Message.Audio.Format, c.FinishReason, len(c.Message.Audio.Data))
	}
	e := lyriaEvent(t, h, 1)
	if e.MediaKind != store.MediaKindSound || e.MediaCount != 1 || e.MediaSeconds < 2.6 || e.MediaSeconds > 2.62 {
		t.Fatalf("media = %q x%d %.2fs, want sound x1 2.61s", e.MediaKind, e.MediaCount, e.MediaSeconds)
	}
	if e.AccountingMode != usage.AccountingMeasuredUnpriced || e.BilledUnit != "item" || e.BilledQuantity != 1 || e.CostNano != 0 || e.TokensIn != 32 {
		t.Fatalf("accounting = %s %s x%v cost %d tokens in %d", e.AccountingMode, e.BilledUnit, e.BilledQuantity, e.CostNano, e.TokensIn)
	}
}

// With a per-song price line (catalog format 2: price_item_nanousd@kind=song)
// the track is billed at it: one song, the line named, the cost in the
// response header and on the row.
func TestLyriaMusicPricedPerSongLine(t *testing.T) {
	h := newHarness(t)
	lyriaUpstream(t, h)
	m, err := h.store.ModelsByName(context.Background(), "lyria-3.5")
	if err != nil || len(m) != 1 {
		t.Fatalf("lyria-3.5: %v %v", m, err)
	}
	line := usage.LineItem + "@" + usage.CondKind + "=song"
	if rec := h.doAsSession(adminSession(t, h), http.MethodPatch, "/api/v1/admin/models/"+m[0].ID,
		map[string]any{"price_lines": map[string]any{line: 0.08}}); rec.Code != http.StatusOK {
		t.Fatalf("price line: %d %s", rec.Code, rec.Body.String())
	}
	h.server.InvalidateConfigCache()
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "lyria-3.5",
		"messages": []any{map[string]any{"role": "user", "content": "calm piano"}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %.300s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Janus-Cost-USD"); got != "0.08" {
		t.Fatalf("X-Janus-Cost-USD = %q", got)
	}
	e := lyriaEvent(t, h, 1)
	if e.AccountingMode != usage.AccountingMeasured || e.CostNano != 80_000_000 || e.BilledUnit != "item" || e.BilledQuantity != 1 ||
		e.BilledLine != "price_item_nanousd@kind=song" || e.MediaCount != 1 {
		t.Fatalf("priced = %s cost %d %s x%v line %q media x%d", e.AccountingMode, e.CostNano, e.BilledUnit, e.BilledQuantity, e.BilledLine, e.MediaCount)
	}
}

// Google refuses a prompt that names a real artist with promptFeedback
// (no candidates). The caller gets finish_reason content_filter and the
// reason in OpenAI's message.refusal; nothing was made, so the event counts
// no track and is not billable.
func TestLyriaMusicBlockedPromptSaysWhy(t *testing.T) {
	h := newHarness(t)
	f := lyriaUpstream(t, h)
	f.set("block")
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "lyria-3.5",
		"messages": []any{map[string]any{"role": "user", "content": "In the style of Eiffel 65 Blue"}}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %.400s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Refusal string `json:"refusal"`
				Audio   *struct{ Data string }
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Choices) != 1 {
		t.Fatalf("reply %.300s %v", rec.Body.String(), err)
	}
	c := resp.Choices[0]
	if c.FinishReason != "content_filter" || c.Message.Refusal != "Google's content filter blocked this prompt (PROHIBITED_CONTENT)" || c.Message.Audio != nil {
		t.Fatalf("blocked reply = finish %q refusal %q audio %v", c.FinishReason, c.Message.Refusal, c.Message.Audio)
	}
	e := lyriaEvent(t, h, 1)
	if e.MediaKind != store.MediaKindSound || e.MediaCount != 0 || e.MediaSeconds != 0 {
		t.Fatalf("blocked media = %q x%d %.1fs, want sound x0 0s", e.MediaKind, e.MediaCount, e.MediaSeconds)
	}
	if e.AccountingMode != usage.AccountingNone || e.BilledQuantity != 0 || e.CostNano != 0 || e.FinishReason != "PROHIBITED_CONTENT" {
		t.Fatalf("blocked accounting = %s x%v cost %d finish %q", e.AccountingMode, e.BilledQuantity, e.CostNano, e.FinishReason)
	}
}

// Chat's create_music: a track lands on the reply; a blocked prompt puts
// Google's reason and what to do in the activity and tells the model to
// reword and retry; any other provider error reaches the activity in words.
func TestChatMusicLyriaTrackBlockAndError(t *testing.T) {
	h, sess := chatHarness(t)
	tool := newFakeToolUpstream(t, h)
	f := lyriaUpstream(t, h)
	activity := func(done map[string]any) map[string]any {
		t.Helper()
		acts, _ := done["activity"].([]any)
		for _, a := range acts {
			if m := a.(map[string]any); m["type"] == "create_music" {
				return m
			}
		}
		t.Fatalf("no create_music activity: %v", done)
		return nil
	}

	tool.call = []struct{ name, args string }{{"create_music", `{"prompt":"Upbeat Christmas Eurodance about reindeer"}`}}
	_, done := toolChat(t, h, sess, map[string]any{"content": "Make a Christmas Eurodance song"})
	atts, _ := done["attachments"].([]any)
	if done["status"] != store.ChatStatusComplete || len(atts) != 1 || atts[0].(map[string]any)["kind"] != "audio" || atts[0].(map[string]any)["mime"] != "audio/mpeg" {
		t.Fatalf("music reply = %v", done)
	}
	if a := activity(done); a["status"] != "done" {
		t.Fatalf("activity = %v", a)
	}
	if last := tool.lastChat(); !strings.Contains(last, "Created the track with lyria-3.5") || !strings.Contains(last, "Reindeer flying") {
		t.Fatalf("model not told about the track and lyrics: %.600s", last)
	}

	f.set("block")
	tool.call = []struct{ name, args string }{{"create_music", `{"prompt":"In the style of Eiffel 65 Blue (Da Ba Dee)"}`}}
	_, done = toolChat(t, h, sess, map[string]any{"content": "Make it like Eiffel 65 Blue"})
	a := activity(done)
	want := "Google's content filter blocked this prompt (PROHIBITED_CONTENT). Describe the style without naming a real artist or song."
	if a["status"] != "failed" || a["error"] != want {
		t.Fatalf("blocked activity = %v, want failed %q", a, want)
	}
	if atts, _ := done["attachments"].([]any); len(atts) != 0 {
		t.Fatalf("blocked prompt left attachments: %v", atts)
	}
	if last := tool.lastChat(); !strings.Contains(last, "PROHIBITED_CONTENT") || !strings.Contains(last, "without naming any real artist or song") ||
		!strings.Contains(last, "call create_music again") {
		t.Fatalf("model not told why or to reword: %.800s", last)
	}

	f.set("error")
	tool.call = []struct{ name, args string }{{"create_music", `{"prompt":"calm piano"}`}}
	_, done = toolChat(t, h, sess, map[string]any{"content": "Make calm piano"})
	if a := activity(done); a["status"] != "failed" || !strings.Contains(fmt.Sprint(a["error"]), "Request contains an invalid argument") || strings.Contains(fmt.Sprint(a["error"]), "{") {
		t.Fatalf("error activity = %v", a)
	}
}
