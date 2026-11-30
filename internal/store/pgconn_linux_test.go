//go:build linux

package store

import (
	"context"
	"net"
	"syscall"
	"testing"
	"time"
)

// TestPostgresDialerSetsTCPUserTimeout reads TCP_USER_TIMEOUT and
// SO_KEEPALIVE back from a socket the PostgreSQL dialer opened.
func TestPostgresDialerSetsTCPUserTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		if c, err := ln.Accept(); err == nil {
			defer func() { _ = c.Close() }()
			time.Sleep(2 * time.Second)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := newPostgresDialer(5*time.Second).DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var userTimeout, keepAlive, keepIdle int
	var gerr error
	if err := raw.Control(func(fd uintptr) {
		if userTimeout, gerr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeoutOption); gerr != nil {
			return
		}
		if keepAlive, gerr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_KEEPALIVE); gerr != nil {
			return
		}
		keepIdle, gerr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE)
	}); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatal(gerr)
	}
	if userTimeout != int(tcpUserTimeout.Milliseconds()) {
		t.Fatalf("TCP_USER_TIMEOUT = %d ms, want %d", userTimeout, tcpUserTimeout.Milliseconds())
	}
	if keepAlive == 0 || keepIdle != int(tcpKeepAliveIdle.Seconds()) {
		t.Fatalf("SO_KEEPALIVE = %d, TCP_KEEPIDLE = %d s", keepAlive, keepIdle)
	}
}
