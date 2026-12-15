package alerting

import (
	"bufio"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// sesLikeSMTP is a minimal SMTP server that behaves like Amazon SES on the
// envelope: MAIL FROM must be a bare address, and a display-name form
// ("MAIL FROM:<Janus <a@b>>") is answered "553 Invalid email address", which
// is exactly what the live server said when Janus first sent through it.
type sesLikeSMTP struct {
	addr     string
	mu       sync.Mutex
	envelope []string
	data     []string
}

func startSESLikeSMTP(t *testing.T) *sesLikeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &sesLikeSMTP{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *sesLikeSMTP) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	say := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
	say("220 fake-ses ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		raw := strings.TrimSpace(line)
		cmd := strings.ToUpper(raw)
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250-fake-ses")
			say("250 8BITMIME")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			arg := strings.TrimSpace(raw[len("MAIL FROM:"):])
			// Drop ESMTP parameters (" BODY=8BITMIME", " SIZE=n").
			for {
				i := strings.LastIndex(arg, " ")
				if i < 0 || !strings.Contains(arg[i+1:], "=") {
					break
				}
				arg = strings.TrimSpace(arg[:i])
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(arg, "<"), ">")
			if strings.ContainsAny(inner, "<> ") || !strings.Contains(inner, "@") {
				say(`553 "` + inner + ` Invalid email address."`)
				continue
			}
			f.mu.Lock()
			f.envelope = append(f.envelope, inner)
			f.mu.Unlock()
			say("250 Ok")
		case strings.HasPrefix(cmd, "RCPT TO"):
			say("250 Ok")
		case cmd == "DATA":
			say("354 End data with <CR><LF>.<CR><LF>")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			f.mu.Lock()
			f.data = append(f.data, b.String())
			f.mu.Unlock()
			say("250 Ok queued")
		case cmd == "QUIT":
			say("221 Bye")
			return
		default:
			say("250 Ok")
		}
	}
}

func (f *sesLikeSMTP) cfg(from string) SMTPConfig {
	host, port, _ := net.SplitHostPort(f.addr)
	p, _ := strconv.Atoi(port)
	return SMTPConfig{Host: host, Port: p, From: from, Timeout: 5 * time.Second}
}

// The documented and conventional From form carries a display name. The
// envelope must use only the address, or every send fails with 553.
func TestSendMailUsesBareAddressForEnvelope(t *testing.T) {
	f := startSESLikeSMTP(t)
	for _, from := range []string{"Janus Alerts <alerts@send.example.com>", "alerts@send.example.com"} {
		msg := []byte("From: " + from + "\r\nTo: a@example.com\r\nSubject: t\r\n\r\nbody\r\n")
		if err := SendMail(f.cfg(from), []string{"a@example.com"}, msg); err != nil {
			t.Fatalf("From %q: %v", from, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.envelope) != 2 || f.envelope[0] != "alerts@send.example.com" || f.envelope[1] != "alerts@send.example.com" {
		t.Fatalf("envelope senders = %q, want the bare address twice", f.envelope)
	}
	if !strings.HasPrefix(f.data[0], "From: Janus Alerts <alerts@send.example.com>\r\n") {
		t.Fatalf("the From header must keep the display name:\n%s", f.data[0])
	}
}

func TestSendMailRejectsAnInvalidFromClearly(t *testing.T) {
	f := startSESLikeSMTP(t)
	err := SendMail(f.cfg("not an address"), []string{"a@example.com"}, []byte("x\r\n"))
	if err == nil || !strings.Contains(err.Error(), "JANUS_SMTP_FROM") {
		t.Fatalf("err = %v, want a message naming JANUS_SMTP_FROM", err)
	}
}

func TestAlertMessageHasTheHeadersReceiversExpect(t *testing.T) {
	ev := Event{Title: "Quota 90% — team Café", Body: "line one\nline two"}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	msg := string(alertMessage("Janus <janus@send.example.com>", []string{"a@example.com", "b@example.com"}, ev, now))
	head, body, ok := strings.Cut(msg, "\r\n\r\n")
	if !ok {
		t.Fatalf("no header/body separator:\n%s", msg)
	}
	for _, want := range []string{
		"From: Janus <janus@send.example.com>\r\n",
		"To: a@example.com, b@example.com\r\n",
		"Date: Mon, 14 Dec 2026 12:00:00 +0000\r\n",
		"MIME-Version: 1.0\r\n",
		"Content-Type: text/plain; charset=utf-8\r\n",
	} {
		if !strings.Contains(head+"\r\n", want) {
			t.Errorf("missing header %q in:\n%s", strings.TrimSpace(want), head)
		}
	}
	if !strings.Contains(head, "Message-ID: <") || !strings.Contains(head, "@send.example.com>") {
		t.Errorf("Message-ID must be on the sending domain:\n%s", head)
	}
	if !strings.Contains(head, "Subject: =?utf-8?q?") {
		t.Errorf("a non-ASCII subject must be encoded:\n%s", head)
	}
	if body != "line one\r\nline two\r\n" {
		t.Errorf("body line endings = %q, want CRLF", body)
	}
}

// A title carrying CR/LF must not inject headers.
func TestAlertMessageTitleCannotInjectHeaders(t *testing.T) {
	ev := Event{Title: "x\r\nBcc: evil@example.com", Body: "b"}
	msg := string(alertMessage("janus@send.example.com", []string{"a@example.com"}, ev, time.Now()))
	head, _, _ := strings.Cut(msg, "\r\n\r\n")
	for _, l := range strings.Split(head, "\r\n") {
		if strings.HasPrefix(strings.ToLower(l), "bcc:") {
			t.Fatalf("header injected: %q", l)
		}
	}
}
