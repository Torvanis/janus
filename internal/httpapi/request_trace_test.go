package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/torvanis/janus/internal/store"
)

// logTo sends the harness's log, and the default log, to a buffer.
func logTo(t *testing.T, h *harness) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	l := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	old := slog.Default()
	slog.SetDefault(l)
	t.Cleanup(func() { slog.SetDefault(old) })
	h.server.Logger = l
	h.server.router = nil
	h.handler = h.server.Handler()
	return buf
}

func logLine(buf *bytes.Buffer, msg string) string {
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, `"msg":"`+msg+`"`) {
			return line
		}
	}
	return ""
}

func TestAccessLogNamesTheSignedInPerson(t *testing.T) {
	h := newHarness(t)
	session, err := h.server.Sessions.Create(context.Background(), h.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	buf := logTo(t, h)
	want := `"user_id":"` + h.user.ID + `"`
	if rec := h.do(http.MethodGet, "/api/v1/me", nil); rec.Code != http.StatusOK || !strings.Contains(logLine(buf, "http request"), want) {
		t.Errorf("token: %d %s", rec.Code, logLine(buf, "http request"))
	}
	buf.Reset()
	if rec := h.doAsSession(session, http.MethodGet, "/api/v1/me", nil); rec.Code != http.StatusOK || !strings.Contains(logLine(buf, "http request"), want) {
		t.Errorf("session: %d %s", rec.Code, logLine(buf, "http request"))
	}
	buf.Reset()
	h.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !strings.Contains(logLine(buf, "http request"), `"user_id":""`) {
		t.Errorf("anonymous: %s", logLine(buf, "http request"))
	}
}

// A crash inside a request can be found again: the request log has the row, the
// access log the line, and the panic its stack, all under the client's ID.
func TestCrashedRequestLeavesATrace(t *testing.T) {
	h := newHarness(t)
	buf := logTo(t, h)
	q := h.server.Quota
	h.server.Quota = nil // stands in for any nil dereference in the pipeline
	rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "test-model", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	h.server.Quota = q
	h.server.pending.Wait(context.Background())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	id := rec.Header().Get("X-Janus-Request-ID")
	rows, _, err := h.store.ListRequests(context.Background(), store.RequestFilter{Limit: 10, IncludeInternal: true})
	if err != nil || len(rows) != 1 {
		t.Fatalf("request-log rows = %d, %v; want 1", len(rows), err)
	}
	if e := rows[0]; e.RequestID != id || e.HTTPStatus != 500 || e.ErrorCode != CodeServerError || e.UserID != h.user.ID || e.ModelName != "test-model" {
		t.Errorf("row = request %q status %d code %q user %q model %q", e.RequestID, e.HTTPStatus, e.ErrorCode, e.UserID, e.ModelName)
	}
	line := logLine(buf, "http request")
	if !strings.Contains(line, `"status":500`) || !strings.Contains(line, `"level":"ERROR"`) || !strings.Contains(line, id) {
		t.Errorf("access-log line: %q", line)
	}
	if p := logLine(buf, "panic recovered"); !strings.Contains(p, "handleProxy") || !strings.Contains(p, "quota/engine.go") || !strings.Contains(p, id) {
		t.Errorf("the panic log does not say where it happened: %q", p)
	}
	if strings.Contains(rec.Body.String(), "goroutine") {
		t.Error("the stack reached the client")
	}
}

// A person leaving a page is not a fault of the gateway.
func TestLeavingAPageIsNotLoggedAsAnError(t *testing.T) {
	h := newHarness(t)
	buf := logTo(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/requests", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	WriteError(rec, r, fmt.Errorf("query: %w", context.Canceled))
	if rec.Code != StatusClientClosedRequest || strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("canceled request: %d, log %s", rec.Code, buf)
	}
	gone := &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}
	WriteJSON(failingWriter{httptest.NewRecorder(), gone}, http.StatusOK, map[string]any{"a": 1})
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("broken pipe: %s", buf)
	}

	// Real faults keep their error line, whether or not somebody waits.
	WriteError(httptest.NewRecorder(), r, errors.New("disk full"))
	if !strings.Contains(logLine(buf, "unhandled error"), "disk full") {
		t.Error("a real error of a canceled request is hidden")
	}
	buf.Reset()
	rec = httptest.NewRecorder()
	WriteError(rec, httptest.NewRequest(http.MethodGet, "/x", nil), fmt.Errorf("query: %w", context.Canceled))
	if rec.Code != http.StatusInternalServerError || logLine(buf, "unhandled error") == "" {
		t.Errorf("work canceled while the caller still waits: %d, log %s", rec.Code, buf)
	}
	buf.Reset()
	WriteJSON(httptest.NewRecorder(), http.StatusOK, map[string]any{"a": make(chan int)})
	if !strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Error("a value that cannot be encoded is not logged as an error")
	}
}

type failingWriter struct {
	http.ResponseWriter
	err error
}

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }
