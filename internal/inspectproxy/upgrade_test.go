package inspectproxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/torvanis/janus/internal/store"
)

type upgradePolicy struct {
	fakePolicy
	applies bool
	fail    error
}

func (u *upgradePolicy) Applies(context.Context, Principal) (bool, error) { return u.applies, u.fail }

// Codex opens its model path as a WebSocket, which cannot be checked. Where a
// check applies it gets a 426, its signal to go on over HTTPS; elsewhere it is
// relayed and listed as not inspected.
func TestWebSocketIsRefusedWhereACheckApplies(t *testing.T) {
	const codex, realtime = "/backend-api/codex/responses", "/backend-api/codex/realtime"
	for _, c := range []struct {
		name     string
		pol      Policy
		failOpen bool
		path     string
		status   int
		decision string
		reason   string
	}{
		{"a check applies", &upgradePolicy{applies: true}, false, codex, http.StatusUpgradeRequired, "", reasonUpgradeRefused},
		{"a check applies, another path", &upgradePolicy{applies: true}, false, realtime, http.StatusUpgradeRequired, "", reasonUpgradeRefused},
		{"none applies", &upgradePolicy{}, false, codex, http.StatusSwitchingProtocols, "", reasonNotInspected},
		{"none applies, another path", &upgradePolicy{}, false, realtime, http.StatusSwitchingProtocols, "", reasonNotInspected},
		{"no policy at all", nil, false, codex, http.StatusSwitchingProtocols, "", reasonNotInspected},
		{"unknown, fail closed", &upgradePolicy{fail: errors.New("db down")}, false, codex, http.StatusUpgradeRequired, "", reasonUpgradeRefused},
		{"unknown, fail open", &upgradePolicy{fail: errors.New("db down")}, true, codex, http.StatusSwitchingProtocols, store.InspectDecisionError, reasonUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			up := &countingUpstream{}
			up.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				up.hits.Add(1)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			}))
			up.srv.StartTLS()
			t.Cleanup(up.srv.Close)
			r := policyRig(t, up, c.pol, c.failOpen, "chatgpt.com")
			conn, _, resp := rawConnect(t, r.addr, "chatgpt.com:443", basic(goodKey), nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatal(resp.Status)
			}
			tc := tls.Client(conn, &tls.Config{RootCAs: r.caPool, ServerName: "chatgpt.com", NextProtos: []string{"http/1.1"}})
			_, _ = io.WriteString(tc, "GET "+c.path+" HTTP/1.1\r\nHost: chatgpt.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
			res, err := http.ReadResponse(bufio.NewReader(tc), nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != c.status || (up.hits.Load() > 0) != (c.status == http.StatusSwitchingProtocols) {
				t.Errorf("status %d with %d calls to the vendor, want %d", res.StatusCode, up.hits.Load(), c.status)
			}
			select {
			case ev := <-r.rec.ch:
				if ev.HTTPStatus != c.status || ev.Decision != c.decision || ev.PolicyReason != c.reason || ev.Provider != "openai" {
					t.Errorf("recorded %+v", ev)
				}
			case <-time.After(5 * time.Second):
				t.Error("not recorded")
			}
		})
	}
}
