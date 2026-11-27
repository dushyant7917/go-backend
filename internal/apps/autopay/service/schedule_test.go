package service

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The ladder, the 3-day / 7-day gaps and the access formula are tested where they live, in
// internal/common/rollingbilling. These are the autopay-side pieces.

func TestPlanEnd(t *testing.T) {
	base := time.Date(2026, 1, 31, 22, 0, 0, 0, time.UTC)
	want := map[string]time.Time{
		"weekly": base.AddDate(0, 0, 7), "fortnightly": base.AddDate(0, 0, 15),
		// a billing month is 28 days
		"monthly": base.AddDate(0, 0, 28), "quarterly": base.AddDate(0, 0, 84),
		"half_yearly": base.AddDate(0, 0, 168), "yearly": base.AddDate(0, 0, 336),
	}
	for freq, w := range want {
		got, err := PlanEnd(freq, base)
		if err != nil || !got.Equal(w) || got.Location() != time.UTC {
			t.Errorf("PlanEnd(%s) = %v (%v), want %v in UTC", freq, got, err, w)
		}
	}
	// as_presented is no longer a billing frequency: it must be rejected instead of silently meaning "monthly"
	if _, err := PlanEnd("as_presented", base); err == nil {
		t.Error("as_presented must be an error")
	}
}

func TestMinimumMaxDebitAmountIsTheLadderFloor(t *testing.T) {
	if MinAttemptAmount != 9900 {
		t.Fatalf("MinAttemptAmount = %d, want Rs 99", MinAttemptAmount)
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
