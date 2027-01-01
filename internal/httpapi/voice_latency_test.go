package httpapi

import (
	"context"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/voice"
)

// latencySamples reads how many requests the counter has and the count and sum
// of the gateway latency histogram, for the /v1 endpoints.
func latencySamples(t *testing.T, s *Server) (requests, samples, seconds float64) {
	t.Helper()
	w := httptest.NewRecorder()
	s.MetricsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	line := regexp.MustCompile(`^(janus_requests_total|janus_gateway_latency_seconds_count|janus_gateway_latency_seconds_sum)\{.*endpoint="/v1/\*".*\} (\S+)$`)
	for _, l := range strings.Split(w.Body.String(), "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			t.Fatal(err)
		}
		switch m[1] {
		case "janus_requests_total":
			requests += v
		case "janus_gateway_latency_seconds_count":
			samples += v
		default:
			seconds += v
		}
	}
	return requests, samples, seconds
}

// A voice call lasts as long as people talk: it is counted as a request and
// left out of the latency. An answer the call delegated has a latency of its
// own, from its start to its end.
func TestVoiceCallLengthIsNotGatewayLatency(t *testing.T) {
	g := newVoiceRig(t)
	c, _, err := g.dial(t, g.urlA, "/v1/live/sessions", g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	c.send(delegating("gpt-6-luna"))
	c.wait("session.started")
	g.f.call(0).delegate(t, 0)
	voiceWait(t, "the delegated answer in the metrics", func() bool { n, _, _ := latencySamples(t, g.a); return n == 1 })
	if _, samples, _ := latencySamples(t, g.a); samples != 1 {
		t.Errorf("the delegated answer: %v samples, want its own one", samples)
	}
	c.send(map[string]any{"type": "session.close"})
	c.wait("session.closed")
	voiceWait(t, "the call in the metrics", func() bool { n, _, _ := latencySamples(t, g.a); return n == 2 })
	if _, samples, _ := latencySamples(t, g.a); samples != 1 {
		t.Errorf("%v latency samples, want none for the call", samples)
	}
}

func TestDelegatedAnswerLatencyIsItsOwnLength(t *testing.T) {
	g := newVoiceRig(t)
	token, user, err := g.a.resolveToken(t.Context(), g.h.token)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/v1/live/sessions", nil)
	r = r.WithContext(context.WithValue(context.WithValue(r.Context(), ctxUser, user), ctxToken, token))
	c := g.a.newVoiceCall(r, voice.OpenAILive, time.Now())
	c.meter.backend("gpt-6-luna", g.brain, "")
	answer := voice.Usage{Kind: voice.UsageDelegated, Model: g.brain.Name, Final: true, Tokens: adapter.Usage{TokensIn: 1, TokensOut: 1, Reported: true}}
	answer.Began = time.Now().Add(-time.Minute)
	c.recordDelegated(t.Context(), answer)
	if n, samples, seconds := latencySamples(t, g.a); n != 1 || samples != 1 || seconds < 60 {
		t.Errorf("%v requests, %v samples, %v seconds, want one of a minute", n, samples, seconds)
	}
	answer.Began = time.Time{} // its start was not seen
	c.recordDelegated(t.Context(), answer)
	if n, samples, _ := latencySamples(t, g.a); n != 2 || samples != 1 {
		t.Errorf("%v requests, %v samples, want the second answer counted without a latency", n, samples)
	}
}
