package inspectproxy

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

// TestProxyAuthenticationUnavailable: when the key cannot be checked because
// the credential store is unreachable, the proxy answers a retryable 503,
// not 407 (which tells the tool its key is wrong).
func TestProxyAuthenticationUnavailable(t *testing.T) {
	r := newRig(t, nil, func(o *Options) {
		o.Authenticate = func(context.Context, string) (Principal, error) {
			return Principal{}, fmt.Errorf("%w: database unreachable", ErrAuthUnavailable)
		}
	})
	_, _, resp := rawConnect(t, r.addr, "api.anthropic.com:443", basic(goodKey), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("503 must carry Retry-After")
	}
	if resp.Header.Get("Proxy-Authenticate") != "" {
		t.Fatal("a backend failure must not ask for credentials again")
	}
	assertNoSecrets(t, "logs", r.logs.String())
}
