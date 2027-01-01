package telemetry

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The method is whatever the caller wrote, and callers without a valid key are
// counted too: invented names must share one series.
func TestInventedMethodsShareOneSeries(t *testing.T) {
	m := New("t", "t")
	before := testutil.CollectAndCount(m.RequestsTotal)
	for i := range 300 {
		m.ObserveGateway("/v1/*", "", "", fmt.Sprintf("X%d", i), 401, time.Millisecond)
	}
	m.ObserveGateway("/v1/*", "", "", "POST", 401, time.Millisecond)
	if got := testutil.CollectAndCount(m.RequestsTotal) - before; got > 2 {
		t.Fatalf("300 invented methods and POST made %d series, want 2", got)
	}
	if got := testutil.ToFloat64(m.RequestsTotal.WithLabelValues("other", "401", "/v1/*", "", "")); got != 300 {
		t.Errorf("method=other counted %v requests, want 300", got)
	}
}
