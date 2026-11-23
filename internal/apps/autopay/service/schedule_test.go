package service

import (
	"strings"
	"testing"
	"time"

	"go-backend/internal/apps/autopay/models"

	"github.com/google/uuid"
)

func TestAttemptAmountLadder(t *testing.T) {
	p := DefaultRetryPolicy()
	// every billing frequency follows the same ladder: max(Rs 99, previous - Rs 100); amounts in paise
	cases := []struct {
		name    string
		max     int64
		attempt int
		want    int64
	}{
		{"first attempt is the full amount", 94300, 1, 94300},
		{"943 -> 843", 94300, 2, 84300},
		{"943 -> 743", 94300, 3, 74300},
		{"199 -> 99", 19900, 2, 9900},
		{"199 stays at 99", 19900, 3, 9900},
		{"199 stays at 99 on the last attempt", 19900, 9, 9900},
		{"249 -> 149", 24900, 2, 14900},
		{"249 -> 99", 24900, 3, 9900},
		{"249 stays at 99", 24900, 4, 9900},
		{"a Rs 99 mandate is always Rs 99", 9900, 5, 9900},
		{"a legacy mandate below the minimum is never charged above its own max", 5000, 2, 5000},
	}
	for _, c := range cases {
		if got := p.AttemptAmount(c.max, c.attempt); got != c.want {
			t.Errorf("%s: AttemptAmount(%d, %d) = %d, want %d", c.name, c.max, c.attempt, got, c.want)
		}
	}
}

func TestNextRetryAtIsEveryThreeDaysFromCycleStart(t *testing.T) {
	p := DefaultRetryPolicy()
	start := time.Date(2026, 11, 1, 20, 0, 0, 0, time.UTC)
	for attempts, wantDays := range map[int]int{1: 3, 2: 6, 3: 9, 8: 24} {
		if got, want := p.NextRetryAt(start, attempts), start.AddDate(0, 0, wantDays); !got.Equal(want) {
			t.Errorf("NextRetryAt after %d attempts = %v, want %v", attempts, got, want)
		}
	}
}

func cycleOfPlan(frequency string, extraDays int) *models.AutopayBillingCycle {
	start := time.Date(2026, 11, 1, 22, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, billingDays[frequency]+extraDays)
	return &models.AutopayBillingCycle{StartAt: start, EndAt: &end}
}

func TestMaxCountedAttemptsDependsOnThePlan(t *testing.T) {
	p := DefaultRetryPolicy()
	// retries are T+3, T+6, ...; the last one may be at most 3 days before the cycle ends (the next billing date)
	cases := []struct {
		frequency string
		want      int
	}{
		{"weekly", 2},      // 7 days: last retry allowed at T+4 -> only the T+3 retry
		{"fortnightly", 5}, // 15 days: last retry allowed at T+12 (exactly 3 days before the end counts) -> T+3, 6, 9, 12
		{"monthly", 9},     // 28 days: last retry of the ladder is T+24, allowed up to T+25
		{"quarterly", 9}, {"half_yearly", 9}, {"yearly", 9},
	}
	for _, c := range cases {
		if got := p.MaxCountedAttempts(cycleOfPlan(c.frequency, 0)); got != c.want {
			t.Errorf("%s: MaxCountedAttempts = %d, want %d", c.frequency, got, c.want)
		}
	}
	// the boundary is inclusive: a retry exactly 3 days before the end is made, one a minute later is not
	if got := p.MaxCountedAttempts(cycleOfPlan("fortnightly", 0)); got != 5 {
		t.Fatalf("T+12 is exactly 3 days before a 15-day end and must be allowed, got %d attempts", got)
	}
	short := cycleOfPlan("fortnightly", 0)
	end := short.EndAt.Add(-time.Minute)
	short.EndAt = &end
	if got := p.MaxCountedAttempts(short); got != 4 {
		t.Fatalf("a retry a minute inside the 3 days must not be made, got %d attempts", got)
	}
	// no end, no limit from the plan
	if got := p.MaxCountedAttempts(&models.AutopayBillingCycle{StartAt: time.Now()}); got != 9 {
		t.Fatalf("a cycle without an end gets the full %d, got %d", 9, got)
	}
	if got := p.MaxCountedAttempts(nil); got != 9 {
		t.Fatalf("nil cycle: %d", got)
	}
}

func TestShortenedTenureDays(t *testing.T) {
	cases := []struct {
		frequency string
		attempt   int
		months    int // billing months of DaysPerMonth days
		shortened bool
	}{
		// monthly and anything shorter never shortens, whatever the attempt (and so whatever amount was debited)
		{"monthly", 1, 0, false}, {"monthly", 2, 0, false}, {"monthly", 5, 0, false}, {"monthly", 9, 0, false},
		{"fortnightly", 6, 0, false}, {"weekly", 6, 0, false},
		// a first-attempt success is always the full plan
		{"yearly", 1, 0, false}, {"quarterly", 1, 0, false},
		// yearly follows the ladder
		{"yearly", 2, 3, true}, {"yearly", 3, 3, true}, {"yearly", 4, 2, true}, {"yearly", 5, 2, true}, {"yearly", 6, 1, true}, {"yearly", 9, 1, true},
		// half-yearly and quarterly follow it too, capped at their own length
		{"half_yearly", 2, 3, true}, {"half_yearly", 4, 2, true}, {"half_yearly", 7, 1, true},
		{"quarterly", 2, 3, false}, {"quarterly", 3, 3, false}, {"quarterly", 4, 2, true}, {"quarterly", 6, 1, true},
		{"as_presented", 4, 0, false}, // not a frequency
		{"bimonthly", 6, 0, false},    // not a frequency any more
		{"daily", 3, 0, false},        // not a frequency any more
	}
	for _, c := range cases {
		days, shortened := ShortenedTenureDays(c.frequency, c.attempt, true)
		if shortened != c.shortened || (shortened && days != c.months*DaysPerMonth) {
			t.Errorf("ShortenedTenureDays(%s, %d) = (%d, %v), want (%d, %v)", c.frequency, c.attempt, days, shortened, c.months*DaysPerMonth, c.shortened)
		}
	}
}

func TestNextChargeDueAt(t *testing.T) {
	base := time.Date(2026, 1, 31, 22, 0, 0, 0, time.UTC)
	want := map[string]time.Time{
		"weekly": base.AddDate(0, 0, 7), "fortnightly": base.AddDate(0, 0, 15),
		// a billing month is 28 days
		"monthly": base.AddDate(0, 0, 28), "quarterly": base.AddDate(0, 0, 84),
		"half_yearly": base.AddDate(0, 0, 168), "yearly": base.AddDate(0, 0, 336),
	}
	for freq, w := range want {
		got, err := NextChargeDueAt(freq, base)
		if err != nil || !got.Equal(w) || got.Location() != time.UTC {
			t.Errorf("NextChargeDueAt(%s) = %v (%v), want %v in UTC", freq, got, err, w)
		}
	}
	// as_presented is no longer a billing frequency: it must be rejected instead of silently meaning "monthly"
	if _, err := NextChargeDueAt("as_presented", base); err == nil {
		t.Error("as_presented must be an error")
	}
}

func TestIdentifiersAreGatewaySafeAndUnique(t *testing.T) {
	cycle := uuid.New()
	first := MerchantPaymentIDFor(cycle, 2, 0)
	replacement := MerchantPaymentIDFor(cycle, 2, 1)
	if first == replacement {
		t.Fatal("a replacement attempt must get a different merchant payment id")
	}
	for _, id := range []string{NewMerchantAutopayID(), first, replacement, AuthorizationMerchantPaymentID(cycle),
		PreDebitNotificationIDFor(first, 1), DebitExecutionIDFor(first, 2)} {
		if strings.ContainsAny(id, "- ./") || len(id) > 100 {
			t.Errorf("id %q is not gateway-safe", id)
		}
	}
	if PreDebitNotificationIDFor(first, 1) == PreDebitNotificationIDFor(first, 2) {
		t.Error("each notification send needs its own id")
	}
}

func TestPerAttemptLimitsAreTwo(t *testing.T) {
	if maxTemporaryRejectionsPerChargeAttempt != 2 || maxGatewayUnavailableRetriesPerChargeAttempt != 2 || maxPreDebitNotificationSendAttempts != 2 {
		t.Fatal("the per-attempt limits were decided to be 2")
	}
	if minNotificationAgeBeforeDebit != 26*time.Hour {
		t.Fatalf("the notification must be 26h old before a debit, got %v", minNotificationAgeBeforeDebit)
	}
}

func TestShortenedTenureDaysIgnoresAnAttemptThatDoesNotCount(t *testing.T) {
	// a gateway_unavailable replacement attempt reuses the number but never shortens the cycle
	if days, shortened := ShortenedTenureDays("yearly", 4, false); shortened {
		t.Fatalf("a non-counting attempt shortened the cycle to %d days", days)
	}
	if days, shortened := ShortenedTenureDays("yearly", 4, true); !shortened || days != 2*DaysPerMonth {
		t.Fatalf("yearly attempt 4 = (%d, %v), want (%d, true)", days, shortened, 2*DaysPerMonth)
	}
}

func TestAddBillingMonthsIsWholeDaysInUTC(t *testing.T) {
	// no calendar overflow: Jan 31 + 1 billing month is exactly 28 days later (Feb 28), not Mar 3
	jan31 := time.Date(2026, 1, 31, 22, 0, 0, 0, time.UTC)
	if got, want := AddBillingMonths(jan31, 1), time.Date(2026, 2, 28, 22, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("Jan 31 + 1 = %v, want %v", got, want)
	}
	if got, want := AddBillingMonths(jan31, 12), jan31.AddDate(0, 0, 336); !got.Equal(want) {
		t.Errorf("12 billing months = %v, want %v", got, want)
	}
	if got := AddBillingMonths(jan31, 6); got.Location() != time.UTC {
		t.Errorf("not UTC: %v", got.Location())
	}
}
