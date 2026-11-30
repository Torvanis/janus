//go:build !linux

package store

import (
	"syscall"
	"time"
)

// setTCPUserTimeout is a no-op outside Linux; keepalives and the connect
// timeout still apply.
func setTCPUserTimeout(time.Duration) func(network, address string, c syscall.RawConn) error {
	return nil
}
