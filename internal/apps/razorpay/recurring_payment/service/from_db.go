package service

import (
	metaEventRepo "go-backend/internal/apps/meta_event/repository"
	metaEventSvc "go-backend/internal/apps/meta_event/service"
	metaDatasetRepo "go-backend/internal/apps/metadataset/config/repository"
	posthogConfigRepository "go-backend/internal/apps/posthog/config/repository"
	configRepo "go-backend/internal/apps/razorpay/config/repository"
	recurringPaymentRepo "go-backend/internal/apps/razorpay/recurring_payment/repository"
	userRepo "go-backend/internal/apps/user/repository"

	"gorm.io/gorm"
)

// NewRecurringPaymentServiceFromDB assembles the service and every repository it needs from a database connection.
// The billing crons all build it this way.
func NewRecurringPaymentServiceFromDB(db *gorm.DB) RecurringPaymentService {
	return NewRecurringPaymentService(
		recurringPaymentRepo.NewRecurringPaymentRepository(db),
		configRepo.NewRazorpayConfigRepository(db),
		userRepo.NewUserRepository(db),
		metaDatasetRepo.NewMetaDatasetConfigRepository(db),
		posthogConfigRepository.NewPostHogConfigRepository(db),
		metaEventSvc.NewMetaEventService(metaEventRepo.NewMetaEventRepository(db)),
	)
}
