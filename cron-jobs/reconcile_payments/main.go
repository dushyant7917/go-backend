package main

import (
	"errors"

	"go-backend/internal/apps/razorpay/recurring_payment/service"
	"go-backend/internal/common/cronrun"

	"gorm.io/gorm"
)

func main() {
	cronrun.Run("Reconcile payments job", func(db *gorm.DB, _ string) error {
		svc := service.NewRecurringPaymentServiceFromDB(db)
		// reconcile first (applies payments captured at Razorpay whose webhook we missed), then heal what is still stale,
		// then cancel the tokens of payments we retired: each step needs the state the one before it left
		err := errors.Join(svc.ReconcilePayments(), svc.HealStaleSchedules(), svc.CancelRetiredTokens())
		svc.WaitForEvents() // flush Meta/PostHog events before the process exits
		return err
	})
}
