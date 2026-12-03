package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"go-backend/internal/common/rollingbilling"
	"net/http"
	"sync"
	"testing"
	"time"

	clientModels "go-backend/internal/apps/razorpay/config/models"
	configRepo "go-backend/internal/apps/razorpay/config/repository"
	"go-backend/internal/apps/razorpay/recurring_payment/models"
	repo "go-backend/internal/apps/razorpay/recurring_payment/repository"
	userModels "go-backend/internal/apps/user/models"
	userRepo "go-backend/internal/apps/user/repository"
	pkgrazorpay "go-backend/pkg/razorpay"
	"go-backend/pkg/utils"

	"github.com/google/uuid"
	razorpay "github.com/razorpay/razorpay-go"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
)

// ---- fakes ----------------------------------------------------------------------------------------------------------

type endedCall struct {
	id     uuid.UUID
	status models.RecurringPaymentStatus
}
type closedCall struct {
	id     uuid.UUID
	status models.BillingCycleStatus
}

type sweepRepo struct {
	repo.RecurringPaymentRepository
	mu sync.Mutex

	stale    []models.RecurringPayment
	pastEnd  []models.RecurringPayment
	pending  []models.RecurringPayment // flagged for token cancellation
	cycles   map[uuid.UUID]*models.BillingCycle
	attempts map[uuid.UUID][]models.PaymentAttempt

	newCycles        []models.RecurringPayment // the notice crons' and the debit crons' selections (the nightly token-status refresh)
	retries          []models.RecurringPayment
	debits           []models.RecurringPayment
	savedAttempts    []*models.PaymentAttempt // attempts saved through UpdatePaymentAttempt
	movedNextCharge  []uuid.UUID
	pausedIDs        []uuid.UUID // targeted SetRecurringPaymentStatusIf(active -> paused) writes
	movedNextAttempt []uuid.UUID
	cleared          []uuid.UUID
	savedRPs         []*models.RecurringPayment
	ended            []endedCall // targeted EndRecurringPaymentIfLive writes (the sweeper)
	closedCycles     []closedCall
	savedCycles      []*models.BillingCycle
	staleResult      bool // what the conditional updates report (false = someone else moved it first)
	endNoop          bool // EndRecurringPaymentIfLive / CloseBillingCycleIfPending change nothing (a webhook ended the payment first)
}

func newSweepRepo() *sweepRepo {
	return &sweepRepo{cycles: map[uuid.UUID]*models.BillingCycle{}, attempts: map[uuid.UUID][]models.PaymentAttempt{}, staleResult: true}
}

// FindStaleRecurringPayments is the real query's contract: the stale rows, oldest first, minus the excluded ones, and a row that was
// healed, ended or paused is no longer stale.
func (r *sweepRepo) FindStaleRecurringPayments(_, _, _ time.Time, limit int, excluding []uuid.UUID) ([]models.RecurringPayment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gone := map[uuid.UUID]bool{}
	for _, id := range excluding {
		gone[id] = true
	}
	for _, id := range r.movedNextCharge {
		gone[id] = true
	}
	for _, id := range r.pausedIDs {
		gone[id] = true
	}
	for _, e := range r.ended {
		gone[e.id] = true
	}
	var out []models.RecurringPayment
	for _, rp := range r.stale {
		if gone[rp.ID] {
			continue
		}
		if c, ok := r.cycles[rp.ID]; ok && (r.movedAttemptOf(c.ID)) {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, rp)
	}
	return out, nil
}
func (r *sweepRepo) movedAttemptOf(cycleID uuid.UUID) bool {
	for _, id := range r.movedNextAttempt {
		if id == cycleID {
			return true
		}
	}
	return false
}
func (r *sweepRepo) FindRecurringPaymentsForNewBillingCycle(_, _ time.Time) ([]models.RecurringPayment, error) {
	return r.newCycles, nil
}
func (r *sweepRepo) FindRecurringPaymentsForRetry(_, _ time.Time) ([]models.RecurringPayment, error) {
	return r.retries, nil
}
func (r *sweepRepo) FindActiveRecurringPaymentsWithAttemptDueBefore(time.Time) ([]models.RecurringPayment, error) {
	return r.debits, nil
}
func (r *sweepRepo) UpdatePaymentAttempt(_ *gorm.DB, pa *models.PaymentAttempt) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *pa
	r.savedAttempts = append(r.savedAttempts, &cp)
	return nil
}
func (r *sweepRepo) SetRecurringPaymentStatusIf(id uuid.UUID, _ []models.RecurringPaymentStatus, to models.RecurringPaymentStatus) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if to == models.RecurringPaymentStatusPaused {
		r.pausedIDs = append(r.pausedIDs, id)
	}
	return true, nil
}
func (r *sweepRepo) FindActiveRecurringPaymentsPastEnd(time.Time, int) ([]models.RecurringPayment, error) {
	return r.pastEnd, nil
}
func (r *sweepRepo) FindRecurringPaymentsPendingTokenCancel(int) ([]models.RecurringPayment, error) {
	return r.pending, nil
}
func (r *sweepRepo) EndRecurringPaymentIfLive(_ *gorm.DB, id uuid.UUID, status models.RecurringPaymentStatus) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.endNoop {
		return false, nil
	}
	r.ended = append(r.ended, endedCall{id, status})
	return true, nil
}
func (r *sweepRepo) CloseBillingCycleIfPending(_ *gorm.DB, id uuid.UUID, status models.BillingCycleStatus) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.endNoop {
		return false, nil
	}
	r.closedCycles = append(r.closedCycles, closedCall{id, status})
	return true, nil
}
func (r *sweepRepo) FindBillingCycleByID(id uuid.UUID) (*models.BillingCycle, error) {
	for _, c := range r.cycles {
		if c.ID == id {
			return c, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (r *sweepRepo) FindRecurringPaymentByID(id uuid.UUID) (*models.RecurringPayment, error) {
	for i := range r.stale {
		if r.stale[i].ID == id {
			cp := r.stale[i]
			return &cp, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (r *sweepRepo) FindRecurringPaymentByTokenID(token string) (*models.RecurringPayment, error) {
	for i := range r.stale {
		if r.stale[i].TokenID != nil && *r.stale[i].TokenID == token {
			return &r.stale[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}
func (r *sweepRepo) FindLatestBillingCycleByRecurringPayment(id uuid.UUID) (*models.BillingCycle, error) {
	if c, ok := r.cycles[id]; ok {
		return c, nil
	}
	return nil, gorm.ErrRecordNotFound
}
func (r *sweepRepo) FindPaymentAttemptsByBillingCycle(id uuid.UUID) ([]models.PaymentAttempt, error) {
	return r.attempts[id], nil
}
func (r *sweepRepo) SetNextChargeAtIfStale(id uuid.UUID, _, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.staleResult {
		r.movedNextCharge = append(r.movedNextCharge, id)
	}
	return r.staleResult, nil
}
func (r *sweepRepo) SetCycleNextAttemptAtIfStale(id uuid.UUID, _, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.staleResult {
		r.movedNextAttempt = append(r.movedNextAttempt, id)
	}
	return r.staleResult, nil
}

// MergeRecurringPaymentMetadata records the write and applies it to the rows the fake serves, as the database would.
func (r *sweepRepo) MergeRecurringPaymentMetadata(id uuid.UUID, values map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, list := range [][]models.RecurringPayment{r.stale, r.pending} {
		for i := range list {
			if list[i].ID == id {
				for k, v := range values {
					list[i].Metadata[k] = v
				}
			}
		}
	}
	return nil
}
func (r *sweepRepo) ClearGatewayCancelPending(id uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleared = append(r.cleared, id)
	return nil
}
func (*sweepRepo) BeginTransaction() *gorm.DB         { return nil }
func (*sweepRepo) CommitTransaction(*gorm.DB) error   { return nil }
func (*sweepRepo) RollbackTransaction(*gorm.DB) error { return nil }
func (r *sweepRepo) UpdateRecurringPayment(_ *gorm.DB, rp *models.RecurringPayment) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *rp
	r.savedRPs = append(r.savedRPs, &cp)
	return nil
}
func (r *sweepRepo) UpdateBillingCycle(_ *gorm.DB, bc *models.BillingCycle) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *bc
	r.savedCycles = append(r.savedCycles, &cp)
	return nil
}

type fakeConfigs struct {
	configRepo.RazorpayConfigRepository
}

func (fakeConfigs) FindByAppNameAndEnv(app, env string) (*clientModels.RazorpayConfig, error) {
	return &clientModels.RazorpayConfig{AppName: app, Environment: env, RazorpayKeyID: "k", RazorpayKeySecret: "s"}, nil
}

type fakeToken struct {
	pkgrazorpay.Client
	mu          sync.Mutex
	fetch       func(customer, token string) (*pkgrazorpay.Token, error)
	cancel      func(customer, token string) (string, error)
	cancelCalls int
	fetchCalls  int
	ineffective bool            // a cancel is accepted but the token stays live
	cancelled   map[string]bool // tokens a cancel really took effect on (FetchToken then says cancelled)
}

func (f *fakeToken) FetchToken(_ context.Context, customer, token string) (*pkgrazorpay.Token, error) {
	f.mu.Lock()
	f.fetchCalls++
	f.mu.Unlock()
	if f.fetch != nil {
		return f.fetch(customer, token)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cancelled[token] {
		return &pkgrazorpay.Token{ID: token, Status: "cancelled"}, nil
	}
	return &pkgrazorpay.Token{ID: token, Status: "confirmed"}, nil
}
func (f *fakeToken) CancelToken(_ context.Context, customer, token string) (string, error) {
	f.mu.Lock()
	f.cancelCalls++
	f.mu.Unlock()
	status, err := "cancellation_initiated", error(nil)
	if f.cancel != nil {
		status, err = f.cancel(customer, token)
	}
	if err == nil && !f.ineffective {
		f.mu.Lock()
		if f.cancelled == nil {
			f.cancelled = map[string]bool{}
		}
		f.cancelled[token] = true
		f.mu.Unlock()
	}
	return status, err
}

func newSweepService(t *testing.T, r *sweepRepo, tok *fakeToken) *recurringPaymentService {
	t.Helper()
	old := tokenCallRetryDelays
	tokenCallRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { tokenCallRetryDelays = old })
	return &recurringPaymentService{
		repo: r, configRepo: fakeConfigs{}, userRepo: failingUserRepo{},
		clientCache: map[string]*razorpay.Client{}, configCache: map[string]*clientModels.RazorpayConfig{},
		orderLimiter: rate.NewLimiter(rate.Inf, 1), paymentLimiter: rate.NewLimiter(rate.Inf, 1),
		newTokenClient: func(pkgrazorpay.Credentials) pkgrazorpay.Client { return tok },
	}
}

func activePayment(cycleStatus models.BillingCycleStatus, cycleNumber int) (models.RecurringPayment, *models.BillingCycle) {
	token, customer := "tok_"+uuid.NewString(), "cust_"+uuid.NewString()
	rp := models.RecurringPayment{ID: uuid.New(), AppName: "app", Status: models.RecurringPaymentStatusActive, TokenID: &token, RazorpayCustomerID: &customer, MaxAmount: 29900, Frequency: "monthly", Metadata: utils.Metadata{}}
	bc := &models.BillingCycle{ID: uuid.New(), RecurringPaymentID: rp.ID, CycleNumber: cycleNumber, Status: cycleStatus}
	return rp, bc
}

func apiError(status int, code, reason string) error {
	return &pkgrazorpay.APIError{HTTPStatus: status, Code: code, Reason: reason, Description: reason}
}

// ---- stale-schedule sweeper -----------------------------------------------------------------------------------------

func TestHealStaleSchedulesPutsEachKindBackOnSchedule(t *testing.T) {
	r := newSweepRepo()
	h1, c1 := activePayment(models.BillingCycleStatusPaid, 2)
	h2, c2 := activePayment(models.BillingCycleStatusPending, 2)
	h3, c3 := activePayment(models.BillingCycleStatusFailed, 2)
	r.stale = []models.RecurringPayment{h1, h2, h3}
	r.cycles[h1.ID], r.cycles[h2.ID], r.cycles[h3.ID] = c1, c2, c3
	svc := newSweepService(t, r, &fakeToken{})

	if err := svc.HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	has := func(ids []uuid.UUID, id uuid.UUID) bool {
		for _, x := range ids {
			if x == id {
				return true
			}
		}
		return false
	}
	if !has(r.movedNextCharge, h1.ID) || !has(r.movedNextCharge, h3.ID) || len(r.movedNextCharge) != 2 {
		t.Errorf("H1 and H3 move next_charge_at: %v", r.movedNextCharge)
	}
	if !has(r.movedNextAttempt, c2.ID) || len(r.movedNextAttempt) != 1 {
		t.Errorf("H2 moves the pending cycle's next_attempt_at: %v", r.movedNextAttempt)
	}
}

func TestHealStaleSchedulesAppliesWhatRazorpayReportsInsteadOfHealing(t *testing.T) {
	for status, want := range map[string]models.RecurringPaymentStatus{
		"cancelled":              models.RecurringPaymentStatusCancelled,
		"cancellation_initiated": models.RecurringPaymentStatusCancelled,
		"expired":                models.RecurringPaymentStatusExpired,
		"rejected":               models.RecurringPaymentStatusExpired,
	} {
		r := newSweepRepo()
		rp, bc := activePayment(models.BillingCycleStatusPending, 3)
		r.stale = []models.RecurringPayment{rp}
		r.cycles[rp.ID] = bc
		svc := newSweepService(t, r, &fakeToken{fetch: func(_, tok string) (*pkgrazorpay.Token, error) {
			return &pkgrazorpay.Token{ID: tok, Status: status}, nil
		}})
		if err := svc.HealStaleSchedules(); err != nil {
			t.Fatal(err)
		}
		if len(r.movedNextCharge)+len(r.movedNextAttempt) != 0 {
			t.Errorf("%s token: a dead token must not be healed", status)
		}
		if len(r.ended) != 1 || r.ended[0].status != want {
			t.Errorf("%s token: want the payment %s locally, got %+v", status, want, r.ended)
		}
		if len(r.closedCycles) != 1 || r.closedCycles[0].status == models.BillingCycleStatusPending {
			t.Errorf("%s token: the open round must be closed, got %+v", status, r.closedCycles)
		}
		if len(r.savedRPs) != 0 {
			t.Errorf("%s token: the sweeper must write only the columns it changes, not save its stale copy", status)
		}
	}
}

func TestHealStaleSchedulesMarksAPausedTokenPausedInsteadOfHealingIt(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	r.stale, r.cycles[rp.ID] = []models.RecurringPayment{rp}, bc
	svc := newSweepService(t, r, &fakeToken{fetch: func(_, tok string) (*pkgrazorpay.Token, error) {
		return &pkgrazorpay.Token{ID: tok, Status: "paused"}, nil
	}})
	if err := svc.HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if len(r.pausedIDs) != 1 || r.pausedIDs[0] != rp.ID {
		t.Fatalf("a paused token must mark the payment paused, got %v", r.pausedIDs)
	}
	if len(r.movedNextCharge)+len(r.movedNextAttempt) != 0 || len(r.ended) != 0 || len(r.closedCycles) != 0 || len(r.savedRPs) != 0 {
		t.Errorf("a paused payment is not healed, ended or saved over: its schedule and open round stay as they are")
	}
}

func TestHealStaleSchedulesSkipsWhatItCannotBeSureAbout(t *testing.T) {
	failing := &fakeToken{fetch: func(_, _ string) (*pkgrazorpay.Token, error) {
		return nil, apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "nope")
	}}
	initiated := &fakeToken{fetch: func(_, tok string) (*pkgrazorpay.Token, error) {
		return &pkgrazorpay.Token{ID: tok, Status: "initiated"}, nil
	}}
	for name, tok := range map[string]*fakeToken{"a token that cannot be fetched": failing, "a token in a status we do not act on": initiated} {
		r := newSweepRepo()
		rp, bc := activePayment(models.BillingCycleStatusPaid, 2)
		r.stale = []models.RecurringPayment{rp}
		r.cycles[rp.ID] = bc
		svc := newSweepService(t, r, tok)
		if err := svc.HealStaleSchedules(); err != nil {
			t.Fatal(err)
		}
		if len(r.movedNextCharge) != 0 || len(r.savedRPs) != 0 || len(r.ended) != 0 || len(r.pausedIDs) != 0 {
			t.Errorf("%s: must be left alone, moved=%v saved=%d ended=%d", name, r.movedNextCharge, len(r.savedRPs), len(r.ended))
		}
	}
	// a payment without a token or customer id can never be checked: not healed
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPaid, 2)
	rp.TokenID = nil
	r.stale, r.cycles[rp.ID] = []models.RecurringPayment{rp}, bc
	if err := newSweepService(t, r, &fakeToken{}).HealStaleSchedules(); err != nil || len(r.movedNextCharge) != 0 {
		t.Fatalf("a payment without a token must not be healed: %v %v", err, r.movedNextCharge)
	}
}

func TestHealStaleSchedulesLetsAConcurrentMoveWin(t *testing.T) {
	r := newSweepRepo()
	r.staleResult = false // a webhook / cron moved it between the select and the update
	rp, bc := activePayment(models.BillingCycleStatusPaid, 2)
	r.stale, r.cycles[rp.ID] = []models.RecurringPayment{rp}, bc
	if err := newSweepService(t, r, &fakeToken{}).HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if len(r.movedNextCharge) != 0 {
		t.Fatal("nothing may be reported as moved when the conditional update did not apply")
	}
}

func TestHealStaleSchedulesIsBoundedPerRun(t *testing.T) {
	old := staleScheduleBatch
	staleScheduleBatch = 2
	t.Cleanup(func() { staleScheduleBatch = old })
	r := newSweepRepo()
	for i := 0; i < 3; i++ { // 3 stale: one more than the batch
		rp, bc := activePayment(models.BillingCycleStatusPaid, 2)
		r.stale = append(r.stale, rp)
		r.cycles[rp.ID] = bc
	}
	if err := newSweepService(t, r, &fakeToken{}).HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if len(r.movedNextCharge) != 2 {
		t.Errorf("one run heals one batch, healed %d", len(r.movedNextCharge))
	}
}

// The cap is on rows HEALED (healing is what creates debits), so rows that cannot be healed must not use up its slots: two
// payments the sweeper can never check sit ahead of three healable ones and a batch of two still heals two.
func TestHealStaleSchedulesCapCountsHealedRowsNotExaminedOnes(t *testing.T) {
	old := staleScheduleBatch
	staleScheduleBatch = 2
	t.Cleanup(func() { staleScheduleBatch = old })
	r := newSweepRepo()
	broken := map[string]bool{}
	for i := 0; i < 2; i++ {
		rp, bc := activePayment(models.BillingCycleStatusPaid, 2)
		broken[*rp.TokenID] = true
		r.stale = append(r.stale, rp)
		r.cycles[rp.ID] = bc
	}
	for i := 0; i < 3; i++ {
		rp, bc := activePayment(models.BillingCycleStatusPaid, 2)
		r.stale = append(r.stale, rp)
		r.cycles[rp.ID] = bc
	}
	tok := &fakeToken{fetch: func(_, token string) (*pkgrazorpay.Token, error) {
		if broken[token] {
			return nil, apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "nope")
		}
		return &pkgrazorpay.Token{ID: token, Status: "confirmed"}, nil
	}}
	if err := newSweepService(t, r, tok).HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if len(r.movedNextCharge) != 2 {
		t.Fatalf("two healable payments must be healed although two unhealable ones come first, healed %d", len(r.movedNextCharge))
	}
	for _, id := range r.movedNextCharge {
		for _, rp := range r.stale[:2] {
			if id == rp.ID {
				t.Fatal("an unhealable payment was healed")
			}
		}
	}
}

func TestHealStaleSchedulesExpiresAPaymentPastItsOwnEnd(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 2)
	r.pastEnd = []models.RecurringPayment{rp}
	r.cycles[rp.ID] = bc
	if err := newSweepService(t, r, &fakeToken{}).HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if len(r.ended) != 1 || r.ended[0].status != models.RecurringPaymentStatusExpired {
		t.Fatalf("a payment past its own end must be expired, got %+v", r.ended)
	}
}

// ---- token cancellation ---------------------------------------------------------------------------------------------

func TestCancelRetiredTokensOutcomes(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantCleared bool
		wantCalls   int
	}{
		{"cancelled", nil, true, 1},
		// "already gone" while the token still reads confirmed is not believed
		{"already gone (invalid_mandate_state) but still confirmed", apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "invalid_mandate_state"), false, 1},
		{"rejected by Razorpay: kept for a human", apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "something_else"), false, 1},
		{"a gateway outage is retried (3 tries) then kept", apiError(http.StatusServiceUnavailable, "SERVER_ERROR", "down"), false, 3},
		{"a transport error is retried then kept", errors.New("connection reset"), false, 3},
		{"concurrent request is retried", apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "concurrent_request_in_progress"), false, 3},
	}
	for _, c := range cases {
		r := newSweepRepo()
		rp, _ := activePayment(models.BillingCycleStatusPaid, 2)
		rp.Status = models.RecurringPaymentStatusExpired
		rp.Metadata[rollingbilling.GatewayCancelPendingKey] = true
		r.pending = []models.RecurringPayment{rp}
		tok := &fakeToken{cancel: func(_, _ string) (string, error) { return "", c.err }}
		if err := newSweepService(t, r, tok).CancelRetiredTokens(); err != nil {
			t.Fatal(err)
		}
		if got := len(r.cleared) == 1; got != c.wantCleared {
			t.Errorf("%s: flag cleared = %v, want %v", c.name, got, c.wantCleared)
		}
		if tok.cancelCalls != c.wantCalls {
			t.Errorf("%s: %d cancel calls, want %d", c.name, tok.cancelCalls, c.wantCalls)
		}
	}
}

func TestCancelRetiredTokensClearsTheFlagWhenThereIsNothingToCancel(t *testing.T) {
	r := newSweepRepo()
	rp, _ := activePayment(models.BillingCycleStatusPaid, 2)
	rp.TokenID = nil
	r.pending = []models.RecurringPayment{rp}
	tok := &fakeToken{}
	if err := newSweepService(t, r, tok).CancelRetiredTokens(); err != nil {
		t.Fatal(err)
	}
	if len(r.cleared) != 1 || tok.cancelCalls != 0 {
		t.Fatalf("no token: the flag is cleared without a Razorpay call, cleared=%d calls=%d", len(r.cleared), tok.cancelCalls)
	}
}

func TestExpiryFlagsTheTokenForCancellation(t *testing.T) {
	bc := &models.BillingCycle{Status: models.BillingCycleStatusPending}
	rp := &models.RecurringPayment{Status: models.RecurringPaymentStatusActive}
	failCycleAndExpire(bc, rp) // metadata starts nil: must be created
	if rp.Metadata[rollingbilling.GatewayCancelPendingKey] != true {
		t.Fatalf("the token must be flagged for cancellation: %v", rp.Metadata)
	}
}

// ---- a paused token ends the payment and is cancelled at Razorpay ----------------------------------------------------------

func signedWebhook(payload []byte) string {
	mac := hmac.New(sha256.New, []byte("")) // the fake config has an empty webhook secret
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestACancelledTokenEndsThePaymentWithoutACancellationFlag(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	r.stale = []models.RecurringPayment{rp}
	r.cycles[rp.ID] = bc
	payload := []byte(`{"event":"token.cancelled","payload":{"token":{"entity":{"id":"` + *rp.TokenID + `"}}}}`)
	if err := newSweepService(t, r, &fakeToken{}).HandleWebhook(payload, signedWebhook(payload)); err != nil {
		t.Fatal(err)
	}
	if len(r.savedRPs) != 1 || r.savedRPs[0].Status != models.RecurringPaymentStatusCancelled || r.savedRPs[0].Metadata[rollingbilling.GatewayCancelPendingKey] == true {
		t.Fatalf("a cancelled token is already cancelled at Razorpay: no flag, got %+v", r.savedRPs)
	}
}

// ---- a paused token: the payment is marked paused (nothing is cancelled), and resumes with a confirmed token ------------------

func tokenWebhook(event, token string, extra string) ([]byte, string) {
	payload := []byte(`{"event":"` + event + `","payload":{"token":{"entity":{"id":"` + token + `"` + extra + `}}}}`)
	return payload, signedWebhook(payload)
}

func TestAPausedTokenMarksThePaymentPausedAndCancelsNothing(t *testing.T) {
	r := newSweepRepo()
	next := time.Now().UTC().Add(5 * 24 * time.Hour)
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	rp.NextChargeAt = &next
	r.stale = []models.RecurringPayment{rp}
	r.cycles[rp.ID] = bc
	svc := newSweepService(t, r, &fakeToken{})

	payload, sig := tokenWebhook("token.paused", *rp.TokenID, "")
	if err := svc.HandleWebhook(payload, sig); err != nil {
		t.Fatal(err)
	}
	if len(r.savedRPs) != 1 || r.savedRPs[0].Status != models.RecurringPaymentStatusPaused {
		t.Fatalf("the payment must be saved as paused: %+v", r.savedRPs)
	}
	got := r.savedRPs[0]
	if got.NextChargeAt == nil || !got.NextChargeAt.Equal(next) {
		t.Fatalf("a pause keeps the schedule so a resume continues where it stopped: %v", got.NextChargeAt)
	}
	if got.Metadata[rollingbilling.GatewayCancelPendingKey] == true {
		t.Fatal("a pause must not flag the token for cancellation")
	}
	if len(r.savedCycles) != 0 || len(r.closedCycles) != 0 || len(r.ended) != 0 {
		t.Fatal("a pause must not close the open round or end the payment")
	}

	// a payment that is not active is left as it is: the event is idempotent and never revives or relabels one that ended
	for _, status := range []models.RecurringPaymentStatus{models.RecurringPaymentStatusPaused, models.RecurringPaymentStatusCancelled, models.RecurringPaymentStatusExpired} {
		r2 := newSweepRepo()
		rp2, bc2 := activePayment(models.BillingCycleStatusPaid, 2)
		rp2.Status = status
		r2.stale = []models.RecurringPayment{rp2}
		r2.cycles[rp2.ID] = bc2
		payload, sig := tokenWebhook("token.paused", *rp2.TokenID, "")
		if err := newSweepService(t, r2, &fakeToken{}).HandleWebhook(payload, sig); err != nil {
			t.Fatal(err)
		}
		if len(r2.savedRPs) != 0 {
			t.Errorf("a %s payment must be left alone by token.paused", status)
		}
	}
}

func TestAConfirmedTokenResumesAPausedPayment(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	rp.Status = models.RecurringPaymentStatusPaused
	r.stale = []models.RecurringPayment{rp}
	r.cycles[rp.ID] = bc
	payload, sig := tokenWebhook("token.confirmed", *rp.TokenID, `,"recurring":true,"customer_id":"`+*rp.RazorpayCustomerID+`"`)
	if err := newSweepService(t, r, &fakeToken{}).HandleWebhook(payload, sig); err != nil {
		t.Fatal(err)
	}
	if len(r.savedRPs) != 1 || r.savedRPs[0].Status != models.RecurringPaymentStatusActive {
		t.Fatalf("a confirmed token must resume a paused payment: %+v", r.savedRPs)
	}

	// for an active payment the same event changes nothing (it is the idempotent authorization case)
	r2 := newSweepRepo()
	rp2, bc2 := activePayment(models.BillingCycleStatusPending, 3)
	r2.stale = []models.RecurringPayment{rp2}
	r2.cycles[rp2.ID] = bc2
	payload2, sig2 := tokenWebhook("token.confirmed", *rp2.TokenID, `,"recurring":true,"customer_id":"`+*rp2.RazorpayCustomerID+`"`)
	if err := newSweepService(t, r2, &fakeToken{}).HandleWebhook(payload2, sig2); err != nil {
		t.Fatal(err)
	}
	if len(r2.savedRPs) != 0 {
		t.Fatal("token.confirmed on an active payment must change nothing")
	}
}

// A paused mandate cannot be debited: the charge cron leaves its attempt alone (no Razorpay call), and charges it after a resume.
func TestThePausedPaymentIsNotCharged(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPending, 3)
	rp.Status = models.RecurringPaymentStatusPaused
	r.stale = []models.RecurringPayment{rp}
	r.cycles[rp.ID] = bc
	svc := newSweepService(t, r, &fakeToken{})
	svc.userRepo = okUserRepo{}
	order := "order_1"
	pa := models.PaymentAttempt{ID: uuid.New(), BillingCycleID: bc.ID, RazorpayOrderID: &order, Status: models.PaymentAttemptStatusCreated, Amount: 29900}
	// no Razorpay client is configured in the test: reaching the order fetch would panic or fail
	if err := svc.createRazorpayRecurringPayment(pa); err != nil {
		t.Fatalf("a paused payment must be skipped without error, got %v", err)
	}
	if len(r.savedRPs) != 0 || len(r.savedCycles) != 0 {
		t.Fatal("a skipped charge must change nothing")
	}
}

// okUserRepo finds a user (the charge path needs one).
type okUserRepo struct{ userRepo.UserRepository }

func (okUserRepo) FindByID(id uuid.UUID) (*userModels.User, error) {
	return &userModels.User{ID: id}, nil
}

func flaggedPayment() (*sweepRepo, models.RecurringPayment) {
	r := newSweepRepo()
	rp, _ := activePayment(models.BillingCycleStatusPaid, 2)
	rp.Status = models.RecurringPaymentStatusExpired
	rp.Metadata[rollingbilling.GatewayCancelPendingKey] = true
	r.pending = []models.RecurringPayment{rp}
	return r, rp
}

// A token already dead at Razorpay (cancelled by hand, say) is confirmed by reading it: no cancel call.
func TestCancelRetiredTokensClearsATokenAlreadyDeadWithoutCancellingIt(t *testing.T) {
	for _, status := range []string{"cancelled", "expired", "rejected"} {
		r, rp := flaggedPayment()
		tok := tokenAt(map[string]string{*rp.TokenID: status})
		if err := newSweepService(t, r, tok).CancelRetiredTokens(); err != nil {
			t.Fatal(err)
		}
		if len(r.cleared) != 1 || tok.cancelCalls != 0 {
			t.Errorf("%s: cleared=%d cancel calls=%d, want cleared with no cancel", status, len(r.cleared), tok.cancelCalls)
		}
	}
}

func TestCancelRetiredTokensWaitsWhileRazorpayIsStillCancelling(t *testing.T) {
	r, rp := flaggedPayment()
	tok := tokenAt(map[string]string{*rp.TokenID: "cancellation_initiated"})
	if err := newSweepService(t, r, tok).CancelRetiredTokens(); err != nil {
		t.Fatal(err)
	}
	if len(r.cleared) != 0 || tok.cancelCalls != 0 {
		t.Fatalf("in progress: keep the flag and do not cancel again, cleared=%d calls=%d", len(r.cleared), tok.cancelCalls)
	}
}

// The bug this replaces: Razorpay accepted a cancel, the flag was cleared, and the token stayed live for ever.
func TestAnAcceptedCancelThatDoesNotTakeEffectIsRetriedAndRemembered(t *testing.T) {
	r, rp := flaggedPayment()
	tok := &fakeToken{ineffective: true}
	svc := newSweepService(t, r, tok)
	for run := 1; run <= 2; run++ {
		if err := svc.CancelRetiredTokens(); err != nil {
			t.Fatal(err)
		}
		if len(r.cleared) != 0 || tok.cancelCalls != run {
			t.Fatalf("run %d: the token is still live: cleared=%d calls=%d", run, len(r.cleared), tok.cancelCalls)
		}
	}
	if _, tried := rollingbilling.CancelFirstTried(r.pending[0].Metadata); !tried {
		t.Fatalf("the first try must be recorded: %v", r.pending[0].Metadata)
	}
	tok.ineffective = false
	if err := svc.CancelRetiredTokens(); err != nil {
		t.Fatal(err)
	}
	if len(r.cleared) != 1 || r.cleared[0] != rp.ID {
		t.Fatalf("confirmed cancelled: the flag must be cleared, got %v", r.cleared)
	}
}

func TestCancelRetiredTokensBelievesAlreadyGoneOnlyWhenTheTokenCannotBeRead(t *testing.T) {
	r, _ := flaggedPayment()
	gone := apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "invalid_mandate_state")
	tok := &fakeToken{
		fetch: func(_, _ string) (*pkgrazorpay.Token, error) {
			return nil, apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "no such token")
		},
		cancel: func(_, _ string) (string, error) { return "", gone },
	}
	if err := newSweepService(t, r, tok).CancelRetiredTokens(); err != nil {
		t.Fatal(err)
	}
	if len(r.cleared) != 1 {
		t.Fatalf("an unreadable token Razorpay says is gone: clear the flag, got %d", len(r.cleared))
	}
}

// A payment the sweeper keeps rescheduling while nothing comes of it is rescheduled only
// rollingbilling.SweeperMaxHealsWithoutProgress times; once it makes progress it can be healed again.
func TestSweeperStopsReschedulingAPaymentThatNeverProducesAnything(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPaid, 0)
	r.stale, r.cycles[rp.ID] = []models.RecurringPayment{rp}, bc
	svc := newSweepService(t, r, &fakeToken{})
	for run := 1; run <= rollingbilling.SweeperMaxHealsWithoutProgress+2; run++ {
		r.movedNextCharge = nil // stale again: the notice cron got nowhere
		if err := svc.HealStaleSchedules(); err != nil {
			t.Fatal(err)
		}
		want := 0
		if run <= rollingbilling.SweeperMaxHealsWithoutProgress {
			want = 1
		}
		if len(r.movedNextCharge) != want {
			t.Fatalf("run %d: rescheduled %d times, want %d (%v)", run, len(r.movedNextCharge), want, r.stale[0].Metadata)
		}
	}
	// a billing cycle appears: that is progress, so a later stale date is healed again
	r.cycles[rp.ID] = &models.BillingCycle{ID: uuid.New(), RecurringPaymentID: rp.ID, CycleNumber: 1, Status: models.BillingCycleStatusPaid}
	r.movedNextCharge = nil
	if err := svc.HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if len(r.movedNextCharge) != 1 {
		t.Fatalf("after progress the payment can be rescheduled again, got %d", len(r.movedNextCharge))
	}
}

// A read that failed only temporarily must not let an "already gone" answer clear the flag: the next run reads the token.
func TestAlreadyGoneAfterATemporaryReadFailureKeepsTheFlag(t *testing.T) {
	r, _ := flaggedPayment()
	tok := &fakeToken{
		fetch: func(_, _ string) (*pkgrazorpay.Token, error) {
			return nil, apiError(http.StatusServiceUnavailable, "SERVER_ERROR", "down")
		},
		cancel: func(_, _ string) (string, error) {
			return "", apiError(http.StatusBadRequest, "BAD_REQUEST_ERROR", "invalid_mandate_state")
		},
	}
	if err := newSweepService(t, r, tok).CancelRetiredTokens(); err != nil {
		t.Fatal(err)
	}
	if len(r.cleared) != 0 {
		t.Fatalf("nothing was confirmed: the flag must stay, cleared %v", r.cleared)
	}
	// and it is not a refusal a person has to act on
	if got := newSweepService(t, r, tok).cancelRetiredToken(r.pending[0]); got.outcome != cancelWaiting {
		t.Fatalf("outcome = %q, want waiting", got.outcome)
	}
}

// A capped row does not use up the examination budget, so it must not cost a Razorpay call either: after a mass outage there can
// be any number of them.
func TestACappedPaymentIsSkippedWithoutAskingRazorpay(t *testing.T) {
	r := newSweepRepo()
	rp, bc := activePayment(models.BillingCycleStatusPaid, 0)
	rp.Metadata[rollingbilling.SweeperMarkKey] = rollingbilling.HealMark(rollingbilling.HealProgress(0, 0), rollingbilling.SweeperMaxHealsWithoutProgress, time.Now())
	r.stale, r.cycles[rp.ID] = []models.RecurringPayment{rp}, bc
	tok := &fakeToken{}
	if err := newSweepService(t, r, tok).HealStaleSchedules(); err != nil {
		t.Fatal(err)
	}
	if tok.fetchCalls != 0 || len(r.movedNextCharge) != 0 {
		t.Fatalf("capped: want no Razorpay call and no reschedule, fetches=%d moved=%d", tok.fetchCalls, len(r.movedNextCharge))
	}
}
