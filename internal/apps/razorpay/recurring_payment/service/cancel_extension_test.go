package service

import (
	"testing"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
)

// EXPERIMENT:cancel-extend-6months (ad hoc, temporary): wiring tests of the old system's adapter; the rule itself is tested
// in internal/common/cancelextension. Delete with the experiment.

func extensionFixture(freq string, amount int64) (*models.RecurringPayment, *models.BillingCycle) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0).Add(-24 * time.Hour) // this system ends a cycle 24h before the next billing date
	rp := &models.RecurringPayment{Frequency: freq, Status: models.RecurringPaymentStatusCancelled}
	bc := &models.BillingCycle{CycleNumber: 1, StartAt: start, EndAt: &end, Amount: amount, Status: models.BillingCycleStatusPaid}
	return rp, bc
}

func TestExtendPaidCycleOnCancel(t *testing.T) {
	t.Run("ends 24h before the would-be billing date, like every cycle of this system", func(t *testing.T) {
		rp, bc := extensionFixture("monthly", 79900)
		if !extendPaidCycleOnCancel(rp, bc) {
			t.Fatal("not extended")
		}
		if want := time.Date(2027, 4, 30, 0, 0, 0, 0, time.UTC); !bc.EndAt.Equal(want) {
			t.Fatalf("end_at = %v, want %v", bc.EndAt, want)
		}
	})
	t.Run("a cycle that is not paid is ignored", func(t *testing.T) {
		rp, bc := extensionFixture("monthly", 79900)
		bc.Status = models.BillingCycleStatusPending
		before := *bc.EndAt
		if extendPaidCycleOnCancel(rp, bc) || !bc.EndAt.Equal(before) {
			t.Fatal("unpaid cycle extended")
		}
	})
	t.Run("nil inputs are ignored", func(t *testing.T) {
		rp, bc := extensionFixture("monthly", 79900)
		if extendPaidCycleOnCancel(nil, bc) || extendPaidCycleOnCancel(rp, nil) {
			t.Fatal("nil input extended")
		}
	})
}
