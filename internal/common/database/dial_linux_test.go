//go:build linux

package database

import (
	"net"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDialerSetsTheSocketOptionsOnLinux(t *testing.T) {
	host, port := silentServer(t)

	conn, err := defaultDialTuning.dialer().Dial("tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}

	get := func(level, opt int) int {
		var v int
		var gerr error
		if err := raw.Control(func(fd uintptr) { v, gerr = syscall.GetsockoptInt(int(fd), level, opt) }); err != nil || gerr != nil {
			t.Fatalf("getsockopt %d: %v %v", opt, err, gerr)
		}
		return v
	}
	if got, want := get(syscall.IPPROTO_TCP, tcpUserTimeoutOption), int(defaultDialTuning.TCPUserTimeout.Milliseconds()); got != want {
		t.Errorf("TCP_USER_TIMEOUT = %dms, want %dms", got, want)
	}
	if got, want := get(syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE), int(defaultDialTuning.KeepAliveIdle.Seconds()); got != want {
		t.Errorf("TCP_KEEPIDLE = %ds, want %ds", got, want)
	}
	if got := get(syscall.SOL_SOCKET, syscall.SO_KEEPALIVE); got != 1 {
		t.Errorf("SO_KEEPALIVE = %d, want 1", got)
	}
}

// A unix-socket DB_HOST must still connect: TCP_USER_TIMEOUT is a TCP option and is skipped for other networks.
func TestDialerStillConnectsToAUnixSocketOnLinux(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pg.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	conn, err := defaultDialTuning.dialer().Dial("unix", path)
	if err != nil {
		t.Fatalf("dial unix socket: %v", err)
	}
	_ = conn.Close()
}
