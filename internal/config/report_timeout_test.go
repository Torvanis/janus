package config

import (
	"strings"
	"testing"
	"time"
)

func TestReportRunTimeout(t *testing.T) {
	load := func(v string) (*Config, error) {
		setBaseline(t)
		setDevAuth(t)
		t.Setenv("JANUS_PUBLIC_URL", "http://127.0.0.1:8080")
		t.Setenv("JANUS_REPORT_RUN_TIMEOUT", v)
		return Load()
	}
	for v, want := range map[string]time.Duration{"": 10 * time.Minute, "25m": 25 * time.Minute, "90s": 90 * time.Second, "600": 10 * time.Minute} {
		c, err := load(v)
		if err != nil || c.ReportRunTimeout != want {
			t.Fatalf("JANUS_REPORT_RUN_TIMEOUT=%q: %v %v, want %v", v, c, err, want)
		}
	}
	for _, bad := range []string{"soon", "5s", "48h", "-1m"} {
		if _, err := load(bad); err == nil || !strings.Contains(err.Error(), "JANUS_REPORT_RUN_TIMEOUT") {
			t.Fatalf("JANUS_REPORT_RUN_TIMEOUT=%q must fail naming the variable: %v", bad, err)
		}
	}
}
