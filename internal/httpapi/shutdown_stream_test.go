package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestShutdownCutStreamIsMetered: a stream still open when the shutdown
// grace period ends is cut by CutStreams. The client gets an in-band error
// after the text already relayed, and the usage event is written with the
// tokens relayed so far, before Drain returns. Before, http.Server.Shutdown
// returned with the handler still running and the process exited under it:
// no error frame, no usage row (seen in rolling-restart tests with streams over 40 s).
func TestShutdownCutStreamIsMetered(t *testing.T) {
	h := newHarness(t)
	h.streamFrames = []string{
		`data: {"choices":[{"delta":{"content":"The lighthouse keeper "}}]}`,
		`data: {"choices":[{"delta":{"content":"climbed the stairs"}}]}`,
	}
	h.streamHold = make(chan struct{})
	h.streamSent = make(chan struct{}, 1)
	t.Cleanup(func() { close(h.streamHold) })

	done := make(chan struct{})
	var code int
	var body string
	go func() {
		defer close(done)
		rec := h.do(http.MethodPost, "/v1/chat/completions", chatBody("tell me a long story", true))
		code, body = rec.Code, rec.Body.String()
	}()
	select {
	case <-h.streamSent:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream never started streaming")
	}
	time.Sleep(50 * time.Millisecond) // let the gateway relay the frames

	// What main.go does once Shutdown gave up on the grace period.
	h.server.CutStreams()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was not ended by CutStreams")
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.server.Drain(drainCtx); err != nil {
		t.Fatalf("drain after the cut: %v", err)
	}

	if code != http.StatusOK {
		t.Fatalf("status = %d; the stream had started", code)
	}
	if !strings.Contains(body, "climbed the stairs") {
		t.Fatalf("the text relayed before the cut is missing: %s", body)
	}
	if !strings.Contains(body, "shutting down") || !strings.Contains(body, `"code":"server_error"`) {
		t.Fatalf("no in-band shutdown error frame: %s", body)
	}
	events := h.waitForUsageEvents(1)
	e := events[0]
	if e.ErrorCode != CodeServerError {
		t.Errorf("usage error_code = %q, want %q", e.ErrorCode, CodeServerError)
	}
	if e.TokensOut <= 0 {
		t.Errorf("usage tokens_out = %d; the text relayed before the cut must be metered", e.TokensOut)
	}
	if e.HTTPStatus != http.StatusOK {
		t.Errorf("usage http_status = %d, want 200 (the stream had started)", e.HTTPStatus)
	}
}

// TestCutStreamsIsIdempotentAndStopsLaterStreams: CutStreams may be called
// more than once, and a stream that starts after it is ended at once.
func TestCutStreamsIsIdempotentAndStopsLaterStreams(t *testing.T) {
	h := newHarness(t)
	h.streamFrames = []string{`data: {"choices":[{"delta":{"content":"Hello"}}]}`}
	h.streamHold = make(chan struct{})
	t.Cleanup(func() { close(h.streamHold) })
	h.server.CutStreams()
	h.server.CutStreams()
	done := make(chan string)
	go func() {
		done <- h.do(http.MethodPost, "/v1/chat/completions", chatBody("hi", true)).Body.String()
	}()
	select {
	case body := <-done:
		if !strings.Contains(body, "shutting down") {
			t.Fatalf("no shutdown error frame: %s", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stream started after CutStreams was not ended")
	}
	h.waitForUsageEvents(1)
}
