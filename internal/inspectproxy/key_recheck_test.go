package inspectproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// keyState is an authenticator whose answer changes while connections are open.
type keyState struct{ err atomic.Pointer[error] }

func (k *keyState) set(err error) { k.err.Store(&err) }

func (k *keyState) wrap(o *Options) {
	inner := o.Authenticate
	o.Authenticate = func(ctx context.Context, key string) (Principal, error) {
		if e := k.err.Load(); e != nil && *e != nil {
			return Principal{}, *e
		}
		return inner(ctx, key)
	}
}

// The key is revoked while the tool's connection stays open: the next request
// on that connection is refused and nothing reaches the vendor.
func TestRevokedKeyStopsAnOpenConnection(t *testing.T) {
	up := newCountingUpstream(t, jsonReply)
	var key keyState
	r := newRig(t, up.srv, key.wrap)
	c := r.client(true)
	get := func() (int, string) {
		req, err := http.NewRequest(http.MethodGet, "https://api.anthropic.com/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header = clientHeaders(vendorToken)
		resp, err := c.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(body)
	}
	if code, body := get(); code != 200 {
		t.Fatal(code, body)
	}
	// The database is away for a moment: a retryable answer, not a refusal.
	key.set(fmt.Errorf("%w: down", ErrAuthUnavailable))
	if code, body := get(); code != http.StatusServiceUnavailable && !strings.Contains(body, "Service Unavailable") {
		t.Fatalf("while the key cannot be checked: %d %s", code, body)
	}
	key.set(nil)
	if code, body := get(); code != 200 {
		t.Fatal("after the outage:", code, body)
	}
	sent := up.hits.Load()
	key.set(errors.New("revoked"))
	if code, body := get(); code == 200 || !strings.Contains(body, "no longer active") {
		t.Fatalf("first request after the key was revoked: %d %s", code, body)
	}
	// The tool connects again and is asked for a valid key.
	if code, body := get(); code != 0 || !strings.Contains(body, "Proxy Authentication Required") {
		t.Fatalf("next connection: %d %s", code, body)
	}
	if up.hits.Load() != sent {
		t.Fatal("a request with a revoked key reached the vendor")
	}
}

// A tunnel is not decrypted, so its key is checked at an interval.
func TestRevokedKeyClosesAnOpenTunnel(t *testing.T) {
	var key keyState
	r := newRig(t, nil, key.wrap)
	r.proxy.keyCheckInterval = 10 * time.Millisecond
	conn, br, resp := rawConnect(t, r.addr, echoServer(t), basic(goodKey), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	ping := func() error {
		if _, err := conn.Write([]byte("ping\n")); err != nil {
			return err
		}
		_, err := br.ReadString('\n')
		return err
	}
	key.set(fmt.Errorf("%w: down", ErrAuthUnavailable))
	time.Sleep(50 * time.Millisecond)
	if err := ping(); err != nil {
		t.Fatalf("an outage closed the tunnel: %v", err)
	}
	key.set(errors.New("revoked"))
	if _, err := br.ReadString('\n'); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("tunnel still open: %v", err)
	}
}
