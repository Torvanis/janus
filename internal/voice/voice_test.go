package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestForModel(t *testing.T) {
	for name, want := range map[string]Protocol{
		"gpt-live-1.2": OpenAILive, "gpt-live-1": OpenAILive, "gpt-realtime-2.1": OpenAIRealtime, "gpt-realtime-2.1-mini": OpenAIRealtime,
		"gpt-4o-realtime-preview": OpenAIRealtime, "gpt-live-transcribe": "", "gpt-realtime-whisper": "", "gpt-realtime-translate": "",
		"gpt-6": "", "grok-voice-3.0": XAIRealtime, "grok-voice-latest": XAIRealtime, "grok-4.7": "", "gemini-live-1": "",
	} {
		if got, ok := ForModel(name); got != want || ok != (want != "") {
			t.Errorf("%s = %q %v, want %q", name, got, ok, want)
		}
	}
}

func TestDecodeKeepsOneMeaning(t *testing.T) {
	ev, err := Decode([]byte(`{"type":"a","n":12345678901234567890,"type":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(Encode(ev)); got != `{"n":12345678901234567890,"type":"b"}` {
		t.Errorf("got %s", got)
	}
	for _, bad := range []string{``, `null`, `[]`, `{"a":1}{"b":2}`, `{`} {
		if _, err := Decode([]byte(bad)); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestToolsThatRunAtTheProvider(t *testing.T) {
	try := func(r Rules, tool string) bool {
		return checkTools(map[string]any{"tools": []any{map[string]any{"type": tool}}}, "tools", r) == nil
	}
	for tool, want := range map[string]bool{"function": true, "mcp": false, "web_search": false, "web_search_preview": false, "file_search": false, "": false} {
		if try(Rules{}, tool) != want {
			t.Errorf("%q allowed = %v", tool, !want)
		}
	}
	if !try(Rules{MCP: true}, "mcp") || try(Rules{MCP: true}, "web_search") || !try(Rules{WebSearch: true}, "web_search") || try(Rules{WebSearch: true, MCP: true}, "code_interpreter") {
		t.Error("an administrator's switch does not do what it says")
	}
}

func TestOutboxPacesSpeechAndLetsEventsOvertake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	o := NewOutbox(100 * time.Millisecond)
	for range 4 {
		o.Push(ctx, Event{Raw: []byte("audio"), AudioMs: 100, Ordered: true})
	}
	o.Push(ctx, Event{Raw: []byte("done"), Ordered: true})
	o.Push(ctx, Event{Raw: []byte("urgent")})
	began := time.Now()
	var got []string
	for range 6 {
		raw, ok := o.Next(ctx)
		if !ok {
			t.Fatal("ended early")
		}
		got = append(got, string(raw))
	}
	if strings.Join(got, " ") != "urgent audio audio audio audio done" {
		t.Errorf("order: %v", got)
	}
	// 400 ms of speech, the last piece due when 300 ms were handed out less
	// the 100 ms lead.
	if took := time.Since(began); took < 180*time.Millisecond || took > 2*time.Second {
		t.Errorf("took %s", took)
	}
	o.Push(ctx, Event{Raw: []byte("audio"), AudioMs: 5000, Ordered: true})
	o.Push(ctx, Event{Raw: []byte("audio"), AudioMs: 5000, Ordered: true})
	if d := o.DropSpeech(); d != 10*time.Second {
		t.Errorf("dropped %s", d)
	}
	o.Push(ctx, Event{Raw: []byte("more"), AudioMs: 5000, Ordered: true})
	o.Cut([]byte("last"))
	o.Push(ctx, Event{Raw: []byte("late")})
	if raw, _ := o.Next(ctx); string(raw) != "last" {
		t.Errorf("after the cut: %s", raw)
	}
	if raw, ok := o.Next(ctx); ok {
		t.Errorf("still delivers %s", raw)
	}
}

func TestWindowGivesOutWholeWords(t *testing.T) {
	var w Window
	now := time.Now()
	w.Add("Proj", now)
	if text, _, _, ok := w.Next(false); ok {
		t.Fatalf("half a word was given out: %q", text)
	}
	w.Add("ect Fal", now)
	if text, from, _, ok := w.Next(false); !ok || text != "Project " || from != 0 {
		t.Fatalf("%q %d %v", text, from, ok)
	}
	if !w.Quiet(now.Add(time.Second), time.Second/2) || w.Quiet(now, time.Second) {
		t.Error("quiet")
	}
	if text, from, _, ok := w.Next(true); !ok || text != "Project Fal" || from != 8 {
		t.Fatalf("%q %d %v", text, from, ok)
	}
	// Long speech is forgotten, its offsets are not.
	w.Add(" "+strings.Repeat("é b ", 8000), now)
	if _, _, base, _ := w.Next(false); base != 0 {
		t.Errorf("base %d", base)
	}
	w.Add("end ", now)
	text, from, base, ok := w.Next(false)
	if !ok || text[from:] != "end " || base == 0 || len(text) > windowKeep+16 || !strings.HasPrefix(strings.TrimLeft(text, " b"), "é") {
		t.Errorf("from %d base %d len %d %q", from, base, len(text), text[:8])
	}
}

// The handshake uses SHA-1, which GODEBUG=fips140=only refuses: it must work
// there too (make test-fips runs this), over TLS that keeps the FIPS rules.
func TestSocketRoundTrip(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		_, raw, err := c.Read(r.Context())
		if err != nil {
			t.Error(err)
			return
		}
		_ = c.Write(r.Context(), websocket.MessageText, raw)
		_ = c.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := Dial(ctx, srv.Client(), "wss"+strings.TrimPrefix(srv.URL, "https"), http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("a", 1<<20)
	if err := c.Write(ctx, websocket.MessageText, []byte(big)); err != nil {
		t.Fatal(err)
	}
	if _, raw, err := c.Read(ctx); err != nil || string(raw) != big {
		t.Fatalf("%d bytes, %v", len(raw), err)
	}
}
