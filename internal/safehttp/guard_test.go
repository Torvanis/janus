package safehttp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestCheckAddr(t *testing.T) {
	for _, tc := range []struct {
		addr         string
		allowPrivate bool
		want         error
	}{
		{"127.0.0.1", true, ErrDestinationThisHost},
		{"::1", true, ErrDestinationThisHost},
		{"169.254.169.254", true, ErrDestinationThisHost},
		{"0.0.0.0", true, ErrDestinationThisHost},
		{"::ffff:127.0.0.1", true, ErrDestinationThisHost},
		{"10.1.2.3", false, ErrDestinationPrivate},
		{"192.168.1.1", false, ErrDestinationPrivate},
		{"100.64.0.1", false, ErrDestinationPrivate},
		{"fd00::1", false, ErrDestinationPrivate},
		{"10.1.2.3", true, nil},
		{"198.51.100.7", true, ErrDestinationReserved},
		{"8.8.8.8", false, nil},
	} {
		if err := CheckAddr(netip.MustParseAddr(tc.addr), tc.allowPrivate); !errors.Is(err, tc.want) && !(err == nil && tc.want == nil) {
			t.Errorf("%s allowPrivate=%v: got %v want %v", tc.addr, tc.allowPrivate, err, tc.want)
		}
	}
}

func TestCheckDestinationURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://hooks.slack.com/services/x": true,
		"http://hooks.example.com/x":         false, // https only by default
		"https://user:pw@example.com/":       false,
		"https://localhost/x":                false,
		"https://127.0.0.1/x":                false,
		"https://10.0.0.5/x":                 false,
		"ftp://example.com/":                 false,
		"not a url":                          false,
	} {
		if _, err := CheckDestinationURL(raw, false); (err == nil) != ok {
			t.Errorf("%s: err=%v want ok=%v", raw, err, ok)
		}
	}
	if _, err := CheckDestinationURL("http://10.0.0.5/hook", true); err != nil {
		t.Errorf("private http allowed by setting: %v", err)
	}
}

// The dial-time check refuses this host whatever the address looked like,
// and the private switch is read per connection.
func TestGuardedClientRefusesAtDialTime(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c := GuardedClient(func() bool { return true }, 2*time.Second, nil)
	_, err := c.Post(srv.URL, "application/json", nil)
	if !errors.Is(err, ErrDestinationThisHost) {
		t.Fatalf("loopback dial: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("request reached the server")
	}
}

func TestGuardedClientRefusesRedirects(t *testing.T) {
	c := GuardedClient(nil, time.Second, nil)
	if err := c.CheckRedirect(nil, nil); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect: %v", err)
	}
}
