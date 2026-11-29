package config

import (
	"strings"
	"testing"
)

func TestReportQueueSettings(t *testing.T) {
	load := func(kv ...string) (*Config, error) {
		setBaseline(t)
		setDevAuth(t)
		t.Setenv("JANUS_PUBLIC_URL", "http://127.0.0.1:8080")
		for _, k := range []string{"JANUS_REPORT_WORKERS", "JANUS_REPORT_MAX_CONCURRENT", "JANUS_REPORT_SCHEDULE_SLOTS", "JANUS_REPORT_EXECUTOR"} {
			t.Setenv(k, "")
		}
		for i := 0; i < len(kv); i += 2 {
			t.Setenv(kv[i], kv[i+1])
		}
		return Load()
	}
	c, err := load()
	if err != nil || c.ReportWorkers != 1 || c.ReportMaxConcurrent != 2 || c.ReportScheduleSlots != 1 || c.ReportExecutor != "planner" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	if c, err = load("JANUS_REPORT_EXECUTOR", " Single "); err != nil || c.ReportExecutor != "single" {
		t.Fatalf("single executor: %+v %v", c, err)
	}
	c, err = load("JANUS_REPORT_WORKERS", "0", "JANUS_REPORT_MAX_CONCURRENT", "6", "JANUS_REPORT_SCHEDULE_SLOTS", "0")
	if err != nil || c.ReportWorkers != 0 || c.ReportMaxConcurrent != 6 || c.ReportScheduleSlots != 0 {
		t.Fatalf("explicit: %+v %v", c, err)
	}
	for _, bad := range [][2]string{{"JANUS_REPORT_WORKERS", "-1"}, {"JANUS_REPORT_WORKERS", "many"}, {"JANUS_REPORT_MAX_CONCURRENT", "0"}, {"JANUS_REPORT_SCHEDULE_SLOTS", "-2"}, {"JANUS_REPORT_EXECUTOR", "chunky"}} {
		if _, err := load(bad[0], bad[1]); err == nil || !strings.Contains(err.Error(), bad[0]) {
			t.Fatalf("%s=%s must fail naming the variable: %v", bad[0], bad[1], err)
		}
	}
}
