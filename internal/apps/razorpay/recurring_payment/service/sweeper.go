package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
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
//     cancels the token, like autopay does, keeping the flag until the token is confirmed dead.
//
// A payment the sweeper has rescheduled rollingbilling.SweeperMaxHealsWithoutProgress times without anything coming of it
// (metadata.sweeper_healed) is not rescheduled again for rollingbilling.SweeperHealMemory, only reported.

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

	// 0. stop rescheduling a payment whose earlier reschedules produced nothing (no new cycle, no new attempt): something about
	// it makes its billing fail every time, so it is only reported (see rollingbilling.SweeperMaxHealsWithoutProgress). Decided
	// from the database alone, before any Razorpay call: capped rows do not use up the run's examination budget, so they must
	// not cost gateway calls either.
	roundSoFar, err := s.repo.FindPaymentAttemptsByBillingCycle(bc.ID)
	if err != nil {
		return "", rollingbilling.SweepSkipped
	}
	progress := rollingbilling.HealProgress(bc.CycleNumber, len(roundSoFar))
	heals := rollingbilling.HealsWithoutProgress(rp.Metadata, progress, time.Now().UTC())
	if heals >= rollingbilling.SweeperMaxHealsWithoutProgress {
		fmt.Printf("[%s] recurring_payment %s was rescheduled %d times and still produced nothing: not rescheduling it again\n", name, rp.ID, heals)
		return "", rollingbilling.SweepCapped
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

	healed := func(kind rollingbilling.StaleKind) (rollingbilling.StaleKind, rollingbilling.SweepOutcome) {
		if err := s.repo.MergeRecurringPaymentMetadata(rp.ID, map[string]any{rollingbilling.SweeperMarkKey: rollingbilling.HealMark(progress, heals+1, time.Now())}); err != nil {
			fmt.Printf("[%s] cannot record that %s was rescheduled: %v\n", name, rp.ID, err)
		}
		return kind, rollingbilling.SweepHealed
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
		return healed(rollingbilling.StaleH2)
	}
	moved, err := s.repo.SetNextChargeAtIfStale(rp.ID, now, windowStart)
	if err != nil {
		return "", rollingbilling.SweepSkipped
	}
	if !moved {
		return "", rollingbilling.SweepMovedOn
	}
	if bc.Status != models.BillingCycleStatusPaid {
		return healed(rollingbilling.StaleH3)
	}
	return healed(rollingbilling.StaleH1)
}

// ==================== 2. cancel the Razorpay token of a payment we retired ====================

// maxCancelProblemsInAlert bounds how many tokens a cancellation alert names.
const maxCancelProblemsInAlert = 10

// cancelResult is what one night's work on one flagged token came to.
type cancelResult struct {
	outcome string // cancelCleared, cancelWaiting or cancelRejected
	detail  string // why it is not cleared: the token's status and / or Razorpay's error
}

const (
	cancelCleared  = "cleared"  // confirmed dead at Razorpay (or there is nothing to cancel): the flag is gone
	cancelWaiting  = "waiting"  // not confirmed dead yet (accepted, in progress, or a temporary failure): try again next run
	cancelRejected = "rejected" // Razorpay refused: a person must look
)

// CancelRetiredTokens cancels, at Razorpay, the tokens of recurring payments we retired ourselves (flagged
// metadata.gateway_cancel_pending). The flag is cleared only once the token is CONFIRMED dead (a fetch shows it cancelled,
// expired or rejected): an accepted cancel can still fail later at the customer's bank, and "already gone" answers have been
// wrong. Until then it is cancelled again each run. Sentry is told, with the token's status and Razorpay's error, about every
// refusal and about tokens still not dead rollingbilling.CancelStaleAfter after the first try (look at those in the Razorpay
// dashboard; once one is cancelled there, the next run confirms it and clears the flag).
func (s *recurringPaymentService) CancelRetiredTokens() error {
	name := "CancelRetiredTokens"
	rps, err := s.repo.FindRecurringPaymentsPendingTokenCancel(staleScheduleBatch)
	if err != nil {
		return fmt.Errorf("find recurring payments pending token cancellation: %w", err)
	}
	if len(rps) == 0 {
		return nil
	}
	now := time.Now().UTC()
	var mu sync.Mutex
	counts := map[string]int{}
	var problems []string
	parallel.ForEach(rps, func(rp models.RecurringPayment) error {
		res := s.cancelRetiredToken(rp)
		stale := false
		if res.outcome != cancelCleared {
			tried := map[string]any{rollingbilling.GatewayCancelLastTriedKey: now.Format(time.RFC3339)}
			if _, ok := rollingbilling.CancelFirstTried(rp.Metadata); !ok {
				tried[rollingbilling.GatewayCancelFirstTriedKey] = now.Format(time.RFC3339)
			}
			if err := s.repo.MergeRecurringPaymentMetadata(rp.ID, tried); err != nil {
				fmt.Printf("[%s] recurring_payment %s: cannot record the cancel try: %v\n", name, rp.ID, err)
			}
			_, stale = rollingbilling.CancelStale(rp.Metadata, now)
			fmt.Printf("[%s] recurring_payment %s: not cancelled (%s): %s\n", name, rp.ID, res.outcome, res.detail)
		}
		mu.Lock()
		defer mu.Unlock()
		counts[res.outcome]++
		if res.outcome == cancelRejected || stale {
			problems = append(problems, fmt.Sprintf("payment %s: %s", rp.ID, res.detail))
		}
		return nil
	}, name)

	msg := fmt.Sprintf("[recurring_payment] token cancellation: %d confirmed cancelled, %d waiting for the next run, %d rejected by Razorpay", counts[cancelCleared], counts[cancelWaiting], counts[cancelRejected])
	fmt.Println(msg)
	if len(problems) > 0 {
		sort.Strings(problems)
		if len(problems) > maxCancelProblemsInAlert {
			problems = append(problems[:maxCancelProblemsInAlert], fmt.Sprintf("and %d more", len(problems)-maxCancelProblemsInAlert))
		}
		sentry.CaptureMessage(msg + "; check these in the Razorpay dashboard (cancel by hand where it lets you): " + strings.Join(problems, " | "))
	}
	return nil
}

// deadTokenStatus reports a token status at which nothing is left to cancel.
func deadTokenStatus(status string) bool {
	switch strings.ToLower(status) {
	case "cancelled", "expired", "rejected":
		return true
	}
	return false
}

// cancelRetiredToken confirms or cancels one flagged token.
func (s *recurringPaymentService) cancelRetiredToken(rp models.RecurringPayment) cancelResult {
	if rp.TokenID == nil || *rp.TokenID == "" || rp.RazorpayCustomerID == nil || *rp.RazorpayCustomerID == "" {
		return s.clearCancelFlag(rp, "no token to cancel")
	}
	client, err := s.tokenClient(rp.AppName)
	if err != nil {
		return cancelResult{cancelWaiting, err.Error()}
	}
	status := func() (string, error) {
		tok, err := retryTokenCall(func() (*pkgrazorpay.Token, error) {
			waitForRateLimit(s.paymentLimiter)
			return client.FetchToken(context.Background(), *rp.RazorpayCustomerID, *rp.TokenID)
		})
		if err != nil {
			return "", err
		}
		return strings.ToLower(tok.Status), nil
	}

	before, fetchErr := status()
	if fetchErr == nil {
		if deadTokenStatus(before) {
			return s.clearCancelFlag(rp, "confirmed "+before+" at Razorpay")
		}
		if before == "cancellation_initiated" {
			return cancelResult{cancelWaiting, "Razorpay is still cancelling it (token status " + before + ")"}
		}
	}

	_, err = retryTokenCall(func() (string, error) {
		waitForRateLimit(s.paymentLimiter)
		return client.CancelToken(context.Background(), *rp.RazorpayCustomerID, *rp.TokenID)
	})
	if err != nil {
		switch {
		case fetchErr != nil && tokenAlreadyGone(err):
			// the token could not be read and Razorpay says there is nothing in a cancellable state. After a temporary read failure
			// that is not enough: keep the flag, without calling it a refusal, and let the next run read the token
			if transientTokenError(fetchErr) {
				return cancelResult{cancelWaiting, "Razorpay says there is nothing to cancel but the token could not be read just now"}
			}
			// Razorpay will not show us the token at all (a definite refusal, not an outage)
			return s.clearCancelFlag(rp, "already gone at Razorpay")
		case transientTokenError(err):
			return cancelResult{cancelWaiting, "cancel failed, temporary: " + err.Error()}
		default:
			return cancelResult{cancelRejected, fmt.Sprintf("token status %s, Razorpay refused the cancel: %v", knownStatus(before, fetchErr), err)}
		}
	}

	// accepted: clear only if Razorpay already shows it dead, else the next run looks again
	after, err := status()
	if err == nil && deadTokenStatus(after) {
		return s.clearCancelFlag(rp, "cancelled at Razorpay")
	}
	return cancelResult{cancelWaiting, "cancel accepted, token status " + knownStatus(after, err)}
}

func knownStatus(status string, fetchErr error) string {
	if fetchErr != nil {
		return "unknown (" + fetchErr.Error() + ")"
	}
	return status
}

func (s *recurringPaymentService) clearCancelFlag(rp models.RecurringPayment, why string) cancelResult {
	if err := s.repo.ClearGatewayCancelPending(rp.ID); err != nil {
		return cancelResult{cancelWaiting, fmt.Sprintf("%s, but the flag could not be cleared: %v", why, err)}
	}
	fmt.Printf("[CancelRetiredTokens] recurring_payment %s: %s\n", rp.ID, why)
	return cancelResult{outcome: cancelCleared}
}
