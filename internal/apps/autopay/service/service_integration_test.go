package service

import (
	"cmp"
	"context"
	"errors"
	"go-backend/internal/common/paymentanalytics"
	"go-backend/internal/common/rollingbilling"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go-backend/internal/apps/autopay/gateway"
	"go-backend/internal/apps/autopay/models"
	"go-backend/internal/apps/autopay/ratelimit"
	"go-backend/internal/apps/autopay/repository"
	userModels "go-backend/internal/apps/user/models"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// End-to-end tests of the core against the real schema with a programmable fake gateway. They are the gateway-neutral
// conformance suite: the same scenarios must hold for every adapter. Run with AUTOPAY_IT_DSN (see ratelimit tests).

// ---- fake gateway ----

type fakeGateway struct {
	mu    sync.Mutex
	calls map[string]int
	caps  gateway.Capabilities

	createMandate     func(gateway.MandateAuthorizationRequest) (*gateway.MandateAuthorizationSession, error)
	authStatus        func(gateway.MandateRef) (*gateway.MandateAuthorizationStatus, error)
	mandateStatus     func(gateway.MandateRef) (*gateway.MandateStatus, error)
	sendNotification  func(gateway.PreDebitNotificationRequest) (*gateway.PreDebitNotificationResult, error)
	fetchNotification func(gateway.ChargeAttemptRef) (*gateway.PreDebitNotificationStatus, error)
	submitDebit       func(gateway.DebitRequest) (*gateway.DebitSubmission, error)
	fetchAttempt      func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error)
	parseWebhook      func(http.Header, []byte) ([]gateway.Event, error)
	cancelErr         error
	cancelIneffective bool            // the cancel is accepted (or answered "already gone") but the mandate stays live
	cancelledIDs      map[string]bool // the mandates a cancel really took effect on (FetchMandateStatus then says cancelled)
}

func newFakeGateway() *fakeGateway {
	return &fakeGateway{
		calls: map[string]int{},
		caps: gateway.Capabilities{
			ChargeAttemptIdentity:   gateway.PaymentIDUnderMandate,
			SupportsIdempotencyKeys: true, PushesMandateStatusWebhooks: true, SupportsMandateCancellation: true,
			OneTimePaymentKinds: []string{gateway.OneTimePaymentKindOrder}, MinAmountMinorUnits: 100, RequestsPerMinuteLimit: 60,
			MinNotificationToDebitGap: 26 * time.Hour,
		},
	}
}

func (f *fakeGateway) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeGateway) hit(name string) {
	f.mu.Lock()
	f.calls[name]++
	f.mu.Unlock()
}

func (f *fakeGateway) Name() gateway.Name                 { return "test" }
func (f *fakeGateway) Capabilities() gateway.Capabilities { return f.caps }

func (f *fakeGateway) CreateMandateAuthorization(_ context.Context, r gateway.MandateAuthorizationRequest) (*gateway.MandateAuthorizationSession, error) {
	f.hit("createMandate")
	if f.createMandate != nil {
		return f.createMandate(r)
	}
	return &gateway.MandateAuthorizationSession{GatewayMandateID: "gw_" + r.MerchantAutopayID, ClientPayload: map[string]any{"session": "s1"}}, nil
}
func (f *fakeGateway) FetchMandateAuthorizationStatus(_ context.Context, r gateway.MandateRef) (*gateway.MandateAuthorizationStatus, error) {
	f.hit("authStatus")
	if f.authStatus != nil {
		return f.authStatus(r)
	}
	return &gateway.MandateAuthorizationStatus{State: gateway.AuthorizationPending}, nil
}
func (f *fakeGateway) FetchMandateStatus(_ context.Context, r gateway.MandateRef) (*gateway.MandateStatus, error) {
	f.hit("mandateStatus")
	if f.mandateStatus != nil {
		return f.mandateStatus(r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelledIDs[r.MerchantAutopayID] {
		return &gateway.MandateStatus{State: gateway.MandateCancelled}, nil
	}
	return &gateway.MandateStatus{State: gateway.MandateActive}, nil
}
func (f *fakeGateway) CancelMandate(_ context.Context, r gateway.MandateRef) error {
	f.hit("cancel")
	if !f.cancelIneffective && (f.cancelErr == nil || gateway.IsKind(f.cancelErr, gateway.ErrorKindAlreadyProcessed)) {
		f.mu.Lock()
		if f.cancelledIDs == nil {
			f.cancelledIDs = map[string]bool{}
		}
		f.cancelledIDs[r.MerchantAutopayID] = true
		f.mu.Unlock()
	}
	return f.cancelErr
}
func (f *fakeGateway) SendPreDebitNotification(_ context.Context, r gateway.PreDebitNotificationRequest) (*gateway.PreDebitNotificationResult, error) {
	f.hit("sendNotification")
	if f.sendNotification != nil {
		return f.sendNotification(r)
	}
	return &gateway.PreDebitNotificationResult{PreDebitNotificationID: r.PreDebitNotificationID, State: gateway.NotificationPending}, nil
}
func (f *fakeGateway) FetchPreDebitNotificationStatus(_ context.Context, r gateway.ChargeAttemptRef) (*gateway.PreDebitNotificationStatus, error) {
	f.hit("fetchNotification")
	if f.fetchNotification != nil {
		return f.fetchNotification(r)
	}
	return &gateway.PreDebitNotificationStatus{State: gateway.NotificationPending}, nil
}
func (f *fakeGateway) SubmitDebit(_ context.Context, r gateway.DebitRequest) (*gateway.DebitSubmission, error) {
	f.hit("submitDebit")
	if f.submitDebit != nil {
		return f.submitDebit(r)
	}
	return &gateway.DebitSubmission{State: gateway.PaymentPending, DebitExecutionID: r.DebitExecutionID}, nil
}
func (f *fakeGateway) FetchChargeAttemptStatus(_ context.Context, r gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
	f.hit("fetchAttempt")
	if f.fetchAttempt != nil {
		return f.fetchAttempt(r)
	}
	return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentPending}, nil
}
func (f *fakeGateway) CreateOneTimePayment(_ context.Context, r gateway.OneTimePaymentRequest) (*gateway.OneTimePaymentSession, error) {
	f.hit("createOneTime")
	return &gateway.OneTimePaymentSession{Kind: r.Kind, GatewayOrderID: "order_" + r.MerchantPaymentID, ClientPayload: map[string]any{"order": "o1"}}, nil
}
func (f *fakeGateway) FetchOneTimePaymentStatus(_ context.Context, _ gateway.OneTimePaymentRef) (*gateway.OneTimePaymentStatus, error) {
	f.hit("fetchOneTime")
	return &gateway.OneTimePaymentStatus{State: gateway.PaymentSucceeded, GatewayPaymentID: "pay_ot"}, nil
}
func (f *fakeGateway) VerifyAndParseWebhook(h http.Header, body []byte) ([]gateway.Event, error) {
	f.hit("parseWebhook")
	if f.parseWebhook != nil {
		return f.parseWebhook(h, body)
	}
	return nil, nil
}

// ---- harness ----

type testResolver struct {
	rg *ResolvedGateway
}

func (r *testResolver) Resolve(_ context.Context, id uuid.UUID) (*ResolvedGateway, error) {
	if id == r.rg.Config.ID {
		return r.rg, nil
	}
	return nil, ErrNotFound
}
func (r *testResolver) ActiveConfigs(context.Context) ([]models.PaymentGatewayConfig, error) {
	return []models.PaymentGatewayConfig{*r.rg.Config}, nil
}
func (r *testResolver) Registered(n gateway.Name) bool { return n == "test" }

type unlimited struct{}

func (unlimited) Wait(context.Context, uuid.UUID, int, ratelimit.Class) error { return nil }

type testUsers struct{ user *userModels.User }

func (u testUsers) FindByID(uuid.UUID) (*userModels.User, error) { return u.user, nil }

type harness struct {
	t      *testing.T
	db     *gorm.DB
	repo   repository.Repository
	gw     *fakeGateway
	svc    *Service
	cfg    *models.PaymentGatewayConfig
	user   *userModels.User
	mu     sync.Mutex
	offset time.Duration // the test clock = real time + offset
	// frequency is the billing frequency create() uses; empty means monthly
	frequency string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("AUTOPAY_IT_DSN")
	if dsn == "" {
		t.Skip("AUTOPAY_IT_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // registered first, so it runs last: after the cleanups below that still use the connection
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	h := &harness{t: t, db: db, repo: repository.New(db), gw: newFakeGateway()}
	cfg := &models.PaymentGatewayConfig{Gateway: "test", AppName: "app-" + uuid.NewString(), Environment: "test", IsActive: true, AcceptsNewAutopay: true}
	if err := db.Create(cfg).Error; err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	t.Cleanup(func() {
		db.Exec(`DELETE FROM autopay_webhook_events WHERE gateway_config_id = ?`, cfg.ID)
		db.Exec(`DELETE FROM autopay_mandates WHERE gateway_config_id = ?`, cfg.ID)
		db.Unscoped().Delete(&models.PaymentGatewayConfig{}, "id = ?", cfg.ID)
	})
	email, phone, cc, name := "a@b.com", "9999999999", "91", "Test User"
	h.user = &userModels.User{ID: uuid.New(), Email: &email, Phone: &phone, CountryCode: &cc, Name: &name, AppName: cfg.AppName}
	// autopay_mandates.user_id is a foreign key to users, so the user must exist as a real row (removed afterwards)
	if err := db.Exec(`INSERT INTO users (id, app_name, email, phone, country_code) VALUES (?, ?, ?, ?, ?)`,
		h.user.ID, cfg.AppName, h.user.ID.String()+"@example.com", "9"+strings.ReplaceAll(h.user.ID.String(), "-", "")[:9], cc).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE id = ?`, h.user.ID) })

	rg := &ResolvedGateway{Config: cfg, Gateway: h.gw, RequestsPerMinute: 60}
	h.svc = New(Deps{
		Repo: h.repo, Gateways: &testResolver{rg: rg}, Limiter: unlimited{}, Users: testUsers{h.user},
		Environment: "test", Now: h.now, Sleep: func(context.Context, time.Duration) error { return nil },
	})
	return h
}

func (h *harness) now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return time.Now().UTC().Add(h.offset)
}

func (h *harness) advanceTo(t time.Time) {
	h.mu.Lock()
	h.offset = t.Sub(time.Now().UTC())
	h.mu.Unlock()
}

func (h *harness) create() *CreateResult {
	h.t.Helper()
	res, err := h.svc.Create(context.Background(), CreateRequest{
		UserID: h.user.ID, AppName: h.cfg.AppName, Gateway: "test", PaymentType: models.PaymentTypeRecurring,
		AuthorizationAmount: 100, MaxDebitAmount: 29900, StartAt: h.now().Add(72 * time.Hour), BillingFrequency: cmp.Or(h.frequency, "monthly"),
	})
	if err != nil {
		h.t.Fatalf("create: %v", err)
	}
	return res
}

// activeMandate creates a mandate and completes its authorization, returning the mandate id.
func (h *harness) activeMandate() uuid.UUID {
	h.t.Helper()
	res := h.create()
	h.gw.authStatus = func(gateway.MandateRef) (*gateway.MandateAuthorizationStatus, error) {
		return &gateway.MandateAuthorizationStatus{State: gateway.AuthorizationSucceeded, GatewayPaymentID: "pay_auth_" + uuid.NewString()}, nil // unique per mandate: gateway payment ids are unique per config
	}
	view, err := h.svc.Verify(context.Background(), res.AutopayMandateID)
	if err != nil || view.Status != models.MandateStatusActive {
		h.t.Fatalf("verify: status=%v err=%v", view, err)
	}
	return res.AutopayMandateID
}

func (h *harness) mandate(id uuid.UUID) *models.AutopayMandate {
	m, err := h.repo.FindMandateByID(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return m
}

func (h *harness) latestAttempt(mandateID uuid.UUID) *models.AutopayChargeAttempt {
	cycle, err := h.repo.FindLatestBillingCycle(mandateID)
	if err != nil {
		h.t.Fatal(err)
	}
	as, err := h.repo.FindChargeAttempts(cycle.ID)
	if err != nil || len(as) == 0 {
		h.t.Fatalf("no attempts: %v", err)
	}
	return &as[len(as)-1]
}

func (h *harness) cycleOf(a *models.AutopayChargeAttempt) *models.AutopayBillingCycle {
	c, err := h.repo.FindBillingCycleByID(a.BillingCycleID)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

// deliverNotification pushes a "delivered" webhook for the attempt through the real HandleWebhook path.
func (h *harness) webhook(key string, events ...gateway.Event) error {
	for i := range events {
		events[i].DedupeKey = key
	}
	h.gw.parseWebhook = func(http.Header, []byte) ([]gateway.Event, error) { return events, nil }
	return h.svc.HandleWebhook(context.Background(), h.cfg.ID, http.Header{}, []byte(key))
}

// billingDay moves the clock to the night the first cycle is notified (the mandate's start) and runs the notify cron.
func (h *harness) firstCycleNotified(mandateID uuid.UUID) *models.AutopayChargeAttempt {
	h.t.Helper()
	m := h.mandate(mandateID)
	h.advanceTo(m.NextChargeDueAt.Add(time.Minute))
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		h.t.Fatalf("NotifyNewCycles: %v", err)
	}
	return h.latestAttempt(mandateID)
}

// readyToDebit delivers the notification 27h before the debit run and moves the clock there.
func (h *harness) readyToDebit(a *models.AutopayChargeAttempt) {
	h.t.Helper()
	delivered := h.now().Add(-time.Minute)
	if err := h.webhook("delivered-"+a.MerchantPaymentID, gateway.Event{
		Type: gateway.EventPreDebitNotificationDelivered, MerchantPaymentID: a.MerchantPaymentID, DeliveredAt: delivered,
	}); err != nil {
		h.t.Fatal(err)
	}
	h.advanceTo(delivered.Add(27 * time.Hour))
}

func (h *harness) debitRun() {
	h.t.Helper()
	if err := h.svc.DebitNotifiedAttempts(context.Background()); err != nil {
		h.t.Fatalf("DebitNotifiedAttempts: %v", err)
	}
}

func transient() error {
	return gateway.NewError(gateway.ErrorKindTransient, "503", "service unavailable", nil)
}

// ---- scenarios ----

func TestRecurringLifecycleEndToEnd(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	m := h.mandate(id)
	if m.NextChargeDueAt == nil || !m.NextChargeDueAt.Equal(*m.StartAt) {
		t.Fatalf("first billing date must be the mandate start: %v vs %v", m.NextChargeDueAt, m.StartAt)
	}
	if active, _ := h.svc.Status(h.user.ID, h.cfg.AppName); active == nil || !active.UsedFreeTrial {
		t.Fatal("completing the authorization uses the free trial")
	}

	a := h.firstCycleNotified(id)
	if a.Status != models.ChargeAttemptStatusAwaitingNotification || a.PreDebitNotificationSentAt == nil || a.PreDebitNotificationSendAttempts != 1 {
		t.Fatalf("after the notify cron: %+v", a)
	}
	if h.gw.count("sendNotification") != 1 {
		t.Fatalf("notification sent %d times", h.gw.count("sendNotification"))
	}

	// not yet delivered: nothing may be debited even when the cycle is due
	h.advanceTo(h.now().Add(27 * time.Hour))
	h.debitRun()
	if h.gw.count("submitDebit") != 0 {
		t.Fatal("an undelivered notification must never be debited")
	}

	h.readyToDebit(a)
	h.debitRun()
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusDebitSubmitted || got.DebitSubmitAttempts != 1 {
		t.Fatalf("after debit run: %+v", got)
	}
	h.debitRun() // the 5:20 run must NOT re-submit a debit that is with the bank
	if h.gw.count("submitDebit") != 1 {
		t.Fatalf("a submitted debit was submitted %d times", h.gw.count("submitDebit"))
	}

	if err := h.webhook("charged-1", gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: a.MerchantPaymentID, GatewayPaymentID: "pay_1"}); err != nil {
		t.Fatal(err)
	}
	got := h.latestAttempt(id)
	cycle := h.cycleOf(got)
	if got.Status != models.ChargeAttemptStatusDebitSucceeded || cycle.Status != models.BillingCycleStatusPaid {
		t.Fatalf("attempt=%s cycle=%s", got.Status, cycle.Status)
	}
	after := h.mandate(id)
	if after.LastSuccessfulChargeAt == nil {
		t.Fatal("last_successful_charge_at must be set")
	}
	// the next round starts 7 days after the success, whatever the billing frequency
	if want := after.LastSuccessfulChargeAt.AddDate(0, 0, 7); !after.NextChargeDueAt.Equal(want) || cycle.EndAt == nil || !cycle.EndAt.Equal(want) {
		t.Fatalf("next charge %v (cycle end %v), want %v", after.NextChargeDueAt, cycle.EndAt, want)
	}
	// the success bought a full plan of access on top of the trial (the debit was exactly max_debit_amount)
	if want := after.LastSuccessfulChargeAt.AddDate(0, 0, 28); after.AccessValidUntil == nil || !after.AccessValidUntil.Equal(want) || cycle.AccessDays != 28 {
		t.Fatalf("access until %v (cycle days %d), want %v (28 days)", after.AccessValidUntil, cycle.AccessDays, want)
	}
	if active, err := h.repo.IsSubscriptionActive(h.user.ID, h.cfg.AppName, h.now()); err != nil || !active {
		t.Fatalf("a paying customer must have access: %v %v", active, err)
	}

	// a duplicate delivery of the same event is acknowledged and changes nothing
	before := h.mandate(id).UpdatedAt
	if err := h.webhook("charged-1", gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: a.MerchantPaymentID}); err != nil {
		t.Fatal(err)
	}
	if !h.mandate(id).UpdatedAt.Equal(before) {
		t.Fatal("a duplicate webhook must not touch the rows")
	}
	var rows int64
	h.db.Model(&models.AutopayWebhookEvent{}).Where("gateway_config_id = ? AND event_dedupe_key = ?", h.cfg.ID, "charged-1").Count(&rows)
	if rows != 1 {
		t.Fatalf("duplicate delivery stored %d rows", rows)
	}
}

func TestGatewayUnavailableDoesNotUseUpAnAttemptOrReduceTheAmount(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)

	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) { return nil, transient() }
	h.debitRun() // 3:30: 3 HTTP tries, then released (limit 2 releases)
	mid := h.latestAttempt(id)
	if mid.Status != models.ChargeAttemptStatusNotificationDelivered || mid.DebitGatewayUnavailableRetryCount != 1 {
		t.Fatalf("after the first run the claim must be released: %+v", mid)
	}
	if h.gw.count("submitDebit") != 3 {
		t.Fatalf("a run makes 3 tries, got %d", h.gw.count("submitDebit"))
	}
	h.debitRun() // 5:20: second release limit reached -> fails as gateway_unavailable without counting
	end := h.latestAttempt(id)
	if end.Status != models.ChargeAttemptStatusDebitFailed || end.CountsTowardAttemptLimit || end.FailureCategory == nil || *end.FailureCategory != models.FailureCategoryGatewayUnavailable {
		t.Fatalf("final attempt: %+v", end)
	}
	cycle := h.cycleOf(end)
	if cycle.CountedChargeAttempts != 0 || cycle.Status != models.BillingCycleStatusAwaitingPayment {
		t.Fatalf("a gateway outage must not use up an attempt: counted=%d status=%s", cycle.CountedChargeAttempts, cycle.Status)
	}

	// the replacement is created by the next notify run, with the SAME number and the SAME (unreduced) amount
	h.gw.sendNotification = nil
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
		t.Fatal(err)
	}
	repl := h.latestAttempt(id)
	if repl.ID == end.ID || repl.AttemptNumber != 1 || repl.Amount != 29900 || repl.MerchantPaymentID == end.MerchantPaymentID {
		t.Fatalf("replacement attempt wrong: number=%d amount=%d id=%s (old %s)", repl.AttemptNumber, repl.Amount, repl.MerchantPaymentID, end.MerchantPaymentID)
	}
}

func TestUnknownOutcomeIsVerifiedBeforeDeciding(t *testing.T) {
	// the debit DID go through: the gateway has it, so it is applied and no replacement is created
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindOutcomeUnknown, "timeout", "no response", errors.New("i/o timeout"))
	}
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentSucceeded, GatewayPaymentID: "pay_x"}, nil
	}
	h.debitRun()
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusDebitSucceeded || got.ID != a.ID {
		t.Fatalf("a debit the gateway has must be applied: %+v", got)
	}

	// the debit never happened: it is released (not failed, not counted) so the 5:20 run retries it
	h2 := newHarness(t)
	id2 := h2.activeMandate()
	a2 := h2.firstCycleNotified(id2)
	h2.readyToDebit(a2)
	h2.gw.submitDebit = h.gw.submitDebit
	h2.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return &gateway.ChargeAttemptStatus{DebitExists: false}, nil
	}
	h2.debitRun()
	got := h2.latestAttempt(id2)
	if got.Status != models.ChargeAttemptStatusNotificationDelivered || got.DebitGatewayUnavailableRetryCount != 1 || h2.cycleOf(got).CountedChargeAttempts != 1 {
		t.Fatalf("no record at the gateway must release the claim without counting: %+v", got)
	}

	// the verification itself fails: leave it debit_submitted for the sync run, never re-submit
	h3 := newHarness(t)
	id3 := h3.activeMandate()
	a3 := h3.firstCycleNotified(id3)
	h3.readyToDebit(a3)
	h3.gw.submitDebit = h.gw.submitDebit
	h3.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) { return nil, transient() }
	h3.debitRun()
	if got := h3.latestAttempt(id3); got.Status != models.ChargeAttemptStatusDebitSubmitted {
		t.Fatalf("an unverifiable outcome must stay debit_submitted, got %s", got.Status)
	}
	h3.debitRun()
	if h3.gw.count("submitDebit") != 3 {
		t.Fatalf("the unverified debit must not be submitted again, got %d submissions", h3.gw.count("submitDebit"))
	}
}

func TestPermanentRejectionCountsAndSchedulesTheReducedRetry(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "INSUFFICIENT_FUNDS", "insufficient funds", nil)
	}
	h.debitRun()
	failed := h.latestAttempt(id)
	cycle := h.cycleOf(failed)
	if failed.Status != models.ChargeAttemptStatusDebitFailed || !failed.CountsTowardAttemptLimit || h.gw.count("submitDebit") != 1 {
		t.Fatalf("a rejection is final and not retried: %+v calls=%d", failed, h.gw.count("submitDebit"))
	}
	// 3 days after the first attempt's date; this round was noticed a minute after its date, so the debit (and the failure)
	// came 27h after it and the retry is the later of the grid and 3 days after the failure (rollingbilling.NextRetryAfter)
	if want := rollingbilling.NextRetryAfter(cycle.StartAt, 1, *cycle.LastChargeAttemptAt); cycle.NextChargeAttemptAt == nil || !cycle.NextChargeAttemptAt.Equal(want) || cycle.NextChargeAttemptAt.Before(cycle.StartAt.AddDate(0, 0, 3)) {
		t.Fatalf("next attempt %v, want %v (never before T+3 days)", cycle.NextChargeAttemptAt, want)
	}

	h.advanceTo(*cycle.NextChargeAttemptAt)
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
		t.Fatal(err)
	}
	retry := h.latestAttempt(id)
	if retry.AttemptNumber != 2 || retry.Amount != 19900 || retry.ID == failed.ID {
		t.Fatalf("retry: number=%d amount=%d (want 2 / 19900 = Rs 100 less)", retry.AttemptNumber, retry.Amount)
	}
	if retry.PreDebitNotificationSentAt == nil {
		t.Fatal("the retry attempt must have its own pre-debit notification")
	}
}

// A weekly plan follows the same ladder as every other plan: 299, 199, 99, then Rs 99 once more, 3 days apart. The first
// failed Rs 99 attempt does not end the mandate; the second one expires it and flags it for cancellation at the gateway.
func TestWeeklyPlanGetsTheSameLadderAsEveryOtherPlan(t *testing.T) {
	h := newHarness(t)
	h.frequency = "weekly"
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "INSUFFICIENT_FUNDS", "insufficient funds", nil)
	}
	id := h.activeMandate()
	first := h.firstCycleNotified(id)
	h.readyToDebit(first)
	h.debitRun()

	wantAmounts := []int64{29900, 19900, 9900, 9900}
	for n := 1; n <= len(wantAmounts); n++ {
		a := h.latestAttempt(id)
		cycle := h.cycleOf(a)
		if a.AttemptNumber != n || a.Amount != wantAmounts[n-1] || a.Status != models.ChargeAttemptStatusDebitFailed {
			t.Fatalf("attempt %d: number=%d amount=%d status=%s, want amount %d failed", n, a.AttemptNumber, a.Amount, a.Status, wantAmounts[n-1])
		}
		m := h.mandate(id)
		if n < len(wantAmounts) {
			if cycle.Status != models.BillingCycleStatusAwaitingPayment || m.Status != models.MandateStatusActive {
				t.Fatalf("after failed attempt %d the round must go on: cycle=%s mandate=%s", n, cycle.Status, m.Status)
			}
			want := rollingbilling.NextRetryAfter(cycle.StartAt, n, *cycle.LastChargeAttemptAt)
			if cycle.NextChargeAttemptAt == nil || !cycle.NextChargeAttemptAt.Equal(want) || cycle.NextChargeAttemptAt.Before(cycle.StartAt.AddDate(0, 0, 3*n)) {
				t.Fatalf("after attempt %d the next one is %v, want %v (never before T+%d days)", n, cycle.NextChargeAttemptAt, want, 3*n)
			}
			h.advanceTo(*cycle.NextChargeAttemptAt)
			if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
				t.Fatal(err)
			}
			h.readyToDebit(h.latestAttempt(id))
			h.debitRun()
			continue
		}
		if cycle.Status != models.BillingCycleStatusFailedAllAttempts || cycle.NextChargeAttemptAt != nil || cycle.EndAt == nil {
			t.Fatalf("the second failed Rs 99 must end the round, got %s next=%v end=%v", cycle.Status, cycle.NextChargeAttemptAt, cycle.EndAt)
		}
		if m.Status != models.MandateStatusExpired || !m.GatewayCancelPending() {
			t.Fatalf("mandate must expire and be flagged for gateway cancellation, got %s metadata=%v", m.Status, m.Metadata)
		}
	}
	// nothing is selected for another retry afterwards
	before := h.gw.count("submitDebit")
	h.advanceTo(h.now().Add(3 * 24 * time.Hour))
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.debitRun()
	if h.gw.count("submitDebit") != before {
		t.Fatal("an expired mandate must never be debited again")
	}
}

// A success in the middle of the ladder ends the round: the next one starts 7 days later and begins at the full amount
// again, with access proportional to what was actually debited.
func TestRetrySuccessEndsTheRoundAndTheNextRoundStartsAtTheFullAmount(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	first := h.firstCycleNotified(id)
	h.readyToDebit(first)
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "INSUFFICIENT_FUNDS", "insufficient funds", nil)
	}
	h.debitRun()
	cycle := h.cycleOf(h.latestAttempt(id))
	h.advanceTo(*cycle.NextChargeAttemptAt)
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
		t.Fatal(err)
	}
	retry := h.latestAttempt(id)
	if retry.Amount != 19900 {
		t.Fatalf("retry amount %d, want 19900", retry.Amount)
	}
	h.readyToDebit(retry)
	h.gw.submitDebit = nil
	if err := h.webhook("charged-retry", gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: retry.MerchantPaymentID, GatewayPaymentID: "pay_retry"}); err != nil {
		t.Fatal(err)
	}
	m := h.mandate(id)
	paid := h.cycleOf(h.latestAttempt(id))
	if paid.Status != models.BillingCycleStatusPaid || paid.Amount != 19900 {
		t.Fatalf("cycle=%s amount=%d", paid.Status, paid.Amount)
	}
	// 28 x 199 / 299 = 18.6 -> 18 days
	if paid.AccessDays != 18 {
		t.Fatalf("access days = %d, want 18", paid.AccessDays)
	}
	if want := m.LastSuccessfulChargeAt.AddDate(0, 0, 7); !m.NextChargeDueAt.Equal(want) {
		t.Fatalf("next round %v, want a success + 7 days = %v", m.NextChargeDueAt, want)
	}

	// 7 days later the next round starts again from the full amount
	h.advanceTo(m.NextChargeDueAt.Add(time.Minute))
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	next := h.latestAttempt(id)
	if next.AttemptNumber != 1 || next.Amount != 29900 || next.BillingCycleID == paid.ID {
		t.Fatalf("the next round must start at the full amount: number=%d amount=%d", next.AttemptNumber, next.Amount)
	}
	if c := h.cycleOf(next); c.EndAt != nil || c.CycleNumber != paid.CycleNumber+1 {
		t.Fatalf("a new round is open (no end yet) and numbered after the previous one: end=%v number=%d", c.EndAt, c.CycleNumber)
	}
}

func TestRevokedMandateIsCancelledNotRetried(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindMandateInvalid, "MANDATE_REVOKED", "mandate revoked", nil)
	}
	h.debitRun()
	if m := h.mandate(id); m.Status != models.MandateStatusCancelled || m.NextChargeDueAt != nil {
		t.Fatalf("mandate = %s", m.Status)
	}
}

func TestATemporaryFailureIsRetriedAtTheSameAmountUpToTheRoundLimit(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	amount, limit := a.Amount, rollingbilling.MaxUncountedAttemptsPerRound

	// every notice of the round fails the same way; the count has to survive the trip through the database each night
	seen := map[string]bool{}
	for night := 1; night <= limit+1; night++ {
		if a.Amount != amount || a.AttemptNumber != 1 || seen[a.MerchantPaymentID] {
			t.Fatalf("night %d: want a new attempt 1 at %d, got %+v", night, amount, a)
		}
		seen[a.MerchantPaymentID] = true
		if err := h.webhook("psp-"+a.MerchantPaymentID, gateway.Event{
			Type: gateway.EventPreDebitNotificationFailed, MerchantPaymentID: a.MerchantPaymentID, FailureDescription: "PSP NOT AVAILABLE",
		}); err != nil {
			t.Fatal(err)
		}
		failed := h.latestAttempt(id)
		if excused := night <= limit; failed.Status != models.ChargeAttemptStatusDebitFailed || failed.CountsTowardAttemptLimit == excused {
			t.Fatalf("night %d: %+v", night, failed)
		}
		if night <= limit {
			h.advanceTo(h.now().Add(24 * time.Hour))
			if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
				t.Fatal(err)
			}
			a = h.latestAttempt(id)
		}
	}
	if c := h.cycleOf(h.latestAttempt(id)); c.CountedChargeAttempts != 1 || c.Metadata.Int(metadataKeyUncountedAttempts) != limit {
		t.Fatalf("only the one past the limit counts: counted=%d metadata=%v", c.CountedChargeAttempts, c.Metadata)
	}
}

func TestNotificationSendFailureIsResentBySyncThenFailsIntoTheLadder(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.gw.sendNotification = func(gateway.PreDebitNotificationRequest) (*gateway.PreDebitNotificationResult, error) {
		return nil, transient()
	}
	a := h.firstCycleNotified(id) // send 1 fails after 3 tries
	if a.Status != models.ChargeAttemptStatusAwaitingNotification || a.PreDebitNotificationSentAt != nil || a.PreDebitNotificationSendAttempts != 1 {
		t.Fatalf("after the failed send: %+v", a)
	}

	h.advanceTo(h.now().Add(24 * time.Hour))
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.latestAttempt(id); got.PreDebitNotificationSendAttempts != 2 {
		t.Fatalf("the sync run must re-send once on the SAME attempt: %+v", got)
	}

	h.advanceTo(h.now().Add(24 * time.Hour))
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	final := h.latestAttempt(id)
	if final.Status != models.ChargeAttemptStatusDebitFailed || final.FailureCategory == nil || *final.FailureCategory != models.FailureCategoryNotificationFailed {
		t.Fatalf("with both sends used up the attempt must fail into the retry ladder: %+v", final)
	}
	if h.cycleOf(final).NextChargeAttemptAt == nil {
		t.Fatal("a retry must be scheduled")
	}
}

func TestSyncSettlesWhatWebhooksMissed(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)

	// notification outcome missed: the sync run fetches it
	h.gw.fetchNotification = func(gateway.ChargeAttemptRef) (*gateway.PreDebitNotificationStatus, error) {
		return &gateway.PreDebitNotificationStatus{State: gateway.NotificationDelivered, DeliveredAt: h.now().Add(-27 * time.Hour)}, nil
	}
	h.advanceTo(h.now().Add(24 * time.Hour))
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusNotificationDelivered || got.PreDebitNotificationDeliveredAt == nil {
		t.Fatalf("sync must confirm the notification: %+v", got)
	}

	// debit result missed
	h.debitRun()
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentSucceeded, GatewayPaymentID: "pay_late"}, nil
	}
	h.advanceTo(h.now().Add(time.Hour))
	h.db.Exec(`UPDATE autopay_charge_attempts SET updated_at = now() - interval '1 hour' WHERE id = ?`, a.ID)
	h.advanceTo(h.now().Add(time.Hour))
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusDebitSucceeded {
		t.Fatalf("sync must settle a debit the webhook missed: %s", got.Status)
	}
}

func TestWebhookRulesSignatureUnknownEntityAndOutOfOrder(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)

	// a bad signature is rejected and nothing is stored
	h.gw.parseWebhook = func(http.Header, []byte) ([]gateway.Event, error) { return nil, gateway.ErrInvalidSignature }
	if err := h.svc.HandleWebhook(context.Background(), h.cfg.ID, http.Header{}, []byte("forged")); !errors.Is(err, ErrInvalidWebhookSignature) {
		t.Fatalf("err = %v", err)
	}
	var rows int64
	h.db.Model(&models.AutopayWebhookEvent{}).Where("gateway_config_id = ?", h.cfg.ID).Count(&rows)
	if rows != 0 {
		t.Fatal("an unauthenticated webhook must not be stored")
	}
	// an unknown config is a 404
	if err := h.svc.HandleWebhook(context.Background(), uuid.New(), http.Header{}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown config: %v", err)
	}

	// an event for an entity we do not own is acknowledged and marked ignored
	if err := h.webhook("unknown-1", gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: "pay_not_ours"}); err != nil {
		t.Fatal(err)
	}
	var statuses []string
	h.db.Model(&models.AutopayWebhookEvent{}).Where("gateway_config_id = ? AND event_dedupe_key = ?", h.cfg.ID, "unknown-1").Pluck("status", &statuses)
	if len(statuses) != 1 || statuses[0] != string(models.WebhookEventStatusIgnoredUnknownEntity) {
		t.Fatalf("statuses = %v", statuses)
	}

	// out of order: success first, then a stale "failed" for the same attempt must not regress it
	if err := h.webhook("ok", gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: a.MerchantPaymentID, GatewayEventAt: h.now()}); err != nil {
		t.Fatal(err)
	}
	if err := h.webhook("late-fail", gateway.Event{Type: gateway.EventAutopayChargeFailed, MerchantPaymentID: a.MerchantPaymentID, GatewayEventAt: h.now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusDebitSucceeded {
		t.Fatalf("a stale failure regressed a succeeded attempt: %s", got.Status)
	}
}

func TestMandateStatusWebhookPausesAndCancels(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	ref := gateway.Event{Type: gateway.EventMandateStatusChanged, MerchantAutopayID: h.mandate(id).MerchantAutopayID}
	paused := ref
	paused.MandateState = gateway.MandatePaused
	if err := h.webhook("pause", paused); err != nil {
		t.Fatal(err)
	}
	if h.mandate(id).Status != models.MandateStatusPaused {
		t.Fatal("pause not applied")
	}
	cancelled := ref
	cancelled.MandateState = gateway.MandateCancelled
	if err := h.webhook("cancel", cancelled); err != nil {
		t.Fatal(err)
	}
	if m := h.mandate(id); m.Status != models.MandateStatusCancelled || m.NextChargeDueAt != nil {
		t.Fatalf("cancel not applied: %s", m.Status)
	}
}

func TestCreateValidationAndGuards(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	base := CreateRequest{
		UserID: h.user.ID, AppName: h.cfg.AppName, Gateway: "test", PaymentType: models.PaymentTypeRecurring,
		AuthorizationAmount: 100, MaxDebitAmount: 29900, StartAt: h.now().Add(72 * time.Hour), BillingFrequency: "monthly",
	}
	cases := map[string]func(*CreateRequest){
		"unknown gateway":         func(r *CreateRequest) { r.Gateway = "nope" },
		"as_presented frequency":  func(r *CreateRequest) { r.BillingFrequency = "as_presented" },
		"start too soon":          func(r *CreateRequest) { r.StartAt = h.now().Add(time.Hour) },
		"recurring without start": func(r *CreateRequest) { r.StartAt = time.Time{} },
		"amount below minimum":    func(r *CreateRequest) { r.AuthorizationAmount = 50 },
		"max below authorization": func(r *CreateRequest) { r.MaxDebitAmount = 50 },
		"bad currency":            func(r *CreateRequest) { r.Currency = "rupees" },
	}
	for name, mutate := range cases {
		req := base
		mutate(&req)
		if _, err := h.svc.Create(ctx, req); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
	if h.gw.count("createMandate") != 0 {
		t.Fatal("validation must fail before the gateway is called")
	}

	// kill switch: accepts_new_autopay = false rejects NEW autopays
	h.db.Model(&models.PaymentGatewayConfig{}).Where("id = ?", h.cfg.ID).Update("accepts_new_autopay", false)
	if _, err := h.svc.Create(ctx, base); !errors.Is(err, ErrGatewayNotAvailable) {
		t.Fatalf("kill switch: %v", err)
	}
	h.db.Model(&models.PaymentGatewayConfig{}).Where("id = ?", h.cfg.ID).Update("accepts_new_autopay", true)

	// a user may hold several mandates: a second create is not refused
	second, err := h.svc.Create(ctx, base)
	if err != nil {
		t.Fatalf("second mandate for the same user: %v", err)
	}
	// every mandate is sent to the gateway (and stored) with a 10-year expiry counted from start_at
	if end := h.mandate(second.AutopayMandateID).EndAt; end == nil || !end.Equal(base.StartAt.AddDate(10, 0, 0).UTC()) {
		t.Fatalf("mandate end_at = %v, want start_at + 10 years", end)
	}
	var existing int64
	h.db.Model(&models.AutopayMandate{}).Where("gateway_config_id = ?", h.cfg.ID).Count(&existing)

	// a gateway outage while creating is reported as unavailable and leaves no rows behind
	h.gw.createMandate = func(gateway.MandateAuthorizationRequest) (*gateway.MandateAuthorizationSession, error) {
		return nil, transient()
	}
	if _, err := h.svc.Create(ctx, base); !errors.Is(err, ErrGatewayUnavailable) {
		t.Fatalf("outage: %v", err)
	}
	var n int64
	h.db.Model(&models.AutopayMandate{}).Where("gateway_config_id = ?", h.cfg.ID).Count(&n)
	if n != existing {
		t.Fatalf("a failed create left %d new rows", n-existing)
	}
}

func TestOneTimePaymentVerifyAndCancelRules(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// The test clock keeps running (real time + offset), so "now" cannot be compared for equality after the call: the
	// stored start_at must fall between the clock read just before Create and the one just after it.
	before := h.now()
	res, err := h.svc.Create(ctx, CreateRequest{
		UserID: h.user.ID, AppName: h.cfg.AppName, Gateway: "test", PaymentType: models.PaymentTypeOneTime,
		Amount: 9900, StartAt: h.now().Add(30 * 24 * time.Hour), BillingFrequency: "monthly", // a client-sent start_at is ignored
	})
	after := h.now()
	if err != nil {
		t.Fatal(err)
	}
	// Postgres keeps microseconds and Go nanoseconds, so compare at microsecond precision
	if m := h.mandate(res.AutopayMandateID); m.StartAt == nil || m.StartAt.Before(before.Truncate(time.Microsecond)) || m.StartAt.After(after) {
		t.Fatalf("a one-time payment starts at the server's now (between %v and %v), got start_at=%v", before, after, m.StartAt)
	}
	if _, err := h.svc.Cancel(ctx, res.AutopayMandateID); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("a one-time payment cannot be cancelled: %v", err)
	}
	view, err := h.svc.Verify(ctx, res.AutopayMandateID)
	if err != nil || view.Status != models.MandateStatusActive {
		t.Fatalf("verify: %+v %v", view, err)
	}
	m := h.mandate(res.AutopayMandateID)
	if m.NextChargeDueAt != nil || m.LastSuccessfulChargeAt == nil {
		t.Fatal("a paid one-time payment has no next charge date")
	}
	if active, _ := h.svc.Status(h.user.ID, h.cfg.AppName); !active.ActiveSubscription {
		t.Fatal("a paid one-time payment gives access for its window")
	}
}

type failingUsers struct{}

func (failingUsers) FindByID(uuid.UUID) (*userModels.User, error) {
	return nil, errors.New("users db down")
}

func TestFailedUserLookupDoesNotBurnANotificationSendOrStrandADebit(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.svc.users = failingUsers{}

	m := h.mandate(id)
	h.advanceTo(m.NextChargeDueAt.Add(time.Minute))
	if err := h.svc.NotifyNewCycles(context.Background()); err != nil {
		t.Fatal(err)
	}
	a := h.latestAttempt(id)
	if a.PreDebitNotificationSendAttempts != 0 || h.gw.count("sendNotification") != 0 {
		t.Fatalf("no call was made, so no send may be used up: sends=%d calls=%d", a.PreDebitNotificationSendAttempts, h.gw.count("sendNotification"))
	}

	// same for the debit: the claim must not happen before the call can be made
	h.svc.users = testUsers{h.user}
	if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil { // sends the notification now that users work
		t.Fatal(err)
	}
	a = h.latestAttempt(id)
	h.readyToDebit(a)
	h.svc.users = failingUsers{}
	h.debitRun()
	after := h.latestAttempt(id)
	if after.Status != models.ChargeAttemptStatusNotificationDelivered || after.DebitSubmitAttempts != 0 || h.gw.count("submitDebit") != 0 {
		t.Fatalf("an attempt must not be claimed (debit_submitted) when the debit cannot be made: %+v", after)
	}
}

func TestUnknownDebitOutcomeOnAGatewayWithoutIdempotencyKeysIsVerifiedNotRepeated(t *testing.T) {
	h := newHarness(t)
	h.gw.caps.SupportsIdempotencyKeys = false
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a)
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindOutcomeUnknown, "timeout", "no response", errors.New("i/o timeout"))
	}
	h.gw.fetchAttempt = func(gateway.ChargeAttemptRef) (*gateway.ChargeAttemptStatus, error) {
		return &gateway.ChargeAttemptStatus{DebitExists: true, Debit: gateway.PaymentSucceeded, Notification: gateway.NotificationDelivered}, nil
	}
	h.debitRun()
	if n := h.gw.count("submitDebit"); n != 1 {
		t.Fatalf("a debit that may have gone through must not be submitted again, got %d submissions", n)
	}
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusDebitSucceeded {
		t.Fatalf("the verification found the debit: %+v", got)
	}
}

func TestOrderPerAttemptGatewayNeverDebitsWithoutAnOrder(t *testing.T) {
	h := newHarness(t)
	h.gw.caps.ChargeAttemptIdentity = gateway.OrderPerChargeAttempt
	id := h.activeMandate()
	a := h.firstCycleNotified(id) // the fake's notification result carries no order id
	h.readyToDebit(a)
	h.debitRun()
	if h.gw.count("submitDebit") != 0 {
		t.Fatal("a debit without the gateway order of its notification cannot be matched and must not be sent")
	}
	if got := h.latestAttempt(id); got.Status != models.ChargeAttemptStatusNotificationDelivered || got.DebitSubmitAttempts != 0 {
		t.Fatalf("the attempt must stay unclaimed: %+v", got)
	}

	// once the order id is known the debit goes ahead
	orderID := "order_x"
	if err := h.repo.UpdateChargeAttemptFields(a.ID, map[string]interface{}{"gateway_order_id": orderID}); err != nil {
		t.Fatal(err)
	}
	h.debitRun()
	if h.gw.count("submitDebit") != 1 {
		t.Fatalf("with an order id the debit is sent, got %d", h.gw.count("submitDebit"))
	}
}

func TestNotificationWithoutAnOutcomeForTooLongFailsIntoTheRetryLadder(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id) // sent; the gateway keeps answering "pending"

	h.advanceTo(h.now().Add(24 * time.Hour))
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.latestAttempt(id); got.ID != a.ID || got.Status != models.ChargeAttemptStatusAwaitingNotification {
		t.Fatalf("a day later it is still waiting: %+v", got)
	}

	h.advanceTo(h.now().Add(30 * time.Hour)) // > 48h after the send
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := h.latestAttempt(id)
	if got.Status != models.ChargeAttemptStatusDebitFailed || got.FailureCategory == nil || *got.FailureCategory != models.FailureCategoryNotificationFailed || got.FailureCode != "notification_outcome_timeout" {
		t.Fatalf("an attempt whose notification never resolves must fail, not block the cycle forever: %+v", got)
	}
	if c := h.cycleOf(got); c.NextChargeAttemptAt == nil || c.Status != models.BillingCycleStatusAwaitingPayment {
		t.Fatalf("the cycle must be scheduled for a retry: %+v", c)
	}
}

func TestLateSendResultDoesNotOverwriteWhatAWebhookAlreadySettled(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)
	h.readyToDebit(a) // the delivered webhook won the race against the send call's bookkeeping

	if err := h.svc.recordNotificationSent(a.ID, &gateway.PreDebitNotificationResult{State: gateway.NotificationPending}); err != nil {
		t.Fatal(err)
	}
	got := h.latestAttempt(id)
	if got.Status != models.ChargeAttemptStatusNotificationDelivered || got.PreDebitNotificationStatus == nil || *got.PreDebitNotificationStatus != "delivered" {
		t.Fatalf("a late 'pending' must not undo 'delivered': %+v", got)
	}

	// same for the debit: a webhook settled it before the submit bookkeeping ran
	h.debitRun()
	if err := h.webhook("ok-"+a.MerchantPaymentID, gateway.Event{Type: gateway.EventAutopayChargeSucceeded, MerchantPaymentID: a.MerchantPaymentID}); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.UpdateChargeAttemptFields(a.ID, map[string]interface{}{"debit_execution_status": "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.recordDebitSubmitted(a.ID, &gateway.DebitSubmission{State: gateway.PaymentPending}); err != nil {
		t.Fatal(err)
	}
	got = h.latestAttempt(id)
	if got.Status != models.ChargeAttemptStatusDebitSucceeded || got.DebitExecutionStatus == nil || *got.DebitExecutionStatus != "succeeded" {
		t.Fatalf("a late 'pending' must not undo the settled debit: %+v", got)
	}
}

func TestPanickingTransitionReleasesItsRowLocks(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	a := h.firstCycleNotified(id)

	func() {
		defer func() { _ = recover() }() // what the batch runner does
		_ = h.svc.mutateAttempt(a.ID, func(State) Effects { panic("boom") })
	}()

	done := make(chan error, 1)
	go func() { done <- h.svc.mutateAttempt(a.ID, func(State) Effects { return Effects{} }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the panicked transaction still holds its row locks")
	}
}

func TestCancellingAnAlreadyCancelledMandateStillCancelsLocally(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	// the gateway says the mandate is already gone (the adapters report this as already-processed)
	h.gw.cancelErr = gateway.NewError(gateway.ErrorKindAlreadyProcessed, "already_cancelled", "already cancelled", nil)
	view, err := h.svc.Cancel(context.Background(), id)
	if err != nil || view.Status != models.MandateStatusCancelled {
		t.Fatalf("cancel of an already cancelled mandate must succeed locally: %+v %v", view, err)
	}
	// a real rejection is still an error and leaves the mandate alone
	id2 := h.activeMandate()
	h.gw.cancelErr = gateway.NewError(gateway.ErrorKindRejectedPermanently, "x", "cannot", nil)
	if _, err := h.svc.Cancel(context.Background(), id2); err == nil {
		t.Fatal("a rejected cancel must fail")
	}
	if m := h.mandate(id2); m.Status != models.MandateStatusActive {
		t.Fatalf("a failed cancel must not change the mandate: %s", m.Status)
	}
}

// retireByFailingEveryAttempt walks the mandate down the whole ladder with rejected debits (299, 199, 99, 99), so the
// core expires the mandate itself while the gateway's mandate is still live.
func (h *harness) retireByFailingEveryAttempt(id uuid.UUID) {
	h.t.Helper()
	h.gw.submitDebit = func(gateway.DebitRequest) (*gateway.DebitSubmission, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "INSUFFICIENT_FUNDS", "insufficient funds", nil)
	}
	a := h.firstCycleNotified(id)
	for i := 0; i < 8; i++ {
		h.readyToDebit(a)
		h.debitRun()
		if m := h.mandate(id); m.Status == models.MandateStatusExpired {
			if !m.GatewayCancelPending() {
				h.t.Fatalf("an expired-by-us mandate must be flagged: metadata=%v", m.Metadata)
			}
			return
		}
		cycle := h.cycleOf(h.latestAttempt(id))
		if cycle.NextChargeAttemptAt == nil {
			h.t.Fatalf("the round must go on until the mandate expires, cycle=%s", cycle.Status)
		}
		h.advanceTo(*cycle.NextChargeAttemptAt)
		if err := h.svc.NotifyRetryAttempts(context.Background()); err != nil {
			h.t.Fatal(err)
		}
		a = h.latestAttempt(id)
	}
	h.t.Fatal("the mandate was not expired by failing the whole ladder")
}

func TestMandateExpiredByAllFailedAttemptsIsCancelledAtTheGatewayBySync(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.retireByFailingEveryAttempt(id)
	if h.gw.count("cancel") != 0 {
		t.Fatal("nothing may be cancelled at the gateway inside the failing run (webhooks have a 4s budget)")
	}

	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.gw.count("cancel") != 1 {
		t.Fatalf("the sync run must cancel the retired mandate at the gateway once, got %d calls", h.gw.count("cancel"))
	}
	if m := h.mandate(id); m.GatewayCancelPending() || m.Status != models.MandateStatusExpired {
		t.Fatalf("flag must be cleared and the status stay expired: status=%s metadata=%v", m.Status, m.Metadata)
	}
	// done: the next run makes no call
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.gw.count("cancel") != 1 {
		t.Fatalf("a cancelled mandate must not be cancelled again, got %d calls", h.gw.count("cancel"))
	}
}

func TestGatewayCancelOutcomeOfARetiredMandateDecidesWhetherTheNextSyncRetries(t *testing.T) {
	for name, tc := range map[string]struct {
		err         error
		wantPending bool
	}{
		"cancelled":    {err: nil},
		"already gone": {err: gateway.NewError(gateway.ErrorKindAlreadyProcessed, "nothing_to_cancel", "already cancelled", nil)},
		// "not usable" while the gateway still shows the mandate live is not believed
		"not usable but shown live": {err: gateway.NewError(gateway.ErrorKindMandateInvalid, "subscription_not_active", "not active", nil), wantPending: true},
		"rejected":                  {err: gateway.NewError(gateway.ErrorKindRejectedPermanently, "x", "cannot cancel", nil), wantPending: true},
		"gateway outage":            {err: transient(), wantPending: true},
		"unknown outcome":           {err: gateway.NewError(gateway.ErrorKindOutcomeUnknown, "transport", "timeout", nil), wantPending: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.activeMandate()
			h.retireByFailingEveryAttempt(id)

			h.gw.cancelErr = tc.err
			if err := h.svc.SyncFromGateway(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := h.mandate(id).GatewayCancelPending(); got != tc.wantPending {
				t.Fatalf("flag kept = %v, want %v", got, tc.wantPending)
			}
			if !tc.wantPending {
				return
			}
			// the problem goes away (or someone cancels it in the dashboard): the next run finishes it
			h.gw.cancelErr = nil
			if err := h.svc.SyncFromGateway(context.Background()); err != nil {
				t.Fatal(err)
			}
			if h.mandate(id).GatewayCancelPending() {
				t.Fatal("the retry succeeded: the flag must be cleared")
			}
		})
	}
}

func TestAuthorizationCompletedAfterWeClosedTheMandateIsCancelledAtTheGateway(t *testing.T) {
	h := newHarness(t)
	res := h.create()
	// the customer took too long: the mandate is closed locally (expired), then the authorization arrives
	if err := h.svc.mutateMandate(res.AutopayMandateID, func(m *models.AutopayMandate, latest *models.AutopayBillingCycle) Effects {
		return h.svc.engine.OnMandateStatusChanged(m, latest, gateway.MandateExpired)
	}); err != nil {
		t.Fatal(err)
	}
	a, err := h.repo.FindAuthorizationChargeAttempt(res.AutopayMandateID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.mutateAttempt(a.ID, func(st State) Effects {
		return h.svc.engine.OnMandateAuthorizationSucceeded(st, "gw_mandate_1", "pay_late")
	}); err != nil {
		t.Fatal(err)
	}
	m := h.mandate(res.AutopayMandateID)
	if m.Status != models.MandateStatusExpired || !m.GatewayCancelPending() || m.GatewayMandateID == nil {
		t.Fatalf("late authorization must flag the closed mandate: status=%s metadata=%v", m.Status, m.Metadata)
	}
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.gw.count("cancel") != 1 {
		t.Fatalf("the sync run must cancel it at the gateway, got %d calls", h.gw.count("cancel"))
	}
}

// "Not usable" for a mandate the gateway does not show as live means there is nothing to cancel.
func TestAMandateTheGatewayShowsNotLiveAndNotUsableHasNothingToCancel(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.retireByFailingEveryAttempt(id)
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandateAwaitingAuthorization}, nil
	}
	h.gw.cancelErr = gateway.NewError(gateway.ErrorKindMandateInvalid, "token_missing", "no token", nil)
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.mandate(id).GatewayCancelPending() {
		t.Fatal("nothing is live at the gateway: the flag must be cleared")
	}
}

// A cancel the gateway accepts (or calls "already gone") that does not take effect keeps the flag, so the next run cancels again;
// the flag is cleared only once the gateway shows the mandate cancelled.
func TestACancelThatDoesNotTakeEffectKeepsTheFlagUntilTheGatewayConfirms(t *testing.T) {
	for name, err := range map[string]error{
		"accepted":     nil,
		"already gone": gateway.NewError(gateway.ErrorKindAlreadyProcessed, "invalid_mandate_state", "invalid", nil),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.activeMandate()
			h.retireByFailingEveryAttempt(id)
			h.gw.cancelErr, h.gw.cancelIneffective = err, true

			for run := 1; run <= 2; run++ {
				if err := h.svc.SyncFromGateway(context.Background()); err != nil {
					t.Fatal(err)
				}
				m := h.mandate(id)
				if !m.GatewayCancelPending() {
					t.Fatalf("run %d: the mandate is still live, the flag must stay", run)
				}
				if _, tried := rollingbilling.CancelFirstTried(m.Metadata); !tried {
					t.Fatalf("run %d: the first try must be remembered: %v", run, m.Metadata)
				}
				if h.gw.count("cancel") != run {
					t.Fatalf("run %d: it must be cancelled again, got %d calls", run, h.gw.count("cancel"))
				}
			}

			h.gw.cancelIneffective = false
			if err := h.svc.SyncFromGateway(context.Background()); err != nil {
				t.Fatal(err)
			}
			m := h.mandate(id)
			if m.GatewayCancelPending() {
				t.Fatal("confirmed cancelled: the flag must be cleared")
			}
			if _, tried := rollingbilling.CancelFirstTried(m.Metadata); tried {
				t.Fatalf("the first-try time goes with the flag: %v", m.Metadata)
			}
		})
	}
}

// While the gateway is still processing a cancellation it is neither cancelled again nor believed done.
func TestACancellationInProgressIsWaitedFor(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.retireByFailingEveryAttempt(id)
	inProgress := true
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return &gateway.MandateStatus{State: gateway.MandateCancelled, CancelInProgress: inProgress}, nil
	}
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.mandate(id).GatewayCancelPending() || h.gw.count("cancel") != 0 {
		t.Fatalf("in progress: keep the flag, do not cancel again (calls=%d)", h.gw.count("cancel"))
	}
	inProgress = false
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.mandate(id).GatewayCancelPending() || h.gw.count("cancel") != 0 {
		t.Fatal("confirmed cancelled: clear without another cancel call")
	}
}

// After an accepted cancel, "awaiting authorization" is not confirmation (adapters report any status they do not know that way):
// the flag stays unless the cancel itself said there was nothing to cancel.
func TestAnUnconfirmedStateAfterAnAcceptedCancelKeepsTheFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		err         error
		wantPending bool
	}{
		"accepted":          {err: nil, wantPending: true},
		"nothing to cancel": {err: gateway.NewError(gateway.ErrorKindAlreadyProcessed, "nothing_to_cancel", "never authorized", nil)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := h.activeMandate()
			h.retireByFailingEveryAttempt(id)
			h.gw.cancelErr = tc.err
			h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
				return &gateway.MandateStatus{State: gateway.MandateAwaitingAuthorization}, nil
			}
			if err := h.svc.SyncFromGateway(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := h.mandate(id).GatewayCancelPending(); got != tc.wantPending {
				t.Fatalf("flag kept = %v, want %v", got, tc.wantPending)
			}
		})
	}
}

// A mandate the gateway could not be read for must not be cleared on a "not usable" answer.
func TestNotUsableAfterATemporaryReadFailureKeepsTheFlag(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.retireByFailingEveryAttempt(id)
	h.gw.cancelErr = gateway.NewError(gateway.ErrorKindMandateInvalid, "subscription_not_active", "not active", nil)
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) { return nil, transient() }
	_ = h.svc.SyncFromGateway(context.Background())
	if !h.mandate(id).GatewayCancelPending() {
		t.Fatal("nothing was confirmed: the flag must stay")
	}
}

// A gateway that will not show the mandate at all and says there is nothing to cancel is believed (else the flag would stay for
// ever); a temporary read failure is not (see TestNotUsableAfterATemporaryReadFailureKeepsTheFlag).
func TestNothingToCancelOnAMandateTheGatewayWillNotShowClearsTheFlag(t *testing.T) {
	h := newHarness(t)
	id := h.activeMandate()
	h.retireByFailingEveryAttempt(id)
	h.gw.cancelErr = gateway.NewError(gateway.ErrorKindAlreadyProcessed, "invalid_mandate_state", "not cancellable", nil)
	h.gw.mandateStatus = func(gateway.MandateRef) (*gateway.MandateStatus, error) {
		return nil, gateway.NewError(gateway.ErrorKindRejectedPermanently, "BAD_REQUEST_ERROR", "no such token", nil)
	}
	if err := h.svc.SyncFromGateway(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.mandate(id).GatewayCancelPending() {
		t.Fatal("there is nothing more to learn about this mandate: the flag must be cleared")
	}
}

// The Meta events are sent from webhooks and crons, so the checkout IP must still be on the mandate after the later
// updates.
func TestTheCheckoutIPStaysOnTheMandate(t *testing.T) {
	h := newHarness(t)
	for _, req := range []CreateRequest{
		{PaymentType: models.PaymentTypeRecurring, AuthorizationAmount: 100, MaxDebitAmount: 29900, StartAt: h.now().Add(72 * time.Hour)},
		{PaymentType: models.PaymentTypeOneTime, Amount: 9900},
	} {
		req.UserID, req.AppName, req.Gateway, req.BillingFrequency, req.ClientIP = h.user.ID, h.cfg.AppName, "test", "monthly", "49.36.10.5"
		res, err := h.svc.Create(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		h.gw.authStatus = func(gateway.MandateRef) (*gateway.MandateAuthorizationStatus, error) {
			return &gateway.MandateAuthorizationStatus{State: gateway.AuthorizationSucceeded, GatewayPaymentID: "pay_ip_" + uuid.NewString()}, nil
		}
		if _, err := h.svc.Verify(context.Background(), res.AutopayMandateID); err != nil {
			t.Fatal(err)
		}
		if got := paymentanalytics.ClientIP(h.mandate(res.AutopayMandateID).Metadata); got != "49.36.10.5" {
			t.Fatalf("%s: saved IP = %q", req.PaymentType, got)
		}
	}
}
