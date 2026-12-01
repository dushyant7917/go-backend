// cleanup_expired_otps deletes phone_otp and email_otp rows whose OTP expired more than the grace period ago, in
// batches. An OTP is only valid for 10 minutes, and expires_at is moved forward on every new request for the same
// phone/email (the upsert), so a row past this cutoff has not been requested again for that long and is dead weight.
// created_at is never used: it is the FIRST request ever, so a returning user's live OTP can have an old created_at.
// Usage: go run main.go [days] (default 1).
package main

import (
	"log"
	"os"
	"strconv"
	"time"

	"go-backend/internal/apps/otp/models"
	"go-backend/internal/common/database"
	"go-backend/pkg/utils"

	"github.com/joho/godotenv"
	"gorm.io/gorm"
)

const (
	defaultGraceDays = 1
	batchSize        = 5000
)

func main() {
	env := utils.GetEnv("GO_ENV", "local")
	envFile := ".env." + env
	if err := godotenv.Load(envFile); err != nil {
		if err := godotenv.Load(); err != nil {
			log.Printf("No %s or .env file found, using environment variables", envFile)
		}
	}

	days := defaultGraceDays
	if len(os.Args) > 1 {
		n, err := strconv.Atoi(os.Args[1])
		if err != nil || n <= 0 {
			log.Fatalf("Error: days must be a positive integer, got: %s\nUsage: go run main.go [days]", os.Args[1])
		}
		days = n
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
		log.Fatalf("✗ Failed to connect to database: %v", err)
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -days)
	log.Printf("Deleting OTPs that expired before %s (%d day(s) ago)\n", cutoff.Format(time.RFC3339), days)

	failed := false
	for _, table := range []string{models.PhoneOTP{}.TableName(), models.EmailOTP{}.TableName()} {
		n, err := deleteExpired(db, table, cutoff)
		if err != nil {
			log.Printf("✗ %s: deleted %d before failing: %v\n", table, n, err)
			failed = true
			continue
		}
		log.Printf("✓ %s: deleted %d expired rows\n", table, n)
	}
	if failed {
		os.Exit(1)
	}
}

// deleteExpired removes expired rows of one OTP table in batches so no single statement holds locks for long.
// table comes from the models' TableName(), never user input. expires_at is repeated on the outer DELETE on purpose: if
// a user asks for a new OTP between the subquery and the delete, Postgres re-checks only the outer conditions on the
// updated row, so without it a freshly refreshed OTP would be deleted.
func deleteExpired(db *gorm.DB, table string, cutoff time.Time) (int64, error) {
	var total int64
	for {
		res := db.Exec(
			"DELETE FROM "+table+" WHERE expires_at < ? AND id IN (SELECT id FROM "+table+" WHERE expires_at < ? LIMIT ?)",
			cutoff, cutoff, batchSize,
		)
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
		if res.RowsAffected < batchSize {
			return total, nil
		}
	}
}
