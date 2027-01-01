// Package inspectproxy is Janus's inspecting forward proxy: an HTTP CONNECT
// listener that people point their coding tools at (HTTPS_PROXY) while the
// tools keep their own vendor sign-in. Allow-listed AI API hosts are
// decrypted with per-host certificates from an administrator's CA, and
// every request is relayed to the real host unchanged — same method, path,
// query, headers (minus hop-by-hop) and body — while the response streams
// back unchanged and is read on the side for model and token usage. Every
// other host is tunnelled blind (bytes copied, never decrypted) or refused.
//
// Nothing relayed is ever altered. With a Policy, a recognized model
// request is judged before it is sent: allowed requests go upstream byte
// for byte, blocked ones get a protocol-native error and never reach the
// upstream. Vendor credentials are never stored or logged (only a SHA-256
// fingerprint).
package inspectproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/torvanis/janus/internal/inflight"
	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/truststore"
)

// Principal is the Janus identity a proxy credential resolved to: a user
// API key (UserID + TokenID) or a service token.
type Principal struct {
	UserID         string
	TokenID        string
	ServiceTokenID string
}

func (p Principal) logID() string {
	if p.ServiceTokenID != "" {
		return "svc:" + p.ServiceTokenID
	}
	return p.UserID
}

// Authenticator validates the Janus API key from Proxy-Authorization.
// It returns an error wrapping ErrAuthUnavailable when the key could not be
// checked at all (the database is unreachable), so the proxy answers with a
// retryable 503 instead of asking for credentials again.
type Authenticator func(ctx context.Context, presented string) (Principal, error)

// ErrAuthUnavailable marks an Authenticator failure that says nothing about
// the presented key: the credential store could not be read.
var ErrAuthUnavailable = errors.New("inspect proxy: credential check unavailable")

// Recorder stores one observed call. *store.Store implements it.
type Recorder interface {
	InsertInspectProxyEvent(ctx context.Context, e *store.InspectProxyEvent) error
}

// Options configures a Proxy.
type Options struct {
	// Authority mints the per-host certificates of decrypted hosts.
	Authority *Authority
	// Hosts are decrypted and observed; "*.example.com" matches any
	// subdomain of example.com (not example.com itself).
	Hosts []string
	// DenyUnknown refuses (403) hosts not in Hosts instead of tunnelling.
	DenyUnknown  bool
	Authenticate Authenticator
	Recorder     Recorder
	Logger       *slog.Logger
	// Recognizers read provider protocols; nil means DefaultRecognizers.
	Recognizers []Recognizer
	// Policy judges every recognized model request before it is
	// forwarded; nil forwards everything (observe only).
	Policy Policy
	// FailOpen forwards a request whose policy check failed or timed out
	// (recorded as decision=error) instead of blocking it.
	FailOpen bool
	// Transport replaces the upstream round tripper (nil = direct egress
	// that refuses private addresses). Gateway tests set it to count what
	// reaches the vendor.
	Transport http.RoundTripper
}

// Proxy is the CONNECT handler. It implements http.Handler for the
// listener people configure as their HTTPS proxy.
type Proxy struct {
	opts      Options
	log       *slog.Logger
	exact     map[string]bool
	suffixes  []string
	recognize []Recognizer

	// mitm serves the decrypted connections. Each one is handed over
	// through ln after its TLS handshake, with its CONNECT target and
	// principal parked in conns until ConnContext picks them up.
	mitm  *http.Server
	ln    *chanListener
	conns sync.Map // *tls.Conn -> *connInfo

	transport http.RoundTripper
	// policyTimeout bounds one policy check (tests shorten it).
	policyTimeout time.Duration
	// keyCheckInterval is the constant of that name (tests shorten it).
	keyCheckInterval time.Duration
	// allowAnyDestination lifts the port-443 and public-address rules;
	// tests use it to reach httptest servers on loopback.
	allowAnyDestination bool

	tunnelsMu sync.Mutex
	tunnels   map[net.Conn]struct{}
	pending   inflight.Group
	server    *http.Server
}

type connInfo struct {
	host      string // CONNECT host, lower case
	authority string // host:port to dial
	principal Principal
	clientIP  string
	// key is the Janus API key the connection was opened with. It is kept in
	// memory only, never logged, and checked again while the connection
	// lives: see keyRefused.
	key string
}

type connKey struct{}

// New builds a Proxy and starts its internal TLS server.
func New(o Options) (*Proxy, error) {
	if o.Authenticate == nil {
		return nil, errors.New("inspect proxy: an authenticator is required")
	}
	if o.Authority == nil && len(o.Hosts) > 0 {
		return nil, errors.New("inspect proxy: a CA is required to decrypt hosts")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	p := &Proxy{
		opts:      o,
		log:       o.Logger.With("component", "inspect_proxy"),
		exact:     map[string]bool{},
		recognize: o.Recognizers,
		ln:        newChanListener(),
		tunnels:   map[net.Conn]struct{}{},

		policyTimeout:    defaultPolicyTimeout,
		keyCheckInterval: keyCheckInterval,
	}
	if p.recognize == nil {
		p.recognize = DefaultRecognizers()
	}
	for _, h := range o.Hosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if rest, ok := strings.CutPrefix(h, "*."); ok {
			p.suffixes = append(p.suffixes, "."+rest)
		} else if h != "" {
			p.exact[h] = true
		}
	}
	tlsCfg := truststore.ClientConfig()
	p.transport = &http.Transport{
		// Direct egress only: the dialer refuses private destinations,
		// so an outbound HTTP proxy is not consulted (phase 1).
		Proxy:                 nil,
		DialContext:           p.dialContext,
		TLSClientConfig:       tlsCfg,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true, // relay the encoded bytes as sent
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if o.Transport != nil {
		p.transport = o.Transport
	}
	p.mitm = &http.Server{
		Handler:           http.HandlerFunc(p.relay),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       5 * time.Minute,
		ErrorLog:          slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if v, ok := p.conns.LoadAndDelete(c); ok {
				return context.WithValue(ctx, connKey{}, v)
			}
			return ctx
		},
	}
	go func() { _ = p.mitm.Serve(p.ln) }()
	return p, nil
}

// ListenAndServe serves the CONNECT listener on addr until Shutdown.
func (p *Proxy) ListenAndServe(addr string) error {
	p.server = &http.Server{
		Addr:              addr,
		Handler:           p,
		ReadHeaderTimeout: 15 * time.Second,
		ErrorLog:          slog.NewLogLogger(p.log.Handler(), slog.LevelDebug),
	}
	return p.server.ListenAndServe()
}

// Shutdown stops accepting, closes open tunnels, lets decrypted requests
// in flight finish (until ctx ends) and waits for pending records.
func (p *Proxy) Shutdown(ctx context.Context) error {
	if p.server != nil {
		_ = p.server.Shutdown(ctx)
	}
	err := p.mitm.Shutdown(ctx)
	p.tunnelsMu.Lock()
	for c := range p.tunnels {
		_ = c.Close()
	}
	p.tunnelsMu.Unlock()
	if waitErr := p.pending.Wait(ctx); waitErr != nil {
		return waitErr
	}
	return err
}

func (p *Proxy) decrypts(host string) bool {
	if p.exact[host] {
		return true
	}
	for _, s := range p.suffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

// ServeHTTP handles the proxy listener: CONNECT only, authenticated.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		// No plaintext proxying: an absolute-URI request would carry the
		// person's vendor credentials in the clear.
		http.Error(w, "Janus inspecting proxy: only HTTPS (CONNECT) is proxied; plain-HTTP proxying is refused", http.StatusBadRequest)
		return
	}
	clientIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	principal, key, ok, unavailable := p.authenticate(r)
	if unavailable {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "Janus inspecting proxy: credentials cannot be checked right now (database unreachable); retry in a few seconds", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		w.Header().Set("Proxy-Authenticate", `Basic realm="Janus", charset="UTF-8"`)
		http.Error(w, "Janus inspecting proxy: a valid Janus API key is required as the proxy password", http.StatusProxyAuthRequired)
		return
	}
	host, port, err := splitTarget(r.Host)
	if err != nil {
		http.Error(w, "Janus inspecting proxy: bad CONNECT target", http.StatusBadRequest)
		return
	}
	if port != "443" && !p.allowAnyDestination {
		p.log.Warn("inspect proxy refused port", "host", host, "port", port, "user_id", principal.logID())
		http.Error(w, "Janus inspecting proxy: only port 443 is proxied", http.StatusForbidden)
		return
	}
	authority := net.JoinHostPort(host, port)
	info := &connInfo{host: host, authority: authority, principal: principal, clientIP: clientIP, key: key}
	if p.decrypts(host) {
		p.intercept(w, info)
		return
	}
	if p.opts.DenyUnknown {
		p.log.Info("inspect proxy denied host", "host", host, "user_id", principal.logID())
		http.Error(w, "Janus inspecting proxy: this host is not allowed", http.StatusForbidden)
		return
	}
	p.tunnel(w, r, info)
}

// authenticate reads Proxy-Authorization: Basic with the Janus API key as
// the password (the user name is ignored; a key in the user name with an
// empty password is accepted too). The presented value is never logged.
// unavailable is true when the key could not be checked (ErrAuthUnavailable).
func (p *Proxy) authenticate(r *http.Request) (principal Principal, key string, ok, unavailable bool) {
	raw := r.Header.Get("Proxy-Authorization")
	scheme, encoded, found := strings.Cut(raw, " ")
	if !found || !strings.EqualFold(scheme, "Basic") {
		p.log.Info("inspect proxy auth refused", "reason", "missing", "remote", r.RemoteAddr)
		return Principal{}, "", false, false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		p.log.Info("inspect proxy auth refused", "reason", "malformed", "remote", r.RemoteAddr)
		return Principal{}, "", false, false
	}
	user, pass, _ := strings.Cut(string(decoded), ":")
	key = pass
	if key == "" {
		key = user
	}
	if key == "" {
		p.log.Info("inspect proxy auth refused", "reason", "empty_key", "remote", r.RemoteAddr)
		return Principal{}, "", false, false
	}
	got, err := p.opts.Authenticate(r.Context(), key)
	if errors.Is(err, ErrAuthUnavailable) {
		p.log.Warn("inspect proxy auth unavailable", "reason", "database_unreachable", "remote", r.RemoteAddr)
		return Principal{}, "", false, true
	}
	if err != nil {
		p.log.Info("inspect proxy auth refused", "reason", "invalid_key", "remote", r.RemoteAddr)
		return Principal{}, "", false, false
	}
	return got, key, true, false
}

// keyCheckInterval is how often the key of an open tunnel is checked again.
const keyCheckInterval = time.Minute

// keyRefused reports that the key an open connection was made with is no
// longer accepted: revoked, expired, or its owner disabled. err is set when
// that could not be checked.
func (p *Proxy) keyRefused(ctx context.Context, info *connInfo) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, p.policyTimeout)
	defer cancel()
	_, err := p.opts.Authenticate(ctx, info.key)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, ErrAuthUnavailable) || ctx.Err() != nil {
		return false, err
	}
	p.log.Info("inspect proxy closes connection", "reason", "key_no_longer_valid", "host", info.host, "user_id", info.principal.logID())
	return true, nil
}

// watchKey closes a tunnel when its key stops being accepted. A check that
// cannot be made leaves the tunnel open until the next one.
func (p *Proxy) watchKey(ctx context.Context, info *connInfo, closeTunnel func()) {
	tick := time.NewTicker(p.keyCheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if refused, _ := p.keyRefused(ctx, info); refused {
				closeTunnel()
				return
			}
		}
	}
}

func splitTarget(hostport string) (host, port string, err error) {
	host, port, err = net.SplitHostPort(hostport)
	if err != nil {
		host, port, err = hostport, "443", nil
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" || strings.ContainsAny(host, "/@ ") {
		return "", "", errors.New("bad host")
	}
	if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return "", "", errors.New("bad port")
	}
	return host, port, nil
}

// hijack answers the CONNECT and returns the client connection, including
// any bytes the client sent before the answer.
func hijack(w http.ResponseWriter) (net.Conn, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("connection cannot be hijacked")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if n := brw.Reader.Buffered(); n > 0 {
		early, _ := brw.Reader.Peek(n)
		return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(bytes.Clone(early)), conn)}, nil
	}
	return conn, nil
}

type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(b []byte) (int, error) { return c.r.Read(b) }

func (p *Proxy) track(c net.Conn, on bool) {
	p.tunnelsMu.Lock()
	defer p.tunnelsMu.Unlock()
	if on {
		p.tunnels[c] = struct{}{}
	} else {
		delete(p.tunnels, c)
	}
}

// tunnel copies bytes both ways without decrypting them.
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request, info *connInfo) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	upstream, err := p.dialContext(ctx, "tcp", info.authority)
	cancel()
	if err != nil {
		p.log.Info("inspect proxy tunnel dial failed", "host", info.host, "user_id", info.principal.logID(), "error", err.Error())
		http.Error(w, "Janus inspecting proxy: cannot reach the host", http.StatusBadGateway)
		return
	}
	client, err := hijack(w)
	if err != nil {
		_ = upstream.Close()
		return
	}
	p.track(client, true)
	p.track(upstream, true)
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	go p.watchKey(watchCtx, info, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	start := time.Now()
	var up, down int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		up, _ = io.Copy(upstream, client)
		closeWrite(upstream)
	}()
	go func() {
		defer wg.Done()
		down, _ = io.Copy(client, upstream)
		closeWrite(client)
	}()
	wg.Wait()
	_ = client.Close()
	_ = upstream.Close()
	p.track(client, false)
	p.track(upstream, false)
	p.log.Info("inspect proxy tunnel", "host", info.host, "user_id", info.principal.logID(),
		"bytes_up", up, "bytes_down", down, "duration_ms", time.Since(start).Milliseconds())
}

func closeWrite(c net.Conn) {
	if pc, ok := c.(*prefixConn); ok {
		c = pc.Conn
	}
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// intercept terminates the client's TLS with a minted certificate for the
// CONNECT host and hands the connection to the internal HTTP server
// (HTTP/1.1 or h2, as the client negotiates).
func (p *Proxy) intercept(w http.ResponseWriter, info *connInfo) {
	client, err := hijack(w)
	if err != nil {
		return
	}
	tlsConn := tls.Server(client, &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"h2", "http/1.1"},
		// Always the CONNECT host, whatever SNI says: a mismatched SNI
		// then fails the client's own verification.
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return p.opts.Authority.leafFor(info.host)
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		// Typically the client does not trust the Janus CA yet.
		p.log.Info("inspect proxy TLS handshake failed", "host", info.host, "user_id", info.principal.logID(), "error", err.Error())
		_ = tlsConn.Close()
		return
	}
	p.conns.Store(tlsConn, info)
	if !p.ln.push(tlsConn) {
		p.conns.Delete(tlsConn)
	}
}

// dialContext dials upstream hosts. Unless allowAnyDestination is set it
// refuses loopback, private, link-local and other non-public addresses
// after DNS resolution, so the proxy cannot be used to reach the cluster
// or the host network.
func (p *Proxy) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !p.allowAnyDestination {
		d.Control = refuseNonPublic
	}
	return d.DialContext(ctx, network, addr)
}

var errNonPublic = errors.New("destination is not a public address")

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func refuseNonPublic(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || cgnat.Contains(ip) {
		return fmt.Errorf("%s: %w", host, errNonPublic)
	}
	return nil
}

// fingerprint is the first 12 hex digits of the SHA-256 of a credential:
// enough to tell credentials apart in records, useless to replay.
func fingerprint(v string) string {
	if v == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:12]
}

// chanListener hands already-handshaken connections to http.Server.Serve.
type chanListener struct {
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) push(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		_ = c.Close()
		return false
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }
