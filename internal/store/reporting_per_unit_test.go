package store

import "testing"

// The model migration report's cost per request is a per-request amount:
// it shows exactly; its recorded cost is a total and reads "<$0.01".
func TestReportMigrationCostPerRequestIsPerUnit(t *testing.T) {
	for _, c := range reportMigrationColumns {
		if want := c.Key == "cost_per_request_usd"; c.PerUnit != want {
			t.Errorf("column %s PerUnit = %v, want %v", c.Key, c.PerUnit, want)
		}
	}
}
