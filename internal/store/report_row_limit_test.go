package store

import "testing"

// Tests in other packages lower this limit (LowerReportRowLimit); here is the
// value a report runs with.
func TestReportRowLimit(t *testing.T) {
	if reportMaxRows != 250_000 {
		t.Errorf("a report may read %d rows, want 250000", reportMaxRows)
	}
	restore := LowerReportRowLimit(10)
	if reportMaxRows != 10 {
		t.Error("the limit was not lowered")
	}
	restore()
	if reportMaxRows != 250_000 {
		t.Errorf("the limit was not restored: %d", reportMaxRows)
	}
}
