package service

import (
	"fmt"

	"go-backend/internal/apps/inngest/config"
	"go-backend/internal/apps/inngest/config/repository"

	"github.com/inngest/inngestgo"
	"gorm.io/gorm"
)

// NewClientForApp builds the Inngest client of an app from its config row, for the crons and scripts that send events.
// It fails when the app has no active config in the environment (config.ErrNotFound, wrapped).
func NewClientForApp(db *gorm.DB, appName, environment string) (inngestgo.Client, error) {
	creds, err := New(repository.NewConfigRepository(db)).GetCredentials(appName, environment)
	if err != nil {
		return nil, fmt.Errorf("inngest credentials of %q (%s): %w", appName, environment, err)
	}
	return config.NewClient(*creds)
}
