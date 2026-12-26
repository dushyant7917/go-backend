package repository

import (
	"errors"
	"os"
	"testing"
	"time"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/apps/inngest/config/models"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Run with INNGEST_CONFIG_IT_DSN pointing at a scratch database with the inngest_configs migration applied (never
// go_backend). Skipped when unset. Every test uses its own app name and removes what it created.

func integrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("INNGEST_CONFIG_IT_DSN")
	if dsn == "" {
		t.Skip("INNGEST_CONFIG_IT_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return db
}

func newConfig(t *testing.T, db *gorm.DB, active bool) *models.Config {
	t.Helper()
	app := "it-" + uuid.NewString()
	t.Cleanup(func() { db.Exec(`DELETE FROM inngest_configs WHERE app_name = ?`, app) })
	now := time.Now().UTC()
	return &models.Config{AppName: app, Environment: "prod", AppID: "app-id", EventKey: "enc-e", SigningKey: "enc-s", IsActive: active, CreatedAt: now, UpdatedAt: now}
}

func TestCreateAndFindActive(t *testing.T) {
	db := integrationDB(t)
	repo := NewConfigRepository(db)
	c := newConfig(t, db, true)

	if err := repo.Create(c); err != nil {
		t.Fatal(err)
	}
	got, err := repo.FindActive(c.AppName, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != c.ID || got.AppID != "app-id" || got.EventKey != "enc-e" || got.SigningKey != "enc-s" || !got.IsActive {
		t.Errorf("got %+v", got)
	}

	if _, err := repo.FindActive(c.AppName, "local"); !errors.Is(err, config.ErrNotFound) {
		t.Errorf("another environment must not match, got %v", err)
	}
	if _, err := repo.FindActive("it-nobody", "prod"); !errors.Is(err, config.ErrNotFound) {
		t.Errorf("an unknown app must not match, got %v", err)
	}
}

func TestDuplicateIsRejectedEvenWhenTheFirstIsInactive(t *testing.T) {
	db := integrationDB(t)
	repo := NewConfigRepository(db)

	// false must be stored as false, not replaced by the column default (true)
	first := newConfig(t, db, false)
	if err := repo.Create(first); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.FindActive(first.AppName, "prod"); !errors.Is(err, config.ErrNotFound) {
		t.Fatalf("an inactive config must not be found, got %v", err)
	}

	second := *first
	second.ID = uuid.Nil
	if err := repo.Create(&second); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("want ErrDuplicate, got %v", err)
	}
}
