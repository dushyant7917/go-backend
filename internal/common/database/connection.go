package database

import (
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"go-backend/pkg/utils"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// PoolProfile defines connection pool settings for different workload patterns.
type PoolProfile struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// ServerPoolProfile is optimized for the web server:
//   - Many short-lived requests, low latency requirements
//   - MaxOpenConns covers peak concurrent queries with headroom for spikes
//     (current traffic uses only ~2-3 at a time)
//   - MaxIdleConns keeps a few connections warm for fast API response without
//     pinning idle backend slots on PostgreSQL
var ServerPoolProfile = PoolProfile{
	MaxOpenConns:    100,
	MaxIdleConns:    80,
	ConnMaxLifetime: 30 * time.Minute,
	ConnMaxIdleTime: 30 * time.Minute,
}

// CronPoolProfile is optimized for cron jobs:
//   - MaxOpenConns matches max goroutines (11) to prevent pool exhaustion
//   - MaxIdleConns is low (2) because the process exits after the job finishes
//   - ConnMaxIdleTime is short to free PostgreSQL resources quickly
var CronPoolProfile = PoolProfile{
	MaxOpenConns:    11,
	MaxIdleConns:    2,
	ConnMaxLifetime: 10 * time.Minute,
	ConnMaxIdleTime: 1 * time.Minute,
}

// Config holds database configuration
type Config struct {
	Host     string
	Port     string // the session-mode pooler port (5432); the only port migrations use
	User     string
	Password string
	DBName   string
	SSLMode  string
	// TransactionPoolerPort moves the connection onto Supabase's transaction-mode pooler (6543) when set; see
	// withTransactionPooler. Empty means session mode on Port.
	TransactionPoolerPort string
}

// TransactionPoolerPortEnv is the env var behind Config.TransactionPoolerPort. DB_SESSION_POOLER_PORT stays the
// session-mode port and is the only one goose migrations read, so a migration can never end up behind the transaction
// pooler. Unset or empty means no change.
const TransactionPoolerPortEnv = "DB_TRANSACTION_POOLER_PORT"

// ConfigFromEnv is the one place the DB_* env vars are read, for the server, the cron jobs and the scripts. The defaults
// are the local docker-compose database.
func ConfigFromEnv() Config {
	return Config{
		Host:                  utils.GetEnv("DB_HOST", "localhost"),
		Port:                  utils.GetEnv("DB_SESSION_POOLER_PORT", "5432"),
		User:                  utils.GetEnv("DB_USER", "postgres"),
		Password:              utils.GetEnv("DB_PASSWORD", "postgres"),
		DBName:                utils.GetEnv("DB_NAME", "go_backend"),
		SSLMode:               utils.GetEnv("DB_SSL_MODE", "disable"),
		TransactionPoolerPort: strings.TrimSpace(utils.GetEnv(TransactionPoolerPortEnv, "")),
	}
}

// NewConnection creates a connection for the web server (ServerPoolProfile).
func NewConnection(config Config) (*gorm.DB, error) {
	return newConnectionWithProfile(config, ServerPoolProfile, logger.Info)
}

// NewCronConnection creates a connection for cron jobs (CronPoolProfile).
// Uses Warn log level to suppress verbose SQL logs (e.g. vector embeddings in queries).
func NewCronConnection(config Config) (*gorm.DB, error) {
	return newConnectionWithProfile(config, CronPoolProfile, logger.Warn)
}

// withTransactionPooler returns the config pointed at the transaction pooler port when one is set, and whether it did.
// Behind a transaction pooler every transaction can run on a different backend connection, so the driver must not create
// named prepared statements (they would "already exist" or "not exist" on the next backend). The caller therefore also
// turns on pgx's simple protocol, which sends the finished SQL text and prepares nothing. Its one consequence for the
// models is described at utils.JSONValue.
func withTransactionPooler(config Config) (Config, bool) {
	if config.TransactionPoolerPort == "" {
		return config, false
	}
	config.Port = config.TransactionPoolerPort
	return config, true
}

func newConnectionWithProfile(config Config, profile PoolProfile, logLevel logger.LogLevel) (*gorm.DB, error) {
	config, transactionMode := withTransactionPooler(config)
	pgxConfig, err := newPgxConfig(config, transactionMode, defaultDialTuning)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	// gorm is handed an already-opened *sql.DB (instead of a DSN) so the connections use the tuned dialer, see dialTuning.
	sqlDB := stdlib.OpenDB(*pgxConfig)

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		Logger: logger.Default.LogMode(logLevel),
	})
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	sqlDB.SetMaxOpenConns(profile.MaxOpenConns)
	sqlDB.SetMaxIdleConns(profile.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(profile.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(profile.ConnMaxIdleTime)

	pooler := "session"
	if transactionMode {
		pooler = "transaction"
	}
	log.Printf("Database connection established (pooler: %s, port %s; pool: open=%d idle=%d lifetime=%s idleTime=%s)",
		pooler, config.Port, profile.MaxOpenConns, profile.MaxIdleConns, profile.ConnMaxLifetime, profile.ConnMaxIdleTime)
	return db, nil
}
