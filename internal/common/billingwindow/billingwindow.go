// Package billingwindow is the single definition of the pre-debit notice window used by every payment
// billing crons (the old Razorpay ones and the unified autopay ones) and by the repair tooling. Change the numbers here,
// nowhere else.
//
// The daily schedule this window is built around (cron-job.org, UTC; IST is +5:30). These are the unified autopay
// times; the old Razorpay crons run 10 minutes after each of them (reconcile 12:55, retry 1:20,
// process 1:25, charge 3:40 and 5:30 AM IST), which keeps every notice-to-debit gap identical; the one exception is the
// 2nd reconcile, at 5:15 (5 minutes after the sync, so it does not share a minute with the 5:20 debit run):
//
//	Reconcile/Sync (Cron D)     19:15  (12:45 AM IST)
//	Retry failed cycles (Cron B)19:40  ( 1:10 AM IST)
//	Process new cycles (Cron A) 19:45  ( 1:15 AM IST)
//	Charge (Cron C), 1st run    22:00  ( 3:30 AM IST)   <- ChargeRunHour/ChargeRunMinute
//	Reconcile/Sync, 2nd run     23:40  ( 5:10 AM IST)
//	Charge (Cron C), 2nd run    23:50  ( 5:20 AM IST)   <- 1h50m after the 1st: PhonePe wants >= 1.5h between retries
//
// How the window works: debits only happen at the Charge runs, and never before the notice is Min old. A notice
// sent by Cron A/B at 19:45/19:40 therefore always becomes a debit at the very next night's first Charge run,
// 26h15m-26h20m later: above the 24h notice the gateways require, and well inside the 48h a gateway may keep a
// notice valid. Cron A/B select a mandate by WHICH Charge run its charge time falls before, not by how far away
// the charge time is: a charge time between tonight's first Charge run and tomorrow night's is notified now and
// debited tomorrow night. Each mandate is therefore notified on exactly one night (plus CatchUp nights of grace if
// a run was missed, see Bounds), and the notice never ages past its validity.
package billingwindow

import "time"

const (
	// Period is how often the billing crons run: once a day.
	Period = 24 * time.Hour

	// Min is the least notice a customer gets before a debit, and the least age of a pre-debit notice before the
	// debit is made. It sits above the 24h notice every gateway requires (Cashfree documents 25h).
	Min = 26 * time.Hour

	// NoticeRunHour and NoticeRunMinute (UTC) are when Cron A starts: 1:15 AM IST (Cron B runs 5 minutes earlier).
	// The notice crons must start at least Min - Period = 2h before the first Charge run's clock time, otherwise a
	// notice is not yet Min old at the next night's first Charge run and its debit slips a whole day.
	NoticeRunHour   = 19
	NoticeRunMinute = 45

	// ChargeRunHour and ChargeRunMinute (UTC) are when the first Charge run of the day starts: 3:30 AM IST.
	ChargeRunHour   = 22
	ChargeRunMinute = 0

	// SecondChargeRunHour and SecondChargeRunMinute (UTC) are when the second Charge run starts: 5:20 AM IST. It picks up
	// the attempts the first run released after a rejection or a gateway problem. It is 1h50m after the first run
	// because PhonePe wants at least 1.5h between retries of the same debit (see ChargeRunGap and
	// gateway.Capabilities.MinDebitRetryGap); it is still inside PhonePe's non-peak window (until 9:59 AM IST).
	SecondChargeRunHour   = 23
	SecondChargeRunMinute = 50

	// ChargeRunGap is the time between the first and the second Charge run.
	ChargeRunGap = time.Duration(SecondChargeRunHour-ChargeRunHour)*time.Hour + time.Duration(SecondChargeRunMinute-ChargeRunMinute)*time.Minute

	// CatchUp is how many days of missed nights Cron A/B still pick up: a mandate whose charge time is already
	// before tonight's first Charge run (a notice cron run failed or was skipped) is notified now and debited at
	// tomorrow night's run, up to CatchUp days late. Without it, the one night a mandate is selected would be its
	// only chance. Charging a customer long after the date they were told is a business call, so it is capped;
	// older mandates are handled by scripts/reschedule_missed_billing_cycles.
	CatchUp = 2 * Period

	// MinAuthLead is the least start_at lead accepted when a mandate is created: a new mandate is first seen by
	// Cron A up to one Period after it is authorized, and its first debit must still be Min after the notice.
	MinAuthLead = Min + Period
)

// NextNoticeRun returns the start of the first Cron A run strictly after now. The repair tooling uses it to place
// a mandate in a specific night's window.
func NextNoticeRun(now time.Time) time.Time {
	now = now.UTC()
	run := time.Date(now.Year(), now.Month(), now.Day(), NoticeRunHour, NoticeRunMinute, 0, 0, time.UTC)
	if !run.After(now) {
		run = run.Add(Period)
	}
	return run
}

// NextChargeRun returns the start of the first Charge run strictly after now.
func NextChargeRun(now time.Time) time.Time {
	now = now.UTC()
	run := time.Date(now.Year(), now.Month(), now.Day(), ChargeRunHour, ChargeRunMinute, 0, 0, time.UTC)
	if !run.After(now) {
		run = run.Add(Period)
	}
	return run
}

// OldStackRunDelay is how much later the old Razorpay crons run than their autopay counterparts (see the package comment).
const OldStackRunDelay = 10 * time.Minute

// DebitCutoff returns the latest scheduled time of a debit that tonight's Charge runs (both of them, and the old Razorpay
// ones, which run OldStackRunDelay later) still pick up, seen from the sync / reconcile run at now. The nightly status refresh
// uses it to cover every debit of the night, not only the ones already due at the moment it runs.
func DebitCutoff(now time.Time) time.Time {
	now = now.UTC()
	end := time.Date(now.Year(), now.Month(), now.Day(), SecondChargeRunHour, SecondChargeRunMinute, 0, 0, time.UTC).Add(OldStackRunDelay)
	if end.Before(now) {
		end = end.Add(Period)
	}
	return end
}

// NoticesPendingTonight reports whether Bounds(now) is still tonight's notice window, i.e. whether tonight's notice crons (Cron A
// and B, and the old Razorpay ones, which run OldStackRunDelay later) have not necessarily run yet, seen from a sync / reconcile
// run at now. That holds until the night's first Charge run: from then on Bounds has moved on to the next night's window, which is
// not this night's work. The nightly status refresh only looks at the rows the notice crons will process while this is true. (The
// first Charge run, not the notice crons' own start, is the edge on purpose: a first sync / reconcile run that starts late is
// still in time.)
func NoticesPendingTonight(now time.Time) bool {
	now = now.UTC()
	return now.Before(time.Date(now.Year(), now.Month(), now.Day(), ChargeRunHour, ChargeRunMinute, 0, 0, time.UTC))
}

// Bounds returns the earliest and latest charge times that a cron run at now should send notices for.
// The latest is the charge time that falls before tomorrow night's first Charge run, which is when a notice sent
// now is debited. The earliest reaches CatchUp back from tonight's run, so a missed night is recovered.
func Bounds(now time.Time) (start, end time.Time) {
	tonight := NextChargeRun(now)
	return tonight.Add(-CatchUp), tonight.Add(Period)
}

// EarliestDebit returns when a debit whose notice is sent at now may happen: the scheduled charge time, but never
// sooner than Min after the notice. Gateways that take the charge time in the notice (Razorpay's payment_after,
// PhonePe's order expiry) must be given this, not the raw charge time, which for a mandate that is already due is
// in the past.
func EarliestDebit(now, scheduled time.Time) time.Time {
	earliest := now.Add(Min)
	if scheduled.After(earliest) {
		earliest = scheduled
	}
	return earliest.UTC() // callers store this, and datetime columns always hold UTC
}
