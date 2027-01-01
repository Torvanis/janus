package authz

import (
	"testing"

	"github.com/torvanis/janus/internal/store"
)

func TestForwardedAddressWithPortOrBrackets(t *testing.T) {
	for in, want := range map[string]string{
		" 203.0.113.7 ": "203.0.113.7", "203.0.113.7:51234": "203.0.113.7", "2001:db8::7": "2001:db8::7",
		"[2001:db8::7]": "2001:db8::7", "[2001:db8::7]:51234": "2001:db8::7",
		"unknown": "unknown", "host:80": "host:80", "": "", "[]": "[]", "203.0.113.7:1:2": "203.0.113.7:1:2",
	} {
		if got := ForwardedAddress(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	clause := store.RuleClause{Type: store.ClauseXFF, Pattern: "203.0.113.0/24"}
	if !matchClause(clause, RequestSignals{ForwardedFor: "198.51.100.1:1, 203.0.113.7:51234"}) {
		t.Error("the X-Forwarded-For condition misses an address with a port")
	}
	if matchClause(clause, RequestSignals{ForwardedFor: "198.51.100.1:1"}) {
		t.Error("the X-Forwarded-For condition matches another address")
	}
}
