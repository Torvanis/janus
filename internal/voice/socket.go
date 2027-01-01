package voice

import (
	"context"
	"crypto/fips140"
	"net/http"

	"github.com/coder/websocket"
)

// MaxMessage bounds one WebSocket message in either direction. OpenAI takes
// up to 15 MB of audio in one event.
const MaxMessage = 16 << 20

// The WebSocket handshake (RFC 6455) answers a random key with its SHA-1, to
// show that the server speaks WebSocket. It protects nothing, but a process
// that runs with GODEBUG=fips140=only refuses SHA-1 altogether, so only the
// handshake's own steps run without that enforcement. The connection to the
// provider, TLS included, is made on a goroutine started before, which keeps
// it: see enforced.

// Accept turns a request into a WebSocket. The caller must have proved who it
// is with a token in a header it set itself: a browser does not send one on
// another site's behalf, so the Origin header decides nothing here.
//
// For a WebSocket that a browser opens with its session cookie, the caller of
// Accept must check the Origin itself, before it.
func Accept(w http.ResponseWriter, r *http.Request, subprotocols ...string) (*websocket.Conn, error) {
	var c *websocket.Conn
	var err error
	fips140.WithoutEnforcement(func() {
		c, err = websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true, // Origin: see above
			Subprotocols:       append([]string{"realtime"}, subprotocols...),
			CompressionMode:    websocket.CompressionDisabled,
		})
	})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(MaxMessage)
	return c, nil
}

// Dial opens a WebSocket to a provider with client's transport (its trusted
// certificates, proxy and header policy). resp is the provider's answer when
// it refused.
func Dial(ctx context.Context, client *http.Client, url string, header http.Header, subprotocols ...string) (c *websocket.Conn, resp *http.Response, err error) {
	rt := newEnforced(client.Transport)
	defer rt.stop()
	fips140.WithoutEnforcement(func() {
		c, resp, err = websocket.Dial(ctx, url, &websocket.DialOptions{
			HTTPClient:      &http.Client{Transport: rt, CheckRedirect: client.CheckRedirect},
			HTTPHeader:      header,
			Subprotocols:    subprotocols,
			CompressionMode: websocket.CompressionDisabled,
		})
	})
	if err != nil {
		return nil, resp, err
	}
	c.SetReadLimit(MaxMessage)
	return c, resp, nil
}

// enforced makes round trips on a goroutine of its own. A goroutine inherits
// WithoutEnforcement from the one that starts it; this one is started
// outside, so the TLS handshake keeps the FIPS rules.
type enforced struct {
	requests chan *http.Request
	answers  chan answer
}

type answer struct {
	resp *http.Response
	err  error
}

func newEnforced(base http.RoundTripper) *enforced {
	if base == nil {
		base = http.DefaultTransport
	}
	e := &enforced{requests: make(chan *http.Request), answers: make(chan answer)}
	go func() {
		for req := range e.requests {
			resp, err := base.RoundTrip(req) //nolint:bodyclose // handed to the caller
			e.answers <- answer{resp, err}
		}
	}()
	return e
}

func (e *enforced) RoundTrip(req *http.Request) (*http.Response, error) {
	e.requests <- req
	a := <-e.answers
	return a.resp, a.err
}

func (e *enforced) stop() { close(e.requests) }
