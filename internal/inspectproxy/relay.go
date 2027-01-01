package inspectproxy

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/torvanis/janus/internal/adapter"
	"github.com/torvanis/janus/internal/store"
)

// observeCap bounds what is kept of a request or (non-incremental)
// response body for parsing. Bodies are always relayed in full.
const (
	observeCap  = 8 << 20
	sseLineCap  = 1 << 20
	recordAfter = 10 * time.Second
)

// relay forwards one decrypted request to the CONNECT host and streams the
// answer back. httputil.ReverseProxy drops hop-by-hop headers (RFC 9110
// §7.6.1) both ways and flushes every write (FlushInterval -1), so SSE
// frames reach the client as soon as they arrive.
func (p *Proxy) relay(w http.ResponseWriter, r *http.Request) {
	info, _ := r.Context().Value(connKey{}).(*connInfo)
	if info == nil {
		http.Error(w, "Janus inspecting proxy: unknown connection", http.StatusInternalServerError)
		return
	}
	if host, _, err := splitTarget(r.Host); err != nil || host != info.host {
		// The request names a host other than the one CONNECT opened;
		// relaying it would let a client reach any host through an
		// allow-listed tunnel.
		http.Error(w, "Janus inspecting proxy: request host does not match the CONNECT host", http.StatusMisdirectedRequest)
		return
	}
	// The connection can outlive the key it was opened with. Refuse the
	// request and close; the tool's next connection gets the 407.
	refused, err := p.keyRefused(r.Context(), info)
	if refused {
		w.Header().Set("Connection", "close")
		writeBlock(w, hostErrorStyle(info.host), "your Janus API key is no longer active. Create a new key in Janus and set it in your proxy address.")
		return
	}
	if err != nil && !p.opts.FailOpen {
		w.Header().Set("Retry-After", "2")
		w.Header().Set("Connection", "close")
		http.Error(w, "Janus inspecting proxy: credentials cannot be checked right now (database unreachable); retry in a few seconds", http.StatusServiceUnavailable)
		return
	}
	obs := p.newObservation(r, info)
	// A caller the gateway refuses outright (subscription tools turned off
	// for them) gets nothing through, on any path of a decrypted host.
	if ap, ok := p.opts.Policy.(AccessPolicy); ok && p.checkAccess(w, r, obs, ap) {
		return
	}
	// A recognized model request is judged before anything is sent
	// upstream; a blocked one is answered here and never dialled.
	// Everything else (model lists, token counts, telemetry) is relayed
	// without a check.
	switch {
	case r.Header.Get("Upgrade") != "":
		if p.refuseUpgrade(w, r, obs) {
			return
		}
	case p.opts.Policy != nil && obs.proto != nil && p.checkPolicy(w, r, obs):
		return
	}
	rp := &httputil.ReverseProxy{
		Transport:     p.transport,
		FlushInterval: -1,
		ErrorLog:      p.mitm.ErrorLog,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = info.authority
			pr.Out.Host = pr.In.Host
			// ReverseProxy strips these before Rewrite; the client sent
			// them, so they go upstream unchanged.
			for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := pr.In.Header[h]; ok {
					pr.Out.Header[h] = v
				}
			}
			if pr.Out.Body != nil && pr.Out.Body != http.NoBody {
				pr.Out.Body = &requestTee{rc: pr.Out.Body, obs: obs}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			obs.response(resp)
			if resp.StatusCode != http.StatusSwitchingProtocols {
				resp.Body = &responseTee{rc: resp.Body, obs: obs}
			} else {
				obs.note("upgrade_unobserved")
				obs.finish()
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			obs.mu.Lock()
			obs.status = http.StatusBadGateway
			obs.mu.Unlock()
			obs.note("upstream_error")
			obs.finish()
			p.log.Info("inspect proxy upstream error", "host", info.host, "user_id", info.principal.logID(), "error", err.Error())
			http.Error(w, "Janus inspecting proxy: the upstream host could not be reached", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// observation follows one decrypted request: what it asked for, what came
// back, and the usage read on the side.
type observation struct {
	p     *Proxy
	info  *connInfo
	proto *Protocol
	start time.Time
	// id is the inspect_proxy_event id, known up front so violation rows
	// written during the policy check can point at it.
	id string
	// upgrade marks a request to switch protocols (a WebSocket). It is
	// always recorded, since nothing that passes over it is read.
	upgrade bool

	method, path, userAgent string
	reqHeader               http.Header
	reqEncoding             string
	credKind, credFP        string

	mu           sync.Mutex
	reqBuf       capBuffer
	reqBytes     int64
	status       int
	ttfb         time.Duration
	respBytes    int64
	respEncoding string
	incremental  bool // identity SSE: lines are fed as they pass
	respBuf      capBuffer
	line         []byte
	skippingLine bool
	collector    adapter.StreamCollector
	sse          bool
	notes        []string
	decision     string
	policyReason string
	once         sync.Once
}

func (p *Proxy) newObservation(r *http.Request, info *connInfo) *observation {
	o := &observation{
		p: p, info: info, start: time.Now(), id: store.NewID(),
		method: r.Method, path: r.URL.Path, userAgent: r.UserAgent(),
		reqHeader:   r.Header,
		reqEncoding: strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))),
	}
	method := r.Method
	if r.Header.Get("Upgrade") != "" {
		// Codex opens its model path as a WebSocket, which is a GET.
		o.upgrade, method = true, http.MethodPost
	}
	for _, rec := range p.recognize {
		if proto := rec.Recognize(info.host, method, r.URL.Path); proto != nil {
			o.proto = proto
			break
		}
	}
	o.credKind, o.credFP = credential(info.host, r)
	return o
}

// credential names how the client authenticated to the vendor and returns
// the credential's fingerprint. The value itself goes nowhere else.
func credential(host string, r *http.Request) (kind, fp string) {
	if v := r.Header.Get("X-Api-Key"); v != "" {
		return "api_key", fingerprint(v)
	}
	if v := r.Header.Get("X-Goog-Api-Key"); v != "" {
		return "api_key", fingerprint(v)
	}
	if v := r.Header.Get("Authorization"); v != "" {
		scheme, tok, _ := strings.Cut(v, " ")
		tok = strings.TrimSpace(tok)
		if !strings.EqualFold(scheme, "Bearer") {
			return "other", fingerprint(v)
		}
		switch {
		case strings.HasPrefix(tok, "sk-ant-api"):
			return "api_key", fingerprint(tok)
		case strings.HasPrefix(tok, "sk-ant-oat"):
			return "oauth", fingerprint(tok)
		case strings.HasPrefix(tok, "sk-") && host != "chatgpt.com":
			return "api_key", fingerprint(tok)
		case strings.HasPrefix(tok, "xai-"), strings.HasPrefix(tok, "AIza"):
			return "api_key", fingerprint(tok)
		}
		return "oauth", fingerprint(tok)
	}
	if v := r.URL.Query().Get("key"); v != "" {
		return "api_key", fingerprint(v)
	}
	return "", ""
}

func (o *observation) note(n string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, x := range o.notes {
		if x == n {
			return
		}
	}
	o.notes = append(o.notes, n)
}

func (o *observation) setStatus(code int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status = code
	o.ttfb = time.Since(o.start)
}

// decide records the policy outcome (store.InspectDecision*) and its
// reason, which never carries matched text.
func (o *observation) decide(decision, reason string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.decision, o.policyReason = decision, truncate(reason, 256)
}

func (o *observation) requestChunk(b []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reqBytes += int64(len(b))
	if o.proto != nil {
		o.reqBuf.write(b)
	}
}

func (o *observation) response(resp *http.Response) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status = resp.StatusCode
	o.ttfb = time.Since(o.start)
	if o.proto == nil {
		return
	}
	o.respEncoding = strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	o.sse = strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	if o.sse {
		o.collector = o.proto.Usage.NewStreamCollector()
		o.incremental = o.respEncoding == "" || o.respEncoding == "identity"
	}
}

// responseChunk sees each relayed chunk after it was read from upstream.
// It must never fail or block the relay, so a panicking parser is
// contained and noted.
func (o *observation) responseChunk(b []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.respBytes += int64(len(b))
	if o.proto == nil {
		return
	}
	if !o.incremental {
		o.respBuf.write(b)
		return
	}
	defer func() {
		if recover() != nil {
			o.notes = append(o.notes, "parser_panic")
			o.incremental = false
			o.collector = nil
		}
	}()
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			if !o.skippingLine {
				o.line = append(o.line, b...)
				if len(o.line) > sseLineCap {
					o.line, o.skippingLine = o.line[:0], true
					o.notes = append(o.notes, "sse_line_too_long")
				}
			}
			return
		}
		if !o.skippingLine {
			o.line = append(o.line, b[:i]...)
			o.feed(o.line)
		}
		o.line, o.skippingLine = o.line[:0], false
		b = b[i+1:]
	}
}

// feed passes one SSE line to the collector when it can carry usage or a
// finish reason (every provider's usage frame names "usage").
func (o *observation) feed(line []byte) {
	if o.collector == nil {
		return
	}
	if bytes.Contains(line, []byte("usage")) || bytes.Contains(line, []byte("stop_reason")) || bytes.Contains(line, []byte("finish_reason")) {
		o.collector.Feed(bytes.TrimRight(line, "\r"))
	}
}

// finish records the call once: on response close, upgrade or upstream
// error.
func (o *observation) finish() {
	o.once.Do(func() {
		ev := o.event()
		o.p.log.Info("inspect proxy request",
			"host", o.info.host, "method", o.method, "path", o.path, "status", ev.HTTPStatus,
			"user_id", o.info.principal.logID(), "provider", ev.Provider, "model", ev.RequestedModel,
			"credential_kind", o.credKind, "credential_fp", o.credFP,
			"tokens_in", ev.TokensIn, "tokens_out", ev.TokensOut, "latency_ms", ev.LatencyMs, "note", ev.ObserveNote,
			"decision", ev.Decision, "policy_reason", ev.PolicyReason)
		// Calls on unrecognized paths are logged only, unless they were
		// refused: a refused side call (model list, telemetry) is recorded
		// so the attempt shows. So is every WebSocket.
		if (o.proto == nil && !o.upgrade && ev.Decision != store.InspectDecisionBlock) || o.p.opts.Recorder == nil {
			return
		}
		o.p.pending.Add(1)
		go func() {
			defer o.p.pending.Done()
			ctx, cancel := context.WithTimeout(context.Background(), recordAfter)
			defer cancel()
			if err := o.p.opts.Recorder.InsertInspectProxyEvent(ctx, ev); err != nil {
				o.p.log.Warn("inspect proxy record failed", "host", o.info.host, "error", err.Error())
			}
		}()
	})
}

func (o *observation) event() *store.InspectProxyEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	ev := &store.InspectProxyEvent{
		ID:     o.id,
		UserID: o.info.principal.UserID, TokenID: o.info.principal.TokenID, ServiceTokenID: o.info.principal.ServiceTokenID,
		Host: o.info.host, Method: o.method, Path: o.path, ClientIP: o.info.clientIP,
		UserAgent: truncate(o.userAgent, 512), ClientApp: clientApp(o.userAgent),
		HTTPStatus: o.status, RequestBytes: o.reqBytes, ResponseBytes: o.respBytes,
		CredentialKind: o.credKind, CredentialFingerprint: o.credFP,
		BillingMode: store.BillingModeSubscription,
		LatencyMs:   time.Since(o.start).Milliseconds(), TTFBMs: o.ttfb.Milliseconds(),
	}
	if o.credKind == "api_key" {
		ev.BillingMode = store.BillingModeProviderKey
	}
	ev.Provider = hostProvider(o.info.host)
	if o.proto != nil {
		ev.Provider, ev.Protocol = o.proto.Provider, o.proto.Name
		o.readRequest(ev)
		o.readUsage(ev)
	}
	ev.ObserveNote = strings.Join(o.notes, ",")
	ev.Decision, ev.PolicyReason = o.decision, o.policyReason
	return ev
}

func (o *observation) readRequest(ev *store.InspectProxyEvent) {
	if o.reqBuf.truncated {
		o.notes = append(o.notes, "request_truncated")
	}
	body, ok := decode(o.reqEncoding, o.reqBuf.Bytes())
	if !ok {
		o.notes = append(o.notes, "request_encoding_unsupported")
	}
	info := o.proto.ParseRequest(o.reqHeader, o.path, body)
	ev.RequestedModel = truncate(info.Model, 256)
	ev.Streaming = info.Stream || o.sse
	ev.ProviderAccountID = truncate(info.AccountID, 128)
	ev.ProviderSessionID = truncate(info.SessionID, 128)
}

func (o *observation) readUsage(ev *store.InspectProxyEvent) {
	var u adapter.Usage
	var reported bool
	switch {
	case o.collector != nil && o.incremental:
		if len(o.line) > 0 && !o.skippingLine {
			o.feed(o.line)
		}
		u = o.collector.Usage()
		reported = u.Reported
	case o.status == 0 || o.upgrade:
		return
	default:
		if o.respBuf.truncated {
			o.notes = append(o.notes, "response_truncated")
		}
		body, ok := decode(o.respEncoding, o.respBuf.Bytes())
		if !ok {
			o.notes = append(o.notes, "response_encoding_unsupported")
			return
		}
		if o.collector != nil {
			for _, line := range bytes.Split(body, []byte("\n")) {
				o.feed(line)
			}
			u = o.collector.Usage()
			reported = u.Reported
		} else {
			u, reported = o.proto.Usage.ExtractUsage(body)
		}
	}
	ev.UsageReported = reported
	ev.TokensIn, ev.TokensOut, ev.TokensCached = u.TokensIn, u.TokensOut, u.TokensCached
	ev.TokensCacheWrite5m, ev.TokensCacheWrite1h = u.TokensCacheWrite5m, u.TokensCacheWrite1h
	ev.FinishReason = truncate(u.FinishReason, 64)
}

// decode undoes a Content-Encoding for parsing only (the relayed bytes are
// never decoded). Brotli is not supported.
func decode(enc string, b []byte) ([]byte, bool) {
	var r io.Reader
	switch enc {
	case "", "identity":
		return b, true
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, false
		}
		r = zr
	case "deflate":
		zr, err := zlib.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, false
		}
		r = zr
	case "zstd":
		zr, err := zstd.NewReader(bytes.NewReader(b), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, false
		}
		defer zr.Close()
		r = zr
	default:
		return nil, false
	}
	// One byte past the cap, so a policy check can tell a body that was cut
	// from one that ends there.
	out, err := io.ReadAll(io.LimitReader(r, policyBodyCap+1))
	if err != nil && len(out) == 0 {
		return nil, false
	}
	// A truncated compressed body still yields its readable prefix.
	return out, true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// capBuffer keeps the first observeCap bytes written to it.
type capBuffer struct {
	buf       bytes.Buffer
	truncated bool
}

func (c *capBuffer) write(b []byte) {
	room := observeCap - c.buf.Len()
	if len(b) > room {
		b = b[:max(room, 0)]
		c.truncated = true
	}
	c.buf.Write(b)
}

func (c *capBuffer) Bytes() []byte { return c.buf.Bytes() }

type requestTee struct {
	rc  io.ReadCloser
	obs *observation
}

func (t *requestTee) Read(b []byte) (int, error) {
	n, err := t.rc.Read(b)
	if n > 0 {
		t.obs.requestChunk(b[:n])
	}
	return n, err
}

func (t *requestTee) Close() error { return t.rc.Close() }

type responseTee struct {
	rc  io.ReadCloser
	obs *observation
}

func (t *responseTee) Read(b []byte) (int, error) {
	n, err := t.rc.Read(b)
	if n > 0 {
		t.obs.responseChunk(b[:n])
	}
	return n, err
}

func (t *responseTee) Close() error {
	err := t.rc.Close()
	t.obs.finish()
	return err
}
