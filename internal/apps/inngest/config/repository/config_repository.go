package repository

import (
	"errors"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/apps/inngest/config/models"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// ErrDuplicate means the app already has a config in that environment, active or not.
var ErrDuplicate = errors.New("app_name and environment combination already exists")

// uniqueViolation is PostgreSQL's SQLSTATE for a broken unique constraint.
const uniqueViolation = "23505"

// ConfigRepository stores Inngest configs.
type ConfigRepository interface {
	Create(config *models.Config) error
	FindActive(appName, environment string) (*models.Config, error)
}

type configRepository struct {
	db *gorm.DB
}

// NewConfigRepository creates a ConfigRepository.
func NewConfigRepository(db *gorm.DB) ConfigRepository {
	return &configRepository{db: db}
}

func (r *configRepository) Create(c *models.Config) error {
	err := r.db.Create(c).Error
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return ErrDuplicate
	}
	return err
}

// FindActive returns config.ErrNotFound when the app has no active config in the environment.
func (r *configRepository) FindActive(appName, environment string) (*models.Config, error) {
	var c models.Config
	err := r.db.Where("app_name = ? AND environment = ? AND is_active = ?", appName, environment, true).First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, config.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}
