// Package tenureladder holds the one tenure ladder shared by the old Razorpay recurring system and the unified autopay
// system: how long a paid billing cycle of a long plan lasts when it only succeeded on a retry. Change it here only.
package tenureladder

// Months is the tenure, in months, of a cycle by the counted attempt that succeeded: attempt 1 is the full plan (12 is
// the longest plan, a year, so no plan is ever shortened on attempt 1), attempts 2-3 give 3 months, 4-5 give 2 and 6 or
// later give 1. What a month is, and whether a plan is shortened at all, is up to the caller: the old system counts
// calendar months, autopay counts 28-day billing months.
func Months(attemptNumber int) int {
	switch {
	case attemptNumber <= 1:
		return 12
	case attemptNumber <= 3:
		return 3
	case attemptNumber <= 5:
		return 2
	default:
		return 1
	}
}
