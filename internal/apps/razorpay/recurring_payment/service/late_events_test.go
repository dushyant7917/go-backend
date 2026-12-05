package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	repo "go-backend/internal/apps/razorpay/recurring_payment/repository"
	userModels "go-backend/internal/apps/user/models"
	userRepo "go-backend/internal/apps/user/repository"
	"go-backend/internal/common/rollingbilling"

	"github.com/google/uuid"
	rzperrors "github.com/razorpay/razorpay-go/errors"
	"go-backend/pkg/utils"
	"gorm.io/gorm"
)

// failingUserRepo makes every user lookup fail, which makes handlePaymentFailed skip its PostHog goroutine, so the
// state transitions can be tested without any analytics wiring. Only FindByID is implemented. handlePaymentFailed looks the
// user up only to send its payment-failed event, so lookups (when set) counts the events it would have sent.
type failingUserRepo struct {
	userRepo.UserRepository
	lookups *int
}

func (r failingUserRepo) FindByID(uuid.UUID) (*userModels.User, error) {
	if r.lookups != nil {
		*r.lookups++
	}
	return nil, errors.New("no user")
}

// attemptsRepo serves the stored attempts of a billing cycle (the only repository call the round-over check makes).
type attemptsRepo struct {
	repo.RecurringPaymentRepository
	attempts []models.PaymentAttempt
}

func (r attemptsRepo) FindPaymentAttemptsByBillingCycle(uuid.UUID) ([]models.PaymentAttempt, error) {
	return r.attempts, nil
}

// noMoney is a failure that counts straight away.
const noMoney = "Insufficient balance in your account. Please add funds and try again."

// failedAt returns stored failed attempts of the given amounts (what an earlier failure of the same round left behind).
func failedAt(amounts ...int64) []models.PaymentAttempt {
	var out []models.PaymentAttempt
	for _, a := range amounts {
		out = append(out, models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusFailed, Amount: a})
	}
	return out
}

func failedPaymentFixture(rpStatus models.RecurringPaymentStatus, cycleStatus models.BillingCycleStatus, attempts int) (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	next := start.Add(3 * 24 * time.Hour)
	rp := &models.RecurringPayment{ID: uuid.New(), Frequency: "monthly", Status: rpStatus, AppName: "app"}
	bc := &models.BillingCycle{ID: uuid.New(), CycleNumber: 2, StartAt: start, Status: cycleStatus, ChargeAttempts: attempts}
	if cycleStatus == models.BillingCycleStatusPending {
		bc.NextAttemptAt = &next
	}
	return &models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusPending, Amount: 29900}, bc, rp
}

func TestHandlePaymentFailedTransitions(t *testing.T) {
	payload := map[string]interface{}{"error_code": "BAD_REQUEST_ERROR", "error_description": noMoney} // a failure that counts
	svc := func(stored ...models.PaymentAttempt) *recurringPaymentService {
		return &recurringPaymentService{userRepo: failingUserRepo{}, repo: attemptsRepo{attempts: stored}}
	}

	t.Run("a failure on schedule keeps the retry on the grid", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 1)
		bc.StartAt = time.Now().UTC().Add(-25 * time.Hour) // the first debit, 25h after its date
		svc().handlePaymentFailed(pa, bc, rp, payload)
		if pa.Status != models.PaymentAttemptStatusFailed || bc.Status != models.BillingCycleStatusPending || rp.Status != models.RecurringPaymentStatusActive {
			t.Fatalf("attempt=%s cycle=%s rp=%s", pa.Status, bc.Status, rp.Status)
		}
		if want := bc.StartAt.AddDate(0, 0, rollingbilling.RetryIntervalDays); bc.NextAttemptAt == nil || !bc.NextAttemptAt.Equal(want) {
			t.Fatalf("next attempt = %v, want the grid %v", bc.NextAttemptAt, want)
		}
	})

	t.Run("a failure long after the round's grid never retries on consecutive nights", func(t *testing.T) {
		// the round started 20 days ago (a missed run, or the sweeper put it back on schedule): the fixed grid is long past
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 7)
		bc.StartAt = time.Now().UTC().AddDate(0, 0, -20)
		before := time.Now().UTC()
		svc(failedAt(29900, 29900, 29900, 29900, 29900, 29900)...).handlePaymentFailed(pa, bc, rp, payload)
		if bc.NextAttemptAt == nil || bc.NextAttemptAt.Before(before.Add(45*time.Hour)) { // 3 days less the 26h notice lead
			t.Fatalf("a late failure must schedule the retry about 3 days later, got %v (now %v)", bc.NextAttemptAt, before)
		}
	})

	t.Run("many failed attempts above Rs 99 do not end the round", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 9)
		svc(failedAt(29900, 29900, 29900, 29900, 29900, 29900, 29900, 29900)...).handlePaymentFailed(pa, bc, rp, payload)
		if bc.Status != models.BillingCycleStatusPending || rp.Status != models.RecurringPaymentStatusActive || bc.NextAttemptAt == nil {
			t.Fatalf("a round that never reached Rs 99 was ended: cycle=%s rp=%s", bc.Status, rp.Status)
		}
	})

	t.Run("the first failed Rs 99 attempt does not end the mandate", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 3)
		pa.Amount = 9900
		svc(failedAt(29900, 19900)...).handlePaymentFailed(pa, bc, rp, payload)
		if bc.Status != models.BillingCycleStatusPending || rp.Status != models.RecurringPaymentStatusActive || bc.NextAttemptAt == nil {
			t.Fatalf("cycle=%s rp=%s next=%v", bc.Status, rp.Status, bc.NextAttemptAt)
		}
	})

	t.Run("the second consecutive failed Rs 99 attempt fails the cycle, expires the mandate and flags its token for cancellation", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 4)
		pa.Amount = 9900
		svc(failedAt(29900, 19900, 9900)...).handlePaymentFailed(pa, bc, rp, payload)
		if bc.Status != models.BillingCycleStatusFailed || rp.Status != models.RecurringPaymentStatusExpired {
			t.Fatalf("cycle=%s rp=%s", bc.Status, rp.Status)
		}
		if bc.NextAttemptAt != nil || bc.EndAt == nil || rp.NextChargeAt != nil {
			t.Fatalf("the round must be closed: next=%v end=%v rp.next=%v", bc.NextAttemptAt, bc.EndAt, rp.NextChargeAt)
		}
		if rp.Metadata[rollingbilling.GatewayCancelPendingKey] != true {
			t.Fatalf("the Razorpay token must be flagged for cancellation: %v", rp.Metadata)
		}
	})

	t.Run("a legacy ladder (Rs 25 steps) that reaches Rs 99 late still gets its Rs 99 attempts", func(t *testing.T) {
		// monthly Rs 199 on the old ladder: 199, 199, 199, 174, 149 failed and never reached Rs 99, now failing at 124
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, 6)
		pa.Amount = 12400
		svc(failedAt(19900, 19900, 19900, 17400, 14900)...).handlePaymentFailed(pa, bc, rp, payload)
		if rp.Status != models.RecurringPaymentStatusActive || bc.Status != models.BillingCycleStatusPending {
			t.Fatalf("ended before it ever tried Rs 99: cycle=%s rp=%s", bc.Status, rp.Status)
		}
	})

	t.Run("a late failure never relabels a cancelled recurring payment as expired", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusCancelled, models.BillingCycleStatusCancelled, 9)
		svc(failedAt(9900, 9900)...).handlePaymentFailed(pa, bc, rp, payload)
		if pa.Status != models.PaymentAttemptStatusFailed {
			t.Fatal("the failure must still be recorded on the attempt")
		}
		if rp.Status != models.RecurringPaymentStatusCancelled || bc.Status != models.BillingCycleStatusCancelled {
			t.Fatalf("cycle=%s rp=%s", bc.Status, rp.Status)
		}
	})

	t.Run("a late failure never schedules a retry on a closed cycle", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusCancelled, models.BillingCycleStatusCancelled, 2)
		svc().handlePaymentFailed(pa, bc, rp, payload)
		if bc.NextAttemptAt != nil {
			t.Fatalf("a retry was scheduled: %v", bc.NextAttemptAt)
		}
	})

	t.Run("an already expired recurring payment stays as it is", func(t *testing.T) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusExpired, models.BillingCycleStatusFailed, 4)
		svc().handlePaymentFailed(pa, bc, rp, payload)
		if bc.Status != models.BillingCycleStatusFailed || rp.Status != models.RecurringPaymentStatusExpired || bc.NextAttemptAt != nil {
			t.Fatalf("cycle=%s rp=%s next=%v", bc.Status, rp.Status, bc.NextAttemptAt)
		}
	})
}

func TestClosePendingCycle(t *testing.T) {
	next := time.Now()
	t.Run("a pending cycle takes the status and loses its retry time", func(t *testing.T) {
		bc := &models.BillingCycle{Status: models.BillingCycleStatusPending, NextAttemptAt: &next}
		if !closePendingCycle(bc, models.BillingCycleStatusCancelled) || bc.Status != models.BillingCycleStatusCancelled || bc.NextAttemptAt != nil {
			t.Fatalf("cycle = %s next=%v", bc.Status, bc.NextAttemptAt)
		}
	})
	for _, st := range []models.BillingCycleStatus{models.BillingCycleStatusPaid, models.BillingCycleStatusFailed, models.BillingCycleStatusCancelled} {
		t.Run("a "+string(st)+" cycle is left alone", func(t *testing.T) {
			bc := &models.BillingCycle{Status: st, NextAttemptAt: &next}
			if closePendingCycle(bc, models.BillingCycleStatusFailed) || bc.Status != st || bc.NextAttemptAt == nil {
				t.Fatalf("cycle = %s next=%v", bc.Status, bc.NextAttemptAt)
			}
		})
	}
	t.Run("nil is ignored", func(t *testing.T) {
		if closePendingCycle(nil, models.BillingCycleStatusCancelled) {
			t.Fatal("nil closed")
		}
	})
}

func TestHandlePaymentCapturedGrantsAccessAndSchedulesTheNextRoundSevenDaysLater(t *testing.T) {
	s := &recurringPaymentService{userRepo: failingUserRepo{}}
	run := func(frequency string, max, amount int64, left *time.Time, status models.RecurringPaymentStatus) (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment, time.Time) {
		pa, bc, rp := failedPaymentFixture(status, models.BillingCycleStatusPending, 1)
		rp.Frequency, rp.MaxAmount, rp.AccessValidUntil = frequency, max, left
		pa.Amount = amount
		before := time.Now().UTC()
		s.handlePaymentCaptured(pa, bc, rp)
		return pa, bc, rp, before
	}

	// a full yearly charge: 336 days of access and the next round 7 days from now
	pa, bc, rp, before := run("yearly", 89900, 89900, nil, models.RecurringPaymentStatusActive)
	if pa.Status != models.PaymentAttemptStatusCaptured || bc.Status != models.BillingCycleStatusPaid || bc.NextAttemptAt != nil {
		t.Fatalf("attempt=%s cycle=%s next=%v", pa.Status, bc.Status, bc.NextAttemptAt)
	}
	if bc.AccessDays != 336 || rp.AccessValidUntil == nil || rp.AccessValidUntil.Before(before.AddDate(0, 0, 336)) || rp.AccessValidUntil.After(before.AddDate(0, 0, 336).Add(time.Minute)) {
		t.Fatalf("access days %d until %v", bc.AccessDays, rp.AccessValidUntil)
	}
	if rp.NextChargeAt == nil || rp.NextChargeAt.Before(before.AddDate(0, 0, 7)) || rp.NextChargeAt.After(before.AddDate(0, 0, 7).Add(time.Minute)) {
		t.Fatalf("next charge %v, want now + 7 days", rp.NextChargeAt)
	}
	if bc.EndAt == nil || !bc.EndAt.Equal(*rp.NextChargeAt) || bc.Amount != 89900 {
		t.Fatalf("the settled round ends when the next one starts: end=%v next=%v amount=%d", bc.EndAt, rp.NextChargeAt, bc.Amount)
	}

	// a ladder success pays for proportionally less (699 of 899 = 261 days) and extends access that is left
	left := time.Now().UTC().AddDate(0, 0, 10)
	_, bc2, rp2, _ := run("yearly", 89900, 69900, &left, models.RecurringPaymentStatusActive)
	if bc2.AccessDays != 261 || !rp2.AccessValidUntil.Equal(left.AddDate(0, 0, 261)) {
		t.Fatalf("access days %d until %v, want 261 on top of the 10 left (%v)", bc2.AccessDays, rp2.AccessValidUntil, left.AddDate(0, 0, 261))
	}

	// the legacy value as_presented is a monthly plan
	_, bc3, _, _ := run("as_presented", 9900, 9900, nil, models.RecurringPaymentStatusActive)
	if bc3.AccessDays != 28 {
		t.Fatalf("as_presented access days = %d, want 28", bc3.AccessDays)
	}

	// a payment that lands after the mandate ended still buys its access, but never reschedules it
	_, bc4, rp4, _ := run("monthly", 19900, 19900, nil, models.RecurringPaymentStatusCancelled)
	if rp4.AccessValidUntil == nil || bc4.AccessDays != 28 {
		t.Fatalf("the customer paid: access days %d until %v", bc4.AccessDays, rp4.AccessValidUntil)
	}
	if rp4.NextChargeAt != nil {
		t.Fatalf("a cancelled payment must not be rescheduled: %v", rp4.NextChargeAt)
	}
}

// Razorpay or the network failing says nothing about the customer: such an attempt must not count toward ending the mandate
// (a live token would be cancelled, irreversibly, over an outage) and must not move the amount down the ladder.
func TestAGatewayFailureDoesNotCountTowardEndingTheMandate(t *testing.T) {
	newSvc := func(stored ...models.PaymentAttempt) *recurringPaymentService {
		return &recurringPaymentService{userRepo: failingUserRepo{}, repo: &fakeRepoWithAttempts{stored: stored}}
	}
	run := func(svc *recurringPaymentService, err error, attempts int, description string) (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, attempts)
		pa.Amount = 9900 // already at the floor
		_ = svc.handleRecurringPaymentError(err, pa, bc, rp, "", description, nil)
		return pa, bc, rp
	}
	transient := errors.New("connection reset by peer") // not a Razorpay business error: retryable

	// two earlier floor failures are stored; a third, gateway-caused failure must not end the mandate
	pa, bc, rp := run(newSvc(failedAt(9900)...), transient, 3, "")
	if rp.Status != models.RecurringPaymentStatusActive || bc.Status != models.BillingCycleStatusPending {
		t.Fatalf("a gateway failure ended the mandate: rp=%s cycle=%s", rp.Status, bc.Status)
	}
	if rp.Metadata[rollingbilling.GatewayCancelPendingKey] == true {
		t.Fatal("a live token must not be flagged for cancellation over an outage")
	}
	if pa.Metadata[metadataKeyNotCounted] != true {
		t.Fatalf("the attempt must be marked not counted: %v", pa.Metadata)
	}
	if bc.ChargeAttempts != 3 || bc.NextAttemptAt == nil {
		t.Fatalf("attempt numbers are never reused (the table is unique on them) and the retry must be due again: attempts=%d next=%v", bc.ChargeAttempts, bc.NextAttemptAt)
	}

	// and it is not counted later either: one real decline at the floor after it is the FIRST counted floor failure
	svc := newSvc(append(failedAt(), models.PaymentAttempt{ID: pa.ID, Status: models.PaymentAttemptStatusFailed, Amount: 9900, Metadata: pa.Metadata})...)
	if svc.roundIsOver(bc, nil) {
		t.Fatal("a not-counted failed attempt must be skipped by the end-of-mandate check")
	}

	// lack of money counts and, as the second failure at Rs 99, ends the round
	decline := &rzperrors.BadRequestError{Message: noMoney}
	_, bc2, rp2 := run(newSvc(failedAt(9900)...), decline, 3, noMoney)
	if rp2.Status != models.RecurringPaymentStatusExpired || bc2.Status != models.BillingCycleStatusFailed || rp2.Metadata[rollingbilling.GatewayCancelPendingKey] != true {
		t.Fatalf("the second counted failure at Rs 99 must end the mandate and flag the token: rp=%s cycle=%s meta=%v", rp2.Status, bc2.Status, rp2.Metadata)
	}
}

// fakeRepoWithAttempts adds the stored attempts and the (no-op) persistence handleRecurringPaymentError needs.
type fakeRepoWithAttempts struct {
	fakeRepo
	stored  []models.PaymentAttempt
	created []models.PaymentAttempt
}

func (r *fakeRepoWithAttempts) CreatePaymentAttempt(_ *gorm.DB, pa *models.PaymentAttempt) error {
	r.created = append(r.created, *pa)
	return nil
}

func (r *fakeRepoWithAttempts) FindPaymentAttemptsByBillingCycle(uuid.UUID) ([]models.PaymentAttempt, error) {
	return r.stored, nil
}

func TestANewMandateMustAllowTheWholeLadder(t *testing.T) {
	later := time.Now().UTC().Add(100 * time.Hour)
	if err := validateAuthorizationTerms(later, 100, 4900); err == nil || !strings.Contains(err.Error(), "must be at least") {
		t.Fatalf("a maximum below Rs 99 must be rejected, got %v", err)
	}
	if err := validateAuthorizationTerms(later, 100, rollingbilling.FloorAmount); err != nil {
		t.Fatalf("Rs 99 is allowed, got %v", err)
	}
}

// An attempt number is never reused (payment_attempts is unique on cycle + attempt number), and a retry after a Razorpay outage
// must neither stall nor lower the amount: the amount's step counts only the attempts that count.
func TestRetryAfterAnOutageIsANewAttemptNumberAtTheSameLadderStep(t *testing.T) {
	notCounted := utils.Metadata{metadataKeyNotCounted: true}
	failed := func(amount int64, meta utils.Metadata) models.PaymentAttempt {
		return models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusFailed, Amount: amount, Metadata: meta}
	}
	cases := []struct {
		name     string
		stored   []models.PaymentAttempt
		wantStep int
	}{
		{"nothing failed yet", nil, 1},
		{"the first attempt failed at Razorpay's fault: the retry is still the first step", []models.PaymentAttempt{failed(29900, notCounted)}, 1},
		{"one real decline", []models.PaymentAttempt{failed(29900, nil)}, 2},
		{"a decline, then an outage", []models.PaymentAttempt{failed(29900, nil), failed(19900, notCounted)}, 2},
		{"two outages around a decline", []models.PaymentAttempt{failed(29900, notCounted), failed(29900, nil), failed(19900, notCounted)}, 2},
		{"two real declines", []models.PaymentAttempt{failed(29900, nil), failed(19900, nil)}, 3},
	}
	for _, c := range cases {
		repo := &fakeRepoWithAttempts{stored: c.stored}
		svc := &recurringPaymentService{userRepo: failingUserRepo{}, repo: repo}
		bc := &models.BillingCycle{ID: uuid.New(), ChargeAttempts: len(c.stored)}
		if got := svc.ladderStep(bc); got != c.wantStep {
			t.Errorf("%s: ladder step %d, want %d", c.name, got, c.wantStep)
		}
	}

	// createRetryDBRecords: the attempt number is the next unused one, the amount comes from the step
	repo := &fakeRepoWithAttempts{stored: []models.PaymentAttempt{failed(29900, nil), failed(29900, notCounted)}}
	svc := &recurringPaymentService{userRepo: failingUserRepo{}, repo: repo}
	bc := &models.BillingCycle{ID: uuid.New(), ChargeAttempts: 2}
	rp := &models.RecurringPayment{ID: uuid.New(), MaxAmount: 29900}
	step := svc.ladderStep(bc)
	if err := svc.createRetryDBRecords(bc, rp, "order_x", bc.ChargeAttempts+1, step); err != nil {
		t.Fatal(err)
	}
	if len(repo.created) != 1 || repo.created[0].AttemptNumber != 3 || repo.created[0].Amount != 19900 {
		t.Fatalf("the retry must be attempt 3 at Rs 199 (step 2 of the ladder), got %+v", repo.created)
	}
	if bc.ChargeAttempts != 3 {
		t.Fatalf("ChargeAttempts = %d, want 3", bc.ChargeAttempts)
	}
}

// An error that is not really transient must not keep a round retrying every night for ever: after
// rollingbilling.MaxUncountedAttemptsPerRound written-off attempts the next failure counts like any other.
func TestUncountedAttemptsPerRoundAreBounded(t *testing.T) {
	transient := errors.New("connection reset by peer")
	notCounted := utils.Metadata{metadataKeyNotCounted: true}
	var stored []models.PaymentAttempt
	for i := 0; i < rollingbilling.MaxUncountedAttemptsPerRound; i++ {
		stored = append(stored, models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusFailed, Amount: 9900, Metadata: notCounted})
	}
	svc := &recurringPaymentService{userRepo: failingUserRepo{}, repo: &fakeRepoWithAttempts{stored: stored}}
	pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, len(stored)+1)
	pa.Amount = 9900
	_ = svc.handleRecurringPaymentError(transient, pa, bc, rp, "", "", nil)
	if pa.Metadata[metadataKeyNotCounted] == true {
		t.Fatal("past the cap a failure must count, whatever its cause")
	}

	// below the cap it is still written off
	svc2 := &recurringPaymentService{userRepo: failingUserRepo{}, repo: &fakeRepoWithAttempts{stored: stored[:len(stored)-1]}}
	pa2, bc2, rp2 := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, len(stored))
	pa2.Amount = 9900
	_ = svc2.handleRecurringPaymentError(transient, pa2, bc2, rp2, "", "", nil)
	if pa2.Metadata[metadataKeyNotCounted] != true {
		t.Fatal("below the cap a gateway failure is written off")
	}
}

func TestOnlyAFailureCallingForALowerAmountCountsStraightAway(t *testing.T) {
	events := 0
	floorFailure := failedAt(9900) // one counted failure at Rs 99 already: one more would end the mandate
	fail := func(description string, stored []models.PaymentAttempt) (*models.PaymentAttempt, *models.BillingCycle, *models.RecurringPayment) {
		pa, bc, rp := failedPaymentFixture(models.RecurringPaymentStatusActive, models.BillingCycleStatusPending, len(stored)+1)
		pa.Amount = 9900
		events = 0
		svc := &recurringPaymentService{userRepo: failingUserRepo{lookups: &events}, repo: attemptsRepo{attempts: stored}}
		svc.handlePaymentFailed(pa, bc, rp, map[string]interface{}{"error_code": "GATEWAY_ERROR", "error_description": description})
		return pa, bc, rp
	}

	for _, description := range []string{
		"Your UPI app is currently unavailable. Please try again in a few moments.",
		"The payment request failed as the pre-debit notification was not sent to the customer",
		"Your bank declined the payment. Please contact your bank.",
		"",
	} {
		before := time.Now().UTC()
		pa, bc, rp := fail(description, floorFailure)
		if pa.Status != models.PaymentAttemptStatusFailed || pa.Metadata[metadataKeyNotCounted] != true || events != 0 {
			t.Fatalf("%q: attempt=%s meta=%v events=%d", description, pa.Status, pa.Metadata, events)
		}
		if rp.Status != models.RecurringPaymentStatusActive || bc.Status != models.BillingCycleStatusPending || bc.NextAttemptAt == nil || bc.NextAttemptAt.Before(before) {
			t.Fatalf("%q: rp=%s cycle=%s next=%v", description, rp.Status, bc.Status, bc.NextAttemptAt)
		}
	}

	// one calling for a lower amount counts, sends the event and ends the round here
	for _, description := range []string{noMoney, "Transaction failed due to insufficient funds.",
		"Payment amount exceeds your bank's limit. Please try with a lower amount or contact your bank to increase the limit."} {
		pa, _, rp := fail(description, floorFailure)
		if !attemptCounts(*pa) || rp.Status != models.RecurringPaymentStatusExpired || events != 1 {
			t.Fatalf("%q must count: rp=%s meta=%v events=%d", description, rp.Status, pa.Metadata, events)
		}
	}

	// and so does anything else once the round has used up its allowance
	used := failedAt(9900)
	for i := 0; i < rollingbilling.MaxUncountedAttemptsPerRound; i++ {
		used = append(used, models.PaymentAttempt{ID: uuid.New(), Status: models.PaymentAttemptStatusFailed, Amount: 9900, Metadata: utils.Metadata{metadataKeyNotCounted: true}})
	}
	pa, _, rp := fail("PSP NOT AVAILABLE", used)
	if !attemptCounts(*pa) || rp.Status != models.RecurringPaymentStatusExpired || events != 1 {
		t.Fatalf("past the limit it must count: rp=%s meta=%v events=%d", rp.Status, pa.Metadata, events)
	}
}
