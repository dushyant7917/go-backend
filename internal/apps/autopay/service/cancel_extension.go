package service

import (
	"fmt"
	"time"

	"go-backend/internal/apps/autopay/models"
	"go-backend/internal/common/cancelextension"

	"gorm.io/gorm"
)

// EXPERIMENT:cancel-extend-6months (ad hoc, temporary): adapts the shared rule in internal/common/cancelextension to this
// system's models. Remove this file, its call sites in service.go (mutateAttempt, mutateMandate) and its tests when
// the experiment ends (grep the slug). It never touches next_charge_due_at: cancelMandate already clears it and a
// cancelled mandate is never charged again.

// ExtendPaidCycleOnCancel stretches paid's end_at per the shared rule when m is a recurring mandate and paid is a
// paid cycle, and reports whether it changed paid. Pure: the caller persists paid. A cycle here ends exactly at the
// next billing date, so there is no trim.
// EXPERIMENT:cancel-extend-6months (ad hoc, temporary)
func (e *Engine) ExtendPaidCycleOnCancel(m *models.AutopayMandate, paid *models.AutopayBillingCycle) bool {
	if m == nil || paid == nil || m.PaymentType != models.PaymentTypeRecurring || paid.Status != models.BillingCycleStatusPaid {
		return false
	}
	end, ok := cancelextension.ExtendedEnd(m.BillingFrequency, paid.Amount, paid.StartAt, paid.EndAt, 0, AddBillingMonths)
	if ok {
		paid.EndAt = &end
	}
	return ok
}

// extendPaidCycleOnCancel applies ExtendPaidCycleOnCancel inside the transaction that persists a cancel. saved is the
// cycle row the caller is about to save anyway (mutateMandate's latest cycle, mutateAttempt's attempt cycle): when the
// paid cycle is that same row it is changed through saved, because the caller's copy would otherwise overwrite the
// change with its stale end_at; any other paid cycle is saved here. Does nothing unless fx says a live mandate was
// cancelled.
// EXPERIMENT:cancel-extend-6months (ad hoc, temporary)
func (s *Service) extendPaidCycleOnCancel(tx *gorm.DB, fx Effects, m *models.AutopayMandate, saved *models.AutopayBillingCycle) error {
	if !fx.MandateCancelled || m.PaymentType != models.PaymentTypeRecurring || m.BillingFrequency != cancelextension.Frequency {
		return nil // skip the locking query for every other mandate
	}
	paid, err := s.repo.LockLatestPaidBillingCycle(tx, m.ID)
	if err != nil {
		return fmt.Errorf("lock latest paid billing cycle of %s: %w", m.ID, err)
	}
	if paid == nil {
		return nil
	}
	if saved != nil && saved.ID == paid.ID {
		paid = saved
	}
	if !s.engine.ExtendPaidCycleOnCancel(m, paid) {
		return nil
	}
	if paid != saved {
		if err := s.repo.UpdateBillingCycle(tx, paid); err != nil {
			return fmt.Errorf("extend paid billing cycle %s: %w", paid.ID, err)
		}
	}
	fmt.Printf("[autopay] cancelled mandate %s: extended paid billing cycle %s to end_at=%s\n", m.ID, paid.ID, paid.EndAt.Format(time.RFC3339))
	return nil
}
