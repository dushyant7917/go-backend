package service

import (
	"fmt"
	"time"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/apps/inngest/config/models"
	"go-backend/internal/apps/inngest/config/repository"
	"go-backend/pkg/secure"
)

// Service creates Inngest configs and reads their credentials.
type Service interface {
	// CreateConfig adds an app's credentials, encrypted. It never overwrites one: repository.ErrDuplicate is returned.
	CreateConfig(req models.CreateConfigRequest) (*models.Config, error)
	// GetCredentials returns the decrypted credentials of the app's active config in the environment, or
	// config.ErrNotFound when there is none. Any other error is a real failure (database, wrong ENCRYPTION_KEY).
	GetCredentials(appName, environment string) (*config.Credentials, error)
}

type service struct {
	configs repository.ConfigRepository
}

// New creates the Service.
func New(configs repository.ConfigRepository) Service {
	return &service{configs: configs}
}

func (s *service) CreateConfig(req models.CreateConfigRequest) (*models.Config, error) {
	eventKey, err := secure.EncryptString(req.EventKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt event key: %w", err)
	}
	signingKey, err := secure.EncryptString(req.SigningKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt signing key: %w", err)
	}

	now := time.Now().UTC()
	c := &models.Config{
		CreatedAt:   now,
		UpdatedAt:   now,
		AppName:     req.AppName,
		Environment: req.Environment,
		AppID:       req.AppID,
		EventKey:    eventKey,
		SigningKey:  signingKey,
		IsActive:    req.IsActive == nil || *req.IsActive,
	}
	if err := s.configs.Create(c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *service) GetCredentials(appName, environment string) (*config.Credentials, error) {
	c, err := s.configs.FindActive(appName, environment)
	if err != nil {
		return nil, err
	}
	eventKey, err := secure.DecryptString(c.EventKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt event key of %q (%s): %w", appName, environment, err)
	}
	signingKey, err := secure.DecryptString(c.SigningKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt signing key of %q (%s): %w", appName, environment, err)
	}
	return &config.Credentials{AppID: c.AppID, EventKey: eventKey, SigningKey: signingKey}, nil
}
