package service

import (
	"errors"
	"testing"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	userModels "go-backend/internal/apps/user/models"
	userRepo "go-backend/internal/apps/user/repository"

	"github.com/google/uuid"
)

// failingUserRepo makes every user lookup fail, which makes handlePaymentFailed skip its PostHog goroutine, so the
// state transitions can be tested without any analytics wiring. Only FindByID is implemented.
type failingUserRepo struct{ userRepo.UserRepository }

func (failingUserRepo) FindByID(uuid.UUID) (*userModels.User, error) {
	return nil, errors.New("no user")
}

func failedPaymentFixture(rpStatus models.RecurringPaymentStatus, cycleStatus models.BillingCycleStatus, attempts int) (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	next := start.Add(3 * 24 * time.Hour)
	rp := &models.RecurringPayment{ID: uuid.New(), Frequency: "monthly", Status: rpStatus, AppName: "app"}
	bc := &models.BillingCycle{ID: uuid.New(), CycleNumber: 2, StartAt: start, Status: cycleStatus, ChargeAttempts: attempts}
	if cycleStatus == models.BillingCycleStatusPending {
		bc.NextAttemptAt = &next
	}
	return &models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusPending, Amount: 29900}, bc, rp
}

func TestHandlePaymentFailedTransitions(t *testing.T) {
	s := &recurringPaymentService{userRepo: failingUserRepo{}}
	payload := map[string]interface{}{"error_code": "BAD_REQUEST_ERROR"}

	t.Run("a normal failure on a live cycle schedules the next retry", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 2)
		s.handlePaymentFailed(pa, bc, rp, payload)
		if pa.Status != models.PaymentAttemptStatusFailed || bc.Status != models.BillingCycleStatusPending || rp.Status != models.RecurringPaymentStatusActive {
			t.Fatalf("attempt=%s cycle=%s rp=%s", pa.Status, bc.Status, rp.Status)
		}
		if want := bc.StartAt.AddDate(0, 0, 2*retryIntervalDays); bc.NextAttemptAt == nil || !bc.NextAttemptAt.Equal(want) {
			t.Fatalf("next attempt = %v, want %v", bc.NextAttemptAt, want)
		}
	})

	t.Run("using the last attempt fails the cycle and expires the recurring payment", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, maxChargeAttempts)
		s.handlePaymentFailed(pa, bc, rp, payload)
		if bc.Status != models.BillingCycleStatusFailed || rp.Status != models.RecurringPaymentStatusExpired {
			t.Fatalf("cycle=%s rp=%s", bc.Status, rp.Status)
		}
	})

	t.Run("a late failure never relabels a cancelled recurring payment as expired", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusCancelled, models.BillingCycleStatusCancelled, maxChargeAttempts)
		s.handlePaymentFailed(pa, bc, rp, payload)
		if pa.Status != models.PaymentAttemptStatusFailed {
			t.Fatal("the failure must still be recorded on the attempt")
		}
		if rp.Status != models.RecurringPaymentStatusCancelled || bc.Status != models.BillingCycleStatusCancelled {
			t.Fatalf("cycle=%s rp=%s", bc.Status, rp.Status)
		}
	})

	t.Run("a late failure never schedules a retry on a closed cycle", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusCancelled, models.BillingCycleStatusCancelled, 2)
		s.handlePaymentFailed(pa, bc, rp, payload)
		if bc.NextAttemptAt != nil {
			t.Fatalf("a retry was scheduled: %v", bc.NextAttemptAt)
		}
	})

	t.Run("an already expired recurring payment stays as it is", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusExpired, models.BillingCycleStatusFailed, 4)
		s.handlePaymentFailed(pa, bc, rp, payload)
		if bc.Status != models.BillingCycleStatusFailed || rp.Status != models.RecurringPaymentStatusExpired || bc.NextAttemptAt != nil {
			t.Fatalf("cycle=%s rp=%s next=%v", bc.Status, rp.Status, bc.NextAttemptAt)
		}
	})
}

func TestClosePendingCycle(t *testing.T) {
	next := time.Now()
	t.Run("a pending cycle takes the status and loses its retry time", func(t *testing.T) {
		bc := &models.BillingCycle{Status: models.BillingCycleStatusPending, NextAttemptAt: &next}
		if !closePendingCycle(bc, models.BillingCycleStatusCancelled) || bc.Status != models.BillingCycleStatusCancelled || bc.NextAttemptAt != nil {
			t.Fatalf("cycle = %s next=%v", bc.Status, bc.NextAttemptAt)
		}
	})
	for _, st := range []models.BillingCycleStatus{models.BillingCycleStatusPaid, models.BillingCycleStatusFailed, models.BillingCycleStatusCancelled} {
		t.Run("a "+string(st)+" cycle is left alone", func(t *testing.T) {
			bc := &models.BillingCycle{Status: st, NextAttemptAt: &next}
			if closePendingCycle(bc, models.BillingCycleStatusFailed) || bc.Status != st || bc.NextAttemptAt == nil {
				t.Fatalf("cycle = %s next=%v", bc.Status, bc.NextAttemptAt)
			}
		})
	}
	t.Run("nil is ignored", func(t *testing.T) {
		if closePendingCycle(nil, models.BillingCycleStatusCancelled) {
			t.Fatal("nil closed")
		}
	})
}
