// Package service is the gateway-agnostic autopay core: schedules, state transitions, the call policy around gateway
// calls, the API operations, the billing crons and the webhook handler. It talks to gateways only through
// gateway.Gateway.
package service

import (
	"fmt"
	"strings"
	"time"

	"go-backend/internal/apps/autopay/models"
	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/tenureladder"

	"github.com/google/uuid"
)

// Per-attempt limits *(decided)*. They count tries of the SAME charge attempt and are separate from the 3 HTTP tries
// per gateway call and from the counted attempts per billing cycle (at most 9, fewer on a short plan: see RetryPolicy.MaxCountedAttempts).
const (
	// maxTemporaryRejectionsPerChargeAttempt: rejections that are only a timing problem (UPI blackout window).
	// The 2nd one fails the attempt and it counts.
	maxTemporaryRejectionsPerChargeAttempt = 2
	// maxGatewayUnavailableRetriesPerChargeAttempt: releases after a gateway-side failure. After 2 the attempt fails as
	// gateway_unavailable without counting toward the cycle's attempt limit.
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

// RetryPolicy is the retry ladder of a billing cycle. DefaultRetryPolicy holds today's numbers for INR; it is a
// struct so an app can override it later without touching the engine.
type RetryPolicy struct {
	// MaxCountedChargeAttemptsPerBillingCycle: the most attempts (including the first) a cycle gets before it fails and
	// the mandate expires. A cycle shorter than the ladder gets fewer (see MaxCountedAttempts).
	MaxCountedChargeAttemptsPerBillingCycle int
	// RetryIntervalDays: gap between retry attempts (T+3, T+6, T+9, ... from the cycle start).
	RetryIntervalDays int
	// LastRetryDaysBeforeCycleEnd: a retry is only made when it falls at most this many days before the cycle ends (the
	// next billing date), so a short plan is not retried right up to, or past, its own end.
	LastRetryDaysBeforeCycleEnd int
	// Amount ladder, in minor units (paise): every attempt after the first is DeductionPerRetry less than the
	// previous one, never below MinAttemptAmount. The same for every billing frequency.
	DeductionPerRetry int64 // Rs 100 less per attempt from attempt 2
	// MinAttemptAmount is the floor of the ladder and also the smallest max_debit_amount a recurring mandate may
	// be created with (a smaller maximum could not be retried without exceeding the mandate's limit).
	MinAttemptAmount int64 // Rs 99
}

// DefaultRetryPolicy is the unified autopay retry policy for INR (the old Razorpay stack keeps its own ladder).
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxCountedChargeAttemptsPerBillingCycle: 9,
		RetryIntervalDays:                       3,
		LastRetryDaysBeforeCycleEnd:             3,
		DeductionPerRetry:                       10000,
		MinAttemptAmount:                        9900,
	}
}

// MaxCountedAttempts is how many counted attempts (including the first) the cycle gets: the ladder's maximum, cut
// short so that the last retry is at most LastRetryDaysBeforeCycleEnd days before the cycle ends. A monthly plan (28
// days: last retry T+24, allowed up to T+25) and every longer plan get the full 9; a fortnightly plan (15 days, last
// retry allowed at T+12) gets 5 and a weekly plan (7 days, last retry allowed at T+4) gets 2. A cycle without an end
// gets the full maximum.
func (p RetryPolicy) MaxCountedAttempts(c *models.AutopayBillingCycle) int {
	maxAttempts := p.MaxCountedChargeAttemptsPerBillingCycle
	if c == nil || c.EndAt == nil {
		return maxAttempts
	}
	lastRetryAt := c.EndAt.AddDate(0, 0, -p.LastRetryDaysBeforeCycleEnd)
	for attempts := 1; attempts < maxAttempts; attempts++ {
		if p.NextRetryAt(c.StartAt, attempts).After(lastRetryAt) {
			return attempts // the retry that would follow these attempts is too close to the end
		}
	}
	return maxAttempts
}

// NextRetryAt is when the cycle's next charge attempt is due after countedAttempts counted attempts:
// T+3, T+6, T+9, ... days from the cycle start.
func (p RetryPolicy) NextRetryAt(cycleStart time.Time, countedAttempts int) time.Time {
	return cycleStart.AddDate(0, 0, countedAttempts*p.RetryIntervalDays).UTC()
}

// AttemptAmount returns the amount to charge for the given counted attempt number (minor units), for every billing
// frequency: attempt 1 is maxAmount, then Rs 100 less per attempt, never below Rs 99 (max(99, previous - 100)).
// Mandates are created with maxAmount >= MinAttemptAmount, so the result never exceeds maxAmount.
func (p RetryPolicy) AttemptAmount(maxAmount int64, attemptNumber int) int64 {
	if attemptNumber <= 1 {
		return maxAmount
	}
	amount := maxAmount - int64(attemptNumber-1)*p.DeductionPerRetry
	if amount < p.MinAttemptAmount {
		return min(maxAmount, p.MinAttemptAmount) // min() only guards rows created before the minimum existed
	}
	return amount
}

// DaysPerMonth is how long a billing "month" is in autopay: every plan is measured in whole days, so a billing date
// never jumps because a month is short (Jan 31 + 1 month is never Mar 3). The cadence is a fixed number of days, so the
// weekday and time of day stay the same while the day of the month moves earlier by 2-3 days per monthly cycle.
// Autopay mandates are on-demand: the gateways only
// see the mandate's expiry (mandateTenureYears), never our schedule, so nothing outside this system depends on calendar
// months. A monthly plan bills every 28 days, a yearly one every 12 x 28 = 336.
const DaysPerMonth = 28

// AddBillingMonths returns t plus n billing months (n x DaysPerMonth days), in UTC.
func AddBillingMonths(t time.Time, n int) time.Time {
	return t.AddDate(0, 0, n*DaysPerMonth).UTC()
}

// billingDays is the single source of the billing frequencies: the length of one billing cycle, in days (the table's
// CHECK constraint admits the same ones). NextChargeDueAt and ShortenedTenureDays both read it.
var billingDays = map[string]int{
	"weekly":      7,
	"fortnightly": 15,
	"monthly":     DaysPerMonth,
	"quarterly":   3 * DaysPerMonth,
	"half_yearly": 6 * DaysPerMonth,
	"yearly":      12 * DaysPerMonth,
}

// NextChargeDueAt is the next billing date after base for a billing frequency. Unknown frequencies are an error
// (the table's CHECK constraint only admits the real intervals).
func NextChargeDueAt(frequency string, base time.Time) (time.Time, error) {
	days, ok := billingDays[frequency]
	if !ok {
		return time.Time{}, fmt.Errorf("unknown billing frequency %q", frequency)
	}
	return base.AddDate(0, 0, days).UTC(), nil
}

// ShortenedTenureDays is the tenure, in days, of a paid cycle that only succeeded on a retry, and whether it is shorter
// than the plan's full length. attemptNumber is the counted attempt that succeeded and countsTowardAttemptLimit says
// whether that attempt counted (a gateway_unavailable replacement never shortens a cycle). Only plans longer than one
// billing month (quarterly, half_yearly, yearly) are shortened: a monthly plan, and any plan shorter than a month,
// always keeps its full duration whatever the attempt and whatever amount was debited. The tenure is the shared
// tenureladder.Months ladder in billing months, capped at the plan's own length: a retry never makes a cycle longer than
// the plan (a quarterly plan that succeeded on attempt 2 keeps its 3 months), and attempt 1 is always the full plan.
func ShortenedTenureDays(frequency string, attemptNumber int, countsTowardAttemptLimit bool) (days int, shortened bool) {
	planDays, ok := billingDays[frequency]
	if !countsTowardAttemptLimit || !ok || planDays <= DaysPerMonth {
		return 0, false
	}
	days = tenureladder.Months(attemptNumber) * DaysPerMonth
	return days, days < planDays
}

// ==================== Identifiers ====================
//
// "merchant_*" ids are issued by us and sent to the gateway; they must be unique and gateway-safe
// (letters, digits, underscore).

// NewMerchantAutopayID is the id of a new autopay_mandates row as the gateway knows it.
func NewMerchantAutopayID() string { return "ap_" + compactUUID(uuid.New()) }

// MerchantPaymentIDFor is the id of a charge attempt. replacement is how many earlier NON-counted (gateway
// unavailable) attempts of the same number the cycle already has, so a replacement attempt that reuses its number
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
