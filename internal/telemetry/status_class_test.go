package telemetry

import "testing"

// A request the caller stopped (499) gets its own class, so a person
// pressing Stop never shows up in 4xx error rates.
func TestStatusClassKeepsStopsOutOfErrors(t *testing.T) {
	for status, want := range map[int]string{200: "2xx", 302: "3xx", 404: "4xx", 429: "4xx", 499: "stopped", 500: "5xx", 503: "5xx"} {
		if got := StatusClass(status); got != want {
			t.Errorf("StatusClass(%d) = %q, want %q", status, got, want)
		}
	}
}
