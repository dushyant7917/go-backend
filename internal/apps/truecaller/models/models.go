package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Config is one app's Truecaller OAuth client in one environment.
type Config struct {
	ID          uuid.UUID `gorm:"type:uuid;primaryKey" json:"id"`
	AppName     string    `gorm:"not null;size:100" json:"app_name"`
	Environment string    `gorm:"not null;size:20" json:"environment"`
	ClientID    string    `gorm:"not null;size:255" json:"client_id"`
	// No gorm default tag: with one, GORM would leave out a false value and the column default (true) would apply.
	IsActive  bool      `gorm:"not null" json:"is_active"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName specifies the table name for Config.
func (Config) TableName() string {
	return "truecaller_configs"
}

// BeforeCreate generates the UUID.
func (c *Config) BeforeCreate(tx *gorm.DB) error {
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	return nil
}

// CreateConfigRequest is the body of POST /truecaller-configs.
type CreateConfigRequest struct {
	AppName     string `json:"app_name" binding:"required,max=100"`
	Environment string `json:"environment" binding:"required,max=20"`
	ClientID    string `json:"client_id" binding:"required,max=255"`
	IsActive    *bool  `json:"is_active,omitempty"` // default true
}

// VerifyRequest is the body of POST /truecaller/verify.
type VerifyRequest struct {
	AppName           string `json:"app_name" binding:"required,max=100"`
	AuthorizationCode string `json:"authorization_code" binding:"required"`
	CodeVerifier      string `json:"code_verifier" binding:"required"`
}

// VerifyResponse is the verified number, in the format users are stored in.
type VerifyResponse struct {
	CountryCode string `json:"country_code"`
	Phone       string `json:"phone"`
}
