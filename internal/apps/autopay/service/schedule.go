// Package service is the gateway-agnostic autopay core: schedules, state transitions, the call policy around gateway
// calls, the API operations, the billing crons and the webhook handler. It talks to gateways only through
// gateway.Gateway.
package service

import (
	"fmt"
	"strings"
	"time"

	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/rollingbilling"

	"github.com/google/uuid"
)

// Per-attempt limits *(decided)*. They count tries of the SAME charge attempt and are separate from the 3 HTTP tries
// per gateway call and from the counted attempts of a billing round (they end with a success or with the second consecutive
// failure at the Rs 99 floor: see rollingbilling.IsTerminalFailure).
const (
	// maxTemporaryRejectionsPerChargeAttempt: rejections that are only a timing problem (UPI blackout window).
	// The 2nd one fails the attempt.
	maxTemporaryRejectionsPerChargeAttempt = 2
	// maxGatewayUnavailableRetriesPerChargeAttempt: releases after a gateway-side failure. After 2 the attempt fails as
	// gateway_unavailable. (Whether either failure counts toward the ladder is rollingbilling.FailureCounts' call.)
	maxGatewayUnavailableRetriesPerChargeAttempt = 2
	// maxPreDebitNotificationSendAttempts: the first send plus one re-send by the next sync run.
	maxPreDebitNotificationSendAttempts = 2

	// notificationOutcomeTimeout: a notification that was sent but never reported delivered or failed within this long
	// will not be (the debit is due within ~26h of the send): the attempt fails into the retry ladder instead of
	// blocking its cycle forever.
	notificationOutcomeTimeout = 48 * time.Hour
	// debitPendingAlertAfter: a submitted debit still pending at the gateway this long needs a human (money may move).
	debitPendingAlertAfter = 72 * time.Hour

	// authorizationSyncWindow: how far back the sync run looks for mandates still awaiting authorization. Long enough
	// that a few missed nights still end with the stale mandate being closed instead of lingering for ever.
	authorizationSyncWindow = 30 * 24 * time.Hour

	// minNotificationAgeBeforeDebit is the least age of a delivered notification before a debit (26h: above the 24h
	// the gateways require). Defined once in billingwindow.
	minNotificationAgeBeforeDebit = billingwindow.Min
	// minAuthorizationLeadTime: start_at must be at least this far out so the notify cron's window catches cycle 1.
	minAuthorizationLeadTime = billingwindow.MinAuthLead

	// mandateTenureYears is how long a recurring mandate lives after start_at; it is sent to every gateway as the
	// mandate's expiry. Official docs: Razorpay token.expire_at default 10 years, max 30; PhonePe expireAt max 30
	// years; Cashfree subscription_expiry_time states no maximum.
	mandateTenureYears = 10
)

// The billing policy (round ladder, 7-day / 3-day gaps, access days, the two-failures-at-Rs-99 rule) lives in
// internal/common/rollingbilling, shared with the old Razorpay stack. This file keeps only what is autopay's own.

// MinAttemptAmount is the smallest max_debit_amount a recurring mandate may be created with: the floor of the ladder
// (a smaller maximum could not be retried without exceeding the mandate's limit).
const MinAttemptAmount = rollingbilling.FloorAmount

// PlanEnd is the end of a plan that starts at start: the access end of a one-time payment, and the check that a billing
// frequency is one we know. Unknown frequencies are an error (the table's CHECK constraint only admits the real ones;
// the old stack's "as_presented" is not accepted here).
func PlanEnd(frequency string, start time.Time) (time.Time, error) {
	days, ok := rollingbilling.PlanDays(frequency)
	if !ok {
		return time.Time{}, fmt.Errorf("unknown billing frequency %q", frequency)
	}
	return start.AddDate(0, 0, days).UTC(), nil
}

// ==================== Identifiers ====================
//
// "merchant_*" ids are issued by us and sent to the gateway; they must be unique and gateway-safe
// (letters, digits, underscore).

// NewMerchantAutopayID is the id of a new autopay_mandates row as the gateway knows it.
func NewMerchantAutopayID() string { return "ap_" + compactUUID(uuid.New()) }

// MerchantPaymentIDFor is the id of a charge attempt. replacement is how many earlier NON-counted (written-off
// temporary failure) attempts of the same number the cycle already has, so a replacement attempt that reuses its number
// still gets a unique id.
func MerchantPaymentIDFor(billingCycleID uuid.UUID, attemptNumber, replacement int) string {
	id := fmt.Sprintf("pay_%s_a%d", compactUUID(billingCycleID), attemptNumber)
	if replacement > 0 {
		id += fmt.Sprintf("_r%d", replacement)
	}
	return id
}

// AuthorizationMerchantPaymentID is the placeholder id of the cycle-0 (authorization) attempt.
func AuthorizationMerchantPaymentID(autopayMandateID uuid.UUID) string {
	return "auth_" + compactUUID(autopayMandateID)
}

// PreDebitNotificationIDFor is the id (and idempotency key) of the n-th notification send of an attempt.
func PreDebitNotificationIDFor(merchantPaymentID string, n int) string {
	return fmt.Sprintf("%s_n%d", merchantPaymentID, n)
}

// DebitExecutionIDFor is the id (and idempotency key) of the n-th debit submission of an attempt.
func DebitExecutionIDFor(merchantPaymentID string, n int) string {
	return fmt.Sprintf("%s_e%d", merchantPaymentID, n)
}

func compactUUID(id uuid.UUID) string { return strings.ReplaceAll(id.String(), "-", "") }
