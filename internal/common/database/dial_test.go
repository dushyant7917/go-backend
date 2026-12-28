package database

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestNewPgxConfigAppliesTheTuningAndTheSessionSettings(t *testing.T) {
	in := Config{Host: "h", Port: "5432", User: "u", Password: "p", DBName: "n", SSLMode: "disable"}

	cfg, err := newPgxConfig(in, false, defaultDialTuning)
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Host != "h" || cfg.Port != 5432 || cfg.User != "u" || cfg.Database != "n" {
		t.Fatalf("connection target not carried over: %+v", cfg.Config)
	}
	if cfg.ConnectTimeout != defaultDialTuning.ConnectTimeout || cfg.DialFunc == nil {
		t.Fatalf("connect timeout / dialer not set: timeout=%v dialFunc=%v", cfg.ConnectTimeout, cfg.DialFunc != nil)
	}
	if cfg.DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol {
		t.Fatal("session mode must keep pgx's default protocol")
	}
}

func TestNewPgxConfigUsesTheSimpleProtocolOnlyInTransactionMode(t *testing.T) {
	cfg, err := newPgxConfig(Config{Host: "h", Port: "6543", User: "u", DBName: "n", SSLMode: "disable"}, true, defaultDialTuning)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
		t.Fatalf("got exec mode %v, want the simple protocol behind a transaction pooler", cfg.DefaultQueryExecMode)
	}
}

// pgx itself masks the password in its parse errors; this fails if that ever stops being true.
func TestNewPgxConfigErrorDoesNotLeakThePassword(t *testing.T) {
	_, err := newPgxConfig(Config{Host: "h", Port: "not-a-port", User: "u", Password: "s3cr3t-pw", DBName: "n", SSLMode: "disable"}, false, defaultDialTuning)
	if err == nil {
		t.Fatal("want an error for a bad port")
	}
	if strings.Contains(err.Error(), "s3cr3t-pw") {
		t.Fatalf("error leaks the password: %v", err)
	}
}

// silentServer listens on a local port and accepts connections but never writes to them, which is what a half-dead
// path looks like to the client. Accepted connections are held open until the test ends. It returns host and port.
func silentServer(t *testing.T) (host, port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close()
		}
	})
	host, port, err = net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// A server that accepts the TCP connection and then never speaks must fail the connect after ConnectTimeout, not hang.
// This is the property the whole change is for, so it is checked through pgx with our dialer, not on the dialer alone.
func TestConnectGivesUpWhenTheServerNeverAnswers(t *testing.T) {
	host, port := silentServer(t)
	tuning := defaultDialTuning
	tuning.ConnectTimeout = 400 * time.Millisecond
	cfg, err := newPgxConfig(Config{Host: host, Port: port, User: "u", DBName: "n", SSLMode: "disable"}, false, tuning)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	elapsed := time.Since(start)

	if err == nil {
		_ = conn.Close(context.Background())
		t.Fatal("connect to a silent server succeeded")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("connect took %v, want it to stop near the 400ms ConnectTimeout", elapsed)
	}
}
