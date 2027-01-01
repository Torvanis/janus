package detect

import (
	"fmt"
	"strings"
	"testing"
)

const testNPI = "1234567893" // the example of the CMS

// A provider number is found where something says that it is one.
func TestProviderNumberWithALabel(t *testing.T) {
	gap := func(n int) string { return strings.Repeat("x ", n/2) }
	for _, text := range []string{
		"NPI 1234567893", "npi: 1234567893", "NPI#1234567893", "The provider is 1234567893.", "Providers: 1245319599, 1234567893",
		"1234567893 is the NPI", "1234567893 (provider)", "N.P.I. 1234567893", "my n p i is 1234567893",
		`{"npi":"1234567893"}`, `{"npi": 1234567893}`, `{"provider_npi":1234567893}`, `{"npiNumber":"1234567893"}`, `{"billingProviderNPI":"1234567893"}`,
		`{\"npi\":\"1234567893\"}`, "npi=1234567893", `{"npis":["1245319599","1679576722","1234567893"]}`,
		"name,npi,city\nAnn,1234567893,Rome\n", "name\tNPI\nAnn\t1234567893", "| Name | NPI |\n|---|---|\n| Ann | 1234567893 |",
		"NPI,name\n" + strings.Repeat("1245319599,Someone with a rather long name\n", 50) + "1234567893,Ann\n",
		"NPI " + gap(LabelReach-2) + "1234567893", "1234567893 " + gap(LabelReach-2) + "NPI",
	} {
		found := false
		for _, m := range NewPIIDetector(PIIOptions{}).Detect(text) {
			found = found || m.RuleID == string(ClassNPI) && m.Text == testNPI
		}
		if !found {
			t.Errorf("not found in %.90q", text)
		}
	}
}

// Without one it is a number like any other: a time, an order.
func TestTenDigitsWithoutALabel(t *testing.T) {
	gap := strings.Repeat("x ", LabelReach/2+2)
	for _, text := range []string{
		"1234567893", "order 1234567893 shipped", `{"since": 1767142801}`, `{"created":1234567893}`, "at 1234567893",
		"NPI " + gap + "1234567893", "1234567893 " + gap + "NPI",
		"the snpi 1234567893", "providerless 1234567893", "provided 1234567893", "unipi 1234567893",
		`{"npi":"none","created_at":1234567893}`, `{"provider":"x","startTime":1234567893}`, "npi,created\nnone,1234567893",
	} {
		for _, m := range NewPIIDetector(PIIOptions{}).Detect(text) {
			if m.RuleID == string(ClassNPI) {
				t.Errorf("found in %.90q", text)
			}
		}
	}
	d, hits, n := NewPIIDetector(PIIOptions{}), 0, 0
	for ts := 1767139200; ts < 1767139200+3600*1000; ts += 3601 {
		n++
		hits += len(d.Detect(fmt.Sprintf(`{"since": %d}`, ts)))
	}
	if hits > 0 {
		t.Errorf("%d of %d times in seconds are reported", hits, n)
	}
}
