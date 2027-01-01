package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/auth"
	"github.com/torvanis/janus/internal/store"
)

func TestChatTodayIsWhereThePersonIs(t *testing.T) {
	at := time.Date(2026, 12, 30, 5, 0, 0, 0, time.UTC)
	for _, c := range []struct{ browser, own, want string }{
		{"America/Denver", "Asia/Tokyo", "Tuesday, December 29, 2026 (time zone: America/Denver)"},
		{"", "America/Denver", "Tuesday, December 29, 2026 (time zone: America/Denver)"},
		{"Mars/Olympus", "", "Wednesday, December 30, 2026 (time zone: UTC)"},
		{"Local", "../../etc/passwd", "Wednesday, December 30, 2026 (time zone: UTC)"},
		{"", "", "Wednesday, December 30, 2026 (time zone: UTC)"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set(headerTimeZone, c.browser)
		r = r.WithContext(context.WithValue(r.Context(), ctxUser, &store.User{Timezone: c.own}))
		if got := chatToday(r, at); !strings.HasPrefix(got, "Today is "+c.want+". ") {
			t.Errorf("%q %q: %s", c.browser, c.own, got)
		}
	}
}

// from sends a request as a browser in that time zone does.
func (h *harness) from(t *testing.T, sess *auth.Session, zone, path string, body map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", testOrigin)
	req.Header.Set(headerTimeZone, zone)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: sess.ID})
	req.Header.Set(auth.CSRFHeader, sess.CSRFToken)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
	}
	var out map[string]any
	decodeInto(t, rec, &out)
	return out
}

// dateIn is the day in that zone. Kiritimati and Midway never share one.
func dateIn(t *testing.T, zone string) string {
	t.Helper()
	where, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	return time.Now().In(where).Format("Monday, January 2, 2006")
}

func systemMessage(t *testing.T, h *harness) string {
	t.Helper()
	first := lastUpstreamJSON(t, h)["messages"].([]any)[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("the first message: %v", first)
	}
	return first["content"].(string)
}

// The date comes after everything that stays the same, and is the same with
// every message of the day.
func TestChatTellsTheModelTheDate(t *testing.T) {
	h, sess := chatHarness(t)
	if rec := h.doAsSession(sess, http.MethodPut, "/api/v1/chat/settings", map[string]any{"instructions": "Answer in British English."}); rec.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
	}
	conv := chatConversationFor(t, h, sess, "test-model")
	ask := func(zone, text string) string {
		t.Helper()
		sent := h.from(t, sess, zone, "/api/v1/chat/conversations/"+conv+"/messages", map[string]any{"content": text})
		chatEvents(t, h, sess, sent["run_id"].(string), "")
		return systemMessage(t, h)
	}
	for _, zone := range []string{"Pacific/Kiritimati", "Pacific/Midway"} {
		got := ask(zone, "What day is it?")
		rules, today, _ := strings.Cut(got, "Today is ")
		if !strings.HasPrefix(rules, "Answer in British English.") || !strings.HasPrefix(today, dateIn(t, zone)+" (time zone: "+zone+")") {
			t.Errorf("%s: %q", zone, got)
		}
		if again := ask(zone, "And now?"); again != got {
			t.Errorf("another message of the same day changed the beginning of the request:\n%q\n%q", got, again)
		}
	}
}

// A call has the time zone of the page that asked for it.
func TestVoiceStepsTellTheModelTheDate(t *testing.T) {
	g := newStepsRig(t, false)
	g.e.texts = []string{"What day is it?"}
	conv := g.chat(t, g.sess, "test-model")
	tk := g.h.from(t, g.sess, "Pacific/Kiritimati", "/api/v1/chat/voice/tickets", map[string]any{"conversation_id": conv, "model": "test-model"})
	v, _, err := g.dialPage(t, g.urlA, g.sess, tk["ticket"].(string), testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	v.conv = conv
	v.wait("ready")
	p := &stepsPage{voicePage: v}
	go p.microphone()
	p.talk(1500 * time.Millisecond)
	pipeWait(t, "the answer", func() bool { return p.caption("voice") != "" })
	p.hangUp()
	if want := "Today is " + dateIn(t, "Pacific/Kiritimati"); !g.h.upstreamSaw(want) {
		t.Errorf("the chat model was not told %q", want)
	}
}
