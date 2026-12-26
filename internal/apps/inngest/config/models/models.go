package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Config is one app's Inngest account credentials in one environment. The keys are stored encrypted (pkg/secure) and
// never leave the server in a response.
type Config struct {
	ID          uuid.UUID `gorm:"type:uuid;primaryKey" json:"id"`
	AppName     string    `gorm:"not null;size:100" json:"app_name"`
	Environment string    `gorm:"not null;size:20" json:"environment"`
	AppID       string    `gorm:"not null;size:255" json:"app_id"`
	EventKey    string    `gorm:"not null" json:"-"`
	SigningKey  string    `gorm:"not null" json:"-"`
	// No gorm default tag: with one, GORM would leave out a false value and the column default (true) would apply.
	IsActive  bool      `gorm:"not null" json:"is_active"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName specifies the table name for Config.
func (Config) TableName() string {
	return "inngest_configs"
}

// BeforeCreate generates the UUID.
func (c *Config) BeforeCreate(tx *gorm.DB) error {
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	return nil
}

// CreateConfigRequest is the body of POST /inngest-configs.
type CreateConfigRequest struct {
	AppName     string `json:"app_name" binding:"required,max=100"`
	Environment string `json:"environment" binding:"required,max=20"`
	AppID       string `json:"app_id" binding:"required,max=255"`
	EventKey    string `json:"event_key" binding:"required"`
	SigningKey  string `json:"signing_key" binding:"required"`
	IsActive    *bool  `json:"is_active,omitempty"` // default true
}
