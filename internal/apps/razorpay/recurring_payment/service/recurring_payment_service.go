package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	metaEventSvc "go-backend/internal/apps/meta_event/service"
	metaDatasetRepository "go-backend/internal/apps/metadataset/config/repository"
	"go-backend/internal/apps/posthog/config/repository"
	clientModels "go-backend/internal/apps/razorpay/config/models"
	razorpayConfigRepository "go-backend/internal/apps/razorpay/config/repository"
	"go-backend/internal/apps/razorpay/recurring_payment/models"
	repo "go-backend/internal/apps/razorpay/recurring_payment/repository"
	userModels "go-backend/internal/apps/user/models"
	userRepo "go-backend/internal/apps/user/repository"
	"go-backend/internal/common/billingwindow"
	"go-backend/internal/common/parallel"
	"go-backend/internal/common/paymentanalytics"
	"go-backend/internal/common/rollingbilling"
	pkgrazorpay "go-backend/pkg/razorpay"

	"go-backend/pkg/analytics"
	"go-backend/pkg/notification"
	"go-backend/pkg/utils"

	"github.com/getsentry/sentry-go"

	"github.com/google/uuid"
	razorpay "github.com/razorpay/razorpay-go"
	rzperrors "github.com/razorpay/razorpay-go/errors"
	"gorm.io/gorm"
)

// RecurringPaymentService defines the interface for recurring payment business logic
type RecurringPaymentService interface {
	// API endpoints
	CreateAuthorizationOrder(req models.CreateAuthorizationOrderRequest) (*models.AuthorizationOrderResponse, error)
	CreateRegistrationLink(req models.CreateRegistrationLinkRequest) (*models.RegistrationLinkResponse, error)
	VerifyAuthorizationPayment(req models.VerifyAuthorizationPaymentRequest) (*models.RecurringPaymentResponse, error)
	CreateOneTimePaymentOrder(req models.CreateOneTimePaymentOrderRequest) (*models.OneTimePaymentOrderResponse, error)
	CreateOneTimePaymentLink(req models.CreateOneTimePaymentLinkRequest) (*models.OneTimePaymentLinkResponse, error)
	VerifyOneTimePayment(req models.VerifyOneTimePaymentRequest) (*models.RecurringPaymentResponse, error)
	GetRecurringPaymentByID(id uuid.UUID) (*models.RecurringPaymentResponse, error)
	GetRecurringPaymentStatus(userID uuid.UUID, appName string) (*models.RecurringPaymentStatusResponse, error)
	HandleWebhook(payload []byte, signature string) error

	// WaitForEvents blocks until the background analytics events are delivered (crons call it before exiting).
	WaitForEvents()

	// Cron job methods
	ProcessNewBillingCycles() error  // Cron A: Create new billing cycles and send notifications
	RetryFailedBillingCycles() error // Cron B: Retry failed billing cycles
	ChargePendingPayments() error    // Cron C: Charge pending payment attempts via Razorpay SDK
	ReconcilePayments() error        // Cron D: Sync state from Razorpay for missed webhooks

	// Steps of every reconcile_payments run (12:55 and 5:20 AM IST; see sweeper.go)
	RefreshTokenStatuses() error // sync the Razorpay token status of the payments tonight's crons are about to notify or debit
	HealStaleSchedules() error   // put payments the notice crons can never pick up back on schedule
	CancelRetiredTokens() error  // cancel, at Razorpay, the tokens of payments we expired ourselves
}

// recurringPaymentService implements RecurringPaymentService interface
type recurringPaymentService struct {
	repo        repo.RecurringPaymentRepository
	configRepo  razorpayConfigRepository.RazorpayConfigRepository
	userRepo    userRepo.UserRepository
	clientCache map[string]*razorpay.Client
	configCache map[string]*clientModels.RazorpayConfig
	cacheMutex  sync.RWMutex
	// meta and posthog build and send the Meta CAPI and PostHog events (shared with the autopay system).
	meta    *paymentanalytics.MetaPublisher
	posthog *paymentanalytics.PostHogPublisher
	// Per-resource rate limiters for cron job Razorpay API calls (90 req/min assumed)
	orderLimiter   *rate.Limiter
	paymentLimiter *rate.Limiter
	// events tracks the analytics goroutines (PostHog, Meta) so a cron can wait for them before it exits.
	events sync.WaitGroup
	// newTokenClient builds the thin pkg/razorpay client used for token fetch / cancel (the SDK above has no status codes).
	newTokenClient pkgrazorpay.ClientFactory
}

// razorpayAPIRateLimit is the assumed per-resource rate limit (90 req/min = 1.5 req/sec).
// Burst of 5 absorbs brief spikes without exceeding the per-minute budget meaningfully.
const razorpayAPIRateLimit = rate.Limit(90.0 / 60.0)
const razorpayAPIBurst = 5

// NewRecurringPaymentService creates a new instance of RecurringPaymentService
func NewRecurringPaymentService(
	repo repo.RecurringPaymentRepository,
	configRepo razorpayConfigRepository.RazorpayConfigRepository,
	userRepo userRepo.UserRepository,
	metaDatasetRepo metaDatasetRepository.MetaDatasetConfigRepository,
	posthogConfigRepo repository.PostHogConfigRepository,
	metaEventService metaEventSvc.MetaEventService,
) RecurringPaymentService {
	return &recurringPaymentService{
		repo:           repo,
		configRepo:     configRepo,
		userRepo:       userRepo,
		clientCache:    make(map[string]*razorpay.Client),
		configCache:    make(map[string]*clientModels.RazorpayConfig),
		orderLimiter:   rate.NewLimiter(razorpayAPIRateLimit, razorpayAPIBurst),
		paymentLimiter: rate.NewLimiter(razorpayAPIRateLimit, razorpayAPIBurst),
		newTokenClient: pkgrazorpay.NewFactory(),
		meta:           &paymentanalytics.MetaPublisher{Events: metaEventService, Configs: metaDatasetRepo, Client: notification.NewMetaDatasetClient(), FindUser: userRepo.FindByID},
		posthog:        &paymentanalytics.PostHogPublisher{Configs: posthogConfigRepo, Client: analytics.NewPostHogClient(), FindUser: userRepo.FindByID},
	}
}

// ==================== Cache Helpers ====================

// getRazorpayClient returns a cached Razorpay client or creates a new one
func (s *recurringPaymentService) getRazorpayClient(config *clientModels.RazorpayConfig) *razorpay.Client {
	cacheKey := config.AppName + ":" + config.Environment

	s.cacheMutex.RLock()
	cachedClient, exists := s.clientCache[cacheKey]
	s.cacheMutex.RUnlock()

	if exists {
		return cachedClient
	}

	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()

	if cachedClient, exists := s.clientCache[cacheKey]; exists {
		return cachedClient
	}

	newClient := razorpay.NewClient(config.RazorpayKeyID, config.RazorpayKeySecret)
	s.clientCache[cacheKey] = newClient

	fmt.Printf("[getRazorpayClient] Created and cached new Razorpay client for app: %s\n", config.AppName)
	return newClient
}

// getConfig returns a cached Razorpay config or fetches from database
func (s *recurringPaymentService) getConfig(appName string) (*clientModels.RazorpayConfig, error) {
	env := utils.GetEnv("GO_ENV", "local")
	cacheKey := appName + ":" + env

	s.cacheMutex.RLock()
	cachedConfig, exists := s.configCache[cacheKey]
	s.cacheMutex.RUnlock()

	if exists {
		return cachedConfig, nil
	}

	s.cacheMutex.Lock()
	defer s.cacheMutex.Unlock()

	if cachedConfig, exists := s.configCache[cacheKey]; exists {
		return cachedConfig, nil
	}

	config, err := s.configRepo.FindByAppNameAndEnv(appName, env)
	if err != nil {
		return nil, err
	}

	s.configCache[cacheKey] = config
	fmt.Printf("[getConfig] Fetched and cached config for app: %s\n", appName)
	return config, nil
}

// async runs fn in the background and tracks it: analytics must never block a payment, but a cron process exits as
// soon as its job returns, so WaitForEvents lets it flush them first. A panic in fn is logged and reported.
func (s *recurringPaymentService) async(fn func()) {
	s.events.Add(1)
	go func() {
		defer s.events.Done()
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("[recurring_payment events] PANIC: %v\n", r)
				sentry.CaptureException(fmt.Errorf("[recurring_payment events] panic: %v", r))
			}
		}()
		fn()
	}()
}

// WaitForEvents blocks until every analytics event started so far has been delivered. Cron binaries call it before
// exiting.
func (s *recurringPaymentService) WaitForEvents() { s.events.Wait() }

// ==================== Generic Helpers ====================

// waitForRateLimit blocks until the rate limiter grants a token.
// Uses context.Background() because cron jobs have no cancellation context.
func waitForRateLimit(limiter *rate.Limiter) {
	_ = limiter.Wait(context.Background())
}

// transientErrorDescriptionPhrases are substrings (matched case-insensitively) in a
// Razorpay error description that signal a transient gateway/processing failure worth
// retrying, even though the SDK wraps them as *BadRequestError (see the quirk below).
// Example seen in production: "Payment timed out. Please try again."
var transientErrorDescriptionPhrases = []string{
	"timed out",
	"please try again",
	"too many requests", // rate limited (HTTP 429) — back off and retry
	"rate limit",
}

// hasTransientErrorDescription reports whether the error's description matches a known
// transient phrase. Best-effort heuristic — Razorpay does not expose a machine-readable
// "retryable" flag, so we string-match the human-readable description.
func hasTransientErrorDescription(err error) bool {
	desc := strings.ToLower(extractRazorpayError(err).Description)
	if desc == "" {
		return false
	}
	for _, phrase := range transientErrorDescriptionPhrases {
		if strings.Contains(desc, phrase) {
			return true
		}
	}
	return false
}

// isRetryableRazorpayError returns true for transient errors that are safe to retry.
//
// In practice the razorpay-go SDK switches on a JSON `internal_error_code` field that
// Razorpay's public API does not populate, so it wraps ALL HTTP error responses
// (including genuine 5xx and transient gateway timeouts) as *BadRequestError. We treat
// *BadRequestError as non-retryable by default — a 4xx is usually a business error (bad
// token, mandate cancelled) that won't resolve on retry — EXCEPT when its description
// matches a known transient phrase (e.g. "Payment timed out. Please try again."), which
// we do retry. Transport-level failures (timeouts, connection resets), returned by the
// SDK as the raw error, are always retryable. Safe for idempotent calls (Order.Create,
// Order.Fetch) and for CreateRecurringPayment, which is protected by Razorpay's
// order-level idempotency (one charge per order_id).
func isRetryableRazorpayError(err error) bool {
	if err == nil {
		return false
	}
	var badReq *rzperrors.BadRequestError
	if errors.As(err, &badReq) {
		return hasTransientErrorDescription(err)
	}
	return true
}

// callWithRetry calls fn up to 3 times, backing off 1s then 2s between attempts.
// Retries only errors deemed transient by isRetryableRazorpayError; other errors
// (e.g. business 4xx) return immediately.
func callWithRetry(logPrefix string, fn func() (map[string]interface{}, error)) (map[string]interface{}, error) {
	delays := []time.Duration{time.Second, 2 * time.Second}
	var lastErr error
	for attempt := range 3 {
		result, err := fn()
		if err == nil {
			return result, nil
		}
		lastErr = err
		if !isRetryableRazorpayError(err) || attempt == 2 {
			break
		}
		fmt.Printf("[%s] attempt %d failed (%v), retrying in %s\n", logPrefix, attempt+1, err, delays[attempt])
		time.Sleep(delays[attempt])
	}
	return nil, lastErr
}

// scheduleRetry calculates and sets the next retry time for a billing round (a billing cycle) after an attempt failed at
// failedAt, countedAttempts being the attempts so far that count. Retry pattern: T+3, T+6, T+9... days from the round's start,
// but never sooner than about 3 days after this failure (see rollingbilling.NextRetryAfter).
func scheduleRetry(billingCycle *models.BillingCycle, countedAttempts int, failedAt time.Time) {
	nextRetry := rollingbilling.NextRetryAfter(billingCycle.StartAt, countedAttempts, failedAt)
	billingCycle.NextAttemptAt = &nextRetry
}

// metadataKeyNotCounted marks a failed attempt written off as temporary (see
// rollingbilling.FailureCounts): it does not count toward the end of the mandate and does not move the amount down
// the ladder.
const metadataKeyNotCounted = "not_counted"

// roundAttempts returns the attempts of a billing cycle (one round), with current (the attempt being processed right now,
// not saved yet; nil when none) replacing its stored row or added. A lookup error only loses the stored ones, which can only
// delay the end of a mandate or hold the amount higher, never bring either forward.
func (s *recurringPaymentService) roundAttempts(billingCycleID uuid.UUID, current *models.PaymentAttempt) []models.PaymentAttempt {
	attempts, err := s.repo.FindPaymentAttemptsByBillingCycle(billingCycleID)
	if err != nil {
		fmt.Printf("[roundAttempts] cannot load the attempts of billing_cycle %s: %v\n", billingCycleID, err)
	}
	out := make([]models.PaymentAttempt, 0, len(attempts)+1)
	for _, a := range attempts {
		if current == nil || a.ID != current.ID {
			out = append(out, a)
		}
	}
	if current != nil {
		out = append(out, *current)
	}
	return out
}

// metadataKeyTokenNotBillable marks a failed attempt rejected because the token cannot be billed at all (paused, cancelled or
// expired at Razorpay): like metadataKeyNotCounted it does not count toward the ladder, but it is not a temporary failure, so it does
// not use up the round's allowance of written-off attempts (rollingbilling.MaxUncountedAttemptsPerRound).
const metadataKeyTokenNotBillable = "token_not_billable"

// attemptCounts says whether an attempt counts toward the ladder and the end of the mandate: all do, except one that failed
// written off as temporary (metadataKeyNotCounted) or rejected because the token cannot be billed (metadataKeyTokenNotBillable).
func attemptCounts(a models.PaymentAttempt) bool {
	return a.Metadata[metadataKeyNotCounted] != true && a.Metadata[metadataKeyTokenNotBillable] != true
}

// writtenOffAttempts is how many of the attempts were written off as temporary (metadataKeyNotCounted): the ones that use
// up rollingbilling.MaxUncountedAttemptsPerRound.
func writtenOffAttempts(attempts []models.PaymentAttempt) int {
	n := 0
	for _, a := range attempts {
		if a.Metadata[metadataKeyNotCounted] == true {
			n++
		}
	}
	return n
}

// writeOffAttempt writes off a failed attempt of an open round that does not count (rollingbilling.FailureCounts; failure is
// its code and text): the attempt is marked not counted, the round is put up for the next nightly retry run (which repeats it
// at the same step: the next attempt is a new attempt number, see ladderStep) and true is returned. The counterpart of
// autopay's countsTowardLadder.
func (s *recurringPaymentService) writeOffAttempt(pa *models.PaymentAttempt, bc *models.BillingCycle, now time.Time, failure string) bool {
	if rollingbilling.FailureCounts(failure, writtenOffAttempts(s.roundAttempts(bc.ID, nil))) {
		return false
	}
	if pa.Metadata == nil {
		pa.Metadata = utils.Metadata{}
	}
	pa.Metadata[metadataKeyNotCounted] = true
	bc.NextAttemptAt = &now
	return true
}

// countedAttempts is how many of the attempts count (see attemptCounts).
func countedAttempts(attempts []models.PaymentAttempt) int {
	n := 0
	for _, a := range attempts {
		if attemptCounts(a) {
			n++
		}
	}
	return n
}

// failedCountedAmounts returns the amounts of the failed attempts that count.
func failedCountedAmounts(attempts []models.PaymentAttempt) []int64 {
	var amounts []int64
	for _, a := range attempts {
		if a.Status == models.PaymentAttemptStatusFailed && attemptCounts(a) {
			amounts = append(amounts, a.Amount)
		}
	}
	return amounts
}

// roundIsOver reports whether a failed attempt (current, not saved yet; nil to look only at the stored ones) ends the
// round for good: the second failed attempt at Rs 99 or less (rollingbilling.IsTerminalFailure). It looks at the stored
// amounts, so a round that began on the old ladder still gets its Rs 99 attempts.
func (s *recurringPaymentService) roundIsOver(bc *models.BillingCycle, current *models.PaymentAttempt) bool {
	return rollingbilling.IsTerminalFailure(failedCountedAmounts(s.roundAttempts(bc.ID, current)))
}

// ladderStep is the step of the amount ladder the round's next attempt is at: 1 + the attempts so far that count. An attempt
// number is never reused (the table is unique on cycle and attempt number), so it is NOT the step: a retry after a Razorpay
// outage is a new attempt number at the same step.
func (s *recurringPaymentService) ladderStep(bc *models.BillingCycle) int {
	return countedAttempts(s.roundAttempts(bc.ID, nil)) + 1
}

// closePendingCycle ends a pending billing cycle (an open round) that can never be charged because its mandate is gone: it
// takes the given status, loses its retry time and gets its end, so no cron treats it as an open round any more. A cycle
// that is not pending is left alone. Reports whether it changed bc.
func closePendingCycle(bc *models.BillingCycle, status models.BillingCycleStatus) bool {
	if bc == nil || bc.Status != models.BillingCycleStatusPending {
		return false
	}
	bc.Status = status
	bc.NextAttemptAt = nil
	if bc.EndAt == nil { // a round has none while it is open; cycle 0 already has its trial end
		now := time.Now().UTC()
		bc.EndAt = &now
	}
	return true
}

// failCycleAndExpire ends a billing round that failed twice in a row at the Rs 99 floor: the cycle fails and the
// recurring payment expires.
func failCycleAndExpire(bc *models.BillingCycle, rp *models.RecurringPayment) {
	now := time.Now().UTC()
	bc.Status = models.BillingCycleStatusFailed
	bc.NextAttemptAt = nil
	bc.EndAt = &now
	rp.Status = models.RecurringPaymentStatusExpired
	rp.NextChargeAt = nil
	// the token is still live at Razorpay: the nightly reconcile run cancels it (see CancelRetiredTokens) so it stops incurring
	// the gateway's maintenance fee
	if rp.Metadata == nil {
		rp.Metadata = utils.Metadata{}
	}
	rp.Metadata[rollingbilling.GatewayCancelPendingKey] = true
}

// recurringPaymentEnded reports whether a recurring payment is in a terminal state a late event must not revive or relabel.
func recurringPaymentEnded(rp *models.RecurringPayment) bool {
	return rp.Status == models.RecurringPaymentStatusCancelled || rp.Status == models.RecurringPaymentStatusExpired
}

// handlePaymentCaptured updates records for a captured payment, extends the user's access, schedules the next round, and emits Meta event
func (s *recurringPaymentService) handlePaymentCaptured(
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) {
	// Idempotency: skip if already captured
	if paymentAttempt.Status == models.PaymentAttemptStatusCaptured {
		return
	}

	now := time.Now().UTC()

	paymentAttempt.Status = models.PaymentAttemptStatusCaptured
	billingCycle.Status = models.BillingCycleStatusPaid

	// Use scheduled time if available, otherwise now
	if billingCycle.NextAttemptAt != nil {
		recurringPayment.LastChargedAt = billingCycle.NextAttemptAt
	} else {
		recurringPayment.LastChargedAt = &now
	}
	billingCycle.NextAttemptAt = nil // No more attempts needed - cycle is paid

	// Sync billing cycle amount to the actual captured amount
	billingCycle.Amount = paymentAttempt.Amount

	// The customer paid, so the access it buys is granted (even on a mandate that has since ended), and the round ends:
	// the next one starts rollingbilling.SuccessIntervalDays after the success.
	days := rollingbilling.AccessDays(recurringPayment.Frequency, paymentAttempt.Amount, recurringPayment.MaxAmount)
	until := rollingbilling.ExtendAccess(recurringPayment.AccessValidUntil, now, days)
	recurringPayment.AccessValidUntil = &until
	billingCycle.AccessDays += days // a cycle that was paid twice carries both grants
	if recurringPaymentEnded(recurringPayment) {
		billingCycle.EndAt = &now
	} else {
		nextCharge := rollingbilling.NextRoundAt(now)
		recurringPayment.NextChargeAt = &nextCharge
		billingCycle.EndAt = &nextCharge
	}

	// Emit Meta event for Purchase
	s.async(func() { s.registerPurchaseMetaEvent(recurringPayment, paymentAttempt, billingCycle) })

	// Emit PostHog event for payment captured
	user, err := s.userRepo.FindByID(recurringPayment.UserID)
	if err == nil {
		s.async(func() { s.sendPostHogRecurringPaymentCapturedEvent(recurringPayment, paymentAttempt, user) })
	}
}

// handlePaymentFailed updates records for a failed payment
func (s *recurringPaymentService) handlePaymentFailed(
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
	paymentEntity map[string]interface{},
) {
	// Idempotency: skip if already in a terminal state
	if paymentAttempt.Status == models.PaymentAttemptStatusFailed {
		return
	}

	paymentAttempt.Status = models.PaymentAttemptStatusFailed

	// Extract error details
	if errorCode, ok := paymentEntity["error_code"].(string); ok {
		paymentAttempt.ErrorCode = errorCode
	}
	if errorDesc, ok := paymentEntity["error_description"].(string); ok {
		paymentAttempt.ErrorDescription = errorDesc
	}

	// Only a billing round that is still open has anything to schedule: cycle 0 (the authorization) is never retried, and a
	// late failure on a recurring payment or cycle that already ended (cancelled, expired, failed) is only recorded on the
	// attempt (it must not relabel cancelled as expired or schedule a retry on a closed cycle).
	roundOpen := billingCycle.CycleNumber > 0 && !recurringPaymentEnded(recurringPayment) && billingCycle.Status == models.BillingCycleStatusPending

	// A failure that does not call for a lower amount is temporary: the attempt is written off and, as in autopay, no payment-failed event is sent
	if roundOpen {
		reason, _ := paymentEntity["error_reason"].(string)
		failure := paymentAttempt.ErrorCode + " " + reason + " " + paymentAttempt.ErrorDescription
		if s.writeOffAttempt(paymentAttempt, billingCycle, time.Now().UTC(), failure) {
			return
		}
	}

	// Emit PostHog event for payment failed
	user, err := s.userRepo.FindByID(recurringPayment.UserID)
	if err == nil {
		s.async(func() { s.sendPostHogRecurringPaymentFailedEvent(recurringPayment, paymentAttempt, user) })
	}

	if !roundOpen {
		return
	}

	// The second failed attempt at Rs 99 ends the round and the mandate
	if s.roundIsOver(billingCycle, paymentAttempt) {
		failCycleAndExpire(billingCycle, recurringPayment)
		return
	}

	// Schedule next retry
	scheduleRetry(billingCycle, countedAttempts(s.roundAttempts(billingCycle.ID, paymentAttempt)), time.Now().UTC())
}

// razorpayErrorInfo contains extracted error information from Razorpay error response
type razorpayErrorInfo struct {
	Code        string
	Description string
}

// extractRazorpayError extracts code and description from Razorpay error response
// Razorpay errors have structure: {"error": {"code": "BAD_REQUEST_ERROR", "description": "...", ...}}
func extractRazorpayError(err error) razorpayErrorInfo {
	if err == nil {
		return razorpayErrorInfo{}
	}

	errMsg := err.Error()
	info := razorpayErrorInfo{}

	// Try to parse as JSON
	var errorResponse map[string]interface{}
	if jsonErr := json.Unmarshal([]byte(errMsg), &errorResponse); jsonErr != nil {
		// Not a JSON error, use raw error message as description
		info.Description = errMsg
		return info
	}

	// Extract nested error object
	errorObj, ok := errorResponse["error"].(map[string]interface{})
	if !ok {
		// No nested error object, use raw error message as description
		info.Description = errMsg
		return info
	}

	// Extract code
	if code, ok := errorObj["code"].(string); ok {
		info.Code = code
	}

	// Extract description
	if desc, ok := errorObj["description"].(string); ok {
		info.Description = desc
	} else if info.Code == "" {
		// No description and no code, use raw error message
		info.Description = errMsg
	}

	return info
}

// extractRazorpayErrorCodeFromInfo extracts error code pointer from errorInfo
func extractRazorpayErrorCodeFromInfo(errorInfo razorpayErrorInfo) *string {
	if errorInfo.Code == "" {
		return nil
	}
	return &errorInfo.Code
}

// isTokenError checks if an error code indicates an invalid token
func isTokenError(errorCode string) bool {
	return strings.ToLower(errorCode) == "invalid_token"
}

// isMandateError checks if an error code indicates a mandate failure
func isMandateError(errorCode string) bool {
	lowerCode := strings.ToLower(errorCode)
	return lowerCode == "mandate_cancelled" ||
		lowerCode == "mandate_expired" ||
		lowerCode == "mandate_not_active"
}

// saveRecordsInTransaction saves all records in a single transaction
func (s *recurringPaymentService) saveRecordsInTransaction(
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) error {
	tx := s.repo.BeginTransaction()

	if err := s.repo.UpdatePaymentAttempt(tx, paymentAttempt); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update payment attempt: %w", err)
	}
	if err := s.repo.UpdateBillingCycle(tx, billingCycle); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", err)
	}
	if err := s.repo.UpdateRecurringPayment(tx, recurringPayment); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment: %w", err)
	}

	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// ==================== API Endpoints ====================

// CreateAuthorizationOrder creates a customer, order, and initializes recurring payment records
func (s *recurringPaymentService) CreateAuthorizationOrder(req models.CreateAuthorizationOrderRequest) (*models.AuthorizationOrderResponse, error) {
	// Get user details for email and phone
	user, err := s.userRepo.FindByID(req.UserID)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	config, err := s.activeConfig(req.AppName)
	if err != nil {
		return nil, err
	}

	if err := validateAuthorizationTerms(req.StartAt, req.AuthorizationAmount, req.MaxAmount); err != nil {
		return nil, err
	}

	razorpayClient := s.getRazorpayClient(config)

	// Create customer in Razorpay
	customerID, err := s.createRazorpayCustomer(razorpayClient, user)
	if err != nil {
		return nil, err
	}

	// Create authorization order in Razorpay
	orderID, err := s.createAuthorizationRazorpayOrder(razorpayClient, customerID, req)
	if err != nil {
		return nil, err
	}

	// Create database records
	recurringPayment, billingCycle, paymentAttempt, err := s.createAuthorizationDBRecords(req, customerID, &orderID, nil, nil)
	if err != nil {
		return nil, err
	}

	fmt.Printf("[CreateAuthorizationOrder] Created RecurringPayment: %s, BillingCycle: %s, PaymentAttempt: %s\n",
		recurringPayment.ID, billingCycle.ID, paymentAttempt.ID)

	return &models.AuthorizationOrderResponse{
		RecurringPaymentID: recurringPayment.ID,
		RazorpayOrderID:    orderID,
		RazorpayCustomerID: customerID,
		Amount:             req.AuthorizationAmount,
		Currency:           "INR",
		KeyID:              config.RazorpayKeyID,
	}, nil
}

// CreateRegistrationLink creates a Razorpay registration link for UPI recurring authorization
// Uses Razorpay's Invoice.CreateRegistrationLink API which handles customer + order internally
// https://razorpay.com/docs/api/payments/recurring-payments/upi/create-authorization-transaction/#121-create-a-registration-link
func (s *recurringPaymentService) CreateRegistrationLink(req models.CreateRegistrationLinkRequest) (*models.RegistrationLinkResponse, error) {
	// Get user details for email and phone
	user, err := s.userRepo.FindByID(req.UserID)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	email, contact, err := userContact(user)
	if err != nil {
		return nil, err
	}

	config, err := s.activeConfig(req.AppName)
	if err != nil {
		return nil, err
	}

	if err := validateAuthorizationTerms(req.StartAt, req.AuthorizationAmount, req.MaxAmount); err != nil {
		return nil, err
	}

	razorpayClient := s.getRazorpayClient(config)

	expireBy := time.Now().UTC().Add(24 * time.Hour).Unix()

	// Create registration link via Razorpay Invoice API
	// This API creates customer, order, and returns a hosted link in one call
	linkData := map[string]interface{}{
		"customer": map[string]interface{}{
			"email":   email,
			"contact": contact,
		},
		"type":         "link",
		"amount":       req.AuthorizationAmount,
		"currency":     "INR",
		"description":  "UPI Recurring Authorization",
		"expire_by":    expireBy,
		"sms_notify":   0,
		"email_notify": 0,
		"subscription_registration": map[string]interface{}{
			"method":     "upi",
			"max_amount": req.MaxAmount,
			"expire_at":  req.StartAt.AddDate(1, 0, 0).Unix(), // 1 year from start date
			"frequency":  "as_presented",
		},
		"notes": map[string]interface{}{
			"app_name": req.AppName,
		},
	}

	link, err := razorpayClient.Invoice.CreateRegistrationLink(linkData, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create registration link: %w", err)
	}

	shortURL, ok := link["short_url"].(string)
	if !ok || shortURL == "" {
		return nil, fmt.Errorf("unexpected razorpay response: missing short_url")
	}
	orderID, ok := link["order_id"].(string)
	if !ok || orderID == "" {
		return nil, fmt.Errorf("unexpected razorpay response: missing order_id")
	}
	customerID, ok := link["customer_id"].(string)
	if !ok || customerID == "" {
		return nil, fmt.Errorf("unexpected razorpay response: missing customer_id")
	}
	fmt.Printf("[CreateRegistrationLink] Created registration link: %s, order: %s, customer: %s\n", shortURL, orderID, customerID)

	// Create database records using the customer_id and order_id from Razorpay
	authReq := models.CreateAuthorizationOrderRequest(req)
	_, _, _, err = s.createAuthorizationDBRecords(authReq, customerID, &orderID, nil, nil)
	if err != nil {
		return nil, err
	}

	return &models.RegistrationLinkResponse{
		ShortURL: shortURL,
	}, nil
}

// userContact checks the user details Razorpay needs for a customer, order or payment and returns the email and the
// contact ("+<country code><phone>").
func userContact(user *userModels.User) (email, contact string, err error) {
	if user.Email == nil || *user.Email == "" {
		return "", "", errors.New("user email is required")
	}
	if user.CountryCode == nil || *user.CountryCode == "" {
		return "", "", errors.New("user country_code is required")
	}
	if user.Phone == nil || *user.Phone == "" {
		return "", "", errors.New("user phone is required")
	}
	return *user.Email, utils.E164Phone(*user.CountryCode, *user.Phone), nil
}

// activeConfig returns the app's Razorpay config for the current environment, failing when it does not exist or is not
// active.
func (s *recurringPaymentService) activeConfig(appName string) (*clientModels.RazorpayConfig, error) {
	config, err := s.getConfig(appName)
	if err != nil {
		return nil, fmt.Errorf("failed to find razorpay config: %w", err)
	}
	if !config.IsActive {
		return nil, errors.New("razorpay config is not active")
	}
	return config, nil
}

// validateAuthorizationTerms checks the terms of a new UPI mandate authorization: start_at must be far enough in the
// future (billingwindow.MinAuthLead: the ProcessNewBillingCycles cron looks for next_charge_at inside the billingwindow
// notice window, and would miss creating the first billing cycle if start_at is too close) and authorization_amount
// cannot exceed max_amount (a Razorpay requirement for UPI recurring).
func validateAuthorizationTerms(startAt time.Time, authorizationAmount, maxAmount int64) error {
	if startAt.Before(time.Now().UTC().Add(billingwindow.MinAuthLead)) {
		return fmt.Errorf("start_at must be at least %.0f hours in the future", billingwindow.MinAuthLead.Hours())
	}
	if authorizationAmount > maxAmount {
		return fmt.Errorf("authorization_amount (%d) cannot be greater than max_amount (%d)", authorizationAmount, maxAmount)
	}
	if maxAmount < rollingbilling.FloorAmount {
		// the ladder never goes below Rs 99: a smaller maximum would be at the floor from its first attempt and be retired
		// after two failed debits
		return fmt.Errorf("max_amount (%d) must be at least %d (Rs %d)", maxAmount, rollingbilling.FloorAmount, rollingbilling.FloorAmount/100)
	}
	return nil
}

// createRazorpayCustomer creates a customer in Razorpay, or fetches existing if already exists
func (s *recurringPaymentService) createRazorpayCustomer(razorpayClient *razorpay.Client, user *userModels.User) (string, error) {
	email, contact, err := userContact(user)
	if err != nil {
		return "", err
	}

	customerData := map[string]interface{}{
		"email":         email,
		"contact":       contact,
		"fail_existing": 0,
	}

	customer, err := razorpayClient.Customer.Create(customerData, nil)
	if err != nil {
		// If customer already exists, fetch by phone
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			existingID, fetchErr := s.fetchCustomerByPhone(razorpayClient, contact)
			if fetchErr != nil {
				return "", fmt.Errorf("failed to fetch existing customer: %w", fetchErr)
			}
			fmt.Printf("[CreateAuthorizationOrder] Using existing customer: %s\n", existingID)
			return existingID, nil
		}
		return "", fmt.Errorf("failed to create razorpay customer: %w", err)
	}

	customerID, ok := customer["id"].(string)
	if !ok || customerID == "" {
		return "", errors.New("unexpected razorpay response: missing customer id")
	}
	fmt.Printf("[CreateAuthorizationOrder] Created customer: %s\n", customerID)
	return customerID, nil
}

// fetchCustomerByPhone fetches an existing Razorpay customer by phone contact
func (s *recurringPaymentService) fetchCustomerByPhone(razorpayClient *razorpay.Client, contact string) (string, error) {
	response, err := razorpayClient.Customer.All(map[string]interface{}{"contact": contact}, nil)
	if err != nil {
		return "", fmt.Errorf("failed to query customers: %w", err)
	}
	items, ok := response["items"].([]interface{})
	if !ok || len(items) == 0 {
		return "", errors.New("no customer found with phone")
	}
	customer, ok := items[0].(map[string]interface{})
	if !ok {
		return "", errors.New("invalid customer response")
	}
	customerID, ok := customer["id"].(string)
	if !ok {
		return "", errors.New("invalid customer id")
	}
	return customerID, nil
}

// createAuthorizationRazorpayOrder creates an authorization order in Razorpay
func (s *recurringPaymentService) createAuthorizationRazorpayOrder(
	razorpayClient *razorpay.Client,
	customerID string,
	req models.CreateAuthorizationOrderRequest,
) (string, error) {
	orderData := map[string]interface{}{
		"amount":          req.AuthorizationAmount,
		"currency":        "INR",
		"customer_id":     customerID,
		"method":          "upi",
		"payment_capture": true,
		"token": map[string]interface{}{
			"max_amount": req.MaxAmount,
			"expire_at":  req.StartAt.AddDate(1, 0, 0).Unix(), // 1 year from start date
			"frequency":  "as_presented",
		},
		"notes": map[string]interface{}{
			"purpose":  "authorization",
			"app_name": req.AppName,
		},
	}

	order, err := razorpayClient.Order.Create(orderData, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create razorpay order: %w", err)
	}

	orderID, ok := order["id"].(string)
	if !ok || orderID == "" {
		return "", fmt.Errorf("unexpected razorpay response: missing order id")
	}
	fmt.Printf("[CreateAuthorizationOrder] Created order: %s\n", orderID)
	return orderID, nil
}

// createAuthorizationDBRecords creates the database records for authorization.
// orderID may be nil (e.g. payment-link flow where no order exists at creation time).
// rpMetadata and paMetadata are merged into RecurringPayment and PaymentAttempt
// metadata respectively within the same transaction, so callers never need a
// separate post-commit update for fields like payment_type or payment_link_id.
func (s *recurringPaymentService) createAuthorizationDBRecords(
	req models.CreateAuthorizationOrderRequest,
	customerID string,
	orderID *string,
	rpMetadata utils.Metadata,
	paMetadata utils.Metadata,
) (*models.RecurringPayment, *models.BillingCycle, *models.PaymentAttempt, error) {
	tx := s.repo.BeginTransaction()

	// Create RecurringPayment record
	endAt := req.StartAt.AddDate(1, 0, 0) // One year from start
	rpMeta := make(utils.Metadata)
	for k, v := range rpMetadata {
		rpMeta[k] = v
	}
	paymentanalytics.SaveClientIP(rpMeta, req.ClientIP)
	recurringPayment := &models.RecurringPayment{
		UserID:             req.UserID,
		AppName:            req.AppName,
		RazorpayCustomerID: &customerID,
		Status:             models.RecurringPaymentStatusCreated,
		MaxAmount:          req.MaxAmount,
		Frequency:          req.Frequency,
		StartAt:            &req.StartAt,
		EndAt:              &endAt,
		Metadata:           rpMeta,
	}

	if err := s.repo.CreateRecurringPayment(tx, recurringPayment); err != nil {
		s.repo.RollbackTransaction(tx)
		return nil, nil, nil, fmt.Errorf("failed to create recurring payment: %w", err)
	}

	// Create BillingCycle (cycle 0 for authorization)
	now := time.Now().UTC()
	bcEndAt := req.StartAt.Add(-rollingbilling.OldStackAccessGrace) // the status check keeps access this long past the end
	billingCycle := &models.BillingCycle{
		RecurringPaymentID: recurringPayment.ID,
		CycleNumber:        0,
		StartAt:            now,
		EndAt:              &bcEndAt,
		Amount:             req.AuthorizationAmount,
		Status:             models.BillingCycleStatusPending,
		ChargeAttempts:     1,
		Metadata:           make(utils.Metadata),
	}

	if err := s.repo.CreateBillingCycle(tx, billingCycle); err != nil {
		s.repo.RollbackTransaction(tx)
		return nil, nil, nil, fmt.Errorf("failed to create billing cycle: %w", err)
	}

	// Create PaymentAttempt
	paMeta := make(utils.Metadata)
	for k, v := range paMetadata {
		paMeta[k] = v
	}
	paymentAttempt := &models.PaymentAttempt{
		BillingCycleID:  billingCycle.ID,
		AttemptNumber:   1,
		RazorpayOrderID: orderID,
		Status:          models.PaymentAttemptStatusCreated,
		Amount:          req.AuthorizationAmount,
		Metadata:        paMeta,
	}

	if err := s.repo.CreatePaymentAttempt(tx, paymentAttempt); err != nil {
		s.repo.RollbackTransaction(tx)
		return nil, nil, nil, fmt.Errorf("failed to create payment attempt: %w", err)
	}

	if err := s.repo.CommitTransaction(tx); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return recurringPayment, billingCycle, paymentAttempt, nil
}

// VerifyAuthorizationPayment verifies the authorization payment and activates the mandate
func (s *recurringPaymentService) VerifyAuthorizationPayment(req models.VerifyAuthorizationPaymentRequest) (*models.RecurringPaymentResponse, error) {
	paymentAttempt, billingCycle, recurringPayment, payment, err := s.verifyCheckoutPayment(req.RazorpayOrderID, req.RazorpayPaymentID, req.RazorpaySignature)
	if err != nil {
		return nil, err
	}

	// Activate mandate using the same helper as webhook
	if err := s.activateMandateFromPayment(payment, paymentAttempt, billingCycle, recurringPayment); err != nil {
		return nil, err
	}

	fmt.Printf("[VerifyAuthorizationPayment] Activated mandate: recurring_payment_id=%s\n",
		recurringPayment.ID)

	response := recurringPayment.ToResponse()
	return &response, nil
}

// verifyCheckoutPayment is the common start of the two in-app checkout verifications: it finds the attempt of the order,
// verifies Razorpay's checkout signature over "order|payment" with the app's key secret, and fetches the payment from
// Razorpay.
func (s *recurringPaymentService) verifyCheckoutPayment(orderID, paymentID, signature string) (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment, map[string]interface{}, error) {
	paymentAttempt, err := s.repo.FindPaymentAttemptByOrderID(orderID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, nil, nil, errors.New("payment attempt not found")
		}
		return nil, nil, nil, nil, err
	}

	billingCycle, recurringPayment, config, err := s.getPaymentRelatedRecords(paymentAttempt.BillingCycleID)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	if !s.verifySignature(orderID+"|"+paymentID, signature, config.RazorpayKeySecret) {
		return nil, nil, nil, nil, errors.New("invalid signature")
	}

	payment, err := s.getRazorpayClient(config).Payment.Fetch(paymentID, nil, nil)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to fetch payment: %w", err)
	}
	return paymentAttempt, billingCycle, recurringPayment, payment, nil
}

// getPaymentRelatedRecords fetches billing cycle, recurring payment, and config
func (s *recurringPaymentService) getPaymentRelatedRecords(billingCycleID uuid.UUID) (*models.BillingCycle, *models.RecurringPayment, *clientModels.RazorpayConfig, error) {
	billingCycle, err := s.repo.FindBillingCycleByID(billingCycleID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to find billing cycle: %w", err)
	}

	recurringPayment, err := s.repo.FindRecurringPaymentByID(billingCycle.RecurringPaymentID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to find recurring payment: %w", err)
	}

	config, err := s.getConfig(recurringPayment.AppName)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to find razorpay config: %w", err)
	}

	return billingCycle, recurringPayment, config, nil
}

// fetchTokenByCustomerID fetches tokens by customer ID and returns the latest confirmed recurring token
// https://razorpay.com/docs/api/payments/recurring-payments/upi/tokens/#22-fetch-tokens-by-customer-id
func (s *recurringPaymentService) fetchTokenByCustomerID(customerID string, config *clientModels.RazorpayConfig) (string, error) {
	razorpayClient := s.getRazorpayClient(config)

	// Fetch tokens for the customer using All method
	tokensData, err := razorpayClient.Token.All(customerID, nil, nil)
	if err != nil {
		return "", fmt.Errorf("failed to fetch tokens for customer: %w", err)
	}

	// Extract items array
	items, ok := tokensData["items"].([]interface{})
	if !ok || len(items) == 0 {
		return "", errors.New("no tokens found for customer")
	}

	var latestToken string
	var latestCreatedAt int64

	for _, item := range items {
		token, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		// Check if token is recurring
		recurring, _ := token["recurring"].(bool)
		if !recurring {
			continue
		}

		// Check recurring_details.status is confirmed
		recurringDetails, ok := token["recurring_details"].(map[string]interface{})
		if !ok {
			continue
		}
		status, _ := recurringDetails["status"].(string)
		if status != "confirmed" {
			continue
		}

		// Get token ID
		tokenID, ok := token["id"].(string)
		if !ok || tokenID == "" {
			continue
		}

		// Get created_at timestamp to find the latest token
		createdAt, _ := token["created_at"].(float64)
		if createdAt > float64(latestCreatedAt) {
			latestCreatedAt = int64(createdAt)
			latestToken = tokenID
		}
	}

	if latestToken == "" {
		return "", errors.New("no confirmed recurring token found for customer")
	}

	return latestToken, nil
}

// updateAuthorizationPaymentRecords updates all records for verified authorization payment
func (s *recurringPaymentService) updateAuthorizationPaymentRecords(
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
	paymentID, tokenID string,
) error {
	// Idempotency: skip if already processed
	if paymentAttempt.Status == models.PaymentAttemptStatusCaptured {
		return nil
	}

	tx := s.repo.BeginTransaction()

	now := time.Now().UTC()

	paymentAttempt.RazorpayPaymentID = &paymentID
	paymentAttempt.Status = models.PaymentAttemptStatusCaptured
	if err := s.repo.UpdatePaymentAttempt(tx, paymentAttempt); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update payment attempt: %w", err)
	}

	billingCycle.Status = models.BillingCycleStatusPaid
	billingCycle.LastAttemptAt = &now
	if err := s.repo.UpdateBillingCycle(tx, billingCycle); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", err)
	}

	recurringPayment.TokenID = &tokenID
	recurringPayment.Status = models.RecurringPaymentStatusActive
	recurringPayment.LastChargedAt = &now
	recurringPayment.NextChargeAt = recurringPayment.StartAt
	if billingCycle.EndAt != nil { // the trial: cycle 0 runs until the first billing date less rollingbilling.OldStackAccessGrace, which the status check adds back
		trialEnd := billingCycle.EndAt.UTC()
		recurringPayment.AccessValidUntil = &trialEnd
	}
	recurringPayment.Metadata["authorized_at"] = now.Format(time.RFC3339)
	if err := s.repo.UpdateRecurringPayment(tx, recurringPayment); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment: %w", err)
	}

	return s.repo.CommitTransaction(tx)
}

// GetRecurringPaymentByID retrieves a recurring payment by ID
func (s *recurringPaymentService) GetRecurringPaymentByID(id uuid.UUID) (*models.RecurringPaymentResponse, error) {
	rp, err := s.repo.FindRecurringPaymentByID(id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("recurring payment not found")
		}
		return nil, err
	}

	response := rp.ToResponse()
	return &response, nil
}

// GetRecurringPaymentStatus checks if user has active recurring payment and completed authorization
func (s *recurringPaymentService) GetRecurringPaymentStatus(userID uuid.UUID, appName string) (*models.RecurringPaymentStatusResponse, error) {
	// Check for active recurring payment
	hasActive, err := s.hasActiveRecurringPayment(userID, appName)
	if err != nil {
		return nil, err
	}

	// Check if user has ever completed authorization payment (availed free trial)
	hasCompletedAuth, err := s.repo.HasCompletedAuthorizationPayment(userID, appName)
	if err != nil {
		return nil, err
	}

	return &models.RecurringPaymentStatusResponse{
		ActiveSubscription: hasActive,
		UsedFreeTrial:      hasCompletedAuth,
	}, nil
}

// hasActiveRecurringPayment checks if user has an active recurring payment mandate
func (s *recurringPaymentService) hasActiveRecurringPayment(userID uuid.UUID, appName string) (bool, error) {
	_, err := s.repo.FindActiveRecurringPaymentByUserID(userID, appName)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ==================== Webhook Handling ====================

// HandleWebhook processes Razorpay webhook events
func (s *recurringPaymentService) HandleWebhook(payload []byte, signature string) error {
	fmt.Printf("[Webhook] ========== New Recurring Payment Webhook ==========\n")

	var event map[string]interface{}
	if err := json.Unmarshal(payload, &event); err != nil {
		return fmt.Errorf("failed to parse webhook payload: %w", err)
	}

	eventType, ok := event["event"].(string)
	if !ok {
		return errors.New("invalid webhook payload: missing event type")
	}

	payloadData, ok := event["payload"].(map[string]interface{})
	if !ok {
		return errors.New("invalid webhook payload: missing payload data")
	}

	fmt.Printf("[Webhook] Event type: %s\n", eventType)

	switch eventType {
	case "payment.captured", "payment.failed":
		return s.handlePaymentWebhook(eventType, payloadData, payload, signature)
	case "payment_link.paid":
		return s.handlePaymentLinkPaidWebhook(payloadData, payload, signature)
	case "token.confirmed", "token.cancelled", "token.paused":
		return s.handleTokenWebhook(eventType, payloadData, payload, signature)
	default:
		fmt.Printf("[Webhook] Unknown event type (ignoring): %s\n", eventType)
		return nil
	}
}

// handlePaymentWebhook handles payment-related webhook events
func (s *recurringPaymentService) handlePaymentWebhook(eventType string, payloadData map[string]interface{}, rawPayload []byte, signature string) error {
	paymentEntity, err := extractPaymentEntity(payloadData)
	if err != nil {
		fmt.Printf("[Webhook ERROR] Failed to extract payment entity: %v\n", err)
		return err
	}

	// Log payment entity details for debugging
	if orderID, ok := paymentEntity["order_id"].(string); ok {
		fmt.Printf("[Webhook] Payment entity order_id: %s\n", orderID)
	}
	if paymentID, ok := paymentEntity["id"].(string); ok {
		fmt.Printf("[Webhook] Payment entity id: %s\n", paymentID)
	}

	paymentAttempt, err := s.findPaymentAttemptFromEntity(paymentEntity)
	if err != nil {
		fmt.Printf("[Webhook ERROR] Failed to find payment attempt: %v\n", err)
		return fmt.Errorf("failed to find payment attempt: %w", err)
	}

	// If paymentAttempt is nil, the order/payment doesn't belong to recurring_payment module
	// This can happen if the webhook is for a subscription or other payment type
	// Return nil to acknowledge the webhook without processing
	if paymentAttempt == nil {
		fmt.Printf("[Webhook] Payment not found in recurring_payment module, ignoring webhook\n")
		return nil
	}

	fmt.Printf("[Webhook] Found payment attempt: id=%s, billing_cycle_id=%s\n", paymentAttempt.ID, paymentAttempt.BillingCycleID)

	return s.verifyAndProcessPaymentEvent(eventType, paymentEntity, paymentAttempt, rawPayload, signature)
}

// handlePaymentLinkPaidWebhook handles payment_link.paid webhook events.
// Razorpay does not include payment_link_id in payment.captured for PaymentLink payments,
// so we rely on this dedicated event to activate one-time payment link records.
func (s *recurringPaymentService) handlePaymentLinkPaidWebhook(payloadData map[string]interface{}, rawPayload []byte, signature string) error {
	// Extract payment_link_id from payload.payment_link.entity.id
	paymentLinkWrap, ok := payloadData["payment_link"].(map[string]interface{})
	if !ok {
		return errors.New("invalid payment_link.paid payload: missing payment_link")
	}
	paymentLinkEntity, ok := paymentLinkWrap["entity"].(map[string]interface{})
	if !ok {
		return errors.New("invalid payment_link.paid payload: missing payment_link entity")
	}
	linkID, ok := paymentLinkEntity["id"].(string)
	if !ok || linkID == "" {
		return errors.New("invalid payment_link.paid payload: missing payment_link id")
	}

	fmt.Printf("[Webhook] payment_link.paid: link_id=%s\n", linkID)

	paymentEntity, err := extractPaymentEntity(payloadData)
	if err != nil {
		return err
	}

	paymentAttempt, err := s.repo.FindPaymentAttemptByPaymentLinkID(linkID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			fmt.Printf("[Webhook] PaymentLink %s not found in recurring_payment module (ignoring)\n", linkID)
			return nil
		}
		return fmt.Errorf("failed to find payment attempt by payment_link_id: %w", err)
	}

	fmt.Printf("[Webhook] Found payment attempt: id=%s, billing_cycle_id=%s\n", paymentAttempt.ID, paymentAttempt.BillingCycleID)

	return s.verifyAndProcessPaymentEvent("payment.captured", paymentEntity, paymentAttempt, rawPayload, signature)
}

// verifyAndProcessPaymentEvent is the common tail of the payment webhooks, after the payment attempt was found: load
// its records, verify the webhook signature with the app's secret (no state changes before that), then apply the event.
func (s *recurringPaymentService) verifyAndProcessPaymentEvent(eventType string, paymentEntity map[string]interface{}, paymentAttempt *models.PaymentAttempt, rawPayload []byte, signature string) error {
	billingCycle, recurringPayment, config, err := s.getPaymentRelatedRecords(paymentAttempt.BillingCycleID)
	if err != nil {
		fmt.Printf("[Webhook ERROR] Failed to get payment related records: %v\n", err)
		return err
	}
	fmt.Printf("[Webhook] Found billing_cycle=%s, recurring_payment=%s, config_app=%s\n", billingCycle.ID, recurringPayment.ID, config.AppName)

	fmt.Printf("[Webhook] Verifying webhook signature...\n")
	if err := s.checkWebhookSignature(config, rawPayload, signature); err != nil {
		return err
	}

	return s.processPaymentEvent(eventType, paymentEntity, paymentAttempt, billingCycle, recurringPayment)
}

// extractPaymentEntity extracts the payment entity from webhook payload
func extractPaymentEntity(payloadData map[string]interface{}) (map[string]interface{}, error) {
	paymentWrap, ok := payloadData["payment"].(map[string]interface{})
	if !ok {
		return nil, errors.New("invalid payment webhook payload")
	}

	paymentEntity, ok := paymentWrap["entity"].(map[string]interface{})
	if !ok {
		return nil, errors.New("invalid payment entity in webhook")
	}

	return paymentEntity, nil
}

// extractTokenEntity extracts the token entity from webhook payload
func extractTokenEntity(payloadData map[string]interface{}) (map[string]interface{}, error) {
	tokenWrap, ok := payloadData["token"].(map[string]interface{})
	if !ok {
		return nil, errors.New("invalid token webhook payload")
	}

	tokenEntity, ok := tokenWrap["entity"].(map[string]interface{})
	if !ok {
		return nil, errors.New("invalid token entity in webhook")
	}

	return tokenEntity, nil
}

// handleTokenWebhook handles token-related webhook events
func (s *recurringPaymentService) handleTokenWebhook(eventType string, payloadData map[string]interface{}, rawPayload []byte, signature string) error {
	tokenEntity, err := extractTokenEntity(payloadData)
	if err != nil {
		fmt.Printf("[Webhook ERROR] Failed to extract token entity: %v\n", err)
		return err
	}

	tokenID, ok := tokenEntity["id"].(string)
	if !ok || tokenID == "" {
		return errors.New("invalid token entity: missing id")
	}
	fmt.Printf("[Webhook] Token entity id: %s\n", tokenID)

	switch eventType {
	case "token.confirmed":
		return s.handleTokenConfirmed(tokenEntity, rawPayload, signature)
	case "token.cancelled":
		return s.handleTokenCancelled(tokenID, rawPayload, signature)
	case "token.paused":
		return s.handleTokenPaused(tokenID, rawPayload, signature)
	default:
		fmt.Printf("[Webhook] Unknown token event type (ignoring): %s\n", eventType)
		return nil
	}
}

// handleTokenConfirmed processes a token.confirmed webhook event
func (s *recurringPaymentService) handleTokenConfirmed(tokenEntity map[string]interface{}, rawPayload []byte, signature string) error {
	tokenID, ok := tokenEntity["id"].(string)
	if !ok || tokenID == "" {
		return errors.New("invalid token entity: missing id")
	}

	// Defensive: only process recurring tokens
	recurring, _ := tokenEntity["recurring"].(bool)
	if !recurring {
		fmt.Printf("[Webhook] Token %s is not recurring, ignoring token.confirmed\n", tokenID)
		return nil
	}

	customerID, _ := tokenEntity["customer_id"].(string)

	// Try finding recurring payment by token_id first
	rp, err := s.repo.FindRecurringPaymentByTokenID(tokenID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to find recurring payment by token: %w", err)
	}

	// If not found by token_id, try finding by customer_id
	if rp == nil {
		if customerID == "" {
			fmt.Printf("[Webhook] Token %s has no customer_id and no recurring payment found by token_id, ignoring token.confirmed\n", tokenID)
			return nil
		}
		rp, err = s.repo.FindRecurringPaymentByCustomerID(customerID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				fmt.Printf("[Webhook] No recurring payment found for customer %s with unset token, ignoring\n", customerID)
				return nil
			}
			return fmt.Errorf("failed to find recurring payment by customer: %w", err)
		}
		fmt.Printf("[Webhook] Found recurring_payment=%s for customer=%s, token not yet set\n", rp.ID, customerID)
	}

	// Verify the webhook signature (must happen before any state changes)
	if err := s.verifyWebhookForApp(rp.AppName, rawPayload, signature); err != nil {
		return err
	}

	// A confirmed token for a payment that is paused is the customer resuming the mandate (the authorization happened long ago)
	if rp.TokenID != nil && *rp.TokenID == tokenID && rp.Status == models.RecurringPaymentStatusPaused {
		return s.setPaymentStatus(rp, models.RecurringPaymentStatusActive, "token.confirmed (resumed)")
	}

	// Idempotency: skip if token already linked to this recurring payment
	if rp.TokenID != nil && *rp.TokenID == tokenID {
		fmt.Printf("[Webhook] Token %s already linked to recurring_payment=%s, skipping token.confirmed\n", tokenID, rp.ID)
		return nil
	}

	// Set the token_id
	rp.TokenID = &tokenID
	tx := s.repo.BeginTransaction()
	if err := s.repo.UpdateRecurringPayment(tx, rp); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment with token: %w", err)
	}
	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	fmt.Printf("[Webhook] Processed token.confirmed: recurring_payment=%s, token_id=%s\n", rp.ID, tokenID)
	return nil
}

// handleTokenPaused processes a token.paused webhook event: the customer paused the mandate, so nothing can be debited until
// they resume it. The payment is only marked paused: its schedule and open round are left as they are (the cron finders and the
// charge cron skip a payment that is not active), and a later resume (see handleTokenConfirmed) continues where it stopped.
// Nothing is cancelled at Razorpay.
func (s *recurringPaymentService) handleTokenPaused(tokenID string, rawPayload []byte, signature string) error {
	rp, err := s.repo.FindRecurringPaymentByTokenID(tokenID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			fmt.Printf("[Webhook] Token %s not found in recurring_payments, ignoring token.paused\n", tokenID)
			return nil
		}
		return fmt.Errorf("failed to find recurring payment by token: %w", err)
	}
	if rp.Status != models.RecurringPaymentStatusActive { // idempotent; a cancelled / expired / paused payment stays as it is
		fmt.Printf("[Webhook] Recurring payment %s is %s, ignoring token.paused\n", rp.ID, rp.Status)
		return nil
	}
	if err := s.verifyWebhookForApp(rp.AppName, rawPayload, signature); err != nil {
		return err
	}
	return s.setPaymentStatus(rp, models.RecurringPaymentStatusPaused, "token.paused")
}

// setPaymentStatus saves a recurring payment with a new status (a webhook-driven pause or resume).
func (s *recurringPaymentService) setPaymentStatus(rp *models.RecurringPayment, status models.RecurringPaymentStatus, why string) error {
	rp.Status = status
	tx := s.repo.BeginTransaction()
	if err := s.repo.UpdateRecurringPayment(tx, rp); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment: %w", err)
	}
	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	fmt.Printf("[Webhook] Processed %s: recurring_payment=%s, status=%s\n", why, rp.ID, status)
	return nil
}

// handleTokenCancelled processes a token.cancelled webhook event
func (s *recurringPaymentService) handleTokenCancelled(tokenID string, rawPayload []byte, signature string) error {
	// Find recurring payment by token_id
	rp, err := s.repo.FindRecurringPaymentByTokenID(tokenID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			fmt.Printf("[Webhook] Token %s not found in recurring_payments, ignoring\n", tokenID)
			return nil
		}
		return fmt.Errorf("failed to find recurring payment by token: %w", err)
	}

	fmt.Printf("[Webhook] Found recurring_payment=%s, status=%s\n", rp.ID, rp.Status)

	// Idempotency: skip if already in a terminal state
	if rp.Status == models.RecurringPaymentStatusCancelled || rp.Status == models.RecurringPaymentStatusExpired {
		fmt.Printf("[Webhook] Recurring payment %s already %s, skipping token.cancelled\n", rp.ID, rp.Status)
		return nil
	}

	// Handle active, paused, or created recurring payments
	if rp.Status != models.RecurringPaymentStatusActive &&
		rp.Status != models.RecurringPaymentStatusPaused &&
		rp.Status != models.RecurringPaymentStatusCreated {
		fmt.Printf("[Webhook] Recurring payment %s status is %s, not handling token.cancelled\n", rp.ID, rp.Status)
		return nil
	}

	// Verify the webhook signature
	if err := s.verifyWebhookForApp(rp.AppName, rawPayload, signature); err != nil {
		return err
	}

	// Find latest billing cycle for this recurring payment
	bc, err := s.repo.FindLatestBillingCycleByRecurringPayment(rp.ID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("failed to find latest billing cycle: %w", err)
	}

	// Get user for PostHog event
	user, _ := s.userRepo.FindByID(rp.UserID)

	// Determine amount for PostHog event
	var amount int64
	if bc != nil {
		amount = bc.Amount
	} else {
		amount = rp.MaxAmount
	}

	// Emit PostHog event before status change (following existing pattern)
	if user != nil {
		s.async(func() { s.sendPostHogRecurringPaymentCancelledEvent(rp, amount, user) })
	}

	// Update records in a single transaction
	tx := s.repo.BeginTransaction()

	rp.Status = models.RecurringPaymentStatusCancelled
	rp.NextChargeAt = nil
	if err := s.repo.UpdateRecurringPayment(tx, rp); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment: %w", err)
	}

	// Cancel pending billing cycle if it exists
	if closePendingCycle(bc, models.BillingCycleStatusCancelled) {
		if err := s.repo.UpdateBillingCycle(tx, bc); err != nil {
			s.repo.RollbackTransaction(tx)
			return fmt.Errorf("failed to update billing cycle: %w", err)
		}
	}

	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	fmt.Printf("[Webhook] Processed token.cancelled: recurring_payment=%s, status=cancelled\n", rp.ID)
	return nil
}

// findPaymentAttemptFromEntity finds payment attempt from webhook payment entity.
// Tries order_id, then payment_id, then payment_link_id in order. Each lookup
// falls through on ErrRecordNotFound so that the payment_link_id branch remains
// reachable even when Razorpay includes an order_id we don't own (e.g. the
// internal order Razorpay auto-creates for a PaymentLink payment).
func (s *recurringPaymentService) findPaymentAttemptFromEntity(paymentEntity map[string]interface{}) (*models.PaymentAttempt, error) {
	if orderID, ok := paymentEntity["order_id"].(string); ok && orderID != "" {
		pa, err := s.repo.FindPaymentAttemptByOrderID(orderID)
		if err == nil {
			return pa, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		fmt.Printf("[Webhook] Order %s not found in payment_attempts, trying next lookup\n", orderID)
	}

	if paymentID, ok := paymentEntity["id"].(string); ok && paymentID != "" {
		pa, err := s.repo.FindPaymentAttemptByPaymentID(paymentID)
		if err == nil {
			return pa, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		fmt.Printf("[Webhook] Payment %s not found in payment_attempts, trying next lookup\n", paymentID)
	}

	if linkID, ok := paymentEntity["payment_link_id"].(string); ok && linkID != "" {
		pa, err := s.repo.FindPaymentAttemptByPaymentLinkID(linkID)
		if err == nil {
			return pa, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		fmt.Printf("[Webhook] PaymentLink %s not found in payment_attempts, ignoring\n", linkID)
	}

	fmt.Printf("[Webhook] Payment not found in recurring_payment module (ignoring webhook)\n")
	return nil, nil
}

// processPaymentEvent updates records based on payment event
func (s *recurringPaymentService) processPaymentEvent(
	eventType string,
	paymentEntity map[string]interface{},
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) error {
	fmt.Printf("[processPaymentEvent] Processing %s for billing_cycle=%s, cycle_number=%d\n",
		eventType, billingCycle.ID, billingCycle.CycleNumber)

	if paymentID, ok := paymentEntity["id"].(string); ok {
		paymentAttempt.RazorpayPaymentID = &paymentID
	}

	switch eventType {
	case "payment.captured":
		// Handle authorization payment (cycle 0) - activate mandate or one-time payment
		if billingCycle.CycleNumber == 0 {
			if recurringPayment.Metadata["payment_type"] == "one_time" {
				fmt.Printf("[processPaymentEvent] Activating one-time payment for cycle 0\n")
				if err := s.activateOneTimePayment(paymentEntity, paymentAttempt, billingCycle, recurringPayment); err != nil {
					fmt.Printf("[processPaymentEvent ERROR] Failed to activate one-time payment: %v\n", err)
					return err
				}
			} else {
				fmt.Printf("[processPaymentEvent] Activating mandate for cycle 0 authorization\n")
				if err := s.activateMandateFromPayment(paymentEntity, paymentAttempt, billingCycle, recurringPayment); err != nil {
					fmt.Printf("[processPaymentEvent ERROR] Failed to activate mandate: %v\n", err)
					return err
				}
			}
		} else {
			fmt.Printf("[processPaymentEvent] Handling payment captured for cycle %d\n", billingCycle.CycleNumber)
			s.handlePaymentCaptured(paymentAttempt, billingCycle, recurringPayment)
		}
	case "payment.failed":
		fmt.Printf("[processPaymentEvent] Handling payment failed for cycle %d\n", billingCycle.CycleNumber)
		s.handlePaymentFailed(paymentAttempt, billingCycle, recurringPayment, paymentEntity)
	}

	fmt.Printf("[processPaymentEvent] Saving records to database...\n")
	if err := s.saveRecordsInTransaction(paymentAttempt, billingCycle, recurringPayment); err != nil {
		fmt.Printf("[processPaymentEvent ERROR] Failed to save records: %v\n", err)
		return err
	}

	fmt.Printf("[Webhook] Processed %s: payment_attempt=%s, status=%s\n",
		eventType, paymentAttempt.ID, paymentAttempt.Status)

	return nil
}

// activateMandateFromPayment activates the mandate from payment data
// Used by both webhook and VerifyAuthorizationPayment
func (s *recurringPaymentService) activateMandateFromPayment(
	paymentEntity map[string]interface{},
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) error {
	// Idempotency: skip if already processed
	if paymentAttempt.Status == models.PaymentAttemptStatusCaptured {
		return nil
	}

	// Extract token_id from payment entity
	tokenID, err := extractTokenIDFromPaymentEntity(paymentEntity)
	if err != nil {
		config, configErr := s.getConfig(recurringPayment.AppName)
		if configErr != nil {
			return fmt.Errorf("failed to get config to fetch token: %w", configErr)
		}

		// Try to get customer_id from payment entity or recurring payment
		customerID := ""
		if cid, ok := paymentEntity["customer_id"].(string); ok && cid != "" {
			customerID = cid
		} else if recurringPayment.RazorpayCustomerID != nil {
			customerID = *recurringPayment.RazorpayCustomerID
		}

		if customerID == "" {
			return fmt.Errorf("failed to extract token_id and customer_id is missing: %w", err)
		}

		// Fetch token from Razorpay using customer ID
		var tokenErr error
		tokenID, tokenErr = s.fetchTokenByCustomerID(customerID, config)
		if tokenErr != nil {
			fmt.Printf("[activateMandateFromPayment ERROR] Failed to fetch token by customer ID: %v\n", tokenErr)
			return fmt.Errorf("failed to fetch token by customer ID: %w", tokenErr)
		}
	}

	// Get user for Meta event
	user, err := s.userRepo.FindByID(recurringPayment.UserID)
	if err != nil {
		fmt.Printf("[activateMandateFromPayment ERROR] Failed to find user: %v\n", err)
		return fmt.Errorf("failed to find user: %w", err)
	}

	// Get payment ID
	paymentID := ""
	if pid, ok := paymentEntity["id"].(string); ok {
		paymentID = pid
	}

	// Update all records using the same function as VerifyAuthorizationPayment
	if err := s.updateAuthorizationPaymentRecords(paymentAttempt, billingCycle, recurringPayment, paymentID, tokenID); err != nil {
		fmt.Printf("[activateMandateFromPayment ERROR] Failed to update authorization payment records: %v\n", err)
		return err
	}

	// Emit Meta pixel event for StartTrial
	s.async(func() { s.registerStartTrialMetaEvent(recurringPayment, paymentAttempt, user) })

	// Emit PostHog event for recurring payment started
	s.async(func() { s.sendPostHogRecurringPaymentStartedEvent(recurringPayment, paymentAttempt, user) })

	// If cycle 0 amount equals MaxAmount, this is a real charge — also emit Purchase event
	if paymentAttempt.Amount == recurringPayment.MaxAmount {
		fmt.Printf("[activateMandateFromPayment] Cycle 0 amount equals MaxAmount (%d), emitting captured events\n", paymentAttempt.Amount)

		// Emit Meta pixel event for Purchase
		s.async(func() { s.registerPurchaseMetaEvent(recurringPayment, paymentAttempt, billingCycle) })

		// Emit PostHog event for recurring payment captured
		s.async(func() { s.sendPostHogRecurringPaymentCapturedEvent(recurringPayment, paymentAttempt, user) })
	}

	return nil
}

// extractTokenIDFromPaymentEntity extracts token_id from payment entity
func extractTokenIDFromPaymentEntity(paymentEntity map[string]interface{}) (string, error) {
	tokenID, ok := paymentEntity["token_id"].(string)
	if !ok || tokenID == "" {
		// Also check for "token" key (Razorpay sometimes uses different key names)
		if tokenData, ok := paymentEntity["token"].(map[string]interface{}); ok {
			if tokenID, ok := tokenData["id"].(string); ok && tokenID != "" {
				return tokenID, nil
			}
		}
		return "", errors.New("token_id not found in payment entity")
	}
	return tokenID, nil
}

// ==================== Cron Jobs ====================

// RetryFailedBillingCycles processes billing cycles that need retry attempts
func (s *recurringPaymentService) RetryFailedBillingCycles() error {
	fmt.Printf("[RetryFailedBillingCycles] Starting\n")

	windowStart, windowEnd := billingwindow.Bounds(time.Now().UTC())

	recurringPayments, err := s.repo.FindRecurringPaymentsForRetry(windowStart, windowEnd)
	if err != nil {
		return fmt.Errorf("failed to find recurring payments for retry: %w", err)
	}

	fmt.Printf("[RetryFailedBillingCycles] Found %d recurring payments needing retry\n", len(recurringPayments))

	parallel.ForEach(recurringPayments, s.processPendingBillingCycleRetry, "RetryFailedBillingCycles")
	return nil
}

// ProcessNewBillingCycles sends pre-debit notifications for NEW billing cycles
func (s *recurringPaymentService) ProcessNewBillingCycles() error {
	fmt.Printf("[SendPreDebitNotifications] Starting\n")

	windowStart, windowEnd := billingwindow.Bounds(time.Now().UTC())

	recurringPayments, err := s.repo.FindRecurringPaymentsForNewBillingCycle(windowStart, windowEnd)
	if err != nil {
		return fmt.Errorf("failed to find recurring payments for notification: %w", err)
	}

	fmt.Printf("[SendPreDebitNotifications] Found %d recurring payments needing notification\n", len(recurringPayments))

	parallel.ForEach(recurringPayments, s.processNewBillingCycleForPayment, "ProcessNewBillingCycles")
	return nil
}

// processPendingBillingCycleRetry processes retry for a recurring payment's pending billing cycle
func (s *recurringPaymentService) processPendingBillingCycleRetry(rp models.RecurringPayment) error {
	bc, err := s.repo.FindLatestBillingCycleByRecurringPayment(rp.ID)
	if err != nil {
		return fmt.Errorf("failed to find latest billing cycle: %w", err)
	}

	if bc.Status != models.BillingCycleStatusPending {
		return fmt.Errorf("latest billing cycle is not pending")
	}

	// a round that already failed twice at Rs 99 (e.g. one that was in flight before the rolling policy) ends here
	if s.roundIsOver(bc, nil) {
		return s.markBillingCycleAsFailed(bc, &rp)
	}

	hasPending, err := s.repo.HasPendingPaymentAttemptForBillingCycle(bc.ID)
	if err != nil {
		return fmt.Errorf("failed to check pending attempts: %w", err)
	}
	if hasPending {
		fmt.Printf("[processPendingBillingCycleRetry] Skipping billing_cycle %s: pending attempt already exists\n", bc.ID)
		return nil
	}

	config, err := s.getConfig(rp.AppName)
	if err != nil {
		return fmt.Errorf("failed to find config: %w", err)
	}

	razorpayClient := s.getRazorpayClient(config)

	// A retry that is already due (a missed night) or due within the minimum notice cannot be debited before the
	// customer's notice has aged billingwindow.Min. The new time is persisted with the attempt (createRetryDBRecords)
	// so Cron C waits for it too.
	if bc.NextAttemptAt != nil {
		debitAt := billingwindow.EarliestDebit(time.Now().UTC(), *bc.NextAttemptAt)
		bc.NextAttemptAt = &debitAt
	}

	newChargeAttempts := bc.ChargeAttempts + 1 // a new, never reused attempt number
	step := s.ladderStep(bc)                   // the amount's step: attempts that were Razorpay's fault do not move it
	user, err := s.userRepo.FindByID(rp.UserID)
	if err != nil {
		return fmt.Errorf("failed to find user: %w", err)
	}
	orderID, err := s.createRetryOrder(razorpayClient, &rp, bc, newChargeAttempts, step, user)
	if err != nil {
		errorInfo := extractRazorpayError(err)
		return s.handleOrderCreationError(err, &rp, bc, errorInfo.Code)
	}

	if err := s.createRetryDBRecords(bc, &rp, orderID, newChargeAttempts, step); err != nil {
		return err
	}

	fmt.Printf("[processPendingBillingCycleRetry] Created retry order %s for billing_cycle=%s, cycle=%d, attempt=%d\n",
		orderID, bc.ID, bc.CycleNumber, bc.ChargeAttempts)

	return nil
}

// markBillingCycleAsFailed marks a billing cycle and recurring payment as failed
func (s *recurringPaymentService) markBillingCycleAsFailed(bc *models.BillingCycle, rp *models.RecurringPayment) error {
	tx := s.repo.BeginTransaction()
	failCycleAndExpire(bc, rp)
	if err := s.repo.UpdateBillingCycle(tx, bc); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", err)
	}
	if err := s.repo.UpdateRecurringPayment(tx, rp); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment: %w", err)
	}
	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return fmt.Errorf("two consecutive failed attempts at Rs %d reached for billing cycle", rollingbilling.FloorAmount/100)
}

// createRetryOrder creates a Razorpay order for retry
func (s *recurringPaymentService) createRetryOrder(
	razorpayClient *razorpay.Client,
	rp *models.RecurringPayment,
	bc *models.BillingCycle,
	attemptNumber int,
	ladderStep int,
	user *userModels.User,
) (string, error) {
	// Nil check to prevent panic
	if bc.NextAttemptAt == nil {
		return "", fmt.Errorf("billing cycle next_attempt_at is nil")
	}

	amount := rollingbilling.AttemptAmount(rp.MaxAmount, ladderStep)
	orderData := map[string]interface{}{
		"amount":          amount,
		"currency":        "INR",
		"payment_capture": true,
		"notification": map[string]interface{}{
			"token_id":      rp.TokenID,
			"payment_after": bc.NextAttemptAt.Unix(),
		},
		"notes": map[string]interface{}{
			"recurring_payment_id": rp.ID.String(),
			"cycle_number":         bc.CycleNumber,
			"attempt_number":       attemptNumber,
		},
	}

	order, err := callWithRetry("createRetryOrder", func() (map[string]interface{}, error) {
		waitForRateLimit(s.orderLimiter)
		return razorpayClient.Order.Create(orderData, nil)
	})
	if err != nil {
		// Emit PostHog event for order creation failure
		errorInfo := extractRazorpayError(err)
		s.async(func() {
			s.sendPostHogOrderCreationFailedEvent(rp, amount, extractRazorpayErrorCodeFromInfo(errorInfo), user)
		})
		return "", err
	}

	orderID, ok := order["id"].(string)
	if !ok || orderID == "" {
		return "", fmt.Errorf("invalid order response: missing or invalid id field")
	}
	return orderID, nil
}

// handleOrderCreationError handles errors during order creation
// bc is the pending cycle being retried (nil when a new cycle was being created): when the token or mandate is dead
// it is failed together with the recurring payment so it is not left as an open round.
func (s *recurringPaymentService) handleOrderCreationError(
	err error,
	rp *models.RecurringPayment,
	bc *models.BillingCycle,
	errorCode string,
) error {
	if isTokenError(errorCode) || isMandateError(errorCode) {
		rp.Status = models.RecurringPaymentStatusExpired
		tx := s.repo.BeginTransaction()
		if closePendingCycle(bc, models.BillingCycleStatusFailed) {
			if updateErr := s.repo.UpdateBillingCycle(tx, bc); updateErr != nil {
				s.repo.RollbackTransaction(tx)
				return fmt.Errorf("token invalid, failed to update billing cycle: %w", updateErr)
			}
		}
		if updateErr := s.repo.UpdateRecurringPayment(tx, rp); updateErr != nil {
			s.repo.RollbackTransaction(tx)
			return fmt.Errorf("token invalid, failed to update recurring payment: %w", updateErr)
		}
		if commitErr := s.repo.CommitTransaction(tx); commitErr != nil {
			return fmt.Errorf("token invalid, failed to commit: %w", commitErr)
		}
		return fmt.Errorf("token invalid, marked as expired: %w", err)
	}
	// A rejection we do not recognise (not one of the codes above, and not a transient Razorpay / network failure) can be a token
	// that is paused, cancelled or expired. One status fetch tells: if so the status is applied (token_status.go) instead of the
	// payment failing the same way every night until it falls out of the crons' look-back window.
	if !isRetryableRazorpayError(err) && s.syncTokenStatus(rp, bc).blocksBilling() {
		return fmt.Errorf("token not billable at Razorpay, its status was applied: %w", err)
	}
	return fmt.Errorf("failed to create order: %w", err)
}

// createRetryDBRecords creates database records for retry
func (s *recurringPaymentService) createRetryDBRecords(
	bc *models.BillingCycle,
	rp *models.RecurringPayment,
	orderID string,
	attemptNumber int,
	ladderStep int,
) error {
	tx := s.repo.BeginTransaction()

	bc.ChargeAttempts = attemptNumber
	if err := s.repo.UpdateBillingCycle(tx, bc); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", err)
	}

	amount := rollingbilling.AttemptAmount(rp.MaxAmount, ladderStep)
	paymentAttempt := &models.PaymentAttempt{
		BillingCycleID:  bc.ID,
		AttemptNumber:   attemptNumber,
		RazorpayOrderID: &orderID,
		Status:          models.PaymentAttemptStatusCreated,
		Amount:          amount,
		Metadata:        make(utils.Metadata),
	}
	if err := s.repo.CreatePaymentAttempt(tx, paymentAttempt); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to create payment attempt: %w", err)
	}

	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// processNewBillingCycleForPayment creates a new billing cycle
func (s *recurringPaymentService) processNewBillingCycleForPayment(rp models.RecurringPayment) error {
	config, err := s.getConfig(rp.AppName)
	if err != nil {
		return fmt.Errorf("failed to find config: %w", err)
	}

	razorpayClient := s.getRazorpayClient(config)

	billingCycles, err := s.repo.FindBillingCyclesByRecurringPayment(rp.ID)
	if err != nil {
		return fmt.Errorf("failed to find billing cycles: %w", err)
	}

	nextCycleNumber := len(billingCycles)
	amount := rollingbilling.AttemptAmount(rp.MaxAmount, 1) // First attempt of a new round

	// Check if the charge date itself is on or after mandate expiry BEFORE creating order.
	if rp.EndAt != nil && rp.NextChargeAt != nil && !rp.NextChargeAt.Before(*rp.EndAt) {
		// Mark as expired - charge date is on or after mandate expiry
		rp.Status = models.RecurringPaymentStatusExpired
		if err := s.repo.UpdateRecurringPayment(nil, &rp); err != nil {
			return fmt.Errorf("failed to update recurring payment: %w", err)
		}
		return fmt.Errorf("next charge date (%s) is on or after mandate end_at (%s)", rp.NextChargeAt.Format(time.RFC3339), rp.EndAt.Format(time.RFC3339))
	}

	user, err := s.userRepo.FindByID(rp.UserID)
	if err != nil {
		return fmt.Errorf("failed to find user: %w", err)
	}
	// The order's payment_after and the cycle's next_attempt_at are never sooner than billingwindow.Min after the
	// notice, even for a charge time that is already due (a missed night); the billing date (start_at) is unchanged.
	if rp.NextChargeAt == nil {
		return fmt.Errorf("recurring payment next_charge_at is nil")
	}
	debitAt := billingwindow.EarliestDebit(time.Now().UTC(), *rp.NextChargeAt)
	orderID, err := s.createNewCycleOrder(razorpayClient, &rp, nextCycleNumber, amount, debitAt, user)
	if err != nil {
		errorInfo := extractRazorpayError(err)
		return s.handleOrderCreationError(err, &rp, nil, errorInfo.Code)
	}

	if err := s.createNewCycleDBRecords(&rp, orderID, nextCycleNumber, amount, debitAt); err != nil {
		return err
	}

	fmt.Printf("[processNewBillingCycleForPayment] Created order %s for recurring_payment=%s, cycle=%d, attempt=%d\n",
		orderID, rp.ID, nextCycleNumber, 1)

	return nil
}

// createNewCycleOrder creates a Razorpay order for a new billing cycle
func (s *recurringPaymentService) createNewCycleOrder(
	razorpayClient *razorpay.Client,
	rp *models.RecurringPayment,
	cycleNumber int,
	amount int64,
	debitAt time.Time,
	user *userModels.User,
) (string, error) {
	// Nil check to prevent panic
	if rp.NextChargeAt == nil {
		return "", fmt.Errorf("recurring payment next_charge_at is nil")
	}

	orderData := map[string]interface{}{
		"amount":          amount,
		"currency":        "INR",
		"payment_capture": true,
		"notification": map[string]interface{}{
			"token_id":      rp.TokenID,
			"payment_after": debitAt.Unix(),
		},
		"notes": map[string]interface{}{
			"recurring_payment_id": rp.ID.String(),
			"cycle_number":         cycleNumber,
			"attempt_number":       1,
		},
	}

	order, err := callWithRetry("createNewCycleOrder", func() (map[string]interface{}, error) {
		waitForRateLimit(s.orderLimiter)
		return razorpayClient.Order.Create(orderData, nil)
	})
	if err != nil {
		// Emit PostHog event for order creation failure
		errorInfo := extractRazorpayError(err)
		s.async(func() {
			s.sendPostHogOrderCreationFailedEvent(rp, amount, extractRazorpayErrorCodeFromInfo(errorInfo), user)
		})
		return "", err
	}

	orderID, ok := order["id"].(string)
	if !ok || orderID == "" {
		return "", fmt.Errorf("invalid order response: missing or invalid id field")
	}
	return orderID, nil
}

// createNewCycleDBRecords creates database records for a new billing cycle
func (s *recurringPaymentService) createNewCycleDBRecords(
	rp *models.RecurringPayment,
	orderID string,
	cycleNumber int,
	amount int64,
	debitAt time.Time,
) error {
	tx := s.repo.BeginTransaction()

	// Nil check for NextChargeAt to prevent panic
	if rp.NextChargeAt == nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("recurring payment next_charge_at is nil")
	}

	billingCycle := &models.BillingCycle{
		RecurringPaymentID: rp.ID,
		CycleNumber:        cycleNumber,
		StartAt:            *rp.NextChargeAt, // a round has no fixed end: end_at is set when it settles (handlePaymentCaptured)
		Amount:             amount,
		Status:             models.BillingCycleStatusPending,
		ChargeAttempts:     1,
		NextAttemptAt:      &debitAt,
		Metadata:           make(utils.Metadata),
	}
	if err := s.repo.CreateBillingCycle(tx, billingCycle); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to create billing cycle: %w", err)
	}

	paymentAttempt := &models.PaymentAttempt{
		BillingCycleID:  billingCycle.ID,
		AttemptNumber:   1,
		RazorpayOrderID: &orderID,
		Status:          models.PaymentAttemptStatusCreated,
		Amount:          amount,
		Metadata:        make(utils.Metadata),
	}
	if err := s.repo.CreatePaymentAttempt(tx, paymentAttempt); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to create payment attempt: %w", err)
	}

	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

// ChargePendingPayments charges pending payment attempts via Razorpay SDK
func (s *recurringPaymentService) ChargePendingPayments() error {
	fmt.Printf("[ChargePendingPayments] Starting\n")

	now := time.Now().UTC()
	paymentAttempts, err := s.repo.FindPendingPaymentAttempts(now)
	if err != nil {
		return fmt.Errorf("failed to find pending payment attempts: %w", err)
	}

	fmt.Printf("[ChargePendingPayments] Found %d pending payment attempts\n", len(paymentAttempts))

	parallel.ForEach(paymentAttempts, s.createRazorpayRecurringPayment, "ChargePendingPayments")
	return nil
}

// createRazorpayRecurringPayment creates a recurring payment via Razorpay SDK
func (s *recurringPaymentService) createRazorpayRecurringPayment(pa models.PaymentAttempt) error {
	billingCycle, recurringPayment, user, config, err := s.getChargeRelatedRecords(&pa)
	if err != nil {
		return err
	}

	// a paused mandate cannot be debited (Razorpay would reject it and the payment would be expired): wait for the resume
	if recurringPayment.Status == models.RecurringPaymentStatusPaused {
		fmt.Printf("[createRazorpayRecurringPayment] recurring_payment=%s is paused, not charging attempt %s\n", recurringPayment.ID, pa.ID)
		return nil
	}

	razorpayClient := s.getRazorpayClient(config)

	order, err := callWithRetry("createRazorpayRecurringPayment/fetchOrder", func() (map[string]interface{}, error) {
		waitForRateLimit(s.orderLimiter)
		return razorpayClient.Order.Fetch(*pa.RazorpayOrderID, nil, nil)
	})
	if err != nil {
		return fmt.Errorf("failed to fetch order: %w", err)
	}

	if orderStatus, ok := order["status"].(string); ok && orderStatus == "paid" {
		fmt.Printf("[createRazorpayRecurringPayment] Order %s already paid, updating records\n", utils.Deref(pa.RazorpayOrderID))
		// Extract payment_id from order for data completeness
		if paymentID := extractPaymentIDFromOrder(order); paymentID != nil {
			pa.RazorpayPaymentID = paymentID
		}
		// Update all records to reflect paid status
		s.handlePaymentCaptured(&pa, billingCycle, recurringPayment)
		if err := s.saveRecordsInTransaction(&pa, billingCycle, recurringPayment); err != nil {
			return err
		}
		return nil
	}

	email, contact, err := userContact(user)
	if err != nil {
		return err
	}

	recurringData := map[string]interface{}{
		"email":       email,
		"contact":     contact,
		"amount":      pa.Amount,
		"currency":    "INR",
		"order_id":    pa.RazorpayOrderID,
		"customer_id": recurringPayment.RazorpayCustomerID,
		"token":       recurringPayment.TokenID,
		"recurring":   true,
		"notes": map[string]interface{}{
			"recurring_payment_id": recurringPayment.ID.String(),
			"cycle_number":         billingCycle.CycleNumber,
			"attempt_number":       pa.AttemptNumber,
		},
	}

	// Retrying is safe even though this moves money: Razorpay enforces order-level
	// idempotency, so only one charge can ever succeed against a given order_id — a
	// duplicate create (e.g. if the first request timed out after Razorpay received it)
	// is rejected at their end. If the original did succeed, the redundant retry returns
	// a duplicate error we record as a failed attempt; the real charge is then corrected
	// to captured by the payment.captured webhook (matched on order_id). NOTE: the
	// reconcile cron does NOT cover this case — it only re-checks created/pending
	// attempts, never failed ones — so the webhook is the sole safety net here.
	payment, err := callWithRetry("createRazorpayRecurringPayment/createRecurring", func() (map[string]interface{}, error) {
		waitForRateLimit(s.paymentLimiter)
		return razorpayClient.Payment.CreateRecurringPayment(recurringData, nil)
	})
	if err != nil {
		errorInfo := extractRazorpayError(err)
		// Emit PostHog event for recurring payment creation failure
		s.async(func() {
			s.sendPostHogRecurringPaymentCreationFailedEvent(recurringPayment, pa.Amount, user, extractRazorpayErrorCodeFromInfo(errorInfo))
		})
		return s.handleRecurringPaymentError(err, &pa, billingCycle, recurringPayment, errorInfo.Code, errorInfo.Description, user)
	}

	if paymentID, ok := payment["razorpay_payment_id"].(string); ok {
		pa.RazorpayPaymentID = &paymentID
	}
	pa.Status = models.PaymentAttemptStatusPending

	now := time.Now().UTC()
	billingCycle.LastAttemptAt = &now

	// Update both records in a single transaction
	tx := s.repo.BeginTransaction()
	if err := s.repo.UpdatePaymentAttempt(tx, &pa); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update payment attempt: %w", err)
	}
	if err := s.repo.UpdateBillingCycle(tx, billingCycle); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", err)
	}
	if err := s.repo.CommitTransaction(tx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	fmt.Printf("[createRazorpayRecurringPayment] Created recurring payment: payment_id=%s, order_id=%s\n",
		utils.Deref(pa.RazorpayPaymentID),
		utils.Deref(pa.RazorpayOrderID),
	)

	return nil
}

// getChargeRelatedRecords fetches all records needed for charging
func (s *recurringPaymentService) getChargeRelatedRecords(pa *models.PaymentAttempt) (*models.BillingCycle, *models.RecurringPayment, *userModels.User, *clientModels.RazorpayConfig, error) {
	billingCycle, err := s.repo.FindBillingCycleByID(pa.BillingCycleID)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to find billing cycle: %w", err)
	}

	recurringPayment, err := s.repo.FindRecurringPaymentByID(billingCycle.RecurringPaymentID)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to find recurring payment: %w", err)
	}

	user, err := s.userRepo.FindByID(recurringPayment.UserID)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to find user: %w", err)
	}

	config, err := s.getConfig(recurringPayment.AppName)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("failed to find config: %w", err)
	}

	return billingCycle, recurringPayment, user, config, nil
}

// handleRecurringPaymentError handles errors during recurring payment creation
func (s *recurringPaymentService) handleRecurringPaymentError(
	err error,
	pa *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
	errorCode string,
	errorDescription string,
	user *userModels.User,
) error {
	now := time.Now().UTC()

	// 1. Update payment attempt fields
	pa.Status = models.PaymentAttemptStatusFailed
	pa.ErrorCode = errorCode
	pa.ErrorDescription = errorDescription

	// 2. Update billing cycle fields
	billingCycle.LastAttemptAt = &now

	// 3. Determine error category and update records accordingly
	isMandateCancelled := strings.ToLower(errorCode) == "mandate_cancelled"
	isTokenOrMandateError := isTokenError(errorCode) || isMandateError(errorCode)
	needsRPUpdate := false

	if isMandateCancelled {
		// Emit PostHog event for recurring payment cancelled
		s.async(func() { s.sendPostHogRecurringPaymentCancelledEvent(recurringPayment, pa.Amount, user) })
		recurringPayment.Status = models.RecurringPaymentStatusCancelled
		recurringPayment.NextChargeAt = nil
		// the round can never be charged now: end it like the token.cancelled webhook does
		closePendingCycle(billingCycle, models.BillingCycleStatusCancelled)
		needsRPUpdate = true
	} else if isTokenOrMandateError {
		recurringPayment.Status = models.RecurringPaymentStatusExpired
		closePendingCycle(billingCycle, models.BillingCycleStatusFailed)
		needsRPUpdate = true
	} else if billingCycle.CycleNumber > 0 && !isRetryableRazorpayError(err) && s.syncTokenStatus(recurringPayment, billingCycle).blocksBilling() {
		// A rejection we do not recognise, and Razorpay says the token cannot be billed (paused, cancelled or expired): that is
		// not the customer's payment failing, so the attempt does not count toward the ladder. syncTokenStatus has already
		// applied the status with targeted writes (and closed the round for a cancelled / expired token), so only the attempt is
		// saved: saving the cycle and payment we hold would undo it.
		if pa.Metadata == nil {
			pa.Metadata = utils.Metadata{}
		}
		pa.Metadata[metadataKeyTokenNotBillable] = true
		if updateErr := s.repo.UpdatePaymentAttempt(nil, pa); updateErr != nil {
			return fmt.Errorf("failed to update payment attempt: %w", updateErr)
		}
		return fmt.Errorf("token not billable at Razorpay, its status was applied and the attempt not counted: %w", err)
	} else if billingCycle.CycleNumber > 0 {
		// Generic error on a billing cycle
		switch {
		case s.writeOffAttempt(pa, billingCycle, now, errorCode+" "+errorDescription):
			// temporary (it does not call for a lower amount): counting it would move the amount down and could cancel a live token over
			// an outage
		case s.roundIsOver(billingCycle, pa):
			// the second failed attempt at Rs 99 ends the round and the mandate
			failCycleAndExpire(billingCycle, recurringPayment)
			needsRPUpdate = true
		default:
			scheduleRetry(billingCycle, countedAttempts(s.roundAttempts(billingCycle.ID, pa)), now)
		}
	}

	// 4. Persist all changes in a single transaction
	tx := s.repo.BeginTransaction()

	if updateErr := s.repo.UpdatePaymentAttempt(tx, pa); updateErr != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update payment attempt: %w", updateErr)
	}

	if updateErr := s.repo.UpdateBillingCycle(tx, billingCycle); updateErr != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", updateErr)
	}

	if needsRPUpdate {
		if updateErr := s.repo.UpdateRecurringPayment(tx, recurringPayment); updateErr != nil {
			s.repo.RollbackTransaction(tx)
			return fmt.Errorf("failed to update recurring payment: %w", updateErr)
		}
	}

	if commitErr := s.repo.CommitTransaction(tx); commitErr != nil {
		return fmt.Errorf("failed to commit transaction: %w", commitErr)
	}

	// 5. Return appropriate error message
	if isMandateCancelled {
		return fmt.Errorf("mandate cancelled: %w", err)
	}
	if isTokenOrMandateError {
		return fmt.Errorf("token invalid, marked as expired: %w", err)
	}
	return fmt.Errorf("failed to create recurring payment: %w", err)
}

// ReconcilePayments reconciles stale pending payments with Razorpay
func (s *recurringPaymentService) ReconcilePayments() error {
	fmt.Printf("[ReconcilePayments] Starting\n")

	now := time.Now().UTC()
	paymentAttempts, err := s.repo.FindPendingPaymentAttempts(now)
	if err != nil {
		return fmt.Errorf("failed to find stale payment attempts: %w", err)
	}

	fmt.Printf("[ReconcilePayments] Found %d stale payment attempts\n", len(paymentAttempts))

	parallel.ForEach(paymentAttempts, s.reconcilePayment, "ReconcilePayments")
	return nil
}

// reconcilePayment reconciles a single payment attempt with Razorpay
func (s *recurringPaymentService) reconcilePayment(pa models.PaymentAttempt) error {
	billingCycle, recurringPayment, config, err := s.getPaymentRelatedRecords(pa.BillingCycleID)
	if err != nil {
		return err
	}

	razorpayClient := s.getRazorpayClient(config)

	if pa.RazorpayPaymentID != nil && *pa.RazorpayPaymentID != "" {
		if err := s.reconcileFromPaymentID(razorpayClient, &pa, billingCycle, recurringPayment); err != nil {
			return err
		}
	} else if pa.RazorpayOrderID != nil && *pa.RazorpayOrderID != "" {
		if err := s.reconcileFromOrderID(razorpayClient, &pa, billingCycle, recurringPayment); err != nil {
			return err
		}
	}

	if err := s.saveRecordsInTransaction(&pa, billingCycle, recurringPayment); err != nil {
		return err
	}

	fmt.Printf("[reconcilePayment] Reconciled payment_attempt=%s, status=%s\n", pa.ID, pa.Status)

	return nil
}

// reconcileFromPaymentID reconciles using payment ID
func (s *recurringPaymentService) reconcileFromPaymentID(
	razorpayClient *razorpay.Client,
	pa *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) error {
	payment, err := callWithRetry("reconcileFromPaymentID/fetchPayment", func() (map[string]interface{}, error) {
		waitForRateLimit(s.paymentLimiter)
		return razorpayClient.Payment.Fetch(*pa.RazorpayPaymentID, nil, nil)
	})
	if err != nil {
		return fmt.Errorf("failed to fetch payment: %w", err)
	}

	status, ok := payment["status"].(string)
	if !ok {
		return nil
	}

	switch status {
	case "captured":
		s.handlePaymentCaptured(pa, billingCycle, recurringPayment)
	case "failed":
		s.handlePaymentFailed(pa, billingCycle, recurringPayment, payment)
	}

	return nil
}

// extractPaymentIDFromOrder extracts the payment_id from an order response
// Order response contains payments under: payments.items[0].id
func extractPaymentIDFromOrder(order map[string]interface{}) *string {
	payments, ok := order["payments"].(map[string]interface{})
	if !ok {
		return nil
	}
	items, ok := payments["items"].([]interface{})
	if !ok || len(items) == 0 {
		return nil
	}
	item, ok := items[0].(map[string]interface{})
	if !ok {
		return nil
	}
	paymentID, ok := item["id"].(string)
	if !ok {
		return nil
	}
	return &paymentID
}

// reconcileFromOrderID reconciles using order ID
func (s *recurringPaymentService) reconcileFromOrderID(
	razorpayClient *razorpay.Client,
	pa *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) error {
	order, err := callWithRetry("reconcileFromOrderID/fetchOrder", func() (map[string]interface{}, error) {
		waitForRateLimit(s.orderLimiter)
		return razorpayClient.Order.Fetch(*pa.RazorpayOrderID, nil, nil)
	})
	if err != nil {
		return fmt.Errorf("failed to fetch order: %w", err)
	}

	if status, ok := order["status"].(string); ok && status == "paid" {
		// Extract payment_id from order for data completeness
		if paymentID := extractPaymentIDFromOrder(order); paymentID != nil {
			pa.RazorpayPaymentID = paymentID
		}
		s.handlePaymentCaptured(pa, billingCycle, recurringPayment)
	}

	return nil
}

// ==================== Signature Verification ====================

// verifySignature verifies Razorpay signature
func (s *recurringPaymentService) verifySignature(message, signature, keySecret string) bool {
	mac := hmac.New(sha256.New, []byte(keySecret))
	mac.Write([]byte(message))
	expectedMAC := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(signature), []byte(expectedMAC))
}

// checkWebhookSignature returns an error unless signature is the valid HMAC of payload under config's webhook secret.
func (s *recurringPaymentService) checkWebhookSignature(config *clientModels.RazorpayConfig, payload []byte, signature string) error {
	if !s.verifyWebhookSignature(payload, signature, config.RazorpayWebhookSecret) {
		fmt.Printf("[Webhook ERROR] Signature verification failed\n")
		return errors.New("invalid webhook signature")
	}
	fmt.Printf("[Webhook] Signature verified successfully\n")
	return nil
}

// verifyWebhookForApp loads the app's Razorpay config and checks the webhook signature against its secret.
func (s *recurringPaymentService) verifyWebhookForApp(appName string, payload []byte, signature string) error {
	config, err := s.getConfig(appName)
	if err != nil {
		return fmt.Errorf("failed to get config: %w", err)
	}
	return s.checkWebhookSignature(config, payload, signature)
}

// verifyWebhookSignature verifies webhook signature
func (s *recurringPaymentService) verifyWebhookSignature(payload []byte, signature, webhookSecret string) bool {
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	mac.Write(payload)
	expectedMAC := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(signature), []byte(expectedMAC))
}

// ==================== Meta Dataset Events ====================

// metaEventFor describes a payment milestone of a recurring payment for Meta (INR).
func metaEventFor(recurringPayment *models.RecurringPayment, amountPaise int64, name, contentName string) paymentanalytics.MetaEvent {
	return paymentanalytics.MetaEvent{
		UserID: recurringPayment.UserID, AppName: recurringPayment.AppName, Currency: "INR", AmountPaise: amountPaise,
		Name: name, ContentName: contentName, EntityTag: "recurring_payment_id", EntityID: recurringPayment.ID.String(),
		ClientIP: paymentanalytics.ClientIP(recurringPayment.Metadata),
	}
}

// registerStartTrialMetaEvent creates a StartTrial meta event and sends it to Meta CAPI
func (s *recurringPaymentService) registerStartTrialMetaEvent(
	recurringPayment *models.RecurringPayment,
	paymentAttempt *models.PaymentAttempt,
	user *userModels.User,
) {
	s.meta.Publish(metaEventFor(recurringPayment, paymentAttempt.Amount, "StartTrial", fmt.Sprintf("%s Recurring Payment", recurringPayment.AppName)), user)
}

// registerPurchaseMetaEvent creates a Purchase meta event and sends it to Meta CAPI (the user is looked up)
func (s *recurringPaymentService) registerPurchaseMetaEvent(
	recurringPayment *models.RecurringPayment,
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
) {
	s.meta.Publish(metaEventFor(recurringPayment, paymentAttempt.Amount, "Purchase",
		fmt.Sprintf("%s Recurring Payment - Cycle %d", recurringPayment.AppName, billingCycle.CycleNumber)), nil)
}

// ==================== PostHog Analytics Events ====================

// sendRecurringPaymentPostHogEvent is the shared body of the recurring-payment PostHog events: it logs, converts the
// amount from paise to rupees and sends the event.
func (s *recurringPaymentService) sendRecurringPaymentPostHogEvent(
	eventName string,
	recurringPayment *models.RecurringPayment,
	user *userModels.User,
	amountPaise int64,
	errorCode *string,
) {
	fmt.Printf("[PostHog] Processing %s event for recurring_payment: %s\n", eventName, recurringPayment.ID)

	s.posthog.Publish(paymentanalytics.PostHogEvent{
		Name: eventName, UserID: recurringPayment.UserID, AppName: recurringPayment.AppName, AmountPaise: amountPaise, ErrorCode: errorCode,
		EntityTag: "recurring_payment_id", EntityID: recurringPayment.ID.String(),
	}, user)
}

// sendPostHogRecurringPaymentStartedEvent sends TrialStarted event to PostHog
func (s *recurringPaymentService) sendPostHogRecurringPaymentStartedEvent(
	recurringPayment *models.RecurringPayment,
	paymentAttempt *models.PaymentAttempt,
	user *userModels.User,
) {
	s.sendRecurringPaymentPostHogEvent(paymentanalytics.PostHogEventTrialStarted, recurringPayment, user, paymentAttempt.Amount, nil)
}

// sendPostHogRecurringPaymentCapturedEvent sends SubscriptionCharged event to PostHog
func (s *recurringPaymentService) sendPostHogRecurringPaymentCapturedEvent(
	recurringPayment *models.RecurringPayment,
	paymentAttempt *models.PaymentAttempt,
	user *userModels.User,
) {
	s.sendRecurringPaymentPostHogEvent(paymentanalytics.PostHogEventSubscriptionCharged, recurringPayment, user, paymentAttempt.Amount, nil)
}

// sendPostHogRecurringPaymentFailedEvent sends RecurringPaymentFailed event to PostHog
func (s *recurringPaymentService) sendPostHogRecurringPaymentFailedEvent(
	recurringPayment *models.RecurringPayment,
	paymentAttempt *models.PaymentAttempt,
	user *userModels.User,
) {
	var errorCode *string
	if paymentAttempt.ErrorCode != "" {
		errorCode = &paymentAttempt.ErrorCode
	}
	s.sendRecurringPaymentPostHogEvent(paymentanalytics.PostHogEventRecurringPaymentFailed, recurringPayment, user, paymentAttempt.Amount, errorCode)
}

// sendPostHogRecurringPaymentCreationFailedEvent sends RecurringPaymentCreationFailed event to PostHog
func (s *recurringPaymentService) sendPostHogRecurringPaymentCreationFailedEvent(
	recurringPayment *models.RecurringPayment,
	amount int64,
	user *userModels.User,
	errorCode *string,
) {
	s.sendRecurringPaymentPostHogEvent(paymentanalytics.PostHogEventRecurringPaymentCreationFailed, recurringPayment, user, amount, errorCode)
}

// sendPostHogRecurringPaymentCancelledEvent sends SubscriptionCancelled event to PostHog (no error code)
func (s *recurringPaymentService) sendPostHogRecurringPaymentCancelledEvent(
	recurringPayment *models.RecurringPayment,
	amount int64,
	user *userModels.User,
) {
	s.sendRecurringPaymentPostHogEvent(paymentanalytics.PostHogEventSubscriptionCancelled, recurringPayment, user, amount, nil)
}

// sendPostHogOrderCreationFailedEvent sends ORDER_CREATION_FAILED event to PostHog
func (s *recurringPaymentService) sendPostHogOrderCreationFailedEvent(
	recurringPayment *models.RecurringPayment,
	amount int64,
	errorCode *string,
	user *userModels.User,
) {
	s.sendRecurringPaymentPostHogEvent(paymentanalytics.PostHogEventOrderCreationFailed, recurringPayment, user, amount, errorCode)
}

// ==================== One-Time Payment ====================

// CreateOneTimePaymentOrder creates a plain Razorpay order for in-app one-time payment checkout.
// Unlike the mandate flow, no UPI token params are set. token_id will remain nil permanently.
func (s *recurringPaymentService) CreateOneTimePaymentOrder(req models.CreateOneTimePaymentOrderRequest) (*models.OneTimePaymentOrderResponse, error) {
	user, err := s.userRepo.FindByID(req.UserID)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	config, err := s.activeConfig(req.AppName)
	if err != nil {
		return nil, err
	}

	razorpayClient := s.getRazorpayClient(config)

	customerID, err := s.createRazorpayCustomer(razorpayClient, user)
	if err != nil {
		return nil, err
	}

	orderData := map[string]interface{}{
		"amount":          req.Amount,
		"currency":        "INR",
		"payment_capture": true,
		"notes": map[string]interface{}{
			"purpose":  "one_time_payment",
			"app_name": req.AppName,
		},
	}
	order, err := razorpayClient.Order.Create(orderData, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create razorpay order: %w", err)
	}
	orderID, ok := order["id"].(string)
	if !ok || orderID == "" {
		return nil, fmt.Errorf("unexpected razorpay response: missing order id")
	}
	fmt.Printf("[CreateOneTimePaymentOrder] Created order: %s, customer: %s\n", orderID, customerID)

	// Reuse authorization DB records helper (amount == max_amount for one-time)
	authReq := models.CreateAuthorizationOrderRequest{
		UserID:              req.UserID,
		AppName:             req.AppName,
		AuthorizationAmount: req.Amount,
		MaxAmount:           req.Amount,
		StartAt:             req.StartAt,
		Frequency:           req.Frequency,
		ClientIP:            req.ClientIP,
	}
	recurringPayment, _, _, err := s.createAuthorizationDBRecords(authReq, customerID, &orderID,
		utils.Metadata{"payment_type": "one_time"}, nil)
	if err != nil {
		return nil, err
	}

	fmt.Printf("[CreateOneTimePaymentOrder] Created RecurringPayment: %s\n", recurringPayment.ID)

	return &models.OneTimePaymentOrderResponse{
		RecurringPaymentID: recurringPayment.ID,
		RazorpayOrderID:    orderID,
		RazorpayCustomerID: customerID,
		Amount:             req.Amount,
		Currency:           "INR",
		KeyID:              config.RazorpayKeyID,
	}, nil
}

// CreateOneTimePaymentLink creates a Razorpay PaymentLink for web-based one-time payment.
// The hosted URL is returned; activation happens via the payment.captured webhook.
func (s *recurringPaymentService) CreateOneTimePaymentLink(req models.CreateOneTimePaymentLinkRequest) (*models.OneTimePaymentLinkResponse, error) {
	user, err := s.userRepo.FindByID(req.UserID)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	email, contact, err := userContact(user)
	if err != nil {
		return nil, err
	}

	config, err := s.activeConfig(req.AppName)
	if err != nil {
		return nil, err
	}

	razorpayClient := s.getRazorpayClient(config)

	customerID, err := s.createRazorpayCustomer(razorpayClient, user)
	if err != nil {
		return nil, err
	}

	linkData := map[string]interface{}{
		"amount":      req.Amount,
		"currency":    "INR",
		"description": "One-time Payment",
		"customer": map[string]interface{}{
			"email":   email,
			"contact": contact,
		},
		"expire_by": time.Now().UTC().Add(24 * time.Hour).Unix(),
		"notify":    map[string]interface{}{"sms": 0, "email": 0},
		"notes":     map[string]interface{}{"app_name": req.AppName},
	}

	link, err := razorpayClient.PaymentLink.Create(linkData, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create payment link: %w", err)
	}

	shortURL, ok := link["short_url"].(string)
	if !ok || shortURL == "" {
		return nil, fmt.Errorf("unexpected razorpay response: missing short_url")
	}
	linkID, ok := link["id"].(string)
	if !ok || linkID == "" {
		return nil, fmt.Errorf("unexpected razorpay response: missing payment link id")
	}
	fmt.Printf("[CreateOneTimePaymentLink] Created payment link: %s, id: %s, customer: %s\n", shortURL, linkID, customerID)

	// Create DB records; order_id is nil at this point (Razorpay creates it internally on payment)
	authReq := models.CreateAuthorizationOrderRequest{
		UserID:              req.UserID,
		AppName:             req.AppName,
		AuthorizationAmount: req.Amount,
		MaxAmount:           req.Amount,
		StartAt:             req.StartAt,
		Frequency:           req.Frequency,
		ClientIP:            req.ClientIP,
	}
	// orderID is nil — Razorpay creates an internal order only when the user pays.
	// payment_type and payment_link_id are set atomically in the same transaction.
	recurringPayment, _, _, err := s.createAuthorizationDBRecords(authReq, customerID, nil,
		utils.Metadata{"payment_type": "one_time"},
		utils.Metadata{"razorpay_payment_link_id": linkID})
	if err != nil {
		return nil, err
	}

	fmt.Printf("[CreateOneTimePaymentLink] Created RecurringPayment: %s\n", recurringPayment.ID)

	return &models.OneTimePaymentLinkResponse{ShortURL: shortURL}, nil
}

// VerifyOneTimePayment verifies the payment from in-app one-time checkout and activates the record.
// Unlike VerifyAuthorizationPayment, no token_id extraction is attempted.
func (s *recurringPaymentService) VerifyOneTimePayment(req models.VerifyOneTimePaymentRequest) (*models.RecurringPaymentResponse, error) {
	paymentAttempt, billingCycle, recurringPayment, payment, err := s.verifyCheckoutPayment(req.RazorpayOrderID, req.RazorpayPaymentID, req.RazorpaySignature)
	if err != nil {
		return nil, err
	}

	if err := s.activateOneTimePayment(payment, paymentAttempt, billingCycle, recurringPayment); err != nil {
		return nil, err
	}

	fmt.Printf("[VerifyOneTimePayment] Activated one-time payment: recurring_payment_id=%s\n", recurringPayment.ID)

	response := recurringPayment.ToResponse()
	return &response, nil
}

// activateOneTimePayment activates a one-time payment record after successful payment capture.
// Unlike activateMandateFromPayment, no token_id is extracted or stored.
func (s *recurringPaymentService) activateOneTimePayment(
	paymentEntity map[string]interface{},
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
) error {
	if paymentAttempt.Status == models.PaymentAttemptStatusCaptured {
		return nil
	}

	paymentID := ""
	if pid, ok := paymentEntity["id"].(string); ok {
		paymentID = pid
	}

	user, err := s.userRepo.FindByID(recurringPayment.UserID)
	if err != nil {
		return fmt.Errorf("failed to find user: %w", err)
	}

	if err := s.updateOneTimePaymentRecords(paymentAttempt, billingCycle, recurringPayment, paymentID); err != nil {
		return err
	}

	s.async(func() { s.registerPurchaseMetaEvent(recurringPayment, paymentAttempt, billingCycle) })
	s.async(func() { s.sendPostHogRecurringPaymentCapturedEvent(recurringPayment, paymentAttempt, user) })

	return nil
}

// updateOneTimePaymentRecords persists the activated state for a one-time payment.
// Differs from updateAuthorizationPaymentRecords: no TokenID is set, NextChargeAt is set to nil
// so cron jobs never attempt future charges.
func (s *recurringPaymentService) updateOneTimePaymentRecords(
	paymentAttempt *models.PaymentAttempt,
	billingCycle *models.BillingCycle,
	recurringPayment *models.RecurringPayment,
	paymentID string,
) error {
	tx := s.repo.BeginTransaction()
	now := time.Now().UTC()

	if paymentID != "" {
		paymentAttempt.RazorpayPaymentID = &paymentID
	}
	paymentAttempt.Status = models.PaymentAttemptStatusCaptured
	if err := s.repo.UpdatePaymentAttempt(tx, paymentAttempt); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update payment attempt: %w", err)
	}

	billingCycle.Status = models.BillingCycleStatusPaid
	billingCycle.LastAttemptAt = &now
	if err := s.repo.UpdateBillingCycle(tx, billingCycle); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update billing cycle: %w", err)
	}

	recurringPayment.Status = models.RecurringPaymentStatusActive
	recurringPayment.LastChargedAt = &now
	recurringPayment.NextChargeAt = nil // prevent cron jobs from processing this record
	if billingCycle.EndAt != nil {      // the purchase keeps the duration fixed at creation (the cycle's end_at)
		purchaseEnd := billingCycle.EndAt.UTC()
		recurringPayment.AccessValidUntil = &purchaseEnd
	}
	recurringPayment.Metadata["authorized_at"] = now.Format(time.RFC3339)
	if err := s.repo.UpdateRecurringPayment(tx, recurringPayment); err != nil {
		s.repo.RollbackTransaction(tx)
		return fmt.Errorf("failed to update recurring payment: %w", err)
	}

	return s.repo.CommitTransaction(tx)
}
