package service

import (
	"testing"
	"time"

	"go-backend/internal/apps/autopay/gateway"
	"go-backend/internal/apps/autopay/models"

	"github.com/google/uuid"
)

// EXPERIMENT:cancel-extend-6months (ad hoc, temporary): wiring tests of the autopay adapter; the rule itself is tested in
// internal/common/cancelextension. Delete with the experiment.

func extensionFixture(freq string, amount int64) (*models.AutopayMandate, *models.AutopayBillingCycle) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := AddBillingMonths(start, 1)
	m := &models.AutopayMandate{ID: uuid.New(), PaymentType: models.PaymentTypeRecurring, BillingFrequency: freq, Status: models.MandateStatusCancelled}
	c := &models.AutopayBillingCycle{ID: uuid.New(), CycleNumber: 1, StartAt: start, EndAt: &end, Amount: amount, Status: models.BillingCycleStatusPaid}
	return m, c
}

func TestExtendPaidCycleOnCancel(t *testing.T) {
	e := newEngine()
	t.Run("a cycle here ends exactly at the next billing date; six billing months are 6 x 28 days from start_at", func(t *testing.T) {
		m, c := extensionFixture("monthly", 79900)
		if !e.ExtendPaidCycleOnCancel(m, c) {
			t.Fatal("not extended")
		}
		if want := c.StartAt.AddDate(0, 0, 6*DaysPerMonth); !c.EndAt.Equal(want) {
			t.Fatalf("end_at = %v, want %v", c.EndAt, want)
		}
	})
	t.Run("a cycle that is not paid is ignored", func(t *testing.T) {
		m, c := extensionFixture("monthly", 79900)
		c.Status = models.BillingCycleStatusCancelled
		if e.ExtendPaidCycleOnCancel(m, c) {
			t.Fatal("unpaid cycle extended")
		}
	})
	t.Run("a one-time payment is ignored", func(t *testing.T) {
		m, c := extensionFixture("monthly", 79900)
		m.PaymentType = models.PaymentTypeOneTime
		if e.ExtendPaidCycleOnCancel(m, c) {
			t.Fatal("one-time extended")
		}
	})
	t.Run("nil inputs are ignored", func(t *testing.T) {
		m, c := extensionFixture("monthly", 79900)
		if e.ExtendPaidCycleOnCancel(nil, c) || e.ExtendPaidCycleOnCancel(m, nil) {
			t.Fatal("nil input extended")
		}
	})
}

// cancelledByGateway delivers a "mandate cancelled" webhook for the mandate.
func (h *harness) cancelledByGateway(id uuid.UUID, key string) {
	h.t.Helper()
	ev := gateway.Event{Type: gateway.EventMandateStatusChanged, MerchantAutopayID: h.mandate(id).MerchantAutopayID, MandateState: gateway.MandateCancelled}
	if err := h.webhook(key, ev); err != nil {
		h.t.Fatal(err)
	}
}

// paidFirstCycle runs the first billing cycle to paid and sets its amount (the harness mandate debits Rs 299).
func (h *harness) paidFirstCycle(amount int64) (mandateID uuid.UUID, cycle *models.AutopayBillingCycle) {
	h.t.Helper()
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.debitRun()
	if err := h.webhook("charged-"+a.MerchantPaymentID, gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: a.MerchantPaymentID, GatewayPaymentID: "pay_" + uuid.NewString()}); err != nil {
		h.t.Fatal(err)
	}
	c := h.cycleOf(h.latestAttempt(id))
	if c.Status != models.BillingCycleStatusPaid {
		h.t.Fatalf("cycle = %s", c.Status)
	}
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", c.ID).Update("amount", amount).Error; err != nil {
		h.t.Fatal(err)
	}
	return id, h.cycleOf(h.latestAttempt(id))
}

// The paid cycle is the latest row (cancel arrives before the next cycle exists): the extension must survive the
// caller re-saving its copy of that same row.
func TestCancelExtendsPaidCycleThatIsTheLatestRow(t *testing.T) {
	h := newHarness(t)
	id, paid := h.paidFirstCycle(79900)
	h.cancelledByGateway(id, "cancel-1")

	got := h.cycleOf(h.latestAttempt(id))
	if want := AddBillingMonths(paid.StartAt, 6); got.EndAt == nil || !got.EndAt.Equal(want) {
		t.Fatalf("end_at = %v, want %v", got.EndAt, want)
	}
	if m := h.mandate(id); m.Status != models.MandateStatusCancelled || m.NextChargeDueAt != nil {
		t.Fatalf("mandate = %s next=%v", m.Status, m.NextChargeDueAt)
	}
	if got.Status != models.BillingCycleStatusPaid {
		t.Fatalf("cycle = %s", got.Status)
	}
}

// The usual case: the next cycle already exists (awaiting payment) and is cancelled, the paid one before it is extended.
func TestCancelExtendsPaidCycleBeforeTheCancelledNextCycle(t *testing.T) {
	h := newHarness(t)
	id, paid := h.paidFirstCycle(79900)
	next := h.mandate(id).NextChargeDueAt
	h.advanceTo(next.Add(time.Minute))
	if err := h.svc.NotifyNewCycles(t.Context()); err != nil {
		t.Fatal(err)
	}
	awaiting := h.cycleOf(h.latestAttempt(id))
	if awaiting.ID == paid.ID || awaiting.Status != models.BillingCycleStatusAwaitingPayment {
		t.Fatalf("next cycle = %s (same row as paid: %v)", awaiting.Status, awaiting.ID == paid.ID)
	}

	h.cancelledByGateway(id, "cancel-2")

	if got, _ := h.repo.FindBillingCycleByID(paid.ID); got.EndAt == nil || !got.EndAt.Equal(AddBillingMonths(paid.StartAt, 6)) {
		t.Fatalf("paid end_at = %v", got.EndAt)
	}
	if got, _ := h.repo.FindBillingCycleByID(awaiting.ID); got.Status != models.BillingCycleStatusCancelled {
		t.Fatalf("next cycle = %s", got.Status)
	}

	// a repeated cancel is absorbed and changes nothing
	before, _ := h.repo.FindBillingCycleByID(paid.ID)
	h.cancelledByGateway(id, "cancel-2-again")
	if after, _ := h.repo.FindBillingCycleByID(paid.ID); !after.EndAt.Equal(*before.EndAt) || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatal("a repeated cancel must not touch the paid cycle")
	}
}

func TestCancelLeavesCycleBelowThresholdAlone(t *testing.T) {
	h := newHarness(t)
	id, paid := h.paidFirstCycle(79899)
	h.cancelledByGateway(id, "cancel-3")
	if got := h.cycleOf(h.latestAttempt(id)); got.EndAt == nil || !got.EndAt.Equal(*paid.EndAt) {
		t.Fatalf("end_at changed to %v", got.EndAt)
	}
}
