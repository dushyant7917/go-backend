package service

import (
	"fmt"
	"sync"

	"go-backend/internal/apps/autopay/models"
	metaEventSvc "go-backend/internal/apps/meta_event/service"
	metaDatasetRepository "go-backend/internal/apps/metadataset/config/repository"
	posthogRepository "go-backend/internal/apps/posthog/config/repository"
	userModels "go-backend/internal/apps/user/models"
	"go-backend/internal/common/paymentanalytics"
	"go-backend/pkg/analytics"
	"go-backend/pkg/notification"

	"github.com/google/uuid"
)

// EventPublisher emits analytics and marketing events for payment milestones. Implementations must not block the
// caller; Wait blocks until in-flight events are delivered (cron binaries call it before exiting).
type EventPublisher interface {
	AuthorizationCompleted(m *models.AutopayMandate, a *models.AutopayChargeAttempt, user *userModels.User)
	Charged(m *models.AutopayMandate, a *models.AutopayChargeAttempt, c *models.AutopayBillingCycle, user *userModels.User)
	PaymentFailed(m *models.AutopayMandate, a *models.AutopayChargeAttempt, user *userModels.User)
	Cancelled(m *models.AutopayMandate, amount int64, user *userModels.User)
	NotificationSendFailed(m *models.AutopayMandate, amount int64, errorCode string)
	DebitSubmitFailed(m *models.AutopayMandate, amount int64, errorCode string)
	Wait()
}

// NopEventPublisher publishes nothing (tests, and apps without analytics).
type NopEventPublisher struct{}

func (NopEventPublisher) AuthorizationCompleted(*models.AutopayMandate, *models.AutopayChargeAttempt, *userModels.User) {
}
func (NopEventPublisher) Charged(*models.AutopayMandate, *models.AutopayChargeAttempt, *models.AutopayBillingCycle, *userModels.User) {
}
func (NopEventPublisher) PaymentFailed(*models.AutopayMandate, *models.AutopayChargeAttempt, *userModels.User) {
}
func (NopEventPublisher) Cancelled(*models.AutopayMandate, int64, *userModels.User)    {}
func (NopEventPublisher) NotificationSendFailed(*models.AutopayMandate, int64, string) {}
func (NopEventPublisher) DebitSubmitFailed(*models.AutopayMandate, int64, string)      {}
func (NopEventPublisher) Wait()                                                        {}

// UserFinder loads users for analytics.
type UserFinder interface {
	FindByID(id uuid.UUID) (*userModels.User, error)
}

type analyticsPublisher struct {
	meta    *paymentanalytics.MetaPublisher
	posthog *paymentanalytics.PostHogPublisher
	wg      sync.WaitGroup
}

// NewAnalyticsPublisher builds the production EventPublisher (Meta Conversions API + PostHog).
func NewAnalyticsPublisher(
	metaDatasetRepo metaDatasetRepository.MetaDatasetConfigRepository,
	posthogConfigRepo posthogRepository.PostHogConfigRepository,
	metaEventService metaEventSvc.MetaEventService,
	users UserFinder,
) EventPublisher {
	var findUser paymentanalytics.UserFinder
	if users != nil {
		findUser = users.FindByID
	}
	return &analyticsPublisher{
		meta:    &paymentanalytics.MetaPublisher{Events: metaEventService, Configs: metaDatasetRepo, Client: notification.NewMetaDatasetClient(), FindUser: findUser},
		posthog: &paymentanalytics.PostHogPublisher{Configs: posthogConfigRepo, Client: analytics.NewPostHogClient(), FindUser: findUser},
	}
}

func (p *analyticsPublisher) Wait() { p.wg.Wait() }

func (p *analyticsPublisher) async(fn func()) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("[autopay events] PANIC: %v\n", r)
			}
		}()
		fn()
	}()
}

func (p *analyticsPublisher) AuthorizationCompleted(m *models.AutopayMandate, a *models.AutopayChargeAttempt, user *userModels.User) {
	mc, amount, clientIP := *m, a.Amount, paymentanalytics.ClientIP(m.Metadata) // read now: the copy shares the map
	p.async(func() {
		p.registerMetaEvent(&mc, amount, "StartTrial", fmt.Sprintf("%s Recurring Payment", mc.AppName), clientIP, user)
		p.sendPostHogEvent(paymentanalytics.PostHogEventTrialStarted, &mc, amount, user, nil)
	})
}

func (p *analyticsPublisher) Charged(m *models.AutopayMandate, a *models.AutopayChargeAttempt, c *models.AutopayBillingCycle, user *userModels.User) {
	mc, amount, cycle, clientIP := *m, a.Amount, c.CycleNumber, paymentanalytics.ClientIP(m.Metadata) // read now: the copy shares the map
	p.async(func() {
		p.registerMetaEvent(&mc, amount, "Purchase", fmt.Sprintf("%s Recurring Payment - Cycle %d", mc.AppName, cycle), clientIP, user)
		p.sendPostHogEvent(paymentanalytics.PostHogEventSubscriptionCharged, &mc, amount, user, nil)
	})
}

func (p *analyticsPublisher) PaymentFailed(m *models.AutopayMandate, a *models.AutopayChargeAttempt, user *userModels.User) {
	mc, amount, code := *m, a.Amount, a.FailureCode
	p.async(func() {
		p.sendPostHogEvent(paymentanalytics.PostHogEventRecurringPaymentFailed, &mc, amount, user, optionalCode(code))
	})
}

func (p *analyticsPublisher) Cancelled(m *models.AutopayMandate, amount int64, user *userModels.User) {
	mc := *m
	p.async(func() { p.sendPostHogEvent(paymentanalytics.PostHogEventSubscriptionCancelled, &mc, amount, user, nil) })
}

func (p *analyticsPublisher) NotificationSendFailed(m *models.AutopayMandate, amount int64, errorCode string) {
	mc := *m
	p.async(func() {
		p.sendPostHogEvent(paymentanalytics.PostHogEventOrderCreationFailed, &mc, amount, nil, optionalCode(errorCode))
	})
}

func (p *analyticsPublisher) DebitSubmitFailed(m *models.AutopayMandate, amount int64, errorCode string) {
	mc := *m
	p.async(func() {
		p.sendPostHogEvent(paymentanalytics.PostHogEventRecurringPaymentCreationFailed, &mc, amount, nil, optionalCode(errorCode))
	})
}

func optionalCode(code string) *string {
	if code == "" {
		return nil
	}
	return &code
}

// registerMetaEvent records a meta_events row (the pixel-dedup anchor) and sends it to Meta CAPI.
func (p *analyticsPublisher) registerMetaEvent(m *models.AutopayMandate, amount int64, eventName, contentName, clientIP string, user *userModels.User) {
	p.meta.Publish(paymentanalytics.MetaEvent{
		UserID: m.UserID, AppName: m.AppName, Currency: m.Currency, AmountPaise: amount, Name: eventName, ContentName: contentName,
		ClientIP: clientIP, EntityTag: "autopay_mandate_id", EntityID: m.ID.String(),
	}, user)
}

func (p *analyticsPublisher) sendPostHogEvent(eventName string, m *models.AutopayMandate, amount int64, user *userModels.User, errorCode *string) {
	p.posthog.Publish(paymentanalytics.PostHogEvent{
		Name: eventName, UserID: m.UserID, AppName: m.AppName, AmountPaise: amount, ErrorCode: errorCode,
		EntityTag: "autopay_mandate_id", EntityID: m.ID.String(),
	}, user)
}
