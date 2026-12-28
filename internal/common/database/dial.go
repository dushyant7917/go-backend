package database

import (
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
)

// dialTuning is how every database connection (server, crons, scripts) is opened and kept alive.
//
// Why it exists: on 2026-12-28 the Koyeb instance lost its network path to the Supabase pooler several times (SYNs and
// packets silently dropped, nothing refused). With no limits at all the OS decided how long to wait: about 2 minutes
// per pooler address to open a connection (6m44s over the 3 addresses) and about 15 minutes before it gave up on an
// open connection that had stopped answering (the 15m38s hangs). Every API request that needed the database hung for
// that long and Go logged it only when it finally failed. The numbers below make a dead path fail in seconds, so the
// request returns an error the app can retry, and the pool recovers on its own when the network is back.
type dialTuning struct {
	// DialTimeout bounds one TCP connect to one address. The pooler host resolves to 3 addresses and pgx tries them in
	// turn, so a single blackholed address does not use up the whole budget.
	DialTimeout time.Duration
	// ConnectTimeout bounds the whole connect: all addresses, TLS and the Postgres startup handshake.
	ConnectTimeout time.Duration
	// KeepAlive* make the OS probe an idle connection: first after Idle, then every Interval, and drop it after Count
	// unanswered probes. Without them pgx falls back to Go's defaults (probe after 15 s idle, then every 15 s, 9 times:
	// about 2.5 minutes to notice a dead path); these give about 30 s, and on Linux TCPUserTimeout shortens it further.
	KeepAliveIdle     time.Duration
	KeepAliveInterval time.Duration
	KeepAliveCount    int
	// TCPUserTimeout (Linux only) is how long sent data may stay unacknowledged before the OS closes the connection
	// with a "connection timed out" error, instead of the default of about 15 minutes. It also applies to the
	// keepalive probes. A query that is simply slow on a healthy connection is not affected: the database keeps
	// acknowledging, so only a dead path trips it.
	TCPUserTimeout time.Duration
}

// defaultDialTuning is used for every connection. The values are well under the 20 s the DailyStory and Sanskaar apps
// wait for a response: a request that fails on a dead connection fails after about 10 s, a connect after at most 8 s.
var defaultDialTuning = dialTuning{
	DialTimeout:       3 * time.Second,
	ConnectTimeout:    8 * time.Second,
	KeepAliveIdle:     15 * time.Second,
	KeepAliveInterval: 5 * time.Second,
	KeepAliveCount:    3,
	TCPUserTimeout:    10 * time.Second,
}

func (t dialTuning) dialer() *net.Dialer {
	return &net.Dialer{
		Timeout: t.DialTimeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     t.KeepAliveIdle,
			Interval: t.KeepAliveInterval,
			Count:    t.KeepAliveCount,
		},
		Control: tcpUserTimeoutControl(t.TCPUserTimeout),
	}
}

// newPgxConfig builds the pgx connection config for config. transactionMode turns on pgx's simple protocol (see
// withTransactionPooler), which is what gorm's PreferSimpleProtocol option did when gorm opened the DSN itself; the
// config is built here instead so the tuned dialer and the connect timeout can be set on it.
func newPgxConfig(config Config, transactionMode bool, tuning dialTuning) (*pgx.ConnConfig, error) {
	dsn := fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
		config.Host,
		config.Port,
		config.User,
		config.Password,
		config.DBName,
		config.SSLMode,
	)
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// pgx masks the password in this error's text (password=xxxxx); TestNewPgxConfigErrorDoesNotLeakThePassword guards that.
		return nil, fmt.Errorf("invalid database settings: %w", err)
	}
	if transactionMode {
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	cfg.ConnectTimeout = tuning.ConnectTimeout
	cfg.DialFunc = tuning.dialer().DialContext
	return cfg, nil
}
