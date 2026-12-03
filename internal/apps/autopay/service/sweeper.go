package service

import (
	"context"
	"fmt"
	"time"

	"go-backend/internal/apps/autopay/gateway"
	"go-backend/internal/apps/autopay/models"
	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/parallel"
	"go-backend/internal/common/rollingbilling"
	"go-backend/pkg/utils"

	"github.com/google/uuid"
)

// The stale-schedule sweeper is the safety net under the notice crons. They only select a mandate whose next date lies in
// [tonight's charge run - 48h, tomorrow's charge run] (billingwindow.Bounds), so a mandate whose date is NULL or older than
// that (a cron outage of more than two nights, a gateway outage, a bug, a bad data fix) is never selected again and would
// silently stop billing. In every autopay_sync_from_gateway run (12:45 AM IST, before the notice crons, and 5:10 AM IST, after them:
// a mandate healed then is noticed the following night) the sweeper finds such mandates and puts them back on
// schedule:
//
//	H1  latest cycle paid, next_charge_due_at NULL / stale                  -> next_charge_due_at = now
//	H2  latest cycle open (awaiting_payment), no live attempt, next_charge_attempt_at NULL / stale -> next_charge_attempt_at = now
//	H3  latest cycle failed/skipped/cancelled on a still ACTIVE mandate     -> next_charge_due_at = now (a fresh round starts)
//
// Before touching a mandate it refreshes the real state from the gateway (a stale date can simply mean a missed webhook,
// and charging again would double-charge): the mandate itself (fetchMandateLive, always, even for a gateway that pushes its
// status: a cancelled / paused / expired mandate is applied locally and NOT healed) and, for H2/H3, the cycle's latest attempt (a
// debit that actually succeeded settles the cycle instead). A gateway error skips the mandate for the night and is reported. The
// cap (staleScheduleBatch per config per night, oldest first, the rest wait and Sentry is told the backlog) is on mandates
// HEALED, because healing is what creates debits: a bug or an outage can never become a same-night mass debit, while checking
// status is not limited and rows that cannot be healed never use up its slots (rollingbilling.Sweep). Mandates past their own
// end_at are expired, not rescheduled.
// staleScheduleBatch is the most mandates healed per gateway config per run (a variable so tests can lower it).
var staleScheduleBatch = rollingbilling.SweeperBatchSize

// closedCycleSettleTime: a cycle closed more recently than this is a transition in progress, not a stuck mandate.
const closedCycleSettleTime = rollingbilling.SweeperSettleTime

// healStaleSchedules is step 6b of the nightly sync, after every missed webhook / outcome has been applied.
func (s *Service) healStaleSchedules(ctx context.Context, rg *ResolvedGateway) {
	now := s.now()
	windowStart, _ := billingwindow.Bounds(now)
	cfgID := rg.Config.ID
	name := "autopay_sweeper"

	// mandates the gateway has already ended by their own expiry
	if past, err := s.repo.FindActiveRecurringMandatesPastEnd(cfgID, now, staleScheduleBatch); err != nil {
		fmt.Printf("[%s] cannot list mandates past their end: %v\n", name, err)
	} else if len(past) > 0 {
		parallel.ForEach(past, func(m models.AutopayMandate) error {
			return s.mutateMandate(m.ID, func(m *models.AutopayMandate, latest *models.AutopayBillingCycle) Effects {
				if m.Status != models.MandateStatusActive || m.EndAt == nil || m.EndAt.After(now) {
					return Effects{Ignored: "stale"}
				}
				s.engine.expireMandate(m, latest)
				return Effects{Changed: true}
			})
		}, name)
		fmt.Printf("[%s] expired %d active mandates past their end_at\n", name, len(past))
	}

	settledBefore := now.Add(-closedCycleSettleTime)
	rep, err := rollingbilling.Sweep(staleScheduleBatch,
		func(limit int, excluding []uuid.UUID) ([]models.AutopayMandate, error) {
			return s.repo.FindStaleRecurringMandates(cfgID, windowStart, settledBefore, now, limit, excluding)
		},
		func(m models.AutopayMandate) uuid.UUID { return m.ID },
		func(m models.AutopayMandate) (rollingbilling.StaleKind, rollingbilling.SweepOutcome) {
			return s.healStaleSchedule(ctx, rg, m, windowStart)
		},
		name)
	if err != nil {
		fmt.Printf("[%s] cannot list stale mandates: %v\n", name, err)
	}
	if rep.NeedsAlert() {
		alert(rep.Message(string(rg.Config.Gateway), staleScheduleBatch))
	}
}

// healStaleSchedule heals one mandate. It returns what was wrong and what the sweeper did (see rollingbilling.SweepOutcome).
func (s *Service) healStaleSchedule(ctx context.Context, rg *ResolvedGateway, m models.AutopayMandate, windowStart time.Time) (rollingbilling.StaleKind, rollingbilling.SweepOutcome) {
	name := "autopay_sweeper"
	latest, err := s.repo.FindLatestBillingCycle(m.ID)
	if err != nil || latest == nil {
		return "", rollingbilling.SweepSkipped
	}

	// 0. stop rescheduling a mandate whose earlier reschedules produced nothing (no new cycle, no new attempt): something about it
	// makes its billing fail every time, so it is only reported (see rollingbilling.SweeperMaxHealsWithoutProgress). Decided from
	// the database alone, before any gateway call: capped rows do not use up the run's examination budget, so they must not cost
	// gateway calls either.
	roundSoFar, err := s.repo.FindChargeAttempts(latest.ID)
	if err != nil {
		return "", rollingbilling.SweepSkipped
	}
	progress := rollingbilling.HealProgress(latest.CycleNumber, len(roundSoFar))
	heals := rollingbilling.HealsWithoutProgress(m.Metadata, progress, s.now())
	if heals >= rollingbilling.SweeperMaxHealsWithoutProgress {
		fmt.Printf("[%s] mandate %s was rescheduled %d times and still produced nothing: not rescheduling it again\n", name, m.ID, heals)
		return "", rollingbilling.SweepCapped
	}

	// 1. the mandate itself, always asked of the gateway (a stale date can simply be a push we missed, even for a gateway that
	// pushes its status): a paused / cancelled / expired mandate is applied locally and not healed; one we cannot check is skipped
	switch s.fetchMandateLive(ctx, rg, &m) {
	case mandateNotLive:
		return "", rollingbilling.SweepSynced
	case mandateUnknown:
		return "", rollingbilling.SweepSkipped
	}

	// 2. an open or failed round: the gateway may know a debit we missed
	if latest.CycleNumber >= 1 && latest.Status != models.BillingCycleStatusPaid {
		attempts, err := s.repo.FindChargeAttempts(latest.ID)
		if err != nil {
			return "", rollingbilling.SweepSkipped
		}
		if len(attempts) > 0 {
			last := attempts[len(attempts)-1]
			st, err := Call(ctx, s.policyFor(rg, cronClass), func(ctx context.Context) (*gateway.ChargeAttemptStatus, error) {
				return rg.Gateway.FetchChargeAttemptStatus(ctx, attemptRef(&m, &last))
			})
			if err != nil {
				fmt.Printf("[%s] cannot check attempt %s with %s, skipping tonight: %v\n", name, last.MerchantPaymentID, rg.Config.Gateway, err)
				return "", rollingbilling.SweepSkipped
			}
			if st.DebitExists && st.Debit == gateway.PaymentPending {
				return "", rollingbilling.SweepMovedOn // still with the bank: not stale
			}
			if st.DebitExists {
				if err := s.applyChargeStatus(last.ID, st); err != nil {
					fmt.Printf("[%s] cannot apply the gateway's view of attempt %s: %v\n", name, last.MerchantPaymentID, err)
					return "", rollingbilling.SweepSkipped
				}
				// a debit we had missed is now recorded (the round settles or moves on) instead of being charged again; a status
				// we already knew changes nothing, and the mandate is healed below if it is still stale
				if fresh, err := s.repo.FindChargeAttemptByID(last.ID); err == nil && fresh.Status != last.Status {
					return "", rollingbilling.SweepSynced
				}
			}
		}
	}

	remember := func(m *models.AutopayMandate) {
		if m.Metadata == nil {
			m.Metadata = utils.Metadata{}
		}
		m.Metadata[rollingbilling.SweeperMarkKey] = rollingbilling.HealMark(progress, heals+1, s.now())
	}

	// 3. heal under the mandate's row lock, re-checking that it is still stale
	var kind rollingbilling.StaleKind
	changed := false
	err = s.mutateMandate(m.ID, func(m *models.AutopayMandate, latest *models.AutopayBillingCycle) Effects {
		if m.Status != models.MandateStatusActive || latest == nil || (m.EndAt != nil && !m.EndAt.After(s.now())) || m.GatewayCancelPending() {
			return Effects{Ignored: "stale"}
		}
		now := s.now()
		if latest.Status == models.BillingCycleStatusAwaitingPayment {
			if latest.CycleNumber < 1 || (latest.NextChargeAttemptAt != nil && !latest.NextChargeAttemptAt.Before(windowStart)) {
				return Effects{Ignored: "stale"}
			}
			if open, err := s.repo.HasOpenChargeAttemptForBillingCycle(latest.ID); err != nil || open {
				return Effects{Ignored: "stale"}
			}
			latest.NextChargeAttemptAt = &now
			remember(m)
			kind, changed = rollingbilling.StaleH2, true
			return Effects{Changed: true}
		}
		if m.NextChargeDueAt != nil && !m.NextChargeDueAt.Before(windowStart) {
			return Effects{Ignored: "stale"}
		}
		m.NextChargeDueAt = &now
		remember(m)
		kind, changed = rollingbilling.StaleH1, true
		if latest.Status != models.BillingCycleStatusPaid {
			kind = rollingbilling.StaleH3
		}
		return Effects{Changed: true}
	})
	if err != nil {
		fmt.Printf("[%s] cannot heal mandate %s: %v\n", name, m.ID, err)
		return "", rollingbilling.SweepSkipped
	}
	if !changed { // no longer stale by the time we got the row lock: a webhook or cron moved it
		return "", rollingbilling.SweepMovedOn
	}
	return kind, rollingbilling.SweepHealed
}
