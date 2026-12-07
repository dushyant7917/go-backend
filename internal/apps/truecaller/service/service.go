// Package service verifies a phone number with Truecaller. It proves the number only: like OTP verify, it creates no
// user and issues no session.
package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"go-backend/internal/apps/truecaller/models"
	"go-backend/internal/apps/truecaller/repository"
	"go-backend/pkg/truecaller"
	"go-backend/pkg/utils"
)

// Verify errors. A Truecaller APIError, when there is one, stays reachable with errors.As.
var (
	ErrNotConfigured  = errors.New("truecaller login is not configured for this app")
	ErrRejected       = errors.New("truecaller verification failed")
	ErrUnusableNumber = errors.New("no verified Indian phone number available from truecaller")
	ErrRateLimited    = errors.New("truecaller is rate limiting requests")
	ErrUnavailable    = errors.New("truecaller is unavailable")
)

// indianPhone matches Truecaller's phone_number for an Indian number and captures the national part. Users are stored as
// country code "91" plus those 10 digits, so no other shape is accepted: it would create a duplicate user.
var indianPhone = regexp.MustCompile(`^\+?` + utils.IndiaCountryCode + `([0-9]{10})$`)

// Service is the Truecaller business logic.
type Service interface {
	CreateConfig(req models.CreateConfigRequest) (*models.Config, error)
	Verify(ctx context.Context, req models.VerifyRequest) (*models.VerifyResponse, error)
}

type service struct {
	configs     repository.ConfigRepository
	client      truecaller.Client
	environment string
}

// New creates the Service. environment (GO_ENV) selects which config of an app is used.
func New(configs repository.ConfigRepository, client truecaller.Client, environment string) Service {
	return &service{configs: configs, client: client, environment: environment}
}

// CreateConfig adds an app's client id. It never overwrites one: repository.ErrDuplicate is returned instead.
func (s *service) CreateConfig(req models.CreateConfigRequest) (*models.Config, error) {
	now := time.Now().UTC()
	config := &models.Config{
		CreatedAt:   now,
		UpdatedAt:   now,
		AppName:     req.AppName,
		Environment: req.Environment,
		ClientID:    req.ClientID,
		IsActive:    req.IsActive == nil || *req.IsActive,
	}
	if err := s.configs.Create(config); err != nil {
		return nil, err
	}
	return config, nil
}

// Verify exchanges the SDK's authorization code and returns the user's verified number.
func (s *service) Verify(ctx context.Context, req models.VerifyRequest) (*models.VerifyResponse, error) {
	config, err := s.configs.FindActive(req.AppName, s.environment)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("load truecaller config: %w", err)
	}

	token, err := s.client.ExchangeCode(ctx, config.ClientID, req.AuthorizationCode, req.CodeVerifier)
	if err != nil {
		return nil, classify(err)
	}
	info, err := s.client.UserInfo(ctx, token)
	if err != nil {
		return nil, classify(err)
	}

	match := indianPhone.FindStringSubmatch(info.PhoneNumber)
	if !info.PhoneNumberVerified || match == nil {
		return nil, ErrUnusableNumber
	}
	return &models.VerifyResponse{CountryCode: utils.IndiaCountryCode, Phone: match[1]}, nil
}

// classify turns a client error into one of the Verify errors.
func classify(err error) error {
	kind := ErrUnavailable

	var apiErr *truecaller.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.StatusCode == http.StatusTooManyRequests:
			kind = ErrRateLimited
		// The token call answers 403 for a bad or expired code or verifier, and also for a wrong client id.
		case apiErr.Op == truecaller.OpToken && apiErr.StatusCode == http.StatusForbidden,
			apiErr.Op == truecaller.OpUserInfo && apiErr.StatusCode == http.StatusUnauthorized:
			kind = ErrRejected
		// 404: the user has no profile. 422: the app did not request the openid scope.
		case apiErr.Op == truecaller.OpUserInfo &&
			(apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusUnprocessableEntity):
			kind = ErrUnusableNumber
		}
	}
	return fmt.Errorf("%w: %w", kind, err)
}
