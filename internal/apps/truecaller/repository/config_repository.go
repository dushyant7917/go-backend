package repository

import (
	"errors"

	"go-backend/internal/apps/truecaller/models"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

var (
	// ErrNotFound means there is no active config for the app and environment.
	ErrNotFound = errors.New("truecaller config not found")
	// ErrDuplicate means the app already has a config in that environment, active or not.
	ErrDuplicate = errors.New("app_name and environment combination already exists")
)

// uniqueViolation is PostgreSQL's SQLSTATE for a broken unique constraint.
const uniqueViolation = "23505"

// ConfigRepository stores Truecaller configs.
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

func (r *configRepository) Create(config *models.Config) error {
	err := r.db.Create(config).Error
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return ErrDuplicate
	}
	return err
}

func (r *configRepository) FindActive(appName, environment string) (*models.Config, error) {
	var config models.Config
	err := r.db.Where("app_name = ? AND environment = ? AND is_active = ?", appName, environment, true).
		First(&config).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &config, nil
}
