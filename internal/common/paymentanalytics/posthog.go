package paymentanalytics

import (
	"fmt"

	posthogRepository "go-backend/internal/apps/posthog/config/repository"
	userModels "go-backend/internal/apps/user/models"
	"go-backend/pkg/analytics"

	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
)

// PostHogSender sends one event to PostHog (*analytics.PostHogClient).
type PostHogSender interface {
	SendEvent(host, apiKey, eventName string, distinctID string, properties map[string]interface{}) error
}

// PostHogPublisher builds a payment event and sends it to PostHog.
type PostHogPublisher struct {
	Configs  posthogRepository.PostHogConfigRepository
	Client   PostHogSender
	FindUser UserFinder // optional: loads the user when Publish is given none
}

// PostHogEvent is one payment milestone for PostHog.
type PostHogEvent struct {
	Name        string // one of the PostHogEvent* names
	UserID      uuid.UUID
	AppName     string
	AmountPaise int64
	ErrorCode   *string
	// EntityTag and EntityID name the payment record in Sentry reports ("recurring_payment_id" or "autopay_mandate_id").
	EntityTag, EntityID string
}

// Publish sends the event. Everything that goes wrong is logged and reported, never returned: an analytics event must
// not fail a payment. user may be nil (see PostHogPublisher.FindUser); it only supplies the state and language.
func (p *PostHogPublisher) Publish(ev PostHogEvent, user *userModels.User) {
	cfg, ok := loadPostHogConfig(p.Configs, ev.AppName)
	if !ok {
		return
	}
	stateID, languageCode := stateAndLanguageCode(resolveUser(user, p.FindUser, ev.UserID, "PostHog"), ev.AppName)
	props := analytics.RecurringPaymentEventProperties{
		UserID: ev.UserID, AppName: ev.AppName, Amount: float64(ev.AmountPaise) / 100.0,
		StateID: stateID, LanguageCode: languageCode, ErrorCode: ev.ErrorCode,
	}
	if err := p.Client.SendEvent(cfg.Host, cfg.APIKey, ev.Name, ev.UserID.String(), props.ToProperties()); err != nil {
		fmt.Printf("[PostHog ERROR] Failed to send %s event: %v\n", ev.Name, err)
		sentry.WithScope(func(scope *sentry.Scope) {
			scope.SetTag("app_name", ev.AppName)
			scope.SetTag("event_name", ev.Name)
			scope.SetTag("user_id", ev.UserID.String())
			scope.SetTag(ev.EntityTag, ev.EntityID)
			sentry.CaptureException(fmt.Errorf("[PostHog] failed to send %s event for %s %s: %w", ev.Name, ev.EntityTag, ev.EntityID, err))
		})
	}
}
