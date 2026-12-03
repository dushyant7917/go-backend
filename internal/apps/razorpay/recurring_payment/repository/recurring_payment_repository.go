package repository

import (
	"encoding/json"
	"time"

	"go-backend/internal/common/rollingbilling"

	"go-backend/internal/apps/razorpay/recurring_payment/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// RecurringPaymentRepository defines the interface for recurring payment data operations
type RecurringPaymentRepository interface {
	// Transaction support
	BeginTransaction() *gorm.DB
	CommitTransaction(tx *gorm.DB) error
	RollbackTransaction(tx *gorm.DB) error

	// RecurringPayment operations
	CreateRecurringPayment(tx *gorm.DB, rp *models.RecurringPayment) error
	FindRecurringPaymentByID(id uuid.UUID) (*models.RecurringPayment, error)
	FindRecurringPaymentsForNotification(windowStart, windowEnd time.Time) ([]models.RecurringPayment, error)
	FindRecurringPaymentsForNewBillingCycle(windowStart, windowEnd time.Time) ([]models.RecurringPayment, error)
	FindRecurringPaymentsForRetry(windowStart, windowEnd time.Time) ([]models.RecurringPayment, error)
	FindActiveRecurringPaymentByUserID(userID uuid.UUID, appName string) (*models.RecurringPayment, error)
	FindRecurringPaymentByTokenID(tokenID string) (*models.RecurringPayment, error)
	FindRecurringPaymentByCustomerID(customerID string) (*models.RecurringPayment, error)
	HasCompletedAuthorizationPayment(userID uuid.UUID, appName string) (bool, error)
	IsSubscriptionActive(userID uuid.UUID, appName string, now time.Time) (bool, error)
	UpdateRecurringPayment(tx *gorm.DB, rp *models.RecurringPayment) error

	// Stale-schedule sweeper and token cancellation (see the service's sweeper.go)
	FindStaleRecurringPayments(windowStart, settledBefore, now time.Time, limit int, excluding []uuid.UUID) ([]models.RecurringPayment, error)
	FindActiveRecurringPaymentsPastEnd(now time.Time, limit int) ([]models.RecurringPayment, error)
	SetNextChargeAtIfStale(id uuid.UUID, next, windowStart time.Time) (bool, error)
	SetCycleNextAttemptAtIfStale(cycleID uuid.UUID, next, windowStart time.Time) (bool, error)
	EndRecurringPaymentIfLive(tx *gorm.DB, id uuid.UUID, status models.RecurringPaymentStatus) (bool, error)
	SetRecurringPaymentStatusIf(id uuid.UUID, from []models.RecurringPaymentStatus, to models.RecurringPaymentStatus) (bool, error)
	CloseBillingCycleIfPending(tx *gorm.DB, cycleID uuid.UUID, status models.BillingCycleStatus) (bool, error)
	FindRecurringPaymentsPendingTokenCancel(limit int) ([]models.RecurringPayment, error)
	ClearGatewayCancelPending(id uuid.UUID) error
	MergeRecurringPaymentMetadata(id uuid.UUID, values map[string]any) error

	// Nightly token-status refresh: the active payments whose attempt is due for debit tonight
	FindActiveRecurringPaymentsWithAttemptDueBefore(cutoff time.Time) ([]models.RecurringPayment, error)

	// BillingCycle operations
	CreateBillingCycle(tx *gorm.DB, bc *models.BillingCycle) error
	FindBillingCycleByID(id uuid.UUID) (*models.BillingCycle, error)
	FindBillingCyclesByRecurringPayment(recurringPaymentID uuid.UUID) ([]models.BillingCycle, error)
	FindLatestBillingCycleByRecurringPayment(recurringPaymentID uuid.UUID) (*models.BillingCycle, error)
	FindPendingBillingCyclesForRetry(retryDate time.Time) ([]models.BillingCycle, error)
	UpdateBillingCycle(tx *gorm.DB, bc *models.BillingCycle) error

	// PaymentAttempt operations
	CreatePaymentAttempt(tx *gorm.DB, pa *models.PaymentAttempt) error
	FindPaymentAttemptByOrderID(orderID string) (*models.PaymentAttempt, error)
	FindPaymentAttemptByPaymentID(paymentID string) (*models.PaymentAttempt, error)
	FindPaymentAttemptByPaymentLinkID(paymentLinkID string) (*models.PaymentAttempt, error)
	FindPaymentAttemptsByBillingCycle(billingCycleID uuid.UUID) ([]models.PaymentAttempt, error)
	FindPendingPaymentAttempts(chargeBefore time.Time) ([]models.PaymentAttempt, error)
	UpdatePaymentAttempt(tx *gorm.DB, pa *models.PaymentAttempt) error

	// Combined operations
	HasPendingPaymentAttemptForBillingCycle(billingCycleID uuid.UUID) (bool, error)
}

// recurringPaymentRepository implements RecurringPaymentRepository interface
type recurringPaymentRepository struct {
	db *gorm.DB
}

// NewRecurringPaymentRepository creates a new instance of RecurringPaymentRepository
func NewRecurringPaymentRepository(db *gorm.DB) RecurringPaymentRepository {
	return &recurringPaymentRepository{db: db}
}

// ==================== Transaction support ====================

// BeginTransaction starts a new database transaction
func (r *recurringPaymentRepository) BeginTransaction() *gorm.DB {
	return r.db.Begin()
}

// CommitTransaction commits a transaction
func (r *recurringPaymentRepository) CommitTransaction(tx *gorm.DB) error {
	return tx.Commit().Error
}

// RollbackTransaction rolls back a transaction
func (r *recurringPaymentRepository) RollbackTransaction(tx *gorm.DB) error {
	return tx.Rollback().Error
}

// getDB returns the transaction db if provided, otherwise returns the default db
func (r *recurringPaymentRepository) getDB(tx *gorm.DB) *gorm.DB {
	if tx != nil {
		return tx
	}
	return r.db
}

// ==================== RecurringPayment operations ====================

// CreateRecurringPayment creates a new recurring payment in the database
func (r *recurringPaymentRepository) CreateRecurringPayment(tx *gorm.DB, rp *models.RecurringPayment) error {
	return r.getDB(tx).Create(rp).Error
}

// FindRecurringPaymentByID retrieves a recurring payment by its ID
func (r *recurringPaymentRepository) FindRecurringPaymentByID(id uuid.UUID) (*models.RecurringPayment, error) {
	var rp models.RecurringPayment
	err := r.db.Where("id = ?", id).First(&rp).Error
	if err != nil {
		return nil, err
	}
	return &rp, nil
}

// FindRecurringPaymentsForNotification finds recurring payments needing pre-debit notification
// Finds payments where next_charge_at is within the notification window (48-72 hours away)
func (r *recurringPaymentRepository) FindRecurringPaymentsForNotification(windowStart, windowEnd time.Time) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	err := r.db.Where("status = ? AND next_charge_at >= ? AND next_charge_at <= ?",
		models.RecurringPaymentStatusActive, windowStart, windowEnd).
		Find(&rps).Error
	if err != nil {
		return nil, err
	}
	return rps, nil
}

// FindRecurringPaymentsForNewBillingCycle finds recurring payments ready for a new billing cycle
// Only returns payments whose latest billing cycle is closed: paid (cycle 0 authorization is always paid), or
// failed/skipped/cancelled on a payment that is still active (the next round starts either way)
func (r *recurringPaymentRepository) FindRecurringPaymentsForNewBillingCycle(windowStart, windowEnd time.Time) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	// Find active recurring payments where:
	// 1. next_charge_at is in the notification window (billingwindow.Bounds)
	// 2. Latest billing cycle is closed, i.e. not pending (cycle 0 authorization is always paid, so first billing cycle qualifies)
	// 3. Mandate hasn't expired (end_at is null OR end_at > window_end)
	err := r.db.Raw(`
		SELECT rp.*
		FROM recurring_payments rp
		WHERE rp.status = ?
		AND rp.next_charge_at >= ?
		AND rp.next_charge_at <= ?
		AND (rp.end_at IS NULL OR rp.end_at > ?)
		AND (
			-- Latest billing cycle is paid
			SELECT bc.status
			FROM billing_cycles bc
			WHERE bc.recurring_payment_id = rp.id
			ORDER BY bc.cycle_number DESC
			LIMIT 1
		) <> ?
	`, models.RecurringPaymentStatusActive, windowStart, windowEnd, windowEnd, models.BillingCycleStatusPending).
		Scan(&rps).Error
	if err != nil {
		return nil, err
	}
	return rps, nil
}

// FindRecurringPaymentsForRetry finds active recurring payments whose latest billing cycle is pending
// and has next_attempt_at in the notification window (billingwindow.Bounds)
func (r *recurringPaymentRepository) FindRecurringPaymentsForRetry(windowStart, windowEnd time.Time) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	// Find active recurring payments where:
	// 1. Latest billing cycle status is pending
	// 2. Latest billing cycle's next_attempt_at is in the notification window (billingwindow.Bounds)
	err := r.db.Raw(`
		SELECT rp.*
		FROM recurring_payments rp
		WHERE rp.status = ?
		AND EXISTS (
			SELECT 1 FROM billing_cycles bc
			WHERE bc.recurring_payment_id = rp.id
			AND bc.status = ?
			AND bc.next_attempt_at >= ?
			AND bc.next_attempt_at <= ?
			AND bc.cycle_number = (
				SELECT MAX(cycle_number)
				FROM billing_cycles
				WHERE recurring_payment_id = rp.id
			)
		)
	`, models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, windowStart, windowEnd).
		Scan(&rps).Error
	if err != nil {
		return nil, err
	}
	return rps, nil
}

// UpdateRecurringPayment updates an existing recurring payment
func (r *recurringPaymentRepository) UpdateRecurringPayment(tx *gorm.DB, rp *models.RecurringPayment) error {
	return r.getDB(tx).Save(rp).Error
}

// FindActiveRecurringPaymentByUserID finds an active recurring payment for a user and app
func (r *recurringPaymentRepository) FindActiveRecurringPaymentByUserID(userID uuid.UUID, appName string) (*models.RecurringPayment, error) {
	var rp models.RecurringPayment
	err := r.db.Where("user_id = ? AND app_name = ? AND status = ?",
		userID, appName, models.RecurringPaymentStatusActive).
		First(&rp).Error
	if err != nil {
		return nil, err
	}
	return &rp, nil
}

// FindRecurringPaymentByTokenID finds a recurring payment by its Razorpay token ID
func (r *recurringPaymentRepository) FindRecurringPaymentByTokenID(tokenID string) (*models.RecurringPayment, error) {
	var rp models.RecurringPayment
	err := r.db.Where("token_id = ?", tokenID).First(&rp).Error
	if err != nil {
		return nil, err
	}
	return &rp, nil
}

// FindRecurringPaymentByCustomerID finds the most recent recurring payment by Razorpay customer ID
// that is in 'created' status and does not yet have a token_id assigned.
func (r *recurringPaymentRepository) FindRecurringPaymentByCustomerID(customerID string) (*models.RecurringPayment, error) {
	var rp models.RecurringPayment
	err := r.db.Where("razorpay_customer_id = ? AND status = ? AND (token_id IS NULL OR token_id = '')",
		customerID, models.RecurringPaymentStatusCreated).
		Order("created_at DESC").
		First(&rp).Error
	if err != nil {
		return nil, err
	}
	return &rp, nil
}

// HasCompletedAuthorizationPayment checks if user has ever completed authorization
// Checks for authorized_at key in metadata (set when cycle 0 payment is captured)
func (r *recurringPaymentRepository) HasCompletedAuthorizationPayment(userID uuid.UUID, appName string) (bool, error) {
	var count int64
	err := r.db.Model(&models.RecurringPayment{}).
		Where("user_id = ? AND app_name = ?", userID, appName).
		Where("metadata ? 'authorized_at'").
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// IsSubscriptionActive returns true if the user has access to the app: one query on the recurring payments, for
// recurring mandates and one-time payments alike. access_valid_until is set when the authorization / one-time payment
// succeeds and extended by every successful charge (see handlePaymentCaptured); NULL means no access. Access lasts until
// then plus rollingbilling.OldStackAccessGrace (cycle 0 ends that long before the first billing date), and an ACTIVE recurring mandate (a
// token: one we are still charging, possibly in a retry round) keeps it for up to rollingbilling.ActiveMandateAccessWindow
// past that date. A one-time purchase (no token) stays "active" for ever, so it never gets that window. Checks across all
// recurring payments for the user to handle the double-authorization edge case.
func (r *recurringPaymentRepository) IsSubscriptionActive(userID uuid.UUID, appName string, now time.Time) (bool, error) {
	var count int64
	err := r.db.Raw(`
		SELECT COUNT(*)
		FROM recurring_payments rp
		WHERE rp.user_id = ?
		  AND rp.app_name = ?
		  AND rp.deleted_at IS NULL
		  AND rp.access_valid_until IS NOT NULL
		  AND (rp.access_valid_until > ? OR (rp.token_id IS NOT NULL AND rp.status = ? AND rp.access_valid_until > ?))
	`, userID, appName, now.Add(-rollingbilling.OldStackAccessGrace), models.RecurringPaymentStatusActive, now.Add(-rollingbilling.ActiveMandateAccessWindow)).Scan(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ==================== BillingCycle operations ====================

// CreateBillingCycle creates a new billing cycle in the database
func (r *recurringPaymentRepository) CreateBillingCycle(tx *gorm.DB, bc *models.BillingCycle) error {
	return r.getDB(tx).Create(bc).Error
}

// FindBillingCycleByID retrieves a billing cycle by its ID
func (r *recurringPaymentRepository) FindBillingCycleByID(id uuid.UUID) (*models.BillingCycle, error) {
	var bc models.BillingCycle
	err := r.db.Where("id = ?", id).First(&bc).Error
	if err != nil {
		return nil, err
	}
	return &bc, nil
}

// FindBillingCyclesByRecurringPayment retrieves all billing cycles for a recurring payment
func (r *recurringPaymentRepository) FindBillingCyclesByRecurringPayment(recurringPaymentID uuid.UUID) ([]models.BillingCycle, error) {
	var bcs []models.BillingCycle
	err := r.db.Where("recurring_payment_id = ?", recurringPaymentID).
		Order("cycle_number ASC").
		Find(&bcs).Error
	if err != nil {
		return nil, err
	}
	return bcs, nil
}

// FindLatestBillingCycleByRecurringPayment retrieves the latest billing cycle for a recurring payment
func (r *recurringPaymentRepository) FindLatestBillingCycleByRecurringPayment(recurringPaymentID uuid.UUID) (*models.BillingCycle, error) {
	var bc models.BillingCycle
	err := r.db.Where("recurring_payment_id = ?", recurringPaymentID).
		Order("cycle_number DESC").
		First(&bc).Error
	if err != nil {
		return nil, err
	}
	return &bc, nil
}

// FindStaleRecurringPayments returns, oldest first, the active recurring payments (with a token) that the notice crons
// would never select again (their finders only look back to windowStart), so they would silently stop billing:
//   - the latest cycle is closed (paid, or failed/skipped/cancelled on a payment that is still active), was closed before
//     settledBefore (not a transition in progress) and next_charge_at is NULL or older than windowStart;
//   - or the latest cycle (>= 1) is still pending with NO live attempt (created/pending) and its next_attempt_at is NULL
//     or older than windowStart.
//
// Payments flagged for token cancellation, past their own end_at, or without a token (one-time payments) are excluded.
func (r *recurringPaymentRepository) FindStaleRecurringPayments(windowStart, settledBefore, now time.Time, limit int, excluding []uuid.UUID) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	args := []interface{}{
		models.RecurringPaymentStatusActive, now,
		models.BillingCycleStatusPending, settledBefore, windowStart,
		models.BillingCycleStatusPending, windowStart,
		models.PaymentAttemptStatusCreated, models.PaymentAttemptStatusPending,
	}
	// the sweeper leaves out what it has already looked at and skipped in this run, so a row that cannot be healed does not
	// use up its page (an empty list is left out of the SQL: NOT IN over an empty list would match nothing)
	notExcluded := ""
	if len(excluding) > 0 {
		notExcluded = "AND rp.id NOT IN ?"
		args = append(args, excluding)
	}
	args = append(args, models.BillingCycleStatusPending, limit)
	err := r.db.Raw(`
		SELECT rp.*
		  FROM recurring_payments rp
		  JOIN LATERAL (SELECT bc.* FROM billing_cycles bc WHERE bc.recurring_payment_id = rp.id ORDER BY bc.cycle_number DESC LIMIT 1) lc ON true
		 WHERE rp.deleted_at IS NULL
		   AND rp.status = ?
		   AND rp.token_id IS NOT NULL
		   AND rp.razorpay_customer_id IS NOT NULL
		   AND (rp.end_at IS NULL OR rp.end_at > ?)
		   AND COALESCE(rp.metadata ->> '`+rollingbilling.GatewayCancelPendingKey+`', '') <> 'true'
		   AND (
		        (lc.status <> ? AND lc.updated_at <= ? AND (rp.next_charge_at IS NULL OR rp.next_charge_at < ?))
		     OR (lc.status = ? AND lc.cycle_number >= 1 AND (lc.next_attempt_at IS NULL OR lc.next_attempt_at < ?)
		         AND NOT EXISTS (SELECT 1 FROM payment_attempts pa
		                          WHERE pa.billing_cycle_id = lc.id AND pa.status IN (?, ?)))
		   )
		   `+notExcluded+`
		 ORDER BY CASE WHEN lc.status = ? THEN lc.next_attempt_at ELSE rp.next_charge_at END ASC NULLS FIRST
		 LIMIT ?`, args...,
	).Scan(&rps).Error
	return rps, err
}

// FindActiveRecurringPaymentsPastEnd returns active recurring payments (with a token) whose own end_at has passed: the
// token has expired at Razorpay, so they are expired here instead of being rescheduled.
func (r *recurringPaymentRepository) FindActiveRecurringPaymentsPastEnd(now time.Time, limit int) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	err := r.db.Where("status = ? AND token_id IS NOT NULL AND end_at IS NOT NULL AND end_at <= ?", models.RecurringPaymentStatusActive, now).
		Order("end_at ASC").Limit(limit).Find(&rps).Error
	return rps, err
}

// SetNextChargeAtIfStale moves the payment's next_charge_at to next only while it is still active and the date is still
// NULL or older than windowStart (atomic: a webhook or cron that moved it in the meantime wins). Reports whether it moved.
func (r *recurringPaymentRepository) SetNextChargeAtIfStale(id uuid.UUID, next, windowStart time.Time) (bool, error) {
	res := r.db.Model(&models.RecurringPayment{}).
		Where("id = ? AND status = ? AND (next_charge_at IS NULL OR next_charge_at < ?)", id, models.RecurringPaymentStatusActive, windowStart).
		Update("next_charge_at", next)
	return res.RowsAffected > 0, res.Error
}

// SetCycleNextAttemptAtIfStale is SetNextChargeAtIfStale for a pending cycle's next_attempt_at. It also re-checks that the
// cycle still has NO live attempt (created / pending): the sweeper's Razorpay calls can take minutes, and an attempt created
// in the meantime must not be given a second order.
func (r *recurringPaymentRepository) SetCycleNextAttemptAtIfStale(cycleID uuid.UUID, next, windowStart time.Time) (bool, error) {
	res := r.db.Model(&models.BillingCycle{}).
		Where(`id = ? AND status = ? AND (next_attempt_at IS NULL OR next_attempt_at < ?)
		       AND NOT EXISTS (SELECT 1 FROM payment_attempts pa WHERE pa.billing_cycle_id = billing_cycles.id AND pa.status IN (?, ?))`,
			cycleID, models.BillingCycleStatusPending, windowStart, models.PaymentAttemptStatusCreated, models.PaymentAttemptStatusPending).
		Update("next_attempt_at", next)
	return res.RowsAffected > 0, res.Error
}

// EndRecurringPaymentIfLive ends a payment whose Razorpay token is gone (status cancelled / expired) and stops its scheduling:
// ONLY the columns it changes, and only while the payment is still active / paused / created, so a webhook that updated the row meanwhile (a payment that extended access, say) is not
// overwritten by a stale copy the way a full save would. Reports whether it changed the row.
func (r *recurringPaymentRepository) EndRecurringPaymentIfLive(tx *gorm.DB, id uuid.UUID, status models.RecurringPaymentStatus) (bool, error) {
	res := r.getDB(tx).Model(&models.RecurringPayment{}).
		Where("id = ? AND status IN ?", id, []models.RecurringPaymentStatus{models.RecurringPaymentStatusActive, models.RecurringPaymentStatusPaused, models.RecurringPaymentStatusCreated}).
		Updates(map[string]interface{}{"status": status, "next_charge_at": nil})
	return res.RowsAffected > 0, res.Error
}

// SetRecurringPaymentStatusIf changes ONLY the status of a payment that is still in one of the from statuses (atomic: a
// webhook or cron that moved it first wins). The token-status refresh holds its copy of the payment across slow Razorpay
// calls, so a full save of that copy could undo a payment that was recorded meanwhile. Reports whether it changed the row.
func (r *recurringPaymentRepository) SetRecurringPaymentStatusIf(id uuid.UUID, from []models.RecurringPaymentStatus, to models.RecurringPaymentStatus) (bool, error) {
	res := r.db.Model(&models.RecurringPayment{}).Where("id = ? AND status IN ?", id, from).Update("status", to)
	return res.RowsAffected > 0, res.Error
}

// FindActiveRecurringPaymentsWithAttemptDueBefore returns the active payments (with a token) that have a pre-debit-notified
// attempt (created / pending) in an open round whose debit is due by cutoff: the payments tonight's charge runs will debit.
func (r *recurringPaymentRepository) FindActiveRecurringPaymentsWithAttemptDueBefore(cutoff time.Time) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	err := r.db.Raw(`
		SELECT rp.*
		  FROM recurring_payments rp
		 WHERE rp.deleted_at IS NULL
		   AND rp.status = ?
		   AND rp.token_id IS NOT NULL
		   AND rp.razorpay_customer_id IS NOT NULL
		   AND rp.id IN (SELECT bc.recurring_payment_id
		                   FROM billing_cycles bc
		                   JOIN payment_attempts pa ON pa.billing_cycle_id = bc.id
		                  WHERE bc.status = ?
		                    AND bc.next_attempt_at IS NOT NULL AND bc.next_attempt_at <= ?
		                    AND pa.status IN (?, ?))`,
		models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, cutoff,
		models.PaymentAttemptStatusCreated, models.PaymentAttemptStatusPending,
	).Scan(&rps).Error
	return rps, err
}

// CloseBillingCycleIfPending closes an open round (status, no retry date, end_at) only while it is still pending.
func (r *recurringPaymentRepository) CloseBillingCycleIfPending(tx *gorm.DB, cycleID uuid.UUID, status models.BillingCycleStatus) (bool, error) {
	res := r.getDB(tx).Model(&models.BillingCycle{}).
		Where("id = ? AND status = ?", cycleID, models.BillingCycleStatusPending).
		Updates(map[string]interface{}{"status": status, "next_attempt_at": nil, "end_at": gorm.Expr("COALESCE(end_at, now())")})
	return res.RowsAffected > 0, res.Error
}

// FindRecurringPaymentsPendingTokenCancel returns the expired / cancelled recurring payments we retired ourselves whose
// Razorpay token has not been confirmed cancelled yet (metadata.gateway_cancel_pending = true): never-tried ones first, then the
// least recently tried (metadata.gateway_cancel_last_tried_at), updated_at breaking ties.
func (r *recurringPaymentRepository) FindRecurringPaymentsPendingTokenCancel(limit int) ([]models.RecurringPayment, error) {
	var rps []models.RecurringPayment
	err := r.db.Where("status IN ? AND token_id IS NOT NULL AND metadata ->> '"+rollingbilling.GatewayCancelPendingKey+"' = 'true'",
		[]models.RecurringPaymentStatus{models.RecurringPaymentStatusExpired, models.RecurringPaymentStatusCancelled}).
		// never tried first, then least recently tried: rows that stay flagged take turns instead of holding the front for ever
		Order("metadata ->> '" + rollingbilling.GatewayCancelLastTriedKey + "' ASC NULLS FIRST, updated_at ASC").
		Limit(limit).Find(&rps).Error
	return rps, err
}

// ClearGatewayCancelPending removes the cancellation flag (and when it was tried) WITHOUT touching updated_at.
func (r *recurringPaymentRepository) ClearGatewayCancelPending(id uuid.UUID) error {
	return r.db.Model(&models.RecurringPayment{}).Where("id = ?", id).
		UpdateColumn("metadata", gorm.Expr("metadata - ?::text - ?::text - ?::text", rollingbilling.GatewayCancelPendingKey, rollingbilling.GatewayCancelFirstTriedKey, rollingbilling.GatewayCancelLastTriedKey)).Error
}

// MergeRecurringPaymentMetadata sets the given metadata keys, leaving the others and every column but metadata (updated_at
// included) as they are.
func (r *recurringPaymentRepository) MergeRecurringPaymentMetadata(id uuid.UUID, values map[string]any) error {
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return r.db.Model(&models.RecurringPayment{}).Where("id = ?", id).
		UpdateColumn("metadata", gorm.Expr("COALESCE(metadata, '{}'::jsonb) || ?::jsonb", string(raw))).Error
}

// FindPendingBillingCyclesForRetry finds billing cycles that need retry processing
func (r *recurringPaymentRepository) FindPendingBillingCyclesForRetry(retryDate time.Time) ([]models.BillingCycle, error) {
	var bcs []models.BillingCycle
	err := r.db.Where("status = ? AND next_attempt_at <= ?", models.BillingCycleStatusPending, retryDate).
		Find(&bcs).Error
	if err != nil {
		return nil, err
	}
	return bcs, nil
}

// UpdateBillingCycle updates an existing billing cycle
func (r *recurringPaymentRepository) UpdateBillingCycle(tx *gorm.DB, bc *models.BillingCycle) error {
	return r.getDB(tx).Save(bc).Error
}

// ==================== PaymentAttempt operations ====================

// CreatePaymentAttempt creates a new payment attempt in the database
func (r *recurringPaymentRepository) CreatePaymentAttempt(tx *gorm.DB, pa *models.PaymentAttempt) error {
	return r.getDB(tx).Create(pa).Error
}

// FindPaymentAttemptByOrderID retrieves a payment attempt by Razorpay order ID
func (r *recurringPaymentRepository) FindPaymentAttemptByOrderID(orderID string) (*models.PaymentAttempt, error) {
	var pa models.PaymentAttempt
	err := r.db.Where("razorpay_order_id = ?", orderID).First(&pa).Error
	if err != nil {
		return nil, err
	}
	return &pa, nil
}

// FindPaymentAttemptByPaymentID retrieves a payment attempt by Razorpay payment ID
func (r *recurringPaymentRepository) FindPaymentAttemptByPaymentID(paymentID string) (*models.PaymentAttempt, error) {
	var pa models.PaymentAttempt
	err := r.db.Where("razorpay_payment_id = ?", paymentID).First(&pa).Error
	if err != nil {
		return nil, err
	}
	return &pa, nil
}

// FindPaymentAttemptByPaymentLinkID retrieves a payment attempt by Razorpay payment link ID stored in metadata
func (r *recurringPaymentRepository) FindPaymentAttemptByPaymentLinkID(paymentLinkID string) (*models.PaymentAttempt, error) {
	var pa models.PaymentAttempt
	err := r.db.Where("metadata->>'razorpay_payment_link_id' = ?", paymentLinkID).First(&pa).Error
	if err != nil {
		return nil, err
	}
	return &pa, nil
}

// FindPaymentAttemptsByBillingCycle retrieves all payment attempts for a billing cycle
func (r *recurringPaymentRepository) FindPaymentAttemptsByBillingCycle(billingCycleID uuid.UUID) ([]models.PaymentAttempt, error) {
	var pas []models.PaymentAttempt
	err := r.db.Where("billing_cycle_id = ?", billingCycleID).
		Order("attempt_number ASC").
		Find(&pas).Error
	if err != nil {
		return nil, err
	}
	return pas, nil
}

// FindPendingPaymentAttempts finds payment attempts where billing_cycle.next_attempt_at has passed
// Filters by status (created/pending) and joins with billing_cycles to check next_attempt_at
func (r *recurringPaymentRepository) FindPendingPaymentAttempts(chargeBefore time.Time) ([]models.PaymentAttempt, error) {
	var pas []models.PaymentAttempt
	err := r.db.Table("payment_attempts pa").
		Select("pa.*").
		Joins("JOIN billing_cycles bc ON bc.id = pa.billing_cycle_id").
		Where("pa.status IN ?", []models.PaymentAttemptStatus{models.PaymentAttemptStatusCreated, models.PaymentAttemptStatusPending}).
		Where("bc.status = ?", models.BillingCycleStatusPending).
		Where("bc.next_attempt_at IS NOT NULL AND bc.next_attempt_at <= ?", chargeBefore).
		Find(&pas).Error
	if err != nil {
		return nil, err
	}
	return pas, nil
}

// UpdatePaymentAttempt updates an existing payment attempt
func (r *recurringPaymentRepository) UpdatePaymentAttempt(tx *gorm.DB, pa *models.PaymentAttempt) error {
	return r.getDB(tx).Save(pa).Error
}

// ==================== Combined operations ====================

// HasPendingPaymentAttemptForBillingCycle checks if there's a pending payment attempt for a billing cycle
func (r *recurringPaymentRepository) HasPendingPaymentAttemptForBillingCycle(billingCycleID uuid.UUID) (bool, error) {
	var count int64
	err := r.db.Model(&models.PaymentAttempt{}).
		Where("billing_cycle_id = ? AND status IN ?",
			billingCycleID,
			[]models.PaymentAttemptStatus{models.PaymentAttemptStatusCreated, models.PaymentAttemptStatusPending}).
		Count(&count).Error

	if err != nil {
		return false, err
	}
	return count > 0, nil
}
