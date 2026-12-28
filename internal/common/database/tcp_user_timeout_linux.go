//go:build linux

package database

import (
	"strings"
	"syscall"
	"time"
)

// tcpUserTimeoutOption is TCP_USER_TIMEOUT from <netinet/tcp.h> (Linux 2.6.37+). The standard syscall package does not
// export it.
const tcpUserTimeoutOption = 0x12

// tcpUserTimeoutControl returns a net.Dialer.Control hook that sets TCP_USER_TIMEOUT on the socket before it connects.
// See dialTuning.TCPUserTimeout.
func tcpUserTimeoutControl(timeout time.Duration) func(network, address string, c syscall.RawConn) error {
	if timeout <= 0 {
		return nil
	}
	return func(network, _ string, c syscall.RawConn) error {
		if !strings.HasPrefix(network, "tcp") {
			return nil // a unix socket (DB_HOST as a socket path) has no TCP options; setting one fails the dial
		}
		var sockErr error
		if err := c.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeoutOption, int(timeout.Milliseconds()))
		}); err != nil {
			return err
		}
		return sockErr
	}
}
