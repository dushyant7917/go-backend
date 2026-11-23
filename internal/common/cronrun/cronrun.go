// Package cronrun is the shared main of a cron binary: it loads the environment, initializes Sentry, opens the cron
// database connection, runs the job, reports a failure to Sentry and exits non-zero on it, so a failed run turns the
// GitHub Actions job red instead of passing silently.
package cronrun

import (
	"log"
	"os"
	"time"

	"go-backend/internal/common/database"
	"go-backend/pkg/utils"

	"github.com/getsentry/sentry-go"
	"github.com/joho/godotenv"
	"gorm.io/gorm"
)

// Run executes job with a cron database connection and the current GO_ENV. name is only used in log lines. It never
// returns on failure: the job's error (or a connection failure) is captured to Sentry, flushed, and the process exits 1.
func Run(name string, job func(db *gorm.DB, env string) error) {
	env := utils.GetEnv("GO_ENV", "local")
	envFile := ".env." + env
	if err := godotenv.Load(envFile); err != nil {
		if err := godotenv.Load(); err != nil {
			log.Printf("No %s or .env file found, using environment variables", envFile)
		}
	}
	log.Printf("Starting %s\n", name)

	if dsn := utils.GetEnv("SENTRY_DSN", ""); dsn != "" {
		if err := sentry.Init(sentry.ClientOptions{Dsn: dsn, Environment: env}); err != nil {
			log.Printf("Sentry initialization failed: %v\n", err)
		} else {
			log.Printf("✓ Sentry initialized\n")
		}
	}

	db, err := database.NewCronConnection(database.Config{
		Host:     utils.GetEnv("DB_HOST", "localhost"),
		Port:     utils.GetEnv("DB_PORT", "5432"),
		User:     utils.GetEnv("DB_USER", "postgres"),
		Password: utils.GetEnv("DB_PASSWORD", ""),
		DBName:   utils.GetEnv("DB_NAME", "gobackend"),
		SSLMode:  utils.GetEnv("DB_SSL_MODE", "disable"),
	})
	if err != nil {
		fail(name, "connect to database", err)
	}
	log.Printf("✓ Database connected successfully\n")

	if err := job(db, env); err != nil {
		fail(name, "run", err)
	}
	sentry.Flush(2 * time.Second)
	log.Printf("✓ %s completed successfully\n", name)
}

func fail(name, what string, err error) {
	sentry.CaptureException(err)
	sentry.Flush(2 * time.Second)
	log.Printf("✗ %s failed to %s: %v\n", name, what, err)
	os.Exit(1)
}
