package rollingbilling

import (
	"testing"
	"time"
)

func TestPlanDays(t *testing.T) {
	for freq, want := range map[string]int{"weekly": 7, "fortnightly": 15, "monthly": 28, "quarterly": 84, "half_yearly": 168, "yearly": 336} {
		got, ok := PlanDays(freq)
		if !ok || got != want {
			t.Errorf("PlanDays(%s) = (%d, %v), want (%d, true)", freq, got, ok, want)
		}
	}
	if _, ok := PlanDays("as_presented"); ok {
		t.Error("PlanDays(as_presented) must be unknown")
	}
	// the old stack's legacy values are monthly
	for _, freq := range []string{"as_presented", "", "daily"} {
		if got := planDaysOrMonthly(freq); got != 28 {
			t.Errorf("planDaysOrMonthly(%q) = %d, want 28", freq, got)
		}
	}
}

func TestAttemptAmountLadder(t *testing.T) {
	// 899: 899, 799, 699, ..., 199, 99, then 99 again
	want := []int64{89900, 79900, 69900, 59900, 49900, 39900, 29900, 19900, 9900, 9900, 9900}
	for i, w := range want {
		if got := AttemptAmount(89900, i+1); got != w {
			t.Errorf("AttemptAmount(899, %d) = %d, want %d", i+1, got, w)
		}
	}
	if got := AttemptAmount(19900, 2); got != 9900 {
		t.Errorf("199 attempt 2 = %d, want 9900", got)
	}
	if got := AttemptAmount(9900, 2); got != 9900 {
		t.Errorf("99 attempt 2 = %d, want 9900", got)
	}
	// a legacy mandate whose maximum is below the floor is never exceeded
	if got := AttemptAmount(5000, 3); got != 5000 {
		t.Errorf("max below the floor: got %d, want 5000", got)
	}
}

func TestTerminalFailureNeedsTwoFailuresAtTheFloor(t *testing.T) {
	cases := []struct {
		name    string
		amounts []int64
		want    bool
	}{
		{"nothing failed", nil, false},
		{"above the floor only", []int64{89900, 79900, 69900}, false},
		{"first failed 99 does not end it", []int64{89900, 19900, 9900}, false},
		{"second failed 99 ends it", []int64{89900, 19900, 9900, 9900}, true},
		{"a Rs 99 mandate fails twice", []int64{9900, 9900}, true},
		{"a Rs 99 mandate fails once", []int64{9900}, false},
		{"legacy ladder that never reached the floor", []int64{19900, 17400, 14900}, false},
		{"legacy ladder with two floor failures", []int64{19900, 9900, 9900}, true},
	}
	for _, c := range cases {
		if got := IsTerminalFailure(c.amounts); got != c.want {
			t.Errorf("%s: IsTerminalFailure(%v) = %v, want %v", c.name, c.amounts, got, c.want)
		}
	}
}

func TestAttemptAmountsThroughFollowTheLadder(t *testing.T) {
	// 899 fails ten times in a row: the tenth attempt is the second one at Rs 99, and only then is it terminal
	for n := 1; n <= 12; n++ {
		got := IsTerminalFailure(AttemptAmountsThrough(89900, n))
		if want := n >= 10; got != want {
			t.Errorf("899 after %d failed attempts: terminal = %v, want %v", n, got, want)
		}
	}
	// 199: 199, 99, 99
	for n, want := range map[int]bool{1: false, 2: false, 3: true} {
		if got := IsTerminalFailure(AttemptAmountsThrough(19900, n)); got != want {
			t.Errorf("199 after %d failed attempts: terminal = %v, want %v", n, got, want)
		}
	}
	// 99: 99, 99
	for n, want := range map[int]bool{1: false, 2: true} {
		if got := IsTerminalFailure(AttemptAmountsThrough(9900, n)); got != want {
			t.Errorf("99 after %d failed attempts: terminal = %v, want %v", n, got, want)
		}
	}
}

func TestSchedule(t *testing.T) {
	start := time.Date(2026, 11, 26, 22, 0, 0, 0, time.UTC)
	for attempts, days := range map[int]int{1: 3, 2: 6, 9: 27} {
		if got, want := NextRetryAt(start, attempts), start.AddDate(0, 0, days); !got.Equal(want) {
			t.Errorf("NextRetryAt(%d) = %v, want %v", attempts, got, want)
		}
	}
	if got, want := NextRoundAt(start), start.AddDate(0, 0, 7); !got.Equal(want) {
		t.Errorf("NextRoundAt = %v, want %v", got, want)
	}
	if NextRoundAt(start.In(time.FixedZone("IST", 19800))).Location() != time.UTC {
		t.Error("dates must come back in UTC")
	}
}

func TestNextRetryAfterKeepsTheGridOnTimeAndNeverRetriesTooSoonWhenLate(t *testing.T) {
	start := time.Date(2026, 11, 1, 22, 0, 0, 0, time.UTC)
	// on schedule: the debit (and so the failure) comes within ~26h of the attempt's date, so the grid (start + 3n days) wins
	for n := 1; n <= 9; n++ {
		due := start.AddDate(0, 0, 3*(n-1))
		failedAt := due.Add(25 * time.Hour)
		if got, want := NextRetryAfter(start, n, failedAt), NextRetryAt(start, n); !got.Equal(want) {
			t.Errorf("attempt %d on schedule: got %v, want the grid %v", n, got, want)
		}
	}
	// late: the round is worked off 20 days after it started, so attempt 3 fails long after its grid date (start + 9 days).
	// The next retry must still be about 3 days after THIS failure, not "yesterday" on the old grid.
	failedAt := start.AddDate(0, 0, 20)
	got := NextRetryAfter(start, 3, failedAt)
	if got.Before(failedAt.Add(45 * time.Hour)) { // 3 days less the 26h notice lead
		t.Fatalf("a late failure at %v schedules the retry at %v, sooner than 3 days less the notice lead", failedAt, got)
	}
	if got.After(failedAt.Add(3 * 24 * time.Hour)) {
		t.Fatalf("retry at %v is more than 3 days after the failure %v", got, failedAt)
	}
	if NextRetryAfter(start, 1, start).Location() != time.UTC {
		t.Error("result must be UTC")
	}
}

func TestAccessDays(t *testing.T) {
	cases := []struct {
		freq        string
		amount, max int64
		want        int
	}{
		{"yearly", 89900, 89900, 336},
		{"yearly", 79900, 89900, 298}, // 336 x 799 / 899 = 298.6
		{"yearly", 69900, 89900, 261}, // 261.2
		{"yearly", 9900, 89900, 37},   // 37.0
		{"monthly", 19900, 19900, 28},
		{"monthly", 9900, 19900, 13}, // 13.9
		{"weekly", 9900, 89900, 1},   // 0.77 -> at least one day
		{"as_presented", 9900, 9900, 28},
		{"yearly", 99900, 89900, 336}, // above the maximum counts as the maximum
		{"yearly", 0, 89900, 1},
		{"yearly", 5000, 0, 336}, // unknown maximum: a full plan
	}
	for _, c := range cases {
		if got := AccessDays(c.freq, c.amount, c.max); got != c.want {
			t.Errorf("AccessDays(%s, %d, %d) = %d, want %d", c.freq, c.amount, c.max, got, c.want)
		}
	}
}

func TestExtendAccess(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	// nothing yet: starts from the charge time
	if got, want := ExtendAccess(nil, now, 28), now.AddDate(0, 0, 28); !got.Equal(want) {
		t.Errorf("no access yet: %v, want %v", got, want)
	}
	// already lapsed: starts from the charge time, not from the old end
	lapsed := now.AddDate(0, 0, -10)
	if got, want := ExtendAccess(&lapsed, now, 28), now.AddDate(0, 0, 28); !got.Equal(want) {
		t.Errorf("lapsed: %v, want %v", got, want)
	}
	// access left: the new days are added on top of it
	left := now.AddDate(0, 0, 5)
	if got, want := ExtendAccess(&left, now, 28), left.AddDate(0, 0, 28); !got.Equal(want) {
		t.Errorf("access left: %v, want %v", got, want)
	}
	if ExtendAccess(&left, now, 1).Location() != time.UTC {
		t.Error("result must be UTC")
	}
}

func TestOnlyAFailureCallingForALowerAmountCountsBeforeTheAllowanceIsUsedUp(t *testing.T) {
	for _, failure := range []string{
		"Insufficient balance in your account. Please add funds and try again.", // Razorpay
		"Transaction failed due to insufficient funds.",
		"DEBIT HAS BEEN FAILED|INSUFFICIENT FUNDS IN CUSTOMER (REMITTER) ACCOUNT", // Cashfree
		"DEBIT FAILED | Insufficient Funds In Customer (Remitter) Account",
		"INSUFFICIENT_BALANCE Z9", // PhonePe code
		"GATEWAY_ERROR insufficient_funds",
		"Payment amount exceeds your bank's limit. Please try with a lower amount or contact your bank to increase the limit.",
		"DEBIT FAILED | Per Transaction Limit Exceeded As Set By Remitting Member",
	} {
		if !FailureCounts(failure, 0) {
			t.Errorf("%q calls for a lower amount", failure)
		}
	}
	for _, failure := range []string{
		"", "DEBIT HAS BEEN FAILED", "PSP NOT AVAILABLE", "Your bank declined the payment.",
		"Payment was unsuccessful due to a temporary issue. Any amount deducted will be refunded within 5-7 working days.",
		"The payment request failed as the pre-debit notification was not sent to the customer",
		"You've exceeded the number of allowed transactions. Please try again later or contact your bank.",
		"You have exceeded the incorrect UPI PIN attempts. You can use another bank account or retry after 24 hours.",
		"Payment was unsuccessful as you have breached the limit to enter UPI PIN incorrectly.",
	} {
		if FailureCounts(failure, 0) {
			t.Errorf("%q does not call for a lower amount", failure)
		}
	}
	// any failure counts once the allowance is used up
	if FailureCounts("PSP NOT AVAILABLE", MaxUncountedAttemptsPerRound-1) || !FailureCounts("PSP NOT AVAILABLE", MaxUncountedAttemptsPerRound) {
		t.Error("a temporary failure is written off exactly MaxUncountedAttemptsPerRound times")
	}
}
