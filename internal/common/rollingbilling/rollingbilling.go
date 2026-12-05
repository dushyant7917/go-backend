// Package rollingbilling holds the one billing policy shared by the old Razorpay recurring system and the unified
// autopay system, so the two cannot drift apart. Change the numbers here, nowhere else.
//
// The policy, for every billing frequency:
//   - A mandate is billed in rounds. A round starts at max_amount and, after each failed attempt that counts, retries
//     RetryIntervalDays later at max(FloorAmount, previous amount - deductionPerRetry).
//   - A failure saying a smaller amount might succeed (too little money, over a bank's amount limit)
//     always counts. Any other failure is treated as temporary: it is written off (retried at the same amount) up to
//     MaxUncountedAttemptsPerRound times a round, and counts after that (FailureCounts).
//   - A round ends with a success (the next round starts SuccessIntervalDays later, again at max_amount) or with the
//     second consecutive failed attempt at FloorAmount or less (the mandate is then retired).
//   - Every success extends how long the user can use the app by PlanDays(frequency) x amount charged / max_amount whole
//     days (at least one), added to whatever access is left (see ExtendAccess).
//   - A user has access while access_valid_until is in the future, or, for an ACTIVE recurring mandate, for up to
//     ActiveMandateAccessWindow past it (the retry rounds in between).
package rollingbilling

import (
	"strings"
	"time"

	"go-backend/internal/common/billingwindow"
)

const (
	// SuccessIntervalDays is the gap between a successful debit and the next round's first attempt.
	SuccessIntervalDays = 7
	// RetryIntervalDays is the gap between the attempts of one round (T+3, T+6, ... from the round's start).
	RetryIntervalDays = 3

	// deductionPerRetry is how much less (minor units, paise) every attempt after the first is than the previous one.
	deductionPerRetry int64 = 10000 // Rs 100
	// FloorAmount is the lowest attempt amount (Rs 99) and also the smallest max_amount a mandate may be created with
	// (a smaller maximum could not be retried without exceeding the mandate's limit).
	FloorAmount int64 = 9900
	// terminalFloorFailures is how many failed counted attempts at FloorAmount or less end the round for good.
	terminalFloorFailures = 2

	// GatewayCancelPendingKey is the metadata key (set to true) on a mandate we retired ourselves while the gateway's mandate
	// may still be live: the nightly run cancels it at the gateway and clears the flag. Used by both billing stacks.
	GatewayCancelPendingKey = "gateway_cancel_pending"

	// GatewayCancelFirstTriedKey is the metadata key (RFC3339) of when the nightly run first tried to cancel a flagged mandate and
	// could not confirm it dead; it is removed together with the flag.
	GatewayCancelFirstTriedKey = "gateway_cancel_first_tried_at"
	// GatewayCancelLastTriedKey is the metadata key (RFC3339) of the latest such try. The old stack takes the flagged tokens least
	// recently tried first, so ones that stay flagged cannot crowd newly retired ones out of a run.
	GatewayCancelLastTriedKey = "gateway_cancel_last_tried_at"
	// CancelStaleAfter is how long after that first try a mandate that is still not confirmed cancelled is reported to a person.
	CancelStaleAfter = 48 * time.Hour

	// SweeperMarkKey is the metadata key under which the stale-schedule sweeper remembers what it last rescheduled (see HealMark).
	SweeperMarkKey = "sweeper_healed"
	// SweeperMaxHealsWithoutProgress is how many times the sweeper reschedules a row that then produces nothing (no new billing
	// cycle, no new attempt) before it stops and only reports it: something about that row makes its billing fail every time.
	SweeperMaxHealsWithoutProgress = 3
	// SweeperHealMemory is how long those reschedules are remembered, counted from the last one. After it the row gets another
	// SweeperMaxHealsWithoutProgress tries: a row that failed only because of an outage (a cron, the gateway or a config down for
	// a week) must come back by itself, while one that is really broken is retried a few times a fortnight and reported.
	SweeperHealMemory = 14 * 24 * time.Hour

	// MaxUncountedAttemptsPerRound is how many failed attempts of one round may be written off as temporary (every failure
	// that does not say a smaller amount might succeed, see FailureCounts). After this many the next failure counts like any other, so an
	// error that never clears cannot keep a round retrying every night for ever.
	MaxUncountedAttemptsPerRound = 3

	// OldStackAccessGrace is the slack the subscription-status check keeps past access_valid_until in the OLD Razorpay stack
	// (autopay has none). Its cycle 0 (the trial, or the first paid period) deliberately ends this long BEFORE the first billing
	// date (createAuthorizationDBRecords), so the access it grants, which is that end, would be a day short of what the
	// customer paid for.
	OldStackAccessGrace = 24 * time.Hour

	// ActiveMandateAccessWindow is how long past access_valid_until a user whose recurring mandate is still ACTIVE keeps access
	// (the subscription-status check, both stacks). An active mandate is one we are still charging, and between two paid
	// periods it is in a retry round that lasts at most about 27 days (a yearly Rs 899 mandate: 10 attempts, 3 days apart), plus up
	// to 2 nights before the first attempt is debited, the day the old stack's cycle 0 ends before its first billing date and
	// about 2 days for each written-off retry (MaxUncountedAttemptsPerRound); the ladder then retires the mandate. 35 days only
	// just covers that. Beyond this window a mandate that is "active" but no longer charging (a stuck row, a missed webhook) stops giving
	// access. A cancelled, expired or paused mandate, and a one-time purchase, get no such window.
	ActiveMandateAccessWindow = 35 * 24 * time.Hour

	// SweeperBatchSize is the most mandates one night's stale-schedule sweeper heals (or tokens it cancels) per run; the rest
	// wait for the next night, so a bug or an outage can never become a same-night mass debit.
	SweeperBatchSize = 300
	// SweeperExamineFactor times the batch size is the most stale candidates one sweeper run looks at (healed, synced or
	// skipped): a limit on the work, not on the debits (that is SweeperBatchSize), so a run in which every gateway check fails
	// still ends.
	SweeperExamineFactor = 3
	// SweeperSettleTime is how long a cycle must have been closed before the sweeper treats its mandate as stuck (a cycle
	// closed more recently is a transition in progress).
	SweeperSettleTime = time.Hour

	// daysPerMonth is how long a billing "month" is: every plan is measured in whole days, so a date never jumps because a
	// month is short. A monthly plan is 28 days, a yearly one 12 x 28 = 336.
	daysPerMonth = 28
)

// lowerAmountReasons are the parts of a failure's code or text (lower case) saying that a smaller amount might succeed:
//   - "insufficient": too little money. Every such wording on record has it (Razorpay "Insufficient balance in your
//     account" and "... due to insufficient funds", Cashfree "... INSUFFICIENT FUNDS IN CUSTOMER (REMITTER) ACCOUNT",
//     PhonePe the code INSUFFICIENT_BALANCE);
//   - the amount is over a bank's limit: Razorpay "Payment amount exceeds your bank's limit. Please try with a lower
//     amount...", Cashfree "... Per Transaction Limit Exceeded As Set By Remitting Member". (Limits on the number of
//     transactions or PIN attempts are not meant: a smaller amount does not help with those.)
var lowerAmountReasons = []string{"insufficient", "payment amount exceeds", "per transaction limit exceeded"}

// FailureCounts says whether a failed attempt of an open round counts, i.e. moves the next one down the amount ladder and
// toward the end of the mandate; failure is the failure's code and text, writtenOff how many attempts of the round have been
// written off so far. The one rule of both stacks: a failure that says a smaller amount might succeed counts straight away;
// any other is treated as temporary and counts only once the round has used up MaxUncountedAttemptsPerRound.
func FailureCounts(failure string, writtenOff int) bool {
	return callsForLowerAmount(failure) || writtenOff >= MaxUncountedAttemptsPerRound
}

// callsForLowerAmount reports whether a failure's code or text says that a smaller amount might succeed (lowerAmountReasons).
func callsForLowerAmount(failure string) bool {
	failure = strings.ToLower(failure)
	for _, r := range lowerAmountReasons {
		if strings.Contains(failure, r) {
			return true
		}
	}
	return false
}

// planDays is the length of one plan, in days, per billing frequency. The old stack's "as_presented" (and anything
// unknown to it) is a monthly plan, which is what its code always defaulted to.
var planDays = map[string]int{
	"weekly":      7,
	"fortnightly": 15,
	"monthly":     daysPerMonth,
	"quarterly":   3 * daysPerMonth,
	"half_yearly": 6 * daysPerMonth,
	"yearly":      12 * daysPerMonth,
}

// PlanDays returns the length of a plan in days. ok is false for a frequency this package does not know; use
// planDaysOrMonthly where the legacy default (monthly) is wanted.
func PlanDays(frequency string) (days int, ok bool) {
	days, ok = planDays[frequency]
	return days, ok
}

// planDaysOrMonthly is PlanDays with the old Razorpay stack's default: "as_presented" and unknown frequencies are monthly.
func planDaysOrMonthly(frequency string) int {
	if days, ok := planDays[frequency]; ok {
		return days
	}
	return daysPerMonth
}

// AttemptAmount returns the amount to charge for the given counted attempt number of a round (minor units): attempt 1 is
// maxAmount, then deductionPerRetry less per attempt, never below FloorAmount. A maxAmount below the floor (rows created
// before the minimum existed) is never exceeded.
func AttemptAmount(maxAmount int64, attemptNumber int) int64 {
	if attemptNumber <= 1 {
		return maxAmount
	}
	amount := maxAmount - int64(attemptNumber-1)*deductionPerRetry
	if amount < FloorAmount {
		return min(maxAmount, FloorAmount)
	}
	return amount
}

// isFloorAmount reports whether an attempt amount is at the floor (or, for a mandate whose maximum is below the floor,
// at its maximum).
func isFloorAmount(amount int64) bool { return amount <= FloorAmount }

// IsTerminalFailure reports whether the failed counted attempts of a round end the mandate: at least
// terminalFloorFailures of them were for FloorAmount or less. It looks at the stored amounts, not at attempt numbers, so a
// round that began on an older ladder (the old Razorpay stack stepped down by other amounts) still gets its floor attempts
// before it ends. Success resets a round, so "consecutive" always means within one round.
func IsTerminalFailure(failedCountedAmounts []int64) bool {
	n := 0
	for _, a := range failedCountedAmounts {
		if isFloorAmount(a) {
			n++
		}
	}
	return n >= terminalFloorFailures
}

// AttemptAmountsThrough returns the amounts of counted attempts 1..attemptNumber of a round that follows AttemptAmount.
// It is the list of failed amounts when every attempt up to attemptNumber failed, which is what autopay (whose attempts
// always follow AttemptAmount) feeds to IsTerminalFailure.
func AttemptAmountsThrough(maxAmount int64, attemptNumber int) []int64 {
	amounts := make([]int64, 0, attemptNumber)
	for n := 1; n <= attemptNumber; n++ {
		amounts = append(amounts, AttemptAmount(maxAmount, n))
	}
	return amounts
}

// NextRetryAt is when a round's next attempt is due after countedAttempts counted attempts: T+3, T+6, T+9, ... days from
// the round's start (so a late attempt does not push the others back).
func NextRetryAt(roundStart time.Time, countedAttempts int) time.Time {
	return roundStart.AddDate(0, 0, countedAttempts*RetryIntervalDays).UTC()
}

// NextRetryAfter is NextRetryAt, but never sooner than a debit 3 days after the failed one: a round that is being worked
// off late (a missed night, or a mandate the sweeper put back on schedule) must not retry on consecutive nights just because
// its fixed grid (round start + 3 x attempts days) is already in the past. failedAt is when the attempt failed. The earliest
// date is failedAt + 3 days - billingwindow.Min, because a retry whose date lies that far ahead is noticed that much earlier
// than its debit; on schedule, the grid is always later, so a round that runs on time keeps its grid.
func NextRetryAfter(roundStart time.Time, countedAttempts int, failedAt time.Time) time.Time {
	grid := NextRetryAt(roundStart, countedAttempts)
	earliest := failedAt.Add(time.Duration(RetryIntervalDays)*24*time.Hour - billingwindow.Min).UTC()
	if earliest.After(grid) {
		return earliest
	}
	return grid
}

// NextRoundAt is when the next round starts after a success at the given time.
func NextRoundAt(successAt time.Time) time.Time {
	return successAt.AddDate(0, 0, SuccessIntervalDays).UTC()
}

// AccessDays is how many whole days of access a successful charge of amount buys on a mandate whose maximum is
// maxAmount: PlanDays x amount / maxAmount rounded down, at least 1. An amount above the maximum counts as the maximum.
func AccessDays(frequency string, amount, maxAmount int64) int {
	plan := planDaysOrMonthly(frequency)
	if maxAmount <= 0 || amount >= maxAmount {
		return plan
	}
	if amount <= 0 {
		return 1
	}
	days := int(int64(plan) * amount / maxAmount)
	if days < 1 {
		return 1
	}
	return days
}

// ExtendAccess returns the new "access valid until" after a successful charge worth days: the charge extends whatever
// access is left, or starts from the charge time when the access had already run out.
func ExtendAccess(current *time.Time, chargedAt time.Time, days int) time.Time {
	base := chargedAt.UTC()
	if current != nil && current.After(base) {
		base = current.UTC()
	}
	return base.AddDate(0, 0, days).UTC()
}
