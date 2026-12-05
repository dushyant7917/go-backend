package paymentanalytics

import (
	"fmt"

	metaEventSvc "go-backend/internal/apps/meta_event/service"
	metaDatasetRepository "go-backend/internal/apps/metadataset/config/repository"
	userModels "go-backend/internal/apps/user/models"
	"go-backend/pkg/notification"

	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
)

// MetaSender sends one event to the Meta Conversions API (*notification.MetaDatasetClient).
type MetaSender interface {
	SendEvent(event notification.MetaEventData) error
}

// MetaPublisher records a meta_events row (the pixel-dedup anchor) and sends the event to Meta CAPI.
type MetaPublisher struct {
	Events   metaEventSvc.MetaEventService
	Configs  metaDatasetRepository.MetaDatasetConfigRepository
	Client   MetaSender
	FindUser UserFinder // optional: loads the user when Publish is given none
}

// MetaEvent is one payment milestone for Meta.
type MetaEvent struct {
	UserID      uuid.UUID
	AppName     string
	Currency    string
	AmountPaise int64
	Name        string // StartTrial, Purchase
	ContentName string
	ClientIP    string // the user's IP at checkout (see ClientIP), empty when unknown
	// EntityTag and EntityID name the payment record in Sentry reports ("recurring_payment_id" or "autopay_mandate_id").
	EntityTag, EntityID string
}

// Publish records the event and sends it. Everything that goes wrong is logged and reported, never returned: a
// marketing event must not fail a payment. user may be nil (see MetaPublisher.FindUser).
func (p *MetaPublisher) Publish(ev MetaEvent, user *userModels.User) {
	value := float64(ev.AmountPaise) / 100.0
	row, err := p.Events.CreateMetaEvent(nil, ev.UserID, ev.AppName, ev.Name, map[string]interface{}{"value": value, "currency": ev.Currency})
	if err != nil {
		fmt.Printf("[Meta Event ERROR] Failed to create %s meta event: %v\n", ev.Name, err)
		return
	}
	cfg, ok := loadMetaConfig(p.Configs, ev.AppName)
	if !ok {
		return
	}
	phone, appData, deviceIDs := userSignals(resolveUser(user, p.FindUser, ev.UserID, "Meta Dataset"))

	eventID := row.ID.String()
	data := notification.NewAppEventData(notification.MetaEventParams{
		DatasetID: cfg.DatasetID, AccessToken: cfg.AccessToken, EventName: ev.Name, ActionSource: "app",
		Phone: phone, UserID: ev.UserID.String(), ClientIP: ev.ClientIP, Currency: ev.Currency, Value: value, ContentName: ev.ContentName,
		ContentID: eventID, DedupSource: eventID, EventID: eventID, AppData: &appData, DeviceIDs: deviceIDs,
	})
	if err := p.Client.SendEvent(data); err != nil {
		fmt.Printf("[Meta Dataset ERROR] Failed to send %s event: %v\n", ev.Name, err)
		sentry.WithScope(func(scope *sentry.Scope) {
			scope.SetTag("app_name", ev.AppName)
			scope.SetTag(ev.EntityTag, ev.EntityID)
			scope.SetTag("event_name", ev.Name)
			sentry.CaptureException(fmt.Errorf("[Meta Dataset] failed to send %s event for %s %s: %w", ev.Name, ev.EntityTag, ev.EntityID, err))
		})
		return
	}
	fmt.Printf("[Meta Dataset] Successfully sent %s event for %s %s (%.2f %s) to dataset_id %s\n", ev.Name, ev.EntityTag, ev.EntityID, value, ev.Currency, cfg.DatasetID)
}
