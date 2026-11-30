//go:build linux

package store

import (
	"strings"
	"syscall"
	"time"
)

// tcpUserTimeoutOption is TCP_USER_TIMEOUT from linux/tcp.h. The syscall
// package defines it only on some Linux architectures.
const tcpUserTimeoutOption = 0x12

// setTCPUserTimeout returns a net.Dialer Control hook that sets
// TCP_USER_TIMEOUT on TCP sockets (Unix-domain sockets are left alone).
func setTCPUserTimeout(d time.Duration) func(network, address string, c syscall.RawConn) error {
	return func(network, _ string, c syscall.RawConn) error {
		if !strings.HasPrefix(network, "tcp") {
			return nil
		}
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeoutOption, int(d.Milliseconds()))
		}); err != nil {
			return err
		}
		return serr
	}
}
