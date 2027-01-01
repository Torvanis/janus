//go:build !fips

package chatgpt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/logging"
	"github.com/pion/opus"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"github.com/torvanis/janus/internal/voice"
)

// Supported reports whether this build can open these calls.
const Supported = true

// protocolHeader names the event protocol this package speaks.
const protocolHeader = "quicksilver=v2"

var callID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

// call is an open call.
type call struct {
	control *websocket.Conn
	peer    *webrtc.PeerConnection
	speech  *webrtc.TrackLocalStaticSample
	mic     microphone

	first []byte // session.started, read while opening
	over  bool   // session.closed was read; only Read uses it

	once sync.Once
	done chan struct{}
}

// Dial opens a call and returns once the model listens. ctx bounds only the
// opening.
func Dial(ctx context.Context, cfg Config) (voice.Link, error) {
	s, err := session(cfg.Start)
	if err != nil {
		return nil, &Error{Step: "create", err: err}
	}
	c := &call{done: make(chan struct{})}
	if err := c.open(ctx, cfg, s); err != nil {
		_ = c.CloseNow()
		return nil, err
	}
	go c.talk()
	return c, nil
}

func (c *call) open(ctx context.Context, cfg Config, s map[string]any) error {
	fail := func(step string, err error) error { return &Error{Step: step, err: err} }
	connected, err := c.newPeer(cfg)
	if err != nil {
		return fail("media", err)
	}
	offer, err := c.offer(ctx)
	if err != nil {
		return fail("media", err)
	}
	header := cfg.Header.Clone()
	header.Set("OpenAI-Alpha", protocolHeader)
	for _, name := range []string{"session-id", "thread-id", "x-session-id"} {
		header.Set(name, uuid.NewString())
	}
	answer, id, err := create(ctx, cfg, header, map[string]any{"sdp": offer, "session": s})
	if err != nil {
		return err
	}
	if err := c.attach(ctx, cfg, header, id); err != nil {
		return err
	}
	if err := c.peer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		return fail("media", err)
	}
	select {
	case <-connected:
	case <-c.done:
		return fail("media", errors.New("the media connection failed"))
	case <-ctx.Done():
		return fail("media", ctx.Err())
	}
	// Until the session says it runs, nothing shows that OpenAI still
	// speaks this protocol.
	for {
		_, raw, err := c.control.Read(ctx)
		if err != nil {
			return fail("start", err)
		}
		switch kind, ev := fromPlan(raw); kind {
		case "session.started":
			c.first = ev
			return nil
		case "error", "session.closed":
			return &Error{Step: "start", Code: errorCode(raw), err: errors.New("the session did not start")}
		}
	}
}

// newPeer prepares the media connection. connected is closed once it is up;
// when it is lost the call ends.
func (c *call) newPeer(cfg Config) (connected chan struct{}, err error) {
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"}
	codecs := &webrtc.MediaEngine{}
	if err := codecs.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: codec, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	interceptors := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(codecs, interceptors); err != nil {
		return nil, err
	}
	settings := webrtc.SettingEngine{LoggerFactory: &logging.DefaultLoggerFactory{Writer: io.Discard, DefaultLogLevel: logging.LogLevelDisabled}}
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6})
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	if private(cfg.CreateURL) {
		settings.SetIncludeLoopbackCandidate(true) // a stand-in for OpenAI, in tests
	} else {
		// The answer names the addresses to call: only ones on the internet.
		settings.SetRemoteIPFilter(public)
	}
	c.peer, err = webrtc.NewAPI(webrtc.WithMediaEngine(codecs), webrtc.WithInterceptorRegistry(interceptors), webrtc.WithSettingEngine(settings)).
		NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	if c.speech, err = webrtc.NewTrackLocalStaticSample(codec, "audio", "janus"); err != nil {
		return nil, err
	}
	if _, err = c.peer.AddTrack(c.speech); err != nil {
		return nil, err
	}
	// The route wants this channel. The same events come over the control
	// connection, so nothing is read from it.
	if _, err = c.peer.CreateDataChannel("oai-events", nil); err != nil {
		return nil, err
	}
	// The model's speech comes over the control connection too, as PCM. What
	// arrives here is only taken in, so that it does not pile up.
	c.peer.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		buf := make([]byte, 1500)
		for {
			if _, _, err := t.Read(buf); err != nil {
				return
			}
		}
	})
	connected = make(chan struct{})
	var once sync.Once
	c.peer.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		switch s {
		case webrtc.PeerConnectionStateConnected:
			once.Do(func() { close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			go func() { _ = c.CloseNow() }()
		}
	})
	return connected, nil
}

// offer is Janus's side of the connection. Janus calls OpenAI and never the
// other way round, so its own addresses, which are private ones, are left out.
func (c *call) offer(ctx context.Context) (string, error) {
	offer, err := c.peer.CreateOffer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(c.peer)
	if err := c.peer.SetLocalDescription(offer); err != nil {
		return "", err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	var out strings.Builder
	for line := range strings.Lines(c.peer.LocalDescription().SDP) {
		if !strings.HasPrefix(line, "a=candidate:") {
			out.WriteString(line)
		}
	}
	return out.String(), nil
}

func create(ctx context.Context, cfg Config, header http.Header, body map[string]any) (answer, id string, err error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return "", "", &Error{Step: "create", err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.CreateURL, bytes.NewReader(raw))
	if err != nil {
		return "", "", &Error{Step: "create", err: err}
	}
	req.Header = header.Clone()
	req.Header.Set("Content-Type", "application/json")
	resp, err := cfg.Client.Do(req)
	if err != nil {
		return "", "", &Error{Step: "create", err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", "", &Error{Step: "create", Status: resp.StatusCode, err: err}
	}
	if resp.StatusCode/100 != 2 {
		return "", "", &Error{Step: "create", Status: resp.StatusCode, Code: errorCode(got), err: errors.New("OpenAI refused the call")}
	}
	where, _, _ := strings.Cut(resp.Header.Get("Location"), "?")
	id = where[strings.LastIndex(where, "/")+1:]
	if !callID.MatchString(id) || !strings.HasPrefix(string(got), "v=0") {
		return "", "", &Error{Step: "create", Status: resp.StatusCode, Code: "unexpected_answer", err: errors.New("the answer is not one Janus knows")}
	}
	return string(got), id, nil
}

// attach opens the control connection. It can lag behind the call by a moment.
func (c *call) attach(ctx context.Context, cfg Config, header http.Header, id string) error {
	for wait := 150 * time.Millisecond; ; wait *= 2 {
		conn, resp, err := voice.Dial(ctx, cfg.Client, cfg.ControlURL+id, header)
		if err == nil {
			c.control = conn
			return nil
		}
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		if status != http.StatusNotFound || wait > time.Second {
			return &Error{Step: "control", Status: status, err: errors.New("OpenAI refused the control connection")}
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return &Error{Step: "control", Status: status, err: ctx.Err()}
		}
	}
}

func errorCode(raw []byte) string {
	var body struct {
		Error failure `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	if body.Error.Code != "" {
		return body.Error.Code
	}
	return body.Error.Type
}

// talk sends the caller's speech, or silence, in real time.
func (c *call) talk() {
	defer func() {
		if p := recover(); p != nil {
			_ = c.CloseNow() // the relay sees a lost connection
		}
	}()
	enc, err := opus.NewEncoder(opus.WithSampleRate(48000), opus.WithChannels(1), opus.WithBitrate(32000))
	if err != nil {
		_ = c.CloseNow()
		return
	}
	const step = 20 * time.Millisecond
	tick := time.NewTicker(step)
	defer tick.Stop()
	frame, packet := make([]byte, 4*frameSize), make([]byte, 1500)
	began, sent := time.Now(), 0
	for {
		select {
		case <-c.done:
			return
		case <-tick.C:
		}
		due := int(time.Since(began) / step)
		if due-sent > 50 {
			sent = due - 1 // the process stood still: the time is lost
		}
		for ; sent < due; sent++ {
			c.mic.frame(frame)
			n, err := enc.Encode(frame, packet)
			if err == nil {
				err = c.speech.WriteSample(media.Sample{Data: bytes.Clone(packet[:n]), Duration: step})
			}
			if err != nil {
				_ = c.CloseNow()
				return
			}
		}
	}
}

// Read returns the next event of the public GPT-Live API.
func (c *call) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if ev := c.first; ev != nil {
		c.first = nil
		return websocket.MessageText, ev, nil
	}
	for !c.over {
		_, raw, err := c.control.Read(ctx)
		if err != nil {
			return 0, nil, err
		}
		kind, ev := fromPlan(raw)
		if ev == nil {
			continue
		}
		c.over = kind == "session.closed"
		return websocket.MessageText, ev, nil
	}
	return 0, nil, io.EOF // as the public API ends a call
}

// Write takes an event of the public GPT-Live API.
func (c *call) Write(ctx context.Context, _ websocket.MessageType, raw []byte) error {
	speech, events, err := toPlan(raw)
	if err != nil {
		return err
	}
	c.mic.push(speech)
	for _, ev := range events {
		if err := c.control.Write(ctx, websocket.MessageText, ev); err != nil {
			return fmt.Errorf("control connection: %w", err)
		}
	}
	return nil
}

// Close ends the connections. The session is ended by session.close.
func (c *call) Close(websocket.StatusCode, string) error { return c.CloseNow() }

// CloseNow ends the connections.
func (c *call) CloseNow() error {
	c.once.Do(func() {
		close(c.done)
		if c.control != nil {
			_ = c.control.CloseNow()
		}
		if c.peer != nil {
			_ = c.peer.Close()
		}
	})
	return nil
}

// public reports whether an address is on the internet.
func public(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedNet.Contains(ip)
}

// sharedNet is carrier-grade NAT space, which clusters use inside too.
var sharedNet = net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

// private reports whether a URL names an address that is not public.
func private(address string) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && !public(ip)
}
