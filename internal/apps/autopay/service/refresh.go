package service

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"go-backend/internal/apps/autopay/models"
	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/parallel"

	"github.com/google/uuid"
)

// refreshMandateStatuses is step 6a of the nightly sync: it asks the gateway for the real status of exactly the mandates the
// night's crons are about to process (the new-cycle notices, the retry notices, and the mandates with an attempt due for debit
// before the last debit run of the night), once per mandate, and applies a paused / cancelled / expired one before anything is
// sent or charged. The selections are the crons' own finders, so they cannot drift apart.
//
// Only for gateways that push their status changes (Razorpay, PhonePe): the push is the primary way a pause or cancellation
// reaches us and this covers one we missed. The others (Cashfree) get a live check at every notice and debit anyway
// (ensureMandateLive). It only reads status, so it has no count cap; the call policy paces the calls, and a gateway error skips
// that mandate (the unrecognised-rejection fallback at notice / debit still covers it).
func (s *Service) refreshMandateStatuses(ctx context.Context, rg *ResolvedGateway) {
	name := "autopay_status_refresh"
	caps := rg.Gateway.Capabilities()
	if !caps.PushesMandateStatusWebhooks {
		return
	}
	now := s.now()
	cfgID := rg.Config.ID
	start, end := billingwindow.Bounds(now)

	// the notice crons run once a night: after them (the 5:10 AM run) there is nothing left to notify tonight, and Bounds has moved
	// on to tomorrow's window, which tomorrow's first run covers
	var newCycles, retries []models.AutopayMandate
	var err1, err2 error
	if billingwindow.NoticesPendingTonight(now) {
		newCycles, err1 = s.repo.FindRecurringMandatesForNewBillingCycle(cfgID, start, end)
		retries, err2 = s.repo.FindRecurringMandatesForRetry(cfgID, start, end)
	}
	attempts, err3 := s.repo.FindChargeAttemptsReadyForDebit(cfgID, billingwindow.DebitCutoff(now), max(minNotificationAgeBeforeDebit, caps.MinNotificationToDebitGap), 0)
	if err := errors.Join(err1, err2, err3); err != nil {
		fmt.Printf("[%s] config %s: cannot list the mandates to refresh: %v\n", name, cfgID, err)
		return
	}

	seen := map[uuid.UUID]bool{}
	var ms []models.AutopayMandate
	add := func(m models.AutopayMandate) {
		if !seen[m.ID] {
			seen[m.ID] = true
			ms = append(ms, m)
		}
	}
	for _, m := range newCycles {
		add(m)
	}
	for _, m := range retries {
		add(m)
	}
	for _, a := range attempts {
		if _, m, err := s.loadCycleAndMandate(a.BillingCycleID); err != nil {
			fmt.Printf("[%s] cannot load the mandate of attempt %s: %v\n", name, a.MerchantPaymentID, err)
		} else {
			add(*m)
		}
	}

	var mu sync.Mutex
	synced, unknown := 0, 0
	parallel.ForEach(ms, func(m models.AutopayMandate) error {
		check := s.fetchMandateLive(ctx, rg, &m)
		mu.Lock()
		defer mu.Unlock()
		switch check {
		case mandateNotLive:
			synced++
		case mandateUnknown:
			unknown++
		}
		return nil
	}, name)

	fmt.Printf("[%s] config %s: checked %d mandates about to be notified or debited: %d had their status applied, %d could not be checked\n", name, cfgID, len(ms), synced, unknown)
	if synced > 0 {
		// a webhook we missed (or have not received yet): worth knowing, nothing to fix by hand
		alert(fmt.Sprintf("%s: %d mandates about to be billed were no longer usable at the gateway (paused / cancelled / expired) and we did not know; their status was applied", rg.Config.Gateway, synced))
	}
}
