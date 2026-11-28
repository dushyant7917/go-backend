package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/parallel"
	"go-backend/internal/common/rollingbilling"
	pkgrazorpay "go-backend/pkg/razorpay"

	"github.com/getsentry/sentry-go"
	"github.com/google/uuid"
)

// Two steps of every reconcile_payments run (12:55 AM IST, before the retry / new-cycle notice crons, and 5:20 AM IST, after
// them: a payment healed then is noticed the following night). Both are idempotent and bounded, so running twice is harmless:
//
//  1. HealStaleSchedules: the stale-schedule sweeper. The notice crons only select a payment whose date lies in
//     [tonight's charge run - 48h, tomorrow's charge run] (billingwindow.Bounds), so a payment whose date is NULL or older
//     than that (a cron outage of more than two nights, a gateway outage, a bug, a bad data fix) would silently stop billing
//     for ever. The sweeper puts it back on schedule:
//
//     H1  latest cycle paid, next_charge_at NULL / stale                       -> next_charge_at = now
//     H2  latest cycle pending, no live attempt, next_attempt_at NULL / stale   -> next_attempt_at = now
//     H3  latest cycle failed/skipped/cancelled on a still ACTIVE payment       -> next_charge_at = now (a fresh round starts)
//
//     It runs AFTER the normal reconciliation of pending attempts and refreshes the real state from Razorpay first (a stale
//     date can simply mean a missed webhook, and charging again would double-charge): the token (a paused / cancelled /
//     expired token is applied locally, see syncTokenStatus, and NOT healed) and, for H2/H3, the latest attempt's order (a
//     payment that was captured is applied instead of charged again). A Razorpay error, or a token status we do not act on,
//     skips the payment for the night and is reported to Sentry. The cap (staleScheduleBatch per run, oldest first; Sentry is
//     told the backlog) is on payments HEALED, because healing is what creates debits: a bug or an outage can never become a
//     same-night mass debit, while checking status is not limited and rows that cannot be healed never use up its slots
//     (rollingbilling.Sweep). Payments past their own end_at (the token expired) are expired, not rescheduled.
//
//  0. RefreshTokenStatuses (token_status.go) runs before the sweeper: it syncs the token status of the payments the notice and
//     charge crons are about to process.
//
//  2. CancelRetiredTokens: a recurring payment we retired ourselves (the ladder ran out) still has a live Razorpay token,
//     which bills the gateway's maintenance fee. failCycleAndExpire flags it (metadata.gateway_cancel_pending) and this step
//     cancels the token, like autopay does.

// staleScheduleBatch is the most payments healed (or tokens cancelled) per run (a variable so tests can lower it).
var staleScheduleBatch = rollingbilling.SweeperBatchSize

// closedCycleSettleTime: a cycle closed more recently than this is a transition in progress, not a stuck payment.
const closedCycleSettleTime = rollingbilling.SweeperSettleTime

// tokenCallRetryDelays are the waits between the (at most 3) tries of one Razorpay token call (a variable for tests).
var tokenCallRetryDelays = []time.Duration{time.Second, 3 * time.Second}

// retryTokenCall runs fn up to 1+len(tokenCallRetryDelays) times while the error looks transient (rate limit, Razorpay
// 5xx, "concurrent request in progress", or a network error).
func retryTokenCall[T any](fn func() (T, error)) (T, error) {
	var zero T
	var last error
	for i := 0; ; i++ {
		v, err := fn()
		if err == nil {
			return v, nil
		}
		last = err
		if !transientTokenError(err) || i >= len(tokenCallRetryDelays) {
			return zero, last
		}
		time.Sleep(tokenCallRetryDelays[i])
	}
}

func transientTokenError(err error) bool {
	apiErr, ok := pkgrazorpay.AsAPIError(err)
	if !ok {
		return true // a transport error: nothing came back from Razorpay
	}
	return apiErr.IsRetryable() || apiErr.IsConcurrentRequest()
}

// tokenAlreadyGone recognizes Razorpay's answer to cancelling a token that is not in a cancellable state (already
// cancelled, rejected, expired): the token is dead either way, so the caller treats it as done.
func tokenAlreadyGone(err error) bool {
	apiErr, ok := pkgrazorpay.AsAPIError(err)
	return ok && apiErr.IsInvalidMandateState()
}

func (s *recurringPaymentService) tokenClient(appName string) (pkgrazorpay.Client, error) {
	config, err := s.getConfig(appName)
	if err != nil {
		return nil, fmt.Errorf("find config for %s: %w", appName, err)
	}
	return s.newTokenClient(pkgrazorpay.Credentials{KeyID: config.RazorpayKeyID, KeySecret: config.RazorpayKeySecret}), nil
}

// ==================== 1. stale-schedule sweeper ====================

// HealStaleSchedules is the nightly stale-schedule sweeper (see the file comment).
func (s *recurringPaymentService) HealStaleSchedules() error {
	name := "HealStaleSchedules"
	now := time.Now().UTC()
	windowStart, _ := billingwindow.Bounds(now)

	// payments whose token expired by itself
	if past, err := s.repo.FindActiveRecurringPaymentsPastEnd(now, staleScheduleBatch); err != nil {
		fmt.Printf("[%s] cannot list payments past their end: %v\n", name, err)
	} else if len(past) > 0 {
		parallel.ForEach(past, s.expirePastEnd, name)
		fmt.Printf("[%s] expired %d active recurring payments past their end_at\n", name, len(past))
	}

	settledBefore := now.Add(-closedCycleSettleTime)
	rep, err := rollingbilling.Sweep(staleScheduleBatch,
		func(limit int, excluding []uuid.UUID) ([]models.RecurringPayment, error) {
			return s.repo.FindStaleRecurringPayments(windowStart, settledBefore, now, limit, excluding)
		},
		func(rp models.RecurringPayment) uuid.UUID { return rp.ID },
		func(rp models.RecurringPayment) (rollingbilling.StaleKind, rollingbilling.SweepOutcome) {
			return s.healStaleSchedule(rp, windowStart)
		},
		name)
	if rep.NeedsAlert() {
		msg := rep.Message("[recurring_payment]", staleScheduleBatch)
		fmt.Println(msg)
		sentry.CaptureMessage(msg)
	}
	if err != nil {
		return fmt.Errorf("find stale recurring payments: %w", err)
	}
	return nil
}

// expirePastEnd expires an active payment whose token has expired by itself (no token cancellation needed).
func (s *recurringPaymentService) expirePastEnd(rp models.RecurringPayment) error {
	bc, err := s.repo.FindLatestBillingCycleByRecurringPayment(rp.ID)
	if err != nil {
		bc = nil
	}
	_, err = s.applyTokenEnded(&rp, bc, models.RecurringPaymentStatusExpired)
	return err
}

// applyTokenEnded records locally that the token is gone: the payment takes the status, stops being scheduled, and its
// pending cycle is closed so it stops counting as an open round (the same effect as the token.cancelled webhook). The sweeper holds its copy of the payment across slow, rate-limited Razorpay calls, so this writes ONLY the columns it changes
// and only while the payment / cycle are still live (a full save of the stale copy could undo a payment that was recorded
// meanwhile). It reports whether it changed anything: false means a webhook (or another run) had already ended the payment.
func (s *recurringPaymentService) applyTokenEnded(rp *models.RecurringPayment, bc *models.BillingCycle, status models.RecurringPaymentStatus) (bool, error) {
	cycleStatus := models.BillingCycleStatusFailed
	if status == models.RecurringPaymentStatusCancelled {
		cycleStatus = models.BillingCycleStatusCancelled
	}
	changed := false
	tx := s.repo.BeginTransaction()
	if bc != nil {
		closed, err := s.repo.CloseBillingCycleIfPending(tx, bc.ID, cycleStatus)
		if err != nil {
			s.repo.RollbackTransaction(tx)
			return false, fmt.Errorf("close the pending cycle: %w", err)
		}
		changed = changed || closed
	}
	ended, err := s.repo.EndRecurringPaymentIfLive(tx, rp.ID, status)
	if err != nil {
		s.repo.RollbackTransaction(tx)
		return false, fmt.Errorf("end the recurring payment: %w", err)
	}
	changed = changed || ended
	if err := s.repo.CommitTransaction(tx); err != nil {
		return false, err
	}
	return changed, nil
}

// healStaleSchedule heals one payment; it reports what was wrong and what the sweeper did (see rollingbilling.SweepOutcome).
func (s *recurringPaymentService) healStaleSchedule(rp models.RecurringPayment, windowStart time.Time) (rollingbilling.StaleKind, rollingbilling.SweepOutcome) {
	name := "HealStaleSchedules"
	bc, err := s.repo.FindLatestBillingCycleByRecurringPayment(rp.ID)
	if err != nil || bc == nil || rp.TokenID == nil || rp.RazorpayCustomerID == nil {
		return "", rollingbilling.SweepSkipped
	}

	// 1. the token: a stale schedule can simply be a webhook we missed, so ask Razorpay. A paused / cancelled / expired token is
	// applied locally and NOT healed; one we cannot check, or whose status we do not act on, is skipped (and alerted on)
	switch s.syncTokenStatus(&rp, bc) {
	case tokenSynced:
		return "", rollingbilling.SweepSynced
	case tokenMovedOn:
		return "", rollingbilling.SweepMovedOn
	case tokenUnknown:
		return "", rollingbilling.SweepSkipped
	}

	// 2. an open or failed round: Razorpay may know a payment we missed
	if bc.CycleNumber >= 1 && bc.Status != models.BillingCycleStatusPaid {
		// the calls above can have taken minutes (shared rate limiter): work on a fresh copy, and leave the payment alone if it
		// moved on meanwhile (a webhook recorded a payment, the notice cron started a round)
		freshRP, err := s.repo.FindRecurringPaymentByID(rp.ID)
		if err != nil {
			return "", rollingbilling.SweepSkipped
		}
		if freshRP.Status != models.RecurringPaymentStatusActive {
			return "", rollingbilling.SweepMovedOn
		}
		freshBC, err := s.repo.FindLatestBillingCycleByRecurringPayment(rp.ID)
		if err != nil {
			return "", rollingbilling.SweepSkipped
		}
		if freshBC.ID != bc.ID || freshBC.Status != bc.Status {
			return "", rollingbilling.SweepMovedOn
		}
		rp, bc = *freshRP, freshBC
		attempts, err := s.repo.FindPaymentAttemptsByBillingCycle(bc.ID)
		if err != nil {
			return "", rollingbilling.SweepSkipped
		}
		if n := len(attempts); n > 0 && attempts[n-1].RazorpayOrderID != nil && *attempts[n-1].RazorpayOrderID != "" {
			pa := attempts[n-1]
			config, err := s.getConfig(rp.AppName)
			if err != nil {
				return "", rollingbilling.SweepSkipped
			}
			was := pa.Status
			if err := s.reconcileFromOrderID(s.getRazorpayClient(config), &pa, bc, &rp); err != nil {
				fmt.Printf("[%s] cannot check the order of %s with Razorpay, skipping tonight: %v\n", name, rp.ID, err)
				return "", rollingbilling.SweepSkipped
			}
			if pa.Status == models.PaymentAttemptStatusCaptured && was != models.PaymentAttemptStatusCaptured {
				// the payment went through: settle the round instead of charging again
				if err := s.saveRecordsInTransaction(&pa, bc, &rp); err != nil {
					fmt.Printf("[%s] cannot save the settled round of %s: %v\n", name, rp.ID, err)
					return "", rollingbilling.SweepSkipped
				}
				return "", rollingbilling.SweepSynced
			}
		}
	}

	// 3. heal with an atomic "only while still stale" update, so a webhook or cron that moved it in the meantime wins
	now := time.Now().UTC()
	if bc.Status == models.BillingCycleStatusPending {
		moved, err := s.repo.SetCycleNextAttemptAtIfStale(bc.ID, now, windowStart)
		if err != nil {
			return "", rollingbilling.SweepSkipped
		}
		if !moved { // a webhook or cron moved it first
			return "", rollingbilling.SweepMovedOn
		}
		return rollingbilling.StaleH2, rollingbilling.SweepHealed
	}
	moved, err := s.repo.SetNextChargeAtIfStale(rp.ID, now, windowStart)
	if err != nil {
		return "", rollingbilling.SweepSkipped
	}
	if !moved {
		return "", rollingbilling.SweepMovedOn
	}
	if bc.Status != models.BillingCycleStatusPaid {
		return rollingbilling.StaleH3, rollingbilling.SweepHealed
	}
	return rollingbilling.StaleH1, rollingbilling.SweepHealed
}

// ==================== 2. cancel the Razorpay token of a payment we retired ====================

// CancelRetiredTokens cancels, at Razorpay, the tokens of recurring payments we retired ourselves (flagged
// metadata.gateway_cancel_pending). Success, "already cancelled / rejected / expired" and a payment with no token to
// cancel clear the flag; a transient failure keeps it for the next night; a definite rejection keeps it and alerts Sentry
// (cancel it by hand in the Razorpay dashboard: the next run then finds it already gone and clears the flag).
func (s *recurringPaymentService) CancelRetiredTokens() error {
	name := "CancelRetiredTokens"
	rps, err := s.repo.FindRecurringPaymentsPendingTokenCancel(staleScheduleBatch)
	if err != nil {
		return fmt.Errorf("find recurring payments pending token cancellation: %w", err)
	}
	if len(rps) == 0 {
		return nil
	}
	var mu sync.Mutex
	cancelled, kept, rejected := 0, 0, 0
	parallel.ForEach(rps, func(rp models.RecurringPayment) error {
		outcome := s.cancelRetiredToken(rp)
		mu.Lock()
		defer mu.Unlock()
		switch outcome {
		case "cleared":
			cancelled++
		case "rejected":
			rejected++
		default:
			kept++
		}
		return nil
	}, name)
	msg := fmt.Sprintf("[recurring_payment] token cancellation: %d cleared, %d kept for the next run, %d rejected by Razorpay", cancelled, kept, rejected)
	fmt.Println(msg)
	if rejected > 0 {
		sentry.CaptureMessage(msg + ": cancel those tokens by hand in the Razorpay dashboard")
	}
	return nil
}

// cancelRetiredToken returns "cleared", "kept" (try again tomorrow) or "rejected" (Razorpay refused: a human must look).
func (s *recurringPaymentService) cancelRetiredToken(rp models.RecurringPayment) string {
	name := "CancelRetiredTokens"
	if rp.TokenID == nil || *rp.TokenID == "" || rp.RazorpayCustomerID == nil || *rp.RazorpayCustomerID == "" {
		return s.clearCancelFlag(rp, "no token to cancel")
	}
	client, err := s.tokenClient(rp.AppName)
	if err != nil {
		fmt.Printf("[%s] %v\n", name, err)
		return "kept"
	}
	_, err = retryTokenCall(func() (string, error) {
		waitForRateLimit(s.paymentLimiter)
		return client.CancelToken(context.Background(), *rp.RazorpayCustomerID, *rp.TokenID)
	})
	switch {
	case err == nil:
		return s.clearCancelFlag(rp, "cancelled at Razorpay")
	case tokenAlreadyGone(err):
		return s.clearCancelFlag(rp, "already gone at Razorpay")
	case transientTokenError(err):
		fmt.Printf("[%s] recurring_payment %s: cancel failed, will retry tomorrow: %v\n", name, rp.ID, err)
		return "kept"
	default:
		fmt.Printf("[%s] recurring_payment %s: Razorpay refused to cancel the token: %v\n", name, rp.ID, err)
		return "rejected"
	}
}

func (s *recurringPaymentService) clearCancelFlag(rp models.RecurringPayment, why string) string {
	if err := s.repo.ClearGatewayCancelPending(rp.ID); err != nil {
		fmt.Printf("[CancelRetiredTokens] recurring_payment %s: %s, but the flag could not be cleared: %v\n", rp.ID, why, err)
		return "kept"
	}
	fmt.Printf("[CancelRetiredTokens] recurring_payment %s: %s\n", rp.ID, why)
	return "cleared"
}
