// Package cancelextension holds the one rule of the cancel-extension experiment, shared by the old Razorpay recurring
// payments and the unified autopay system so the two cannot drift apart. Change the numbers here, nowhere else.
//
// EXPERIMENT:cancel-extend-6months (ad hoc, temporary): when a user cancels a monthly mandate whose latest PAID billing
// cycle was worth at least MinAmount, that cycle's end_at is stretched so it lasts Months from its start_at. When the
// experiment ends, delete this package, the two cancel_extension.go files that call it (old recurring_payment service,
// autopay service), their call sites and their tests: grep the slug above.
package cancelextension

import "time"

const (
	// MinAmount is the minimum amount, in minor units (paise), of the latest paid cycle (Rs 799).
	MinAmount int64 = 79900
	// Months is the duration the paid cycle is stretched to, in months as the caller defines them (see ExtendedEnd).
	Months = 6
	// Frequency is the only billing frequency the experiment applies to.
	Frequency = "monthly"
)

// CalendarMonths adds n calendar months to t: the month of the old Razorpay recurring system.
func CalendarMonths(t time.Time, n int) time.Time { return t.AddDate(0, n, 0) }

// ExtendedEnd returns the end_at a paid cycle should have after its mandate is cancelled, and whether that differs
// from its current end. A cycle is extended only when the mandate's billing frequency is Frequency, the cycle's amount
// is at least MinAmount and it has an end_at. It is never shortened. addMonths says what a month is for the calling
// system (CalendarMonths for the old Razorpay stack, 28-day billing months for autopay). endTrim is subtracted from
// start+Months, for a system that ends a cycle slightly before the next billing date (the old Razorpay stack ends it
// 24h early; autopay uses 0). The caller must have checked that the cycle is paid and the mandate is recurring.
func ExtendedEnd(frequency string, amount int64, start time.Time, end *time.Time, endTrim time.Duration, addMonths func(time.Time, int) time.Time) (time.Time, bool) {
	if frequency != Frequency || amount < MinAmount || end == nil {
		return time.Time{}, false
	}
	target := addMonths(start, Months).Add(-endTrim).UTC()
	if !end.Before(target) {
		return time.Time{}, false
	}
	return target, true
}
