package main

import (
	"go-backend/internal/apps/razorpay/recurring_payment/service"
	"go-backend/internal/common/cronrun"

	"gorm.io/gorm"
)

func main() {
	cronrun.Run("Process new billing cycles job", func(db *gorm.DB, _ string) error {
		svc := service.NewRecurringPaymentServiceFromDB(db)
		err := svc.ProcessNewBillingCycles()
		svc.WaitForEvents() // flush Meta/PostHog events before the process exits
		return err
	})
}
