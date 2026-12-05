// Package paymentanalytics is how the old Razorpay recurring system and the unified autopay system publish payment
// milestones to PostHog and Meta: the event names (so dashboards line up), the per-app config lookups, the
// user-derived properties, and the two publishers that build and send the events and report failures to Sentry. The
// publishers send synchronously; callers run them in the background (and wait for them before a cron exits).
package paymentanalytics

import (
	"errors"
	"fmt"

	metaDatasetModels "go-backend/internal/apps/metadataset/config/models"
	metaDatasetRepository "go-backend/internal/apps/metadataset/config/repository"
	posthogModels "go-backend/internal/apps/posthog/config/models"
	posthogRepository "go-backend/internal/apps/posthog/config/repository"
	userModels "go-backend/internal/apps/user/models"
	"go-backend/internal/common/constants"
	"go-backend/pkg/notification"
	"go-backend/pkg/utils"

	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PostHog event names.
const (
	PostHogEventTrialStarted                   = "TrialStarted"
	PostHogEventSubscriptionCharged            = "SubscriptionCharged"
	PostHogEventRecurringPaymentFailed         = "RecurringPaymentFailed"
	PostHogEventSubscriptionCancelled          = "SubscriptionCancelled"
	PostHogEventOrderCreationFailed            = "OrderCreationFailed"            // the pre-debit notification / order call failed
	PostHogEventRecurringPaymentCreationFailed = "RecurringPaymentCreationFailed" // the debit submission call failed
)

// UserFinder loads a user, for events whose caller has none at hand.
type UserFinder func(id uuid.UUID) (*userModels.User, error)

// reportSkip logs and reports to Sentry that an event is skipped because the app has no usable analytics config.
func reportSkip(system, appName, env string, err error) {
	fmt.Printf("[%s] skipping event for app %s (env %s): %v\n", system, appName, env, err)
	sentry.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("app_name", appName)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			sentry.CaptureException(fmt.Errorf("[%s] no config found for app %s, env %s", system, appName, env))
			return
		}
		sentry.CaptureException(fmt.Errorf("[%s] app %s, env %s: %w", system, appName, env, err))
	})
}

// loadMetaConfig returns the app's active Meta dataset config for the current environment. ok is false (after a log
// line and a Sentry report) when there is none, it is inactive or it has no dataset id.
func loadMetaConfig(repo metaDatasetRepository.MetaDatasetConfigRepository, appName string) (cfg *metaDatasetModels.MetaDatasetConfig, ok bool) {
	env := utils.GetEnv("GO_ENV", "local")
	cfg, err := repo.FindByAppNameAndEnv(appName, env)
	if err != nil {
		reportSkip("Meta Dataset", appName, env, err)
		return nil, false
	}
	if !cfg.IsActive || cfg.DatasetID == "" {
		reportSkip("Meta Dataset", appName, env, errors.New("config is inactive or has no dataset_id"))
		return nil, false
	}
	return cfg, true
}

// loadPostHogConfig returns the app's active PostHog config for the current environment. ok is false (after a log line
// and a Sentry report) when there is none or it is inactive.
func loadPostHogConfig(repo posthogRepository.PostHogConfigRepository, appName string) (cfg *posthogModels.PostHogConfig, ok bool) {
	env := utils.GetEnv("GO_ENV", "local")
	cfg, err := repo.FindByAppNameAndEnv(appName, env)
	if err != nil {
		reportSkip("PostHog", appName, env, err)
		return nil, false
	}
	if !cfg.IsActive {
		reportSkip("PostHog", appName, env, errors.New("config is inactive"))
		return nil, false
	}
	return cfg, true
}

// stateAndLanguageCode pulls state_id and language_code from the user's metadata (DailyStoryApp only).
func stateAndLanguageCode(user *userModels.User, appName string) (stateID, languageCode *string) {
	if appName != constants.AppNameDailyStory || user == nil || user.Metadata == nil {
		return nil, nil
	}
	if v, ok := user.Metadata["state_id"].(string); ok && v != "" {
		stateID = &v
	}
	if v, ok := user.Metadata["language_code"].(string); ok && v != "" {
		languageCode = &v
	}
	return stateID, languageCode
}

// userSignals derives what a Meta event takes from the user: the phone ("+", country code, number; empty when unknown),
// the app data and the device IDs. Without a user the app data is Meta's documented fallback and the rest is empty.
func userSignals(user *userModels.User) (phone string, appData notification.AppData, ids notification.DeviceIDs) {
	if user == nil {
		return "", notification.DefaultAppData(), ids
	}
	if user.CountryCode != nil && user.Phone != nil && *user.CountryCode != "" && *user.Phone != "" {
		phone = utils.E164Phone(*user.CountryCode, *user.Phone)
	}
	appData = notification.AppDataFromUserMetadata(user.Metadata)
	return phone, appData, notification.DeviceIDsFromUserMetadata(user.Metadata, appData)
}

// resolveUser returns user, or finds it with find when it is nil. A failed lookup is reported and the event goes on
// without a user (the properties that come from it are then empty or fall back to defaults).
func resolveUser(user *userModels.User, find UserFinder, userID uuid.UUID, system string) *userModels.User {
	if user != nil || find == nil {
		return user
	}
	found, err := find(userID)
	if err != nil {
		fmt.Printf("[%s ERROR] Failed to find user %s: %v\n", system, userID, err)
		sentry.WithScope(func(scope *sentry.Scope) {
			scope.SetTag("user_id", userID.String())
			sentry.CaptureException(fmt.Errorf("[%s] failed to find user %s: %w", system, userID, err))
		})
		return nil
	}
	return found
}
