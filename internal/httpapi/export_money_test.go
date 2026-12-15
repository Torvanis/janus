package httpapi

import "testing"

func TestExactUSDKeepsEveryRecordedDigit(t *testing.T) {
	cases := map[int64]string{
		0:             "0.000000",
		4_200:         "0.0000042",
		1:             "0.000000001",
		9_999_900:     "0.0099999",
		10_000_000:    "0.010000",
		1_500_000_000: "1.500000",
		-4_200:        "-0.0000042",
		1_234_567_891: "1.234567891",
	}
	for in, want := range cases {
		if got := exactUSD(in); got != want {
			t.Errorf("exactUSD(%d) = %q, want %q", in, got, want)
		}
	}
}
