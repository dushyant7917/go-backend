package service

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	pkgrazorpay "go-backend/pkg/razorpay"
	"go-backend/pkg/utils"

	"github.com/google/uuid"
	rzperrors "github.com/razorpay/razorpay-go/errors"
)

// tokenAt serves a different token status per token id.
func tokenAt(statuses map[string]string) *fakeToken {
	return &fakeToken{fetch: func(_, token string) (*pkgrazorpay.Token, error) {
		st, ok := statuses[token]
		if !ok {
			return nil, apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "unknown token")
		}
		return &pkgrazorpay.Token{ID: token, Status: st}, nil
	}}
}

// A business rejection that is not one of the codes we know (the real answer for a paused token is not documented).
func unknownRejection() error {
	return &rzperrors.BadRequestError{Message: `{"error":{"code":"BAD_REQUEST_ERROR","description":"The mandate is not in a state to be debited"}}`}
}

func TestRefreshTokenStatusesChecksEachPaymentAboutToBeProcessedOnceAndAppliesWhatItFinds(t *testing.T) {
	r := newSweepRepo()
	paused, pausedBC := activePayment(models.BillingCycleStatusPaid, 2)
	cancelled, cancelledBC := activePayment(models.BillingCycleStatusPending, 3)
	live, liveBC := activePayment(models.BillingCycleStatusPaid, 2)
	unreachable, unreachableBC := activePayment(models.BillingCycleStatusPaid, 2)
	r.cycles[paused.ID], r.cycles[cancelled.ID], r.cycles[live.ID], r.cycles[unreachable.ID] = pausedBC, cancelledBC, liveBC, unreachableBC
	// the same payment can be in two selections (a retry notice tonight, its debit the night after): one fetch
	r.newCycles = []models.RecurringPayment{paused, live}
	r.retries = []models.RecurringPayment{cancelled, live}
	r.debits = []models.RecurringPayment{paused, unreachable}
	tok := tokenAt(map[string]string{*paused.TokenID: "paused", *cancelled.TokenID: "cancelled", *live.TokenID: "confirmed"}) // unreachable: the fetch fails

	firstRun := time.Date(2026, 11, 10, 19, 25, 0, 0, time.UTC) // 12:55 AM IST: the notice crons are still to come
	if err := newSweepService(t, r, tok).refreshTokenStatusesAt(firstRun); err != nil {
		t.Fatal(err)
	}
	if tok.fetchCalls != 4 {
		t.Errorf("4 distinct payments must be checked once each, got %d fetches", tok.fetchCalls)
	}
	if len(r.pausedIDs) != 1 || r.pausedIDs[0] != paused.ID {
		t.Errorf("the paused token must mark its payment paused: %v", r.pausedIDs)
	}
	if len(r.ended) != 1 || r.ended[0].id != cancelled.ID || r.ended[0].status != models.RecurringPaymentStatusCancelled {
		t.Errorf("the cancelled token must end its payment: %+v", r.ended)
	}
	if len(r.closedCycles) != 1 || r.closedCycles[0].id != cancelledBC.ID {
		t.Errorf("the cancelled payment's open round must be closed: %+v", r.closedCycles)
	}
	if len(r.savedRPs) != 0 || len(r.savedCycles) != 0 {
		t.Error("the refresh writes only the columns it changes")
	}
}

// After the notice crons have run (the 5:20 AM IST reconcile run) only the payments about to be DEBITED are checked: Bounds has moved
// on to tomorrow's notice window, which tomorrow's first run covers.
func TestTheSecondRefreshRunOnlyChecksThePaymentsAboutToBeDebited(t *testing.T) {
	r := newSweepRepo()
	notice, noticeBC := activePayment(models.BillingCycleStatusPaid, 2)
	debit, debitBC := activePayment(models.BillingCycleStatusPending, 3)
	r.cycles[notice.ID], r.cycles[debit.ID] = noticeBC, debitBC
	r.newCycles, r.retries, r.debits = []models.RecurringPayment{notice}, []models.RecurringPayment{notice}, []models.RecurringPayment{debit}
	tok := tokenAt(map[string]string{*notice.TokenID: "confirmed", *debit.TokenID: "confirmed"})

	secondRun := time.Date(2026, 11, 10, 23, 50, 0, 0, time.UTC)
	if err := newSweepService(t, r, tok).refreshTokenStatusesAt(secondRun); err != nil {
		t.Fatal(err)
	}
	if tok.fetchCalls != 1 {
		t.Fatalf("only the payment with a debit due is checked after the notice crons, got %d fetches", tok.fetchCalls)
	}
}

func TestAnUnrecognisedOrderRejectionOnAPausedTokenAppliesThePauseInsteadOfFailingEveryNight(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	r.cycles[rp.ID] = bc
	tok := tokenAt(map[string]string{*rp.TokenID: "paused"})
	err := newSweepService(t, r, tok).handleOrderCreationError(unknownRejection(), &rp, bc, "BAD_REQUEST_ERROR")
	if err == nil || !strings.Contains(err.Error(), "status was applied") {
		t.Fatalf("the notice still fails tonight, saying why: %v", err)
	}
	if len(r.pausedIDs) != 1 {
		t.Fatalf("the payment must be marked paused: %v", r.pausedIDs)
	}
}

func TestAnUnrecognisedOrderRejectionOnALiveTokenOrATransientErrorChangesNothing(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	r.cycles[rp.ID] = bc
	live := tokenAt(map[string]string{*rp.TokenID: "confirmed"})
	err := newSweepService(t, r, live).handleOrderCreationError(unknownRejection(), &rp, bc, "BAD_REQUEST_ERROR")
	if err == nil || !strings.Contains(err.Error(), "failed to create order") || live.fetchCalls != 1 {
		t.Fatalf("a live token: the rejection is a plain failure after one check: %v (%d fetches)", err, live.fetchCalls)
	}
	// a transport / Razorpay outage is retried tomorrow: no second call to a gateway that is already struggling
	transient := tokenAt(map[string]string{*rp.TokenID: "paused"})
	_ = newSweepService(t, r, transient).handleOrderCreationError(errors.New("connection reset"), &rp, bc, "")
	if transient.fetchCalls != 0 || len(r.pausedIDs) != 0 || len(r.ended) != 0 {
		t.Fatalf("a transient error must not trigger a token check: %d fetches", transient.fetchCalls)
	}
}

// A debit rejected with a code we do not know, on a token that Razorpay says is paused: the customer's payment did not fail, so the
// attempt must not count toward the ladder (two counted failures at Rs 99 retire the mandate) and the round must stay as it is.
func TestADebitRejectedOnAPausedTokenIsNotCountedAndLeavesTheRoundAlone(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	bc.ChargeAttempts = 4
	r.cycles[rp.ID] = bc
	pa := &models.PaymentAttempt{ID: uuid.New(), BillingCycleID: bc.ID, Status: models.PaymentAttemptStatusCreated, Amount: 9900, Metadata: utils.Metadata{}}
	svc := newSweepService(t, r, tokenAt(map[string]string{*rp.TokenID: "paused"}))

	err := svc.handleRecurringPaymentError(unknownRejection(), pa, bc, &rp, "BAD_REQUEST_ERROR", "not debitable", nil)
	if err == nil || !strings.Contains(err.Error(), "not counted") {
		t.Fatalf("the failure is reported: %v", err)
	}
	if len(r.savedAttempts) != 1 || r.savedAttempts[0].Metadata[metadataKeyTokenNotBillable] != true || r.savedAttempts[0].Status != models.PaymentAttemptStatusFailed {
		t.Fatalf("the attempt is recorded as failed and not counted: %+v", r.savedAttempts)
	}
	if len(r.pausedIDs) != 1 {
		t.Fatalf("the payment must be marked paused: %v", r.pausedIDs)
	}
	if len(r.savedCycles) != 0 || len(r.savedRPs) != 0 {
		t.Error("the cycle and payment this call holds must not be saved over the status that was applied")
	}
}

func TestADebitRejectedOnALiveTokenStillCountsLikeBefore(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	r.cycles[rp.ID] = bc
	pa := &models.PaymentAttempt{ID: uuid.New(), BillingCycleID: bc.ID, Status: models.PaymentAttemptStatusCreated, Amount: 29900, Metadata: utils.Metadata{}}
	svc := newSweepService(t, r, tokenAt(map[string]string{*rp.TokenID: "confirmed"}))

	_ = svc.handleRecurringPaymentError(unknownRejection(), pa, bc, &rp, "BAD_REQUEST_ERROR", "insufficient balance", nil)
	if pa.Metadata[metadataKeyNotCounted] == true || bc.NextAttemptAt == nil || len(r.savedCycles) != 1 {
		t.Fatalf("a real failure on a live token counts and schedules the retry: counted=%v next=%v saved=%d", pa.Metadata[metadataKeyNotCounted] != true, bc.NextAttemptAt, len(r.savedCycles))
	}
}

// A token a webhook already ended is not "applied" by us: no alert, no slot, nothing written.
func TestATokenAWebhookAlreadyEndedIsMovedOnNotSynced(t *testing.T) {
	r := newSweepRepo()
	r.endNoop = true // the webhook ended the payment and closed its round first
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	r.cycles[rp.ID] = bc
	svc := newSweepService(t, r, tokenAt(map[string]string{*rp.TokenID: "cancelled"}))
	if got := svc.syncTokenStatus(&rp, bc); got != tokenMovedOn {
		t.Fatalf("syncTokenStatus = %v, want tokenMovedOn", got)
	}
	if !tokenMovedOn.blocksBilling() {
		t.Error("a token that is not billable stays not billable, whoever applied it")
	}
}

// An attempt rejected because the token cannot be billed does not count toward the ladder, but it must not use up the per-round
// allowance of written-off attempts: a later temporary failure would otherwise start counting (and could retire the mandate).
func TestATokenNotBillableAttemptDoesNotUseUpTheWriteOffAllowance(t *testing.T) {
	notBillable := models.PaymentAttempt{Status: models.PaymentAttemptStatusFailed, Metadata: utils.Metadata{metadataKeyTokenNotBillable: true}}
	outage := models.PaymentAttempt{Status: models.PaymentAttemptStatusFailed, Metadata: utils.Metadata{metadataKeyNotCounted: true}}
	counted := models.PaymentAttempt{Status: models.PaymentAttemptStatusFailed, Amount: 9900}
	all := []models.PaymentAttempt{notBillable, notBillable, notBillable, outage, counted}

	if got := countedAttempts(all); got != 1 {
		t.Errorf("only the real failure counts toward the ladder, got %d", got)
	}
	if got := writtenOffAttempts(all); got != 1 {
		t.Errorf("only the written-off attempt uses the allowance, got %d", got)
	}
	if got := failedCountedAmounts(all); len(got) != 1 {
		t.Errorf("a not-billable attempt must not feed the Rs 99 retirement rule: %v", got)
	}
}
