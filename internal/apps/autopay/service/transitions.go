package service

import (
	"fmt"
	"time"

	"go-backend/internal/apps/autopay/gateway"
	"go-backend/internal/apps/autopay/models"
	"go-backend/internal/common/rollingbilling"
	"go-backend/pkg/utils"
)

// Engine applies gateway outcomes (webhook events, fetched statuses, call results) to the mandate / billing cycle /
// charge attempt rows. It is pure: it only mutates the structs it is given and reports what happened in Effects; the
// caller persists the rows in ONE transaction using an optimistic UPDATE ... WHERE status = <expected> (so two
// concurrent deliveries, or a webhook racing a cron, cannot both win) and publishes the Effects exactly once.
//
// The rules (ordering and idempotency) are the ones from the design:
//   - applying the same input twice is a no-op (Effects.Ignored = "duplicate");
//   - debit_succeeded is absorbing: any later event for the attempt is ignored;
//   - a success may be applied from any non-succeeded state (it jumps forward);
//   - a failure applies only from a non-terminal state; a failure for a succeeded attempt is stale;
//   - debit_failed -> debit_succeeded is the one correction (late success) and alerts when money may have been
//     collected twice;
//   - cancelled / expired mandates are absorbing.
type Engine struct {
	Now func() time.Time // UTC
}

// NewEngine returns an Engine with the real clock. The billing policy is in internal/common/rollingbilling.
func NewEngine() *Engine {
	return &Engine{Now: func() time.Time { return time.Now().UTC() }}
}

// State is the entity bundle a charge-related input applies to.
type State struct {
	Mandate *models.AutopayMandate
	Cycle   *models.AutopayBillingCycle
	Attempt *models.AutopayChargeAttempt
}

// Effects is the outcome of applying one input.
type Effects struct {
	// Changed: some row changed and must be persisted.
	Changed bool
	// Ignored explains why the input was not applied ("duplicate", "stale", ...); empty when it was applied. An
	// ignored input may still have Changed = true when it only recorded a missing fact.
	Ignored string

	// Things to publish after the rows are saved (each is true only when the transition actually happened):
	Charged                bool // a debit (or one-time payment) succeeded: purchase analytics
	AuthorizationCompleted bool // the mandate became active: trial-started analytics
	PaymentFailed          bool // a counted failure (or failed authorization): payment-failed analytics
	MandateCancelled       bool // a live mandate was cancelled: cancelled analytics
	LateSuccessCorrection  bool // debit_failed -> debit_succeeded

	// Alert is non-empty when a human must look (customer charged twice, conflicting state): send to Sentry.
	Alert string
}

// Failure describes why a debit (or authorization) failed.
type Failure struct {
	Category    models.FailureCategory
	Code        string
	Description string
	// MandateDead: the mandate itself is unusable (revoked, closed account): cancel it instead of retrying. Decided
	// by the adapter's error classification (gateway.ErrorKindMandateInvalid).
	MandateDead bool
}

func mandateEnded(m *models.AutopayMandate) bool {
	return m.Status == models.MandateStatusCancelled || m.Status == models.MandateStatusExpired
}

// ==================== Pre-debit notification ====================

// OnPreDebitNotificationDelivered applies a delivered notification. deliveredAt is the gateway's delivered time
// (zero when it gave none); the fallback is the time our send call returned, NEVER the time we noticed, because the
// 26h debit gate is measured from it.
func (e *Engine) OnPreDebitNotificationDelivered(s State, deliveredAt time.Time) Effects {
	a := s.Attempt
	switch a.Status {
	case models.ChargeAttemptStatusNotificationDelivered:
		return Effects{Ignored: "duplicate"}
	case models.ChargeAttemptStatusDebitSubmitted, models.ChargeAttemptStatusDebitSucceeded, models.ChargeAttemptStatusDebitFailed:
		// a late "delivered" after the debit moved on: only fill the timestamp if it is missing
		if a.PreDebitNotificationDeliveredAt == nil && !deliveredAt.IsZero() {
			t := deliveredAt.UTC()
			a.PreDebitNotificationDeliveredAt = &t
			return Effects{Changed: true, Ignored: "stale"}
		}
		return Effects{Ignored: "stale"}
	}

	at := deliveredAt.UTC()
	if deliveredAt.IsZero() {
		if a.PreDebitNotificationSentAt == nil {
			return Effects{Ignored: "no_delivery_time"}
		}
		at = a.PreDebitNotificationSentAt.UTC()
	}
	a.Status = models.ChargeAttemptStatusNotificationDelivered
	a.PreDebitNotificationDeliveredAt = &at
	delivered := string(gateway.NotificationDelivered)
	a.PreDebitNotificationStatus = &delivered
	return Effects{Changed: true}
}

// OnPreDebitNotificationFailed fails an attempt whose notification could not be delivered; it goes into the normal
// retry ladder (a new attempt needs a new notification anyway).
func (e *Engine) OnPreDebitNotificationFailed(s State, code, description string) Effects {
	if s.Attempt.Status != models.ChargeAttemptStatusAwaitingNotification {
		return Effects{Ignored: "stale"}
	}
	failed := string(gateway.NotificationFailed)
	s.Attempt.PreDebitNotificationStatus = &failed
	return e.OnChargeFailed(s, Failure{Category: models.FailureCategoryNotificationFailed, Code: code, Description: description})
}

// ==================== Debit result ====================

// OnChargeSucceeded applies a successful debit of a billing cycle >= 1. laterAttemptExists says whether a newer
// attempt was already created on the cycle (only relevant for a late success on a failed attempt).
func (e *Engine) OnChargeSucceeded(s State, laterAttemptExists bool) Effects {
	a, c, m := s.Attempt, s.Cycle, s.Mandate
	if a.Status == models.ChargeAttemptStatusDebitSucceeded {
		return Effects{Ignored: "duplicate"}
	}
	now := e.Now()
	wasFailed := a.Status == models.ChargeAttemptStatusDebitFailed

	fx := Effects{Changed: true}
	a.Status = models.ChargeAttemptStatusDebitSucceeded
	a.FailureCategory, a.FailureCode, a.FailureDescription = nil, "", ""

	if wasFailed {
		fx.LateSuccessCorrection = true
		if c.Status == models.BillingCycleStatusPaid || laterAttemptExists {
			fx.Alert = fmt.Sprintf("autopay attempt %s succeeded after it was marked failed, but cycle %s is %s (later attempt: %t): the customer may have been charged twice and need a refund",
				a.MerchantPaymentID, c.ID, c.Status, laterAttemptExists)
		}
	}

	switch c.Status {
	case models.BillingCycleStatusAwaitingPayment:
		c.Status = models.BillingCycleStatusPaid
		c.NextChargeAttemptAt = nil
		c.LastChargeAttemptAt = &now
		c.Amount = a.Amount // the cycle amount is what was actually debited
		m.LastSuccessfulChargeAt = &now
		e.grantAccess(m, c, a.Amount, now)
		if !mandateEnded(m) {
			// the next round starts SuccessIntervalDays after the success; this round ends then
			next := rollingbilling.NextRoundAt(now)
			m.NextChargeDueAt = &next
			c.EndAt = &next
		} else {
			c.EndAt = &now
		}
		fx.Charged = true
	case models.BillingCycleStatusPaid:
		// another attempt already paid this cycle, so the customer has paid twice: the money moved, so its access is granted
		// too (the same rule as the old Razorpay stack and the backfill's replay) and a human is asked to consider a refund
		e.grantAccess(m, c, a.Amount, now)
		if !wasFailed { // (a written-off attempt turning out paid was already alerted above)
			fx.Alert = joinAlerts(fx.Alert, fmt.Sprintf("autopay attempt %s was debited but cycle %s was already paid by another attempt: the customer may have been charged twice and need a refund", a.MerchantPaymentID, c.ID))
		}
	default:
		// the customer paid on a cycle we had closed: the money moved, so the access it buys is granted too
		e.grantAccess(m, c, a.Amount, now)
		fx.Alert = joinAlerts(fx.Alert, fmt.Sprintf("autopay attempt %s was debited but cycle %s is %s: the money moved on a closed cycle", a.MerchantPaymentID, c.ID, c.Status))
	}
	return fx
}

// grantAccess extends the mandate's access by what a successful debit of amount buys (rollingbilling.AccessDays) and
// records the days on the cycle. Access is extended even on a mandate that has since ended: the customer paid for it.
func (e *Engine) grantAccess(m *models.AutopayMandate, c *models.AutopayBillingCycle, amount int64, now time.Time) {
	days := rollingbilling.AccessDays(m.BillingFrequency, amount, m.MaxDebitAmount)
	until := rollingbilling.ExtendAccess(m.AccessValidUntil, now, days)
	m.AccessValidUntil = &until
	c.AccessDays += days // a cycle that was paid twice carries both grants
}

// metadataKeyUncountedAttempts is the autopay_billing_cycles.metadata key counting the round's written-off attempts.
const metadataKeyUncountedAttempts = "uncounted_attempts"

// countsTowardLadder decides whether a failure of an open round counts toward the cycle's attempt limit and the
// reduced-amount ladder (rollingbilling.FailureCounts). One that does not is recorded on the cycle as written off, so call it
// only for a failure that is about to be applied.
func countsTowardLadder(c *models.AutopayBillingCycle, f Failure) bool {
	used := c.Metadata.Int(metadataKeyUncountedAttempts)
	if rollingbilling.FailureCounts(f.Code+" "+f.Description, used) {
		return true
	}
	if c.Metadata == nil {
		c.Metadata = utils.Metadata{}
	}
	c.Metadata[metadataKeyUncountedAttempts] = used + 1
	return false
}

// OnChargeFailed applies a failed debit, a failed notification or a failed authorization.
func (e *Engine) OnChargeFailed(s State, f Failure) Effects {
	a, c, m := s.Attempt, s.Cycle, s.Mandate
	switch a.Status {
	case models.ChargeAttemptStatusDebitSucceeded:
		return Effects{Ignored: "stale"} // succeeded is absorbing
	case models.ChargeAttemptStatusDebitFailed:
		return Effects{Ignored: "duplicate"}
	}

	// A late failure on a mandate or cycle that already ended must not revive or re-label it.
	roundOpen := !mandateEnded(m) && c.Status == models.BillingCycleStatusAwaitingPayment
	// Only an open round of a billing cycle has a ladder to decide about (and a dead mandate is cancelled whatever the reason);
	// elsewhere this only picks the analytics event, which a gateway-side failure does not get.
	counts := f.Category != models.FailureCategoryGatewayUnavailable
	if c.CycleNumber > 0 && roundOpen && !f.MandateDead {
		counts = countsTowardLadder(c, f)
	}

	a.Status = models.ChargeAttemptStatusDebitFailed
	category := f.Category
	a.FailureCategory = &category
	a.FailureCode = utils.Truncate(f.Code, 255)
	a.FailureDescription = f.Description
	fx := Effects{Changed: true, PaymentFailed: counts}

	// The authorization / one-time cycle has no retry ladder: the customer pays again or the sync cron closes it.
	if c.CycleNumber == 0 {
		fx.PaymentFailed = true
		return fx
	}
	if !roundOpen {
		return fx
	}

	now := e.Now()
	switch {
	case f.MandateDead:
		fx.MandateCancelled = e.cancelMandate(m, c)
	case !counts:
		// Temporary failure: does not use up one of the counted attempts and does not reduce the next amount. The replacement
		// attempt reuses the number and is created by the next notify run.
		a.CountsTowardAttemptLimit = false
		if c.CountedChargeAttempts > 0 {
			c.CountedChargeAttempts--
		}
		c.NextChargeAttemptAt = &now
	case rollingbilling.IsTerminalFailure(rollingbilling.AttemptAmountsThrough(m.MaxDebitAmount, a.AttemptNumber)):
		// the second consecutive failed attempt at the Rs 99 floor: this attempt's amount and every earlier one of the
		// round follow rollingbilling.AttemptAmount, so the round's failed amounts are exactly attempts 1..n of the ladder
		e.failAllAttempts(m, c)
		c.EndAt = &now
	default:
		next := rollingbilling.NextRetryAfter(c.StartAt, c.CountedChargeAttempts, now)
		c.NextChargeAttemptAt = &next
	}
	c.LastChargeAttemptAt = &now
	return fx
}

// ==================== Mandate lifecycle ====================

// failAllAttempts ends a billing round that failed twice in a row at the Rs 99 floor: the cycle fails and the mandate expires.
// The gateway's mandate is still live, so it is flagged for cancellation at the gateway (see markGatewayCancelPending).
func (e *Engine) failAllAttempts(m *models.AutopayMandate, c *models.AutopayBillingCycle) {
	c.Status = models.BillingCycleStatusFailedAllAttempts
	c.NextChargeAttemptAt = nil
	m.Status = models.MandateStatusExpired
	m.NextChargeDueAt = nil
	markGatewayCancelPending(m)
}

// markGatewayCancelPending flags a mandate that we retired ourselves while the gateway's mandate may still be live:
// the nightly sync cancels it there so it stops incurring the gateway's maintenance fee. Only recurring mandates reach
// it (cycles >= 1 and authorizations exist only for them). The gateway mandate id is not required (Cashfree and PhonePe
// cancel by our merchant_autopay_id).
func markGatewayCancelPending(m *models.AutopayMandate) {
	if m.Metadata == nil {
		m.Metadata = utils.Metadata{}
	}
	m.Metadata[models.MetadataKeyGatewayCancelPending] = true
}

// cancelMandate marks the mandate cancelled and stops its pending cycle. Returns true when a live (active or
// paused) mandate was cancelled, i.e. when the cancelled analytics event should fire.
func (e *Engine) cancelMandate(m *models.AutopayMandate, latest *models.AutopayBillingCycle) bool {
	if mandateEnded(m) {
		return false
	}
	wasLive := m.Status == models.MandateStatusActive || m.Status == models.MandateStatusPaused
	m.Status = models.MandateStatusCancelled
	m.NextChargeDueAt = nil
	e.closeOpenCycle(latest, models.BillingCycleStatusCancelled)
	return wasLive
}

func (e *Engine) expireMandate(m *models.AutopayMandate, latest *models.AutopayBillingCycle) {
	if mandateEnded(m) {
		return
	}
	m.Status = models.MandateStatusExpired
	m.NextChargeDueAt = nil
	e.closeOpenCycle(latest, models.BillingCycleStatusCancelled)
}

// closeOpenCycle ends a round that is still open: it takes the status, loses its retry time and gets its end (a round's
// end_at is NULL while it is open and set when it closes, whichever way).
func (e *Engine) closeOpenCycle(c *models.AutopayBillingCycle, status models.BillingCycleStatus) {
	if c == nil || c.Status != models.BillingCycleStatusAwaitingPayment {
		return
	}
	c.Status = status
	c.NextChargeAttemptAt = nil
	if c.EndAt == nil { // a round has none while it is open; cycle 0 already has its trial end
		now := e.Now()
		c.EndAt = &now
	}
}

// OnMandateStatusChanged applies a mandate state the gateway reports (webhook or FetchMandateStatus). latest is the
// mandate's latest billing cycle (may be nil).
func (e *Engine) OnMandateStatusChanged(m *models.AutopayMandate, latest *models.AutopayBillingCycle, state gateway.MandateState) Effects {
	if mandateEnded(m) {
		return Effects{Ignored: "terminal"}
	}
	switch state {
	case gateway.MandatePaused:
		if m.Status != models.MandateStatusActive {
			return Effects{Ignored: "stale"}
		}
		m.Status = models.MandateStatusPaused
		return Effects{Changed: true}
	case gateway.MandateActive:
		if m.Status != models.MandateStatusPaused {
			return Effects{Ignored: "stale"} // activation of a new mandate is MandateAuthorizationSucceeded
		}
		m.Status = models.MandateStatusActive
		return Effects{Changed: true}
	case gateway.MandateCancelled:
		return Effects{Changed: true, MandateCancelled: e.cancelMandate(m, latest)}
	case gateway.MandateExpired:
		e.expireMandate(m, latest)
		return Effects{Changed: true}
	default:
		return Effects{Ignored: "stale"}
	}
}

// OnMandateAuthorizationSucceeded completes authorization: cycle 0 becomes paid and the mandate becomes active, with
// its first billing date at the mandate's start. State.Cycle/Attempt are the cycle-0 rows. Idempotent.
func (e *Engine) OnMandateAuthorizationSucceeded(s State, gatewayMandateID, gatewayPaymentID string) Effects {
	a, c, m := s.Attempt, s.Cycle, s.Mandate
	if a.Status == models.ChargeAttemptStatusDebitSucceeded {
		return Effects{Ignored: "duplicate"}
	}
	if mandateEnded(m) {
		// the authorization payment moved money on a mandate we had already closed (cancelled, or expired because the
		// customer took too long): a human decides whether to refund it
		// the gateway's mandate is live now and we will never charge it: cancel it there
		if gatewayMandateID != "" && m.GatewayMandateID == nil {
			m.GatewayMandateID = &gatewayMandateID
		}
		markGatewayCancelPending(m)
		return Effects{Changed: true, Ignored: "terminal", Alert: fmt.Sprintf("autopay mandate %s was authorized after it was %s: check whether the customer was charged", m.ID, m.Status)}
	}
	now := e.Now()
	a.Status = models.ChargeAttemptStatusDebitSucceeded
	a.FailureCategory, a.FailureCode, a.FailureDescription = nil, "", ""
	if gatewayPaymentID != "" {
		a.GatewayPaymentID = &gatewayPaymentID
	}
	c.Status = models.BillingCycleStatusPaid
	c.LastChargeAttemptAt = &now

	m.Status = models.MandateStatusActive
	m.LastSuccessfulChargeAt = &now
	m.NextChargeDueAt = m.StartAt
	if c.EndAt != nil { // the trial: cycle 0 runs until cycle 1 starts
		trialEnd := c.EndAt.UTC()
		m.AccessValidUntil = &trialEnd
	}
	if gatewayMandateID != "" {
		m.GatewayMandateID = &gatewayMandateID
	}
	if m.Metadata == nil {
		m.Metadata = utils.Metadata{}
	}
	m.Metadata["authorized_at"] = now.Format(time.RFC3339)
	return Effects{Changed: true, AuthorizationCompleted: true}
}

// OnOneTimePaymentSucceeded applies a successful one-time payment (cycle 0 of a one_time row). A late success on a
// previously failed attempt is a correction (a customer can pay again on the same order or link).
func (e *Engine) OnOneTimePaymentSucceeded(s State) Effects {
	a, c, m := s.Attempt, s.Cycle, s.Mandate
	if a.Status == models.ChargeAttemptStatusDebitSucceeded {
		return Effects{Ignored: "duplicate"}
	}
	now := e.Now()
	fx := Effects{Changed: true, Charged: true, LateSuccessCorrection: a.Status == models.ChargeAttemptStatusDebitFailed}
	a.Status = models.ChargeAttemptStatusDebitSucceeded
	a.FailureCategory, a.FailureCode, a.FailureDescription = nil, "", ""
	c.Status = models.BillingCycleStatusPaid
	c.LastChargeAttemptAt = &now
	if !mandateEnded(m) {
		m.Status = models.MandateStatusActive
	}
	m.LastSuccessfulChargeAt = &now
	// the purchase keeps the duration fixed at creation (the cycle's end_at, equal to the mandate's)
	if end := c.EndAt; end != nil {
		until := end.UTC()
		m.AccessValidUntil = &until
	} else if m.EndAt != nil {
		until := m.EndAt.UTC()
		m.AccessValidUntil = &until
	}
	return fx
}

// joinAlerts concatenates alert messages.
func joinAlerts(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "; " + b
}
