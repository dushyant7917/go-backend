package service

import (
	"errors"
	"fmt"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	"go-backend/internal/common/cancelextension"

	"gorm.io/gorm"
)

// EXPERIMENT:cancel-extend-6months (ad hoc, temporary): adapts the shared rule in internal/common/cancelextension to this
// system's models. Remove this file, its two call sites and its test when the experiment ends (grep the slug).
// It never touches recurring_payments.next_charge_at: a cancelled mandate is never charged again.

// cancelExtensionEndTrim: this system ends a cycle 24h before the next billing date (see processNewBillingCycleForPayment).
const cancelExtensionEndTrim = 24 * time.Hour

// extendPaidCycleOnCancel stretches paid's end_at per the shared rule when paid is a paid cycle of rp, and reports
// whether it changed paid.
// EXPERIMENT:cancel-extend-6months (ad hoc, temporary)
func extendPaidCycleOnCancel(rp *models.RecurringPayment, paid *models.BillingCycle) bool {
	if rp == nil || paid == nil || paid.Status != models.BillingCycleStatusPaid {
		return false
	}
	end, ok := cancelextension.ExtendedEnd(rp.Frequency, paid.Amount, paid.StartAt, paid.EndAt, cancelExtensionEndTrim, cancelextension.CalendarMonths)
	if ok {
		paid.EndAt = &end
	}
	return ok
}

// extendLatestPaidCycleOnCancel loads rp's latest paid cycle and, when extendPaidCycleOnCancel changes it, saves it on
// tx. No paid cycle is a normal outcome (nothing to extend). Called inside the transaction that cancels rp.
// EXPERIMENT:cancel-extend-6months (ad hoc, temporary)
func (s *recurringPaymentService) extendLatestPaidCycleOnCancel(tx *gorm.DB, rp *models.RecurringPayment) error {
	if rp.Frequency != cancelextension.Frequency {
		return nil // skip the query for every other frequency
	}
	paid, err := s.repo.FindLatestPaidBillingCycleByRecurringPayment(rp.ID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("failed to find latest paid billing cycle: %w", err)
	}
	if !extendPaidCycleOnCancel(rp, paid) {
		return nil
	}
	if err := s.repo.UpdateBillingCycle(tx, paid); err != nil {
		return fmt.Errorf("failed to extend paid billing cycle %s: %w", paid.ID, err)
	}
	fmt.Printf("[Cancel] Extended paid billing cycle %s of recurring_payment=%s to end_at=%s\n", paid.ID, rp.ID, paid.EndAt.Format(time.RFC3339))
	return nil
}
