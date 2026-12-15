//go:build !fips

package reporting

import "testing"

// PDF chart axes: a non-zero dollar tick under one cent reads "<$0.01", not "$0".
func TestAxisValueSubCentUSD(t *testing.T) {
	for in, want := range map[float64]string{0: "$0", .005: "<$0.01", -.005: "-<$0.01", .25: "$0.25", 5: "$5", 2500: "$2.5k"} {
		if got := axisValue(in, "USD"); got != want {
			t.Errorf("axisValue(%v) = %q, want %q", in, got, want)
		}
	}
}
