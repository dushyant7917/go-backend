package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/parallel"
	pkgrazorpay "go-backend/pkg/razorpay"

	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
)

// The token's real status at Razorpay, applied locally. Webhooks (token.paused, token.cancelled) are the primary way a
// paused or cancelled token reaches us; this is the pull that covers a missed one. It is used in three places:
//
//   - the nightly refresh (RefreshTokenStatuses, in reconcile_payments before the notice and charge crons): the payments those
//     crons are about to notify or debit, so a paused / cancelled token is marked before anything is sent or charged;
//   - the stale-schedule sweeper (sweeper.go), before it puts a payment back on schedule;
//   - an error we do not recognise on a notice or a debit (handleOrderCreationError, handleRecurringPaymentError): one fetch
//     tells a dead token from a real failure of the customer's payment, so the former never counts toward the retry ladder.

// tokenCheck is the outcome of syncTokenStatus.
type tokenCheck int

const (
	// tokenUnknown: Razorpay could not be asked, or its status is not one we act on (initiated, ...). Nothing was changed.
	tokenUnknown tokenCheck = iota
	// tokenUsable: the token is confirmed, so the payment can be billed.
	tokenUsable
	// tokenSynced: the token cannot be billed (paused, cancelled, expired or rejected) and that has been applied locally.
	tokenSynced
	// tokenMovedOn: the token cannot be billed, but the payment was no longer in the state we looked at: a webhook applied the
	// change first. Nothing was written and there is nothing to report.
	tokenMovedOn
)

// blocksBilling reports whether the token cannot be billed, whoever applied that locally.
func (c tokenCheck) blocksBilling() bool { return c == tokenSynced || c == tokenMovedOn }

// syncTokenStatus fetches rp's token from Razorpay and applies a status that stops billing the way the webhooks do: paused
// marks the payment paused (its schedule and open round are left alone, so a later resume continues where it stopped);
// cancelled marks it cancelled; expired / rejected marks it expired. bc is the payment's latest billing cycle if the caller
// has it (an open one is closed together with the payment); nil makes it look the cycle up when it is needed.
//
// It writes only the columns it changes, and only while the payment is still live: the callers hold their copy of the payment
// across slow, rate-limited calls, so a full save of that copy could undo a payment recorded meanwhile.
func (s *recurringPaymentService) syncTokenStatus(rp *models.RecurringPayment, bc *models.BillingCycle) tokenCheck {
	name := "syncTokenStatus"
	if rp.TokenID == nil || *rp.TokenID == "" || rp.RazorpayCustomerID == nil || *rp.RazorpayCustomerID == "" {
		return tokenUnknown
	}
	client, err := s.tokenClient(rp.AppName)
	if err != nil {
		fmt.Printf("[%s] %v\n", name, err)
		return tokenUnknown
	}
	tok, err := retryTokenCall(func() (*pkgrazorpay.Token, error) {
		waitForRateLimit(s.paymentLimiter)
		return client.FetchToken(context.Background(), *rp.RazorpayCustomerID, *rp.TokenID)
	})
	if err != nil {
		fmt.Printf("[%s] cannot check the token of recurring_payment %s: %v\n", name, rp.ID, err)
		return tokenUnknown
	}

	switch strings.ToLower(tok.Status) {
	case "confirmed":
		return tokenUsable
	case "paused":
		moved, err := s.repo.SetRecurringPaymentStatusIf(rp.ID, []models.RecurringPaymentStatus{models.RecurringPaymentStatusActive}, models.RecurringPaymentStatusPaused)
		if err != nil {
			fmt.Printf("[%s] cannot mark recurring_payment %s paused: %v\n", name, rp.ID, err)
			return tokenUnknown
		}
		if !moved { // a webhook got there first: the state is right, nothing for us to report as applied
			fmt.Printf("[%s] recurring_payment %s: the token is paused at Razorpay and the payment is no longer active here\n", name, rp.ID)
			return tokenMovedOn
		}
		fmt.Printf("[%s] recurring_payment %s: the token is paused at Razorpay, marked paused\n", name, rp.ID)
		return tokenSynced
	case "cancelled", "cancellation_initiated":
		return s.endForToken(rp, bc, models.RecurringPaymentStatusCancelled, tok.Status)
	case "expired", "rejected":
		return s.endForToken(rp, bc, models.RecurringPaymentStatusExpired, tok.Status)
	default:
		fmt.Printf("[%s] recurring_payment %s: token status %q is not one to act on\n", name, rp.ID, tok.Status)
		return tokenUnknown
	}
}

func (s *recurringPaymentService) endForToken(rp *models.RecurringPayment, bc *models.BillingCycle, status models.RecurringPaymentStatus, tokenStatus string) tokenCheck {
	if bc == nil {
		bc, _ = s.repo.FindLatestBillingCycleByRecurringPayment(rp.ID) // none: nothing to close
	}
	changed, err := s.applyTokenEnded(rp, bc, status)
	if err != nil {
		fmt.Printf("[syncTokenStatus] cannot apply the %s token to recurring_payment %s: %v\n", tokenStatus, rp.ID, err)
		return tokenUnknown
	}
	if !changed { // a webhook got there first: nothing for us to report as applied
		return tokenMovedOn
	}
	fmt.Printf("[syncTokenStatus] recurring_payment %s: the token is %s at Razorpay, marked %s\n", rp.ID, tokenStatus, status)
	return tokenSynced
}

// RefreshTokenStatuses is the nightly refresh: it syncs the token status of exactly the payments the night's crons are about to
// process, so a paused or cancelled token is applied before a notice is sent or a debit made. They are selected with the
// crons' own finders (new-cycle notices, retry notices, and the payments with an attempt due for debit tonight), once per
// payment. It reads status only, so it has no count cap; the rate limiter paces the calls, and a Razorpay error skips that
// payment (the unrecognised-error fallback at notice / debit still covers it).
func (s *recurringPaymentService) RefreshTokenStatuses() error {
	return s.refreshTokenStatusesAt(time.Now().UTC())
}

func (s *recurringPaymentService) refreshTokenStatusesAt(now time.Time) error {
	name := "RefreshTokenStatuses"
	windowStart, windowEnd := billingwindow.Bounds(now)

	// the notice crons run once a night: after them (the 5:20 AM run) there is nothing left to notify tonight, and Bounds has moved
	// on to tomorrow's window, which tomorrow's first run covers
	var newCycles, retries []models.RecurringPayment
	var err1, err2 error
	if billingwindow.NoticesPendingTonight(now) {
		newCycles, err1 = s.repo.FindRecurringPaymentsForNewBillingCycle(windowStart, windowEnd)
		retries, err2 = s.repo.FindRecurringPaymentsForRetry(windowStart, windowEnd)
	}
	debits, err3 := s.repo.FindActiveRecurringPaymentsWithAttemptDueBefore(billingwindow.DebitCutoff(now))
	if err := errors.Join(err1, err2, err3); err != nil {
		return fmt.Errorf("find the payments to refresh: %w", err)
	}

	seen := map[uuid.UUID]bool{}
	var rps []models.RecurringPayment
	for _, group := range [][]models.RecurringPayment{newCycles, retries, debits} {
		for _, rp := range group {
			if !seen[rp.ID] {
				seen[rp.ID] = true
				rps = append(rps, rp)
			}
		}
	}

	var mu sync.Mutex
	synced, unknown := 0, 0
	parallel.ForEach(rps, func(rp models.RecurringPayment) error {
		check := s.syncTokenStatus(&rp, nil)
		mu.Lock()
		defer mu.Unlock()
		switch check {
		case tokenSynced:
			synced++
		case tokenUnknown:
			unknown++
		}
		return nil
	}, name)

	fmt.Printf("[%s] checked %d payments about to be notified or debited: %d had their token status applied, %d could not be checked\n", name, len(rps), synced, unknown)
	if synced > 0 {
		// a webhook we missed (or have not received yet): worth knowing, nothing to fix by hand
		sentry.CaptureMessage(fmt.Sprintf("[recurring_payment] %d payments about to be billed had a paused / cancelled / expired token at Razorpay that we did not know about; their status was applied", synced))
	}
	return nil
}
