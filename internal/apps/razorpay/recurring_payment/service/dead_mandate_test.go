package service

import (
	"errors"
	"testing"
	"time"

	posthogModels "go-backend/internal/apps/posthog/config/models"
	posthogRepo "go-backend/internal/apps/posthog/config/repository"
	"go-backend/internal/apps/razorpay/recurring_payment/models"
	repo "go-backend/internal/apps/razorpay/recurring_payment/repository"
	"go-backend/internal/common/paymentanalytics"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// fakeRepo implements only what the charge-error handlers touch; every other method panics through the nil embedded
// interface, so a test that strays outside its scope fails loudly.
type fakeRepo struct {
	repo.RecurringPaymentRepository
	cycles []*models.BillingCycle
	rps    []*models.RecurringPayment
}

func (*fakeRepo) BeginTransaction() *gorm.DB                                  { return nil }
func (*fakeRepo) CommitTransaction(*gorm.DB) error                            { return nil }
func (*fakeRepo) RollbackTransaction(*gorm.DB) error                          { return nil }
func (*fakeRepo) UpdatePaymentAttempt(*gorm.DB, *models.PaymentAttempt) error { return nil }
func (f *fakeRepo) UpdateBillingCycle(_ *gorm.DB, bc *models.BillingCycle) error {
	f.cycles = append(f.cycles, bc)
	return nil
}
func (f *fakeRepo) UpdateRecurringPayment(_ *gorm.DB, rp *models.RecurringPayment) error {
	f.rps = append(f.rps, rp)
	return nil
}
func (*fakeRepo) FindLatestPaidBillingCycleByRecurringPayment(uuid.UUID) (*models.BillingCycle, error) {
	return nil, gorm.ErrRecordNotFound
}

// noPostHog reports "no config", so the analytics goroutines started by the handlers return at once.
type noPostHog struct {
	posthogRepo.PostHogConfigRepository
}

func (noPostHog) FindByAppNameAndEnv(string, string) (*posthogModels.PostHogConfig, error) {
	return nil, gorm.ErrRecordNotFound
}

func deadMandateFixture() (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	next := start.Add(time.Hour)
	chargeAt := start
	rp := &models.RecurringPayment{ID: uuid.New(), Frequency: "monthly", Status: models.RecurringPaymentStatusActive, AppName: "app", NextChargeAt: &chargeAt}
	bc := &models.BillingCycle{ID: uuid.New(), CycleNumber: 2, StartAt: start, Status: models.BillingCycleStatusPending, ChargeAttempts: 1, NextAttemptAt: &next}
	return &models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusCreated, Amount: 29900}, bc, rp
}

// A charge rejected because the mandate is gone must end the pending cycle too, or the cycle keeps counting as an
// active period (IsSubscriptionActive counts pending cycles) for its whole duration.
func TestChargeErrorOnADeadMandateEndsThePendingCycle(t *testing.T) {
	cases := []struct {
		code      string
		wantRP    models.RecurringPaymentStatus
		wantCycle models.BillingCycleStatus
	}{
		{"mandate_cancelled", models.RecurringPaymentStatusCancelled, models.BillingCycleStatusCancelled},
		{"MANDATE_CANCELLED", models.RecurringPaymentStatusCancelled, models.BillingCycleStatusCancelled},
		{"mandate_expired", models.RecurringPaymentStatusExpired, models.BillingCycleStatusFailed},
		{"mandate_not_active", models.RecurringPaymentStatusExpired, models.BillingCycleStatusFailed},
		{"invalid_token", models.RecurringPaymentStatusExpired, models.BillingCycleStatusFailed},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			s := &recurringPaymentService{repo: &fakeRepo{}, posthog: &paymentanalytics.PostHogPublisher{Configs: noPostHog{}}}
			pa, bc, rp := deadMandateFixture()
			if err := s.handleRecurringPaymentError(errors.New("rejected"), pa, bc, rp, c.code, "x", nil); err == nil {
				t.Fatal("the charge error must still be reported")
			}
			if rp.Status != c.wantRP || bc.Status != c.wantCycle || bc.NextAttemptAt != nil || pa.Status != models.PaymentAttemptStatusFailed {
				t.Fatalf("rp=%s cycle=%s next=%v attempt=%s", rp.Status, bc.Status, bc.NextAttemptAt, pa.Status)
			}
			if c.wantRP == models.RecurringPaymentStatusCancelled && rp.NextChargeAt != nil {
				t.Fatalf("a cancelled recurring payment keeps next_charge_at = %v", rp.NextChargeAt)
			}
		})
	}

	t.Run("a generic error still just schedules a retry", func(t *testing.T) {
		s := &recurringPaymentService{repo: &fakeRepo{}, posthog: &paymentanalytics.PostHogPublisher{Configs: noPostHog{}}}
		pa, bc, rp := deadMandateFixture()
		_ = s.handleRecurringPaymentError(errors.New("boom"), pa, bc, rp, "SERVER_ERROR", "x", nil)
		if rp.Status != models.RecurringPaymentStatusActive || bc.Status != models.BillingCycleStatusPending || bc.NextAttemptAt == nil {
			t.Fatalf("rp=%s cycle=%s next=%v", rp.Status, bc.Status, bc.NextAttemptAt)
		}
	})
}

func TestOrderCreationErrorOnADeadTokenFailsThePendingCycleToo(t *testing.T) {
	t.Run("retry path: the cycle being retried is failed with the recurring payment", func(t *testing.T) {
		f := &fakeRepo{}
		s := &recurringPaymentService{repo: f}
		_, bc, rp := deadMandateFixture()
		if err := s.handleOrderCreationError(errors.New("x"), rp, bc, "invalid_token"); err == nil {
			t.Fatal("the error must be reported")
		}
		if rp.Status != models.RecurringPaymentStatusExpired || bc.Status != models.BillingCycleStatusFailed || bc.NextAttemptAt != nil {
			t.Fatalf("rp=%s cycle=%s next=%v", rp.Status, bc.Status, bc.NextAttemptAt)
		}
		if len(f.cycles) != 1 || len(f.rps) != 1 {
			t.Fatalf("saved %d cycles and %d recurring payments", len(f.cycles), len(f.rps))
		}
	})
	t.Run("new-cycle path: there is no cycle to close", func(t *testing.T) {
		f := &fakeRepo{}
		s := &recurringPaymentService{repo: f}
		_, _, rp := deadMandateFixture()
		_ = s.handleOrderCreationError(errors.New("x"), rp, nil, "mandate_cancelled")
		if rp.Status != models.RecurringPaymentStatusExpired || len(f.cycles) != 0 || len(f.rps) != 1 {
			t.Fatalf("rp=%s cycles=%d rps=%d", rp.Status, len(f.cycles), len(f.rps))
		}
	})
	t.Run("any other error changes nothing", func(t *testing.T) {
		f := &fakeRepo{}
		s := &recurringPaymentService{repo: f}
		_, bc, rp := deadMandateFixture()
		_ = s.handleOrderCreationError(errors.New("x"), rp, bc, "SERVER_ERROR")
		if rp.Status != models.RecurringPaymentStatusActive || bc.Status != models.BillingCycleStatusPending || len(f.cycles)+len(f.rps) != 0 {
			t.Fatalf("rp=%s cycle=%s", rp.Status, bc.Status)
		}
	})
}
