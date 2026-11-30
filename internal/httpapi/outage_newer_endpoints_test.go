package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/torvanis/janus/internal/quota"
	"github.com/torvanis/janus/internal/store"
)

// Endpoints added after the failover hardening answer a database outage the
// same way /v1/models and the proxy do: a retryable 503 with Retry-After,
// never a 500.
func TestNewerEndpointsDatabaseOutageIs503(t *testing.T) {
	t.Run("gemini native model list", func(t *testing.T) {
		h := outageHarness(t)
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.gem(http.MethodGet, "/v1beta/models", ""))
	})
	t.Run("video job list", func(t *testing.T) {
		h := outageHarness(t)
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodGet, "/v1/videos", nil))
	})
	t.Run("video job lookup", func(t *testing.T) {
		h := outageHarness(t)
		h.breakDatabase()
		assertDatabaseUnavailable(t, h.do(http.MethodGet, "/v1/videos/video_janus_0123456789abcdef", nil))
	})
	t.Run("media quota fails closed with 503", func(t *testing.T) {
		h := newHarness(t)
		createQuota(t, h, store.MetricImageCount, 3)
		h.breakDatabase()
		event := &store.UsageEvent{RequestID: "req-outage"}
		apiErr := h.server.reserveMedia(context.Background(), quota.Subject{UserID: h.user.ID}, "model-x", nil,
			quota.Media{Kind: store.MediaKindImage, Count: 1}, event)
		if apiErr == nil || apiErr.Status() != http.StatusServiceUnavailable || apiErr.RetryAfter != authUnavailableRetryAfter {
			t.Fatalf("media quota during an outage = %+v; want the retryable 503", apiErr)
		}
	})
}
