package inspectproxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/torvanis/janus/internal/store"
)

const (
	goodKey     = "janus_user_key_TEST_SECRET_0001"
	badKey      = "janus_bad_key_TEST_SECRET_0002"
	vendorToken = "sk-ant-oat01-VENDOR_SECRET_DO_NOT_LOG"
	vendorKey   = "sk-ant-api03-VENDOR_KEY_SECRET_DO_NOT_LOG"
	cookieValue = "session=COOKIE_SECRET_DO_NOT_LOG"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type memRecorder struct{ ch chan *store.InspectProxyEvent }

func (m *memRecorder) InsertInspectProxyEvent(_ context.Context, e *store.InspectProxyEvent) error {
	m.ch <- e
	return nil
}

func (m *memRecorder) next(t *testing.T) *store.InspectProxyEvent {
	t.Helper()
	select {
	case e := <-m.ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no inspect proxy event recorded")
		return nil
	}
}

func testCA(t *testing.T) (certPEM, keyPEM []byte, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: "Janus test inspect CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(30 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), pool
}

type rig struct {
	proxy  *Proxy
	addr   string
	logs   *syncBuf
	rec    *memRecorder
	caPool *x509.CertPool
}

// newRig starts a proxy on loopback. With an upstream, every decrypted
// request is dialled to it (whatever the host), trusting its certificate.
func newRig(t *testing.T, upstream *httptest.Server, mutate func(*Options)) *rig {
	t.Helper()
	certPEM, keyPEM, pool := testCA(t)
	ca, err := NewAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	rec := &memRecorder{ch: make(chan *store.InspectProxyEvent, 16)}
	o := Options{
		Authority: ca, Hosts: []string{"api.anthropic.com"}, Recorder: rec,
		Logger: slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Authenticate: func(_ context.Context, k string) (Principal, error) {
			if k == goodKey {
				return Principal{UserID: "user-1", TokenID: "tok-1"}, nil
			}
			return Principal{}, errors.New("invalid key")
		},
	}
	if mutate != nil {
		mutate(&o)
	}
	p, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	p.allowAnyDestination = true
	if upstream != nil {
		upAddr := upstream.Listener.Addr().String()
		upPool := x509.NewCertPool()
		upPool.AddCert(upstream.Certificate())
		p.transport = &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, upAddr)
			},
			TLSClientConfig:   &tls.Config{RootCAs: upPool, ServerName: "example.com"},
			ForceAttemptHTTP2: true, DisableCompression: true,
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return &rig{proxy: p, addr: ln.Addr().String(), logs: logs, rec: rec, caPool: pool}
}

func (r *rig) client(h2 bool) *http.Client {
	proxyURL, _ := url.Parse("http://anyone:" + goodKey + "@" + r.addr)
	tr := &http.Transport{
		Proxy:              http.ProxyURL(proxyURL),
		TLSClientConfig:    &tls.Config{RootCAs: r.caPool},
		DisableCompression: true,
		ForceAttemptHTTP2:  h2,
	}
	if !h2 {
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}
}

func basic(key string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("anyone:"+key))
}

// rawConnect sends CONNECT (plus any early bytes) and reads the answer.
func rawConnect(t *testing.T, proxyAddr, target, proxyAuth string, early []byte) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n"
	if proxyAuth != "" {
		req += "Proxy-Authorization: " + proxyAuth + "\r\n"
	}
	if _, err := conn.Write(append([]byte(req+"\r\n"), early...)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return conn, br, resp
}

func sum(b []byte) string { h := sha256.Sum256(b); return fmt.Sprintf("%x", h) }

func assertNoSecrets(t *testing.T, where, s string) {
	t.Helper()
	for _, secret := range []string{goodKey, badKey, vendorToken, vendorKey, "COOKIE_SECRET_DO_NOT_LOG",
		base64.StdEncoding.EncodeToString([]byte("anyone:" + goodKey))} {
		if strings.Contains(s, secret) {
			t.Fatalf("%s contains a credential value (%.12s…)", where, secret)
		}
	}
}

func TestProxyAuthentication(t *testing.T) {
	r := newRig(t, nil, nil)
	for name, auth := range map[string]string{
		"missing":   "",
		"bad key":   basic(badKey),
		"malformed": "Basic !!!not-base64",
		"bearer":    "Bearer " + goodKey,
		"empty":     basic(""),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, resp := rawConnect(t, r.addr, "api.anthropic.com:443", auth, nil)
			if resp.StatusCode != http.StatusProxyAuthRequired {
				t.Fatalf("status = %d, want 407", resp.StatusCode)
			}
			if !strings.HasPrefix(resp.Header.Get("Proxy-Authenticate"), "Basic") {
				t.Fatalf("Proxy-Authenticate = %q", resp.Header.Get("Proxy-Authenticate"))
			}
		})
	}
	t.Run("plain http proxying is refused", func(t *testing.T) {
		conn, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nProxy-Authorization: " + basic(goodKey) + "\r\n\r\n"))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", resp.StatusCode)
		}
	})
	assertNoSecrets(t, "logs", r.logs.String())
}

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func TestTunnelIsByteTransparent(t *testing.T) {
	r := newRig(t, nil, nil)
	target := echoServer(t)
	payload := make([]byte, 1<<20)
	_, _ = rand.Read(payload)
	early := payload[:4096] // sent in the same write as CONNECT
	conn, br, resp := rawConnect(t, r.addr, target, basic(goodKey), early)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	go func() { _, _ = conn.Write(payload[len(early):]) }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatal(err)
	}
	if sum(got) != sum(payload) {
		t.Fatal("tunnelled bytes differ")
	}
	_ = conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.logs.String(), `"msg":"inspect proxy tunnel"`) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	logs := r.logs.String()
	if !strings.Contains(logs, `"msg":"inspect proxy tunnel"`) || !strings.Contains(logs, `"user_id":"user-1"`) {
		t.Fatalf("tunnel not logged with its user: %s", logs)
	}
	assertNoSecrets(t, "logs", logs)
	select {
	case e := <-r.rec.ch:
		t.Fatalf("a tunnel must not be recorded as a call: %+v", e)
	default:
	}
}

func TestUnknownHostDenyAndPortRules(t *testing.T) {
	r := newRig(t, nil, func(o *Options) { o.DenyUnknown = true })
	if _, _, resp := rawConnect(t, r.addr, echoServer(t), basic(goodKey), nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("deny: status = %d, want 403", resp.StatusCode)
	}
	r.proxy.allowAnyDestination = false
	if _, _, resp := rawConnect(t, r.addr, "api.anthropic.com:8443", basic(goodKey), nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("port: status = %d, want 403", resp.StatusCode)
	}
	for _, a := range []string{"127.0.0.1:443", "10.1.2.3:443", "192.168.1.1:443", "169.254.169.254:80", "[::1]:443", "100.64.0.1:443", "0.0.0.0:443"} {
		if err := refuseNonPublic("tcp", a, nil); !errors.Is(err, errNonPublic) {
			t.Fatalf("%s allowed", a)
		}
	}
	if err := refuseNonPublic("tcp", "160.79.104.10:443", nil); err != nil {
		t.Fatal(err)
	}
}

func TestDecryptedConnectionUsesMintedLeafAndPinsHost(t *testing.T) {
	r := newRig(t, nil, nil)
	conn, br, resp := rawConnect(t, r.addr, "api.anthropic.com:443", basic(goodKey), nil)
	if resp.StatusCode != http.StatusOK || br.Buffered() != 0 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	tc := tls.Client(conn, &tls.Config{RootCAs: r.caPool, ServerName: "api.anthropic.com", NextProtos: []string{"http/1.1"}})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	st := tc.ConnectionState()
	leaf := st.PeerCertificates[0]
	if len(st.PeerCertificates) != 2 || !leaf.Equal(st.VerifiedChains[0][0]) {
		t.Fatalf("chain = %d certs", len(st.PeerCertificates))
	}
	if k, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P256() {
		t.Fatalf("leaf key = %T", leaf.PublicKey)
	}
	if life := leaf.NotAfter.Sub(leaf.NotBefore); life > leafLifetime+leafBackdate {
		t.Fatalf("leaf lifetime %s", life)
	}
	if !slices.Equal(leaf.DNSNames, []string{"api.anthropic.com"}) {
		t.Fatalf("SANs = %v", leaf.DNSNames)
	}
	_, _ = tc.Write([]byte("GET /v1/models HTTP/1.1\r\nHost: evil.example\r\n\r\n"))
	got, err := http.ReadResponse(bufio.NewReader(tc), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("status = %d, want 421", got.StatusCode)
	}
}

const messagesJSON = `{"id":"msg_01J","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"Hi!"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":20,"cache_creation_input_tokens":0,"cache_read_input_tokens":100,"output_tokens":7}}`

const claudeCodeBody = `{"model":"claude-opus-5-5","max_tokens":128000,"stream":%t,` +
	`"metadata":{"user_id":"{\"device_id\":\"d3v1ce\",\"account_uuid\":\"6f1c2a52-0d1e-4f4e-9a55-0c5e2d6c7b11\",\"session_id\":\"0b7c9d3e-1111-4222-8333-944455556666\"}"},` +
	`"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.327.8c9; cc_entrypoint=sdk-cli;"}],` +
	`"messages":[{"role":"user","content":"say hi"}]}`

// upstreamRecord is what the fake api.anthropic.com saw.
type upstreamRecord struct {
	method, requestURI, host string
	header                   http.Header
	bodySum                  string
}

func clientHeaders(auth string) http.Header {
	h := http.Header{}
	if strings.HasPrefix(auth, "sk-ant-api") {
		h.Set("X-Api-Key", auth)
	} else {
		h.Set("Authorization", "Bearer "+auth)
	}
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("Anthropic-Beta", "claude-code-20250219,interleaved-thinking-2025-05-14")
	h.Set("User-Agent", "claude-cli/2.1.327 (external, sdk-cli)")
	h.Set("X-App", "cli")
	h.Set("X-Claude-Code-Session-Id", "0b7c9d3e-1111-4222-8333-944455556666")
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	h.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	h.Set("Cookie", cookieValue)
	h.Set("X-Forwarded-For", "10.9.8.7")
	h.Add("X-Multi", "one")
	h.Add("X-Multi", "two")
	return h
}

func headerKeys(h http.Header) []string {
	var keys []string
	for k := range h {
		if k != "Content-Length" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func TestRelayIsByteIdenticalJSON(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%t", h2), func(t *testing.T) {
			var seen upstreamRecord
			var mu sync.Mutex
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				seen = upstreamRecord{r.Method, r.RequestURI, r.Host, r.Header.Clone(), sum(body)}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Request-Id", "req_011CVfixture")
				w.Header().Add("Set-Cookie", "a=b; Secure")
				w.Header().Set("Anthropic-Organization-Id", "org-fixture")
				_, _ = io.WriteString(w, messagesJSON)
			}))
			upstream.EnableHTTP2 = true
			upstream.StartTLS()
			defer upstream.Close()
			r := newRig(t, upstream, nil)

			body := []byte(fmt.Sprintf(claudeCodeBody, false))
			req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
			req.Header = clientHeaders(vendorToken)
			resp, err := r.client(h2).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if h2 && resp.ProtoMajor != 2 {
				t.Fatalf("client spoke %s, want h2", resp.Proto)
			}
			if resp.StatusCode != 200 || sum(got) != sum([]byte(messagesJSON)) {
				t.Fatalf("response changed: %d %q", resp.StatusCode, got)
			}
			for _, k := range []string{"Request-Id", "Set-Cookie", "Anthropic-Organization-Id", "Content-Type"} {
				if resp.Header.Get(k) == "" {
					t.Fatalf("response header %s lost", k)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if seen.method != "POST" || seen.requestURI != "/v1/messages?beta=true" || seen.host != "api.anthropic.com" || seen.bodySum != sum(body) {
				t.Fatalf("upstream saw %+v", seen)
			}
			want := clientHeaders(vendorToken)
			if !slices.Equal(headerKeys(seen.header), headerKeys(want)) {
				t.Fatalf("header set changed:\n got %v\nwant %v", headerKeys(seen.header), headerKeys(want))
			}
			for k, v := range want {
				if !slices.Equal(seen.header[k], v) {
					t.Fatalf("header %s changed", k)
				}
			}

			ev := r.rec.next(t)
			if ev.Provider != "anthropic" || ev.Protocol != "messages" || ev.RequestedModel != "claude-opus-5-5" || ev.Streaming ||
				ev.Path != "/v1/messages" || ev.UserID != "user-1" || ev.TokenID != "tok-1" || ev.HTTPStatus != 200 ||
				ev.TokensIn != 120 || ev.TokensOut != 7 || ev.TokensCached != 100 || !ev.UsageReported || ev.FinishReason != "end_turn" ||
				ev.ClientApp != "claude-code" || ev.UserAgent != "claude-cli/2.1.327 (external, sdk-cli)" || ev.CredentialKind != "oauth" || ev.BillingMode != store.BillingModeSubscription ||
				ev.CredentialFingerprint != fingerprint(vendorToken) || len(ev.CredentialFingerprint) != 12 ||
				ev.ProviderAccountID != "6f1c2a52-0d1e-4f4e-9a55-0c5e2d6c7b11" || ev.RequestBytes != int64(len(body)) ||
				ev.ResponseBytes != int64(len(messagesJSON)) {
				t.Fatalf("event = %+v", ev)
			}
			raw, _ := json.Marshal(ev)
			assertNoSecrets(t, "record", string(raw))
			assertNoSecrets(t, "logs", r.logs.String())
		})
	}
}

func fixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/anthropic-claude-code.sse")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRelayStreamsSSEUnchangedAndPromptly(t *testing.T) {
	stream := fixture(t)
	events := strings.SplitAfter(string(stream), "\n\n")
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("h2=%t", h2), func(t *testing.T) {
			release := make(chan struct{})
			var reqSum string
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				reqSum = sum(body)
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(200)
				fl := w.(http.Flusher)
				_, _ = io.WriteString(w, events[0])
				fl.Flush()
				// The rest is held until the client has the first event:
				// a proxy that buffers instead of flushing deadlocks here.
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					t.Error("first SSE event was not flushed to the client")
				}
				for _, e := range events[1:] {
					_, _ = io.WriteString(w, e)
					fl.Flush()
				}
			}))
			upstream.EnableHTTP2 = true
			upstream.StartTLS()
			defer upstream.Close()
			r := newRig(t, upstream, nil)

			body := []byte(fmt.Sprintf(claudeCodeBody, true))
			req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages?beta=true", bytes.NewReader(body))
			req.Header = clientHeaders(vendorKey)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := r.client(h2).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			first := make([]byte, len(events[0]))
			if _, err := io.ReadFull(resp.Body, first); err != nil {
				t.Fatal(err)
			}
			close(release)
			rest, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if got := append(first, rest...); sum(got) != sum(stream) {
				t.Fatalf("SSE stream changed:\n%s", got)
			}
			if reqSum != sum(body) {
				t.Fatal("request body changed")
			}
			ev := r.rec.next(t)
			if !ev.Streaming || ev.TokensIn != 4312 || ev.TokensOut != 42 || ev.TokensCached != 4000 || ev.TokensCacheWrite5m != 300 ||
				ev.FinishReason != "end_turn" || !ev.UsageReported || ev.CredentialKind != "api_key" ||
				ev.BillingMode != store.BillingModeProviderKey || ev.CredentialFingerprint != fingerprint(vendorKey) ||
				ev.ProviderSessionID != "0b7c9d3e-1111-4222-8333-944455556666" || ev.ObserveNote != "" {
				t.Fatalf("event = %+v", ev)
			}
			raw, _ := json.Marshal(ev)
			assertNoSecrets(t, "record", string(raw))
			assertNoSecrets(t, "logs", r.logs.String())
		})
	}
}

func TestRelayCompressedSSEIsNotDecodedOnTheWire(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(fixture(t))
	_ = zw.Close()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz.Bytes())
	}))
	defer upstream.Close()
	r := newRig(t, upstream, nil)
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(fmt.Sprintf(claudeCodeBody, true)))
	req.Header = clientHeaders(vendorToken)
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if sum(got) != sum(gz.Bytes()) || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("compressed response was altered")
	}
	ev := r.rec.next(t)
	if ev.TokensOut != 42 || ev.TokensCached != 4000 || !ev.UsageReported {
		t.Fatalf("event = %+v", ev)
	}
}

func TestUpstreamFailureIsRecorded(t *testing.T) {
	upstream := httptest.NewTLSServer(http.NotFoundHandler())
	r := newRig(t, upstream, nil)
	upstream.Close()
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(`{"model":"m"}`))
	req.Header = clientHeaders(vendorToken)
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if ev := r.rec.next(t); ev.HTTPStatus != 502 || ev.ObserveNote != "upstream_error" || ev.UsageReported {
		t.Fatalf("event = %+v", ev)
	}
}

// TestRecordedCacheWritesAreNotDoubled replays the live Claude Code usage
// that was recorded as tokens_in 30211: message_start has the all-1h
// cache_creation breakdown, message_delta only the legacy total. The whole
// prompt is 2 + 11615 + 9297 = 20914.
func TestRecordedCacheWritesAreNotDoubled(t *testing.T) {
	stream := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],` +
		`"usage":{"input_tokens":2,"cache_creation_input_tokens":9297,"cache_read_input_tokens":11615,` +
		`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":9297},"output_tokens":1,"service_tier":"standard"}}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},` +
		`"usage":{"input_tokens":2,"cache_creation_input_tokens":9297,"cache_read_input_tokens":11615,"output_tokens":431}}` + "\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer upstream.Close()
	r := newRig(t, upstream, nil)
	req, _ := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", strings.NewReader(fmt.Sprintf(claudeCodeBody, true)))
	req.Header = clientHeaders(vendorToken)
	resp, err := r.client(false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(got) != stream {
		t.Fatal("stream changed")
	}
	ev := r.rec.next(t)
	if ev.TokensIn != 20914 || ev.TokensCached != 11615 || ev.TokensCacheWrite5m != 0 || ev.TokensCacheWrite1h != 9297 || ev.TokensOut != 431 {
		t.Fatalf("tokens in/cached/5m/1h/out = %d/%d/%d/%d/%d, want 20914/11615/0/9297/431",
			ev.TokensIn, ev.TokensCached, ev.TokensCacheWrite5m, ev.TokensCacheWrite1h, ev.TokensOut)
	}
}

func TestAnthropicRecognizerReadsClaudeCodeStream(t *testing.T) {
	var proto *Protocol
	for _, rec := range DefaultRecognizers() {
		if proto = rec.Recognize("api.anthropic.com", "POST", "/v1/messages"); proto != nil {
			break
		}
	}
	if proto == nil {
		t.Fatal("Anthropic Messages not recognized")
	}
	for _, rec := range DefaultRecognizers() {
		if rec.Recognize("api.anthropic.com", "POST", "/v1/messages/count_tokens") != nil ||
			rec.Recognize("api.anthropic.com", "GET", "/v1/messages") != nil ||
			rec.Recognize("example.com", "POST", "/v1/messages") != nil {
			t.Fatal("recognized a non-billable or foreign call")
		}
	}
	col := proto.Usage.NewStreamCollector()
	for _, line := range bytes.Split(fixture(t), []byte("\n")) {
		col.Feed(line)
	}
	u := col.Usage()
	if u.TokensIn != 4312 || u.TokensOut != 42 || u.TokensCached != 4000 || u.TokensCacheWrite5m != 300 || u.FinishReason != "end_turn" {
		t.Fatalf("usage = %+v", u)
	}
	info := proto.ParseRequest(nil, "/v1/messages", []byte(fmt.Sprintf(claudeCodeBody, true)))
	if info.Model != "claude-opus-5-5" || !info.Stream || info.AccountID != "6f1c2a52-0d1e-4f4e-9a55-0c5e2d6c7b11" {
		t.Fatalf("info = %+v", info)
	}
	legacy := parseAnthropicRequest(nil, "", []byte(`{"model":"x","metadata":{"user_id":"user_abc_account_6f1c2a52-0d1e-4f4e-9a55-0c5e2d6c7b11_session_0b7c9d3e-1111-4222-8333-944455556666"}}`))
	if legacy.AccountID != "6f1c2a52-0d1e-4f4e-9a55-0c5e2d6c7b11" || legacy.SessionID != "0b7c9d3e-1111-4222-8333-944455556666" {
		t.Fatalf("legacy = %+v", legacy)
	}
}

func TestOtherRecognizers(t *testing.T) {
	rs := DefaultRecognizers()
	find := func(host, path string) *Protocol {
		for _, r := range rs {
			if p := r.Recognize(host, "POST", path); p != nil {
				return p
			}
		}
		return nil
	}
	h := http.Header{}
	h.Set("ChatGPT-Account-Id", "acct-123")
	codex := find("chatgpt.com", "/backend-api/codex/responses")
	if codex == nil || codex.ParseRequest(h, "", []byte(`{"model":"gpt-5.5-codex","stream":true}`)) != (RequestInfo{Model: "gpt-5.5-codex", Stream: true, AccountID: "acct-123"}) {
		t.Fatal("codex")
	}
	gem := find("generativelanguage.googleapis.com", "/v1beta/models/gemini-3-pro:streamGenerateContent")
	if gem == nil || gem.ParseRequest(nil, "/v1beta/models/gemini-3-pro:streamGenerateContent", nil) != (RequestInfo{Model: "gemini-3-pro", Stream: true}) {
		t.Fatal("gemini")
	}
	if u, ok := gem.Usage.ExtractUsage([]byte(`[{"candidates":[]},{"candidates":[],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}]`)); !ok || u.TokensIn != 10 || u.TokensOut != 5 {
		t.Fatalf("gemini array usage = %+v %v", u, ok)
	}
	ca := find("cloudcode-pa.googleapis.com", "/v1internal:streamGenerateContent")
	if ca == nil {
		t.Fatal("code assist")
	}
	col := ca.Usage.NewStreamCollector()
	col.Feed([]byte(`data: {"response":{"candidates":[],"usageMetadata":{"promptTokenCount":30,"candidatesTokenCount":4,"totalTokenCount":34}}}`))
	if u := col.Usage(); u.TokensIn != 30 || u.TokensOut != 4 {
		t.Fatalf("code assist usage = %+v", u)
	}
	for _, c := range []struct{ host, path string }{
		{"api.openai.com", "/v1/chat/completions"}, {"api.openai.com", "/v1/responses"},
		{"api.x.ai", "/v1/chat/completions"}, {"api.mistral.ai", "/v1/chat/completions"},
	} {
		if find(c.host, c.path) == nil {
			t.Fatalf("%s%s not recognized", c.host, c.path)
		}
	}
}

func TestDecode(t *testing.T) {
	plain := []byte(`{"usage":{"input_tokens":1}}`)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(plain)
	_ = zw.Close()
	enc, _ := zstd.NewWriter(nil)
	zs := enc.EncodeAll(plain, nil)
	_ = enc.Close()
	for name, c := range map[string]struct {
		enc string
		in  []byte
	}{"identity": {"", plain}, "gzip": {"gzip", gz.Bytes()}, "zstd": {"zstd", zs}} {
		if out, ok := decode(c.enc, c.in); !ok || !bytes.Equal(out, plain) {
			t.Fatalf("%s: %q %v", name, out, ok)
		}
	}
	if _, ok := decode("br", []byte{1, 2}); ok {
		t.Fatal("brotli claimed")
	}
}

func TestAuthorityRenewsAndRejectsNonCA(t *testing.T) {
	certPEM, keyPEM, _ := testCA(t)
	a, err := NewAuthority(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	c1, _ := a.leafFor("api.anthropic.com")
	c2, _ := a.leafFor("api.anthropic.com")
	if c1 != c2 {
		t.Fatal("leaf not cached")
	}
	a.now = func() time.Time { return time.Now().Add(leafLifetime) }
	if c3, _ := a.leafFor("api.anthropic.com"); c3 == c1 {
		t.Fatal("expiring leaf not renewed")
	}
	// A leaf (non-CA) certificate must not be accepted as the CA.
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c1.Certificate[0]})
	leafKey, _ := x509.MarshalECPrivateKey(c1.PrivateKey.(*ecdsa.PrivateKey))
	if _, err := NewAuthority(leafPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKey})); err == nil {
		t.Fatal("non-CA accepted")
	}
}
