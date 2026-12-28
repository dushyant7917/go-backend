//go:build !linux

package database

import (
	"syscall"
	"time"
)

// tcpUserTimeoutControl is a no-op off Linux (local development on macOS or Windows): TCP_USER_TIMEOUT is a Linux
// socket option, and production runs on Linux. Keepalive and the connect timeouts still apply everywhere.
func tcpUserTimeoutControl(time.Duration) func(network, address string, c syscall.RawConn) error {
	return nil
}
