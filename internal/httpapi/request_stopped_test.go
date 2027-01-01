package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/usage"
)

// A request the caller stopped (a Chat reply stopped, an API client that hung
// up) is recorded as 499 request.stopped — not as the 500/503 the cancelled
// upstream call used to leave behind — and it is no fault of the upstream:
// no upstream error is counted, no pool member is failed, nothing is retried.

// doCancelled sends a proxy request and cancels its context once the
// upstream has started working on it (started is signalled by the fake).
func (h *harness) doCancelled(t *testing.T, path string, body map[string]any, started <-chan struct{}) *httptest.ResponseRecorder {
	t.Helper()
	encoded, _ := json.Marshal(body)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)
	go func() {
		select {
		case <-started:
			time.Sleep(50 * time.Millisecond)
		case <-time.After(10 * time.Second):
		}
		cancel()
	}()
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// signal notes that the upstream started, without ever blocking it.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// hold keeps an upstream call open until the caller goes away (bounded, so
// a broken test fails instead of hanging).
func hold(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

func assertStopped(t *testing.T, ev *store.UsageEvent) {
	t.Helper()
	if ev.HTTPStatus != StatusClientClosedRequest || ev.ErrorCode != CodeRequestStopped {
		t.Fatalf("recorded %d %q, want 499 %q", ev.HTTPStatus, ev.ErrorCode, CodeRequestStopped)
	}
	if ev.TokensOut != 0 || ev.CostNano != 0 {
		t.Fatalf("a stop before any output cost %d nano for %d tokens, want 0", ev.CostNano, ev.TokensOut)
	}
}

func TestStoppedNonStreamingCallRecords499(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, 1)
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		}
		_, _ = io.ReadAll(r.Body) // the server notices a gone client only after the body
		signal(started)
		hold(r)
	})
	before := testutil.ToFloat64(h.server.Metrics.UpstreamErrors.WithLabelValues(h.model.UpstreamName, "unreachable"))
	h.doCancelled(t, "/v1/chat/completions", map[string]any{
		"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}},
	}, started)
	ev := h.waitForUsageEvents(1)[0]
	assertStopped(t, ev)
	if ev.AccountingMode != usage.AccountingNone {
		t.Errorf("accounting = %q, want %q", ev.AccountingMode, usage.AccountingNone)
	}
	if after := testutil.ToFloat64(h.server.Metrics.UpstreamErrors.WithLabelValues(h.model.UpstreamName, "unreachable")); after != before {
		t.Errorf("a stop counted as an upstream error (%v -> %v); it feeds the upstream alert", before, after)
	}
	if n := testutil.ToFloat64(h.server.Metrics.PolicyRejections.WithLabelValues(CodeRequestStopped)); n != 0 {
		t.Errorf("a stop counted as a policy rejection: %v", n)
	}
}

// The caller stops while the reply body is still arriving (headers already
// sent by the upstream): still a stop, not the upstream's 200.
func TestStoppedWhileReadingBufferedReplyRecords499(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{}, 1)
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"x","choices":[`))
		w.(http.Flusher).Flush()
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		}
		_, _ = io.ReadAll(r.Body) // the server notices a gone client only after the body
		signal(started)
		hold(r)
	})
	h.doCancelled(t, "/v1/chat/completions", map[string]any{
		"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}},
	}, started)
	assertStopped(t, h.waitForUsageEvents(1)[0])
}

func TestStoppedImageGenerationRecords499(t *testing.T) {
	h := newHarness(t)
	addImageModel(t, h, "test-image")
	started := make(chan struct{}, 1)
	repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
			return
		}
		_, _ = io.ReadAll(r.Body) // the server notices a gone client only after the body
		signal(started)
		hold(r)
	})
	h.doCancelled(t, "/v1/images/generations", map[string]any{"model": "test-image", "prompt": "a lighthouse"}, started)
	ev := h.waitForUsageEvents(1)[0]
	if ev.EndpointPath != "/v1/images/generations" {
		t.Fatalf("event for %s", ev.EndpointPath)
	}
	assertStopped(t, ev)
}

// Real upstream failures keep their status: a 503 from the provider is
// still a 503, and an upstream timeout (nobody stopped anything) is still
// the timeout's status.
func TestUpstreamFailuresAreNotStops(t *testing.T) {
	t.Run("upstream 503", func(t *testing.T) {
		h := newHarness(t)
		repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusServiceUnavailable)
		})
		rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{
			"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		ev := h.waitForUsageEvents(1)[0]
		if rec.Code != http.StatusServiceUnavailable || ev.HTTPStatus != http.StatusServiceUnavailable || ev.ErrorCode == CodeRequestStopped {
			t.Fatalf("upstream 503 answered %d, recorded %d %q", rec.Code, ev.HTTPStatus, ev.ErrorCode)
		}
	})
	t.Run("upstream timeout", func(t *testing.T) {
		h := newHarness(t)
		h.server.Config.UpstreamTTFBTimeout = 200 * time.Millisecond
		repointUpstream(t, h, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
			}
		})
		rec := h.do(http.MethodPost, "/v1/chat/completions", map[string]any{
			"model": "test-model", "messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		ev := h.waitForUsageEvents(1)[0]
		if rec.Code != http.StatusServiceUnavailable || ev.HTTPStatus != http.StatusServiceUnavailable || ev.ErrorCode != CodeUpstreamDown {
			t.Fatalf("upstream timeout answered %d, recorded %d %q; want 503 %q as before", rec.Code, ev.HTTPStatus, ev.ErrorCode, CodeUpstreamDown)
		}
	})
}

// A caller that stops a pooled request is not the member's fault: the
// member is not failed (no breaker, no ejection) and the request is not
// tried again on another member.
func TestStoppedPoolRequestsDoNotFailTheMember(t *testing.T) {
	h := newHarness(t)
	_, engines := seedPool(t, h, "round_robin", "off", "a", "b")
	for _, e := range engines {
		e.slowMs.Store(5000)
	}
	const n = 4
	for i := 0; i < n; i++ {
		before := engines[0].count() + engines[1].count()
		started := make(chan struct{}, 1)
		go func() {
			for engines[0].count()+engines[1].count() == before {
				time.Sleep(5 * time.Millisecond)
			}
			signal(started)
		}()
		h.doCancelled(t, "/v1/chat/completions", map[string]any{
			"model": "qwen-pool", "messages": []map[string]string{{"role": "user", "content": "slow"}},
		}, started)
	}
	h.server.pending.Wait(context.Background())
	if total := engines[0].count() + engines[1].count(); total != n {
		t.Fatalf("%d stopped requests reached the members %d times: a stop must not be retried", n, total)
	}
	if ej, err := h.store.PoolMemberEjections(context.Background(), time.Now().UTC()); err != nil || len(ej) != 0 {
		t.Fatalf("members ejected after stops: %+v %v", ej, err)
	}
	stopped := 0
	for _, ev := range h.waitForUsageEvents(n) {
		if ev.HTTPStatus == StatusClientClosedRequest {
			stopped++
		}
	}
	if stopped != n {
		t.Fatalf("%d of %d stopped pool requests recorded 499", stopped, n)
	}
}
