package service

import (
	"context"
	"errors"
	"go-backend/internal/common/rollingbilling"
	"testing"
	"time"

	"go-backend/internal/apps/autopay/gateway"
	"go-backend/internal/apps/autopay/models"

	"github.com/google/uuid"
)

// Tests of the stale-schedule sweeper (sweeper.go): needs AUTOPAY_IT_DSN like the other service integration tests.

// paidFirstRound takes a fresh mandate through its first billing round to a successful debit (cycle 1 paid).
func (h *harness) paidFirstRound(id uuid.UUID) *models.AutopayChargeAttempt {
	h.t.Helper()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.debitRun()
	if err := h.webhook("charged-"+a.MerchantPaymentID, gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: a.MerchantPaymentID, GatewayPaymentID: "pay_" + a.MerchantPaymentID}); err != nil {
		h.t.Fatal(err)
	}
	return h.latestAttempt(id)
}

// failedFirstRound leaves cycle 1 open with attempt 1 failed (a retry is due in 3 days).
func (h *harness) failedFirstRound(id uuid.UUID) *models.AutopayChargeAttempt {
	h.t.Helper()
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "INSUFFICIENT_FUNDS", "insufficient funds", nil)
	}
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.debitRun()
	return h.latestAttempt(id)
}

func (h *harness) setNextDue(id uuid.UUID, t *time.Time) {
	h.t.Helper()
	if err := h.db.Model(&models.AutopayMandate{}).Where("id = ?", id).Update("next_charge_due_at", t).Error; err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) sweep() {
	h.t.Helper()
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

// settle moves the clock three hours on, so rows written a moment ago count as closed for longer than the settle time.
func (h *harness) settle() { h.advanceTo(h.now().Add(3 * time.Hour)) }

// atRun moves the clock to the next time of day (UTC) at which a nightly run starts, strictly after now.
func (h *harness) atRun(hour, minute int) {
	h.t.Helper()
	now := h.now()
	at := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, time.UTC)
	if !at.After(now) {
		at = at.Add(24 * time.Hour)
	}
	h.advanceTo(at)
}

func (h *harness) near(got *time.Time, want time.Time) bool {
	return got != nil && got.Sub(want).Abs() < time.Minute
}

func TestSweeperPutsAPaidMandateWithAStaleDateBackOnSchedule(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	stale := h.now().AddDate(0, 0, -10) // far behind the notice window: the notice cron would never select it
	h.setNextDue(id, &stale)
	h.settle()

	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c, _ := h.repo.FindLatestBillingCycle(id); c.CycleNumber != 1 {
		t.Fatalf("setup: a stale date must not be notified, latest cycle %d", c.CycleNumber)
	}

	h.sweep()
	if m := h.mandate(id); !h.near(m.NextChargeDueAt, h.now()) {
		t.Fatalf("H1: next_charge_due_at = %v, want now %v", m.NextChargeDueAt, h.now())
	}
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	next := h.latestAttempt(id)
	if c := h.cycleOf(next); c.CycleNumber != 2 || next.AttemptNumber != 1 || next.Amount != 29900 {
		t.Fatalf("the healed mandate must start its next round at the full amount: cycle %d attempt %d amount %d", c.CycleNumber, next.AttemptNumber, next.Amount)
	}
	// idempotent: nothing more to heal
	before := h.mandate(id).NextChargeDueAt
	h.sweep()
	if after := h.mandate(id).NextChargeDueAt; !after.Equal(*before) {
		t.Fatalf("a second sweep moved the date from %v to %v", before, after)
	}
}

func TestSweeperStartsANewRoundForAFailedCycleOnAnActiveMandate(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	c, _ := h.repo.FindLatestBillingCycle(id)
	stale := h.now().AddDate(0, 0, -5)
	h.setNextDue(id, &stale)
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", c.ID).Update("status", models.BillingCycleStatusFailedAllAttempts).Error; err != nil {
		t.Fatal(err)
	}
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", c.ID).UpdateColumn("updated_at", h.now()).Error; err != nil {
		t.Fatal(err) // closed "now" on the harness clock
	}
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) { // nothing new at the gateway
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentSucceeded, GatewayPaymentID: "pay_known"}, nil
	}

	// closed a moment ago: a transition may still be in progress, so it is left alone
	h.sweep()
	if m := h.mandate(id); !m.NextChargeDueAt.Equal(stale) {
		t.Fatalf("a cycle closed a moment ago must not be healed, date moved to %v", m.NextChargeDueAt)
	}

	h.settle()
	h.sweep()
	if m := h.mandate(id); !h.near(m.NextChargeDueAt, h.now()) {
		t.Fatalf("H3: next_charge_due_at = %v, want now", m.NextChargeDueAt)
	}
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.cycleOf(h.latestAttempt(id)); got.CycleNumber != c.CycleNumber+1 || got.Status != models.BillingCycleStatusAwaitingPayment {
		t.Fatalf("a fresh round must follow the failed one: cycle %d status %s", got.CycleNumber, got.Status)
	}
}

func TestSweeperGivesAnOpenRoundWithoutARetryDateItsNextAttempt(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	failed := h.failedFirstRound(id)
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", failed.BillingCycleID).Update("next_charge_attempt_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) { // the gateway agrees it failed
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentFailed}, nil
	}
	h.settle()

	h.sweep()
	cycle := h.cycleOf(failed)
	if !h.near(cycle.NextChargeAttemptAt, h.now()) {
		t.Fatalf("H2: next_charge_attempt_at = %v, want now", cycle.NextChargeAttemptAt)
	}
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if retry := h.latestAttempt(id); retry.AttemptNumber != 2 || retry.Amount != 19900 {
		t.Fatalf("the retry must follow the ladder: attempt %d amount %d", retry.AttemptNumber, retry.Amount)
	}
}

func TestSweeperSettlesADebitTheGatewayHasInsteadOfChargingAgain(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	failed := h.failedFirstRound(id)
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", failed.BillingCycleID).Update("next_charge_attempt_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	// the webhook that would have told us was missed: the gateway says the debit actually went through
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentSucceeded, GatewayPaymentID: "pay_late"}, nil
	}
	h.settle()

	h.sweep()
	cycle := h.cycleOf(failed)
	if cycle.Status != models.BillingCycleStatusPaid {
		t.Fatalf("the late success must settle the cycle, got %s", cycle.Status)
	}
	m := h.mandate(id)
	if want := m.LastSuccessfulChargeAt.AddDate(0, 0, 7); !m.NextChargeDueAt.Equal(want) {
		t.Fatalf("next round %v, want %v", m.NextChargeDueAt, want)
	}
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.latestAttempt(id); got.ID != failed.ID {
		t.Fatal("no new attempt may be created for a cycle the gateway says was paid")
	}
}

func TestSweeperNeverHealsWhatItMustNotTouch(t *testing.T) {
	h := newHarness(t)
	stale := h.now().AddDate(0, 0, -10)
	notHealed := func(name string, id uuid.UUID) {
		t.Helper()
		if m := h.mandate(id); m.NextChargeDueAt == nil || !m.NextChargeDueAt.Equal(stale) {
			t.Errorf("%s: the date was touched: %v", name, m.NextChargeDueAt)
		}
	}

	paused := h.activeMandate()
	h.paidFirstRound(paused)
	h.setNextDue(paused, &stale)
	if err := h.db.Model(&models.AutopayMandate{}).Where("id = ?", paused).Update("status", models.MandateStatusPaused).Error; err != nil {
		t.Fatal(err)
	}

	flagged := h.activeMandate()
	h.paidFirstRound(flagged)
	h.setNextDue(flagged, &stale)
	if err := h.db.Exec(`UPDATE autopay_mandates SET metadata = metadata || '{"gateway_cancel_pending": true}' WHERE id = ?`, flagged).Error; err != nil {
		t.Fatal(err)
	}

	oneTime := h.activeMandate()
	h.paidFirstRound(oneTime)
	h.setNextDue(oneTime, &stale)
	if err := h.db.Model(&models.AutopayMandate{}).Where("id = ?", oneTime).Update("payment_type", models.PaymentTypeOneTime).Error; err != nil {
		t.Fatal(err)
	}

	// an attempt is in flight: the round is not stale, whatever its date says (created last, so the clock has not run past
	// the notification timeout, which the sync would otherwise apply to it)
	live := h.activeMandate()
	liveAttempt := h.firstCycleNotified(live)
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", liveAttempt.BillingCycleID).Update("next_charge_attempt_at", nil).Error; err != nil {
		t.Fatal(err)
	}

	h.settle()
	h.sweep()
	notHealed("paused", paused)
	notHealed("flagged for gateway cancellation", flagged)
	notHealed("one-time", oneTime)
	if c := h.cycleOf(liveAttempt); c.NextChargeAttemptAt != nil {
		t.Errorf("a round with a live attempt must not be given a date: %v", c.NextChargeAttemptAt)
	}
}

func TestSweeperAppliesWhatTheGatewayReportsInsteadOfHealing(t *testing.T) {
	h := newHarness(t)
	h.gw.caps.PushesMandateStatusWebhooks = false // the status is fetched from the gateway, as for Cashfree
	id := h.activeMandate()
	h.paidFirstRound(id)
	stale := h.now().AddDate(0, 0, -10)
	h.setNextDue(id, &stale)
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandateCancelled}, nil
	}
	h.settle()

	h.sweep()
	m := h.mandate(id)
	if m.Status != models.MandateStatusCancelled || m.NextChargeDueAt != nil {
		t.Fatalf("a mandate the customer cancelled at the gateway must be cancelled locally, not healed: status=%s next=%v", m.Status, m.NextChargeDueAt)
	}
}

func TestSweeperSkipsAMandateWhenTheGatewayCannotBeChecked(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	failed := h.failedFirstRound(id)
	if err := h.db.Model(&models.AutopayBillingCycle{}).Where("id = ?", failed.BillingCycleID).Update("next_charge_attempt_at", nil).Error; err != nil {
		t.Fatal(err)
	}
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return nil, errors.New("gateway down")
	}
	h.settle()

	h.sweep()
	if c := h.cycleOf(failed); c.NextChargeAttemptAt != nil {
		t.Fatalf("an unknown gateway state must never be healed: %v", c.NextChargeAttemptAt)
	}
	// the gateway is back: the next run heals it
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentFailed}, nil
	}
	h.sweep()
	if c := h.cycleOf(failed); !h.near(c.NextChargeAttemptAt, h.now()) {
		t.Fatalf("the next run must heal it, got %v", c.NextChargeAttemptAt)
	}
}

func TestSweeperHealsAtMostOneBatchAPerRunOldestFirst(t *testing.T) {
	old := staleScheduleBatch
	staleScheduleBatch = 2
	t.Cleanup(func() { staleScheduleBatch = old })

	h := newHarness(t)
	var ids []uuid.UUID
	for i := 0; i < 3; i++ {
		id := h.activeMandate()
		h.paidFirstRound(id)
		// ids[0] is the stalest. Made stale at once: a later mandate's notify run would otherwise notify an earlier one
		// whose next round has come due on the (jumping) test clock
		d := h.now().AddDate(0, 0, -10+i)
		h.setNextDue(id, &d)
		ids = append(ids, id)
	}
	h.settle()

	healed := func() (n int, which map[uuid.UUID]bool) {
		which = map[uuid.UUID]bool{}
		for _, id := range ids {
			if m := h.mandate(id); h.near(m.NextChargeDueAt, h.now()) {
				n++
				which[id] = true
			}
		}
		return
	}
	h.sweep()
	n, which := healed()
	if n != 2 || !which[ids[0]] || !which[ids[1]] {
		idx := []int{}
		for i, id := range ids {
			if which[id] {
				idx = append(idx, i)
			}
		}
		t.Fatalf("one run must heal the 2 stalest only (indexes 0 and 1), healed %d: indexes %v", n, idx)
	}
	h.sweep()
	if n, _ := healed(); n != 3 {
		t.Fatalf("the backlog must be cleared by the next run, healed %d", n)
	}
}

func TestSweeperExpiresAnActiveMandatePastItsOwnEnd(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	past := h.now().Add(-time.Hour)
	if err := h.db.Model(&models.AutopayMandate{}).Where("id = ?", id).Update("end_at", past).Error; err != nil {
		t.Fatal(err)
	}
	h.sweep()
	if m := h.mandate(id); m.Status != models.MandateStatusExpired || m.NextChargeDueAt != nil {
		t.Fatalf("a mandate past its end must be expired, got status=%s next=%v", m.Status, m.NextChargeDueAt)
	}
}

// A stale mandate may only be stale because a push was missed, even on a gateway that pushes its status: the sweeper always asks
// the gateway, applies a pause, and does not heal the mandate.
func TestSweeperAsksTheGatewayEvenWhenItPushesStatusAndAppliesAPause(t *testing.T) {
	h := newHarness(t)
	if !h.gw.caps.PushesMandateStatusWebhooks {
		t.Fatal("this test is about a gateway that pushes its status")
	}
	id := h.activeMandate()
	h.paidFirstRound(id)
	stale := h.now().AddDate(0, 0, -10)
	h.setNextDue(id, &stale)
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandatePaused}, nil
	}
	h.settle()

	h.sweep()
	if m := h.mandate(id); m.Status != models.MandateStatusPaused || !m.NextChargeDueAt.Equal(stale) {
		t.Fatalf("a mandate paused at the gateway must be marked paused and left unhealed: status=%s date=%v", m.Status, m.NextChargeDueAt)
	}
}

// The nightly refresh checks exactly the mandates the notice crons are about to process, once each, before anything is sent.
func TestNightlyRefreshAppliesAPauseBeforeTheNoticeIsSent(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	h.atRun(19, 15)               // the first sync run of the night: the notice crons are still to come
	due := h.now().Add(time.Hour) // inside tonight's notice window
	h.setNextDue(id, &due)
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandatePaused}, nil
	}
	before := h.gw.count("mandateStatus")

	h.sweep()
	if m := h.mandate(id); m.Status != models.MandateStatusPaused {
		t.Fatalf("the refresh must mark the paused mandate paused, status=%s", m.Status)
	}
	if got := h.gw.count("mandateStatus") - before; got != 1 {
		t.Errorf("one live check per mandate, got %d", got)
	}
	sent := h.gw.count("sendNotification")
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.gw.count("sendNotification") != sent {
		t.Error("a paused mandate must not be sent a notification")
	}
}

// The second run of the night (5:10 AM IST) comes after the notice crons: it must not check tomorrow's notice rows.
func TestTheSecondNightlyRunDoesNotRefreshNoticeRows(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	h.atRun(23, 40)
	due := h.now().Add(time.Hour)
	h.setNextDue(id, &due)
	before := h.gw.count("mandateStatus")
	h.sweep()
	if got := h.gw.count("mandateStatus") - before; got != 0 {
		t.Errorf("no live check for a notice row after the notice crons have run, got %d", got)
	}
}

// A mandate that is not about to be processed (its next charge is months away) costs no call.
func TestNightlyRefreshLeavesAloneTheMandatesNothingIsAboutToProcess(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	h.atRun(19, 15)
	far := h.now().AddDate(0, 3, 0)
	h.setNextDue(id, &far)
	before := h.gw.count("mandateStatus")
	h.sweep()
	if got := h.gw.count("mandateStatus") - before; got != 0 {
		t.Errorf("no live check for a mandate that is not about to be processed, got %d", got)
	}
}

// An unrecognised permanent rejection of a debit on a mandate the gateway says is paused: not the customer's failure. The claim is
// released, the failure is not counted, and the mandate is marked paused.
func TestADebitRejectedOnAMandateTheGatewayReportsPausedIsReleasedNotCounted(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "BAD_REQUEST_ERROR", "not in a state to be debited", nil)
	}
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandatePaused}, nil
	}
	h.debitRun()

	after := h.latestAttempt(id)
	if after.Status != models.ChargeAttemptStatusNotificationDelivered {
		t.Fatalf("the claim must be released for the next run, status=%s", after.Status)
	}
	if c := h.cycleOf(after); c.CountedChargeAttempts != 1 || c.Status != models.BillingCycleStatusAwaitingPayment {
		t.Fatalf("the rejection must not count toward the ladder: counted=%d status=%s", c.CountedChargeAttempts, c.Status)
	}
	if m := h.mandate(id); m.Status != models.MandateStatusPaused {
		t.Fatalf("the mandate must be marked paused, status=%s", m.Status)
	}
}

// The same rejection on a mandate the gateway says is live is the customer's failure and counts as before.
func TestADebitRejectedOnALiveMandateStillFailsTheAttempt(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.failedFirstRound(id) // the gateway reports the mandate active (the default)
	after := h.latestAttempt(id)
	if after.Status != models.ChargeAttemptStatusDebitFailed {
		t.Fatalf("a real rejection fails the attempt, status=%s", after.Status)
	}
}

// An unrecognised permanent rejection of the notification on a mandate the gateway says is cancelled: its state is applied and the
// attempt is not failed.
func TestANotificationRejectedOnAMandateTheGatewayReportsCancelledIsNotCounted(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	due := h.now().Add(time.Hour)
	h.setNextDue(id, &due)
	h.gw.sendNotification = func(gateway.PreDebitNotificationRequest) (*gateway.PreDebitNotificationResult, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "BAD_REQUEST_ERROR", "cannot notify", nil)
	}
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandateCancelled}, nil
	}
	// no refresh ran (a status change after it, or a missed one): the notice goes out on the local "active" status and is rejected
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := h.mandate(id); m.Status != models.MandateStatusCancelled {
		t.Fatalf("the cancellation must be applied, status=%s", m.Status)
	}
	if a := h.latestAttempt(id); a.Status == models.ChargeAttemptStatusDebitFailed {
		t.Fatalf("the attempt must not be failed (and counted) over a mandate that is gone: %s", a.Status)
	}
}

// A mandate the sweeper keeps rescheduling while nothing comes of it (its notice fails every time) is rescheduled only
// rollingbilling.SweeperMaxHealsWithoutProgress times, then left alone.
func TestSweeperStopsReschedulingAMandateThatNeverProducesAnything(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.paidFirstRound(id)
	h.settle()
	for run := 1; run <= rollingbilling.SweeperMaxHealsWithoutProgress+2; run++ {
		stale := h.now().AddDate(0, 0, -10) // the notice cron never got anywhere, so it is stale again
		h.setNextDue(id, &stale)
		askedBefore := h.gw.count("mandateStatus")
		h.sweep()
		m := h.mandate(id)
		healed := !m.NextChargeDueAt.Equal(stale)
		if want := run <= rollingbilling.SweeperMaxHealsWithoutProgress; healed != want {
			t.Fatalf("run %d: rescheduled = %v, want %v (metadata %v)", run, healed, want, m.Metadata)
		}
		// a capped mandate costs no gateway call
		if asked := h.gw.count("mandateStatus"); !healed && asked != askedBefore {
			t.Fatalf("run %d: a capped mandate must not be asked about, %d calls", run, asked-askedBefore)
		}
	}
}
