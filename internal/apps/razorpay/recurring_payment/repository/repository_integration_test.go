package repository

import (
	"os"
	"testing"
	"time"

	"go-backend/internal/apps/razorpay/recurring_payment/models"
	"go-backend/internal/common/rollingbilling"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Run with AUTOPAY_FULL_IT_DSN (or AUTOPAY_IT_DSN) pointing at a scratch database with ALL migrations applied, including
// 20261127000000_add_access_valid_until. Skipped when unset. Every test removes what it created.

func scratchDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("AUTOPAY_FULL_IT_DSN")
	if dsn == "" {
		dsn = os.Getenv("AUTOPAY_IT_DSN")
	}
	if dsn == "" {
		t.Skip("AUTOPAY_FULL_IT_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // registered first, so it runs last: after the cleanups that still use the connection
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	var n int
	if err := db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'recurring_payments' AND column_name = 'access_valid_until'`).Scan(&n).Error; err != nil || n != 1 {
		t.Skip("the scratch database needs the access_valid_until migration")
	}
	return db
}

type rig struct {
	t    *testing.T
	db   *gorm.DB
	repo RecurringPaymentRepository
	user uuid.UUID
	app  string
	now  time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db := scratchDB(t)
	r := &rig{t: t, db: db, repo: NewRecurringPaymentRepository(db), user: uuid.New(), app: "rp-it-" + uuid.NewString(), now: time.Now().UTC().Truncate(time.Microsecond)}
	must(t, db.Exec(`INSERT INTO users (id, app_name, email) VALUES (?, ?, ?)`, r.user, r.app, r.user.String()+"@example.com").Error)
	t.Cleanup(func() {
		db.Exec(`DELETE FROM recurring_payments WHERE app_name = ?`, r.app)
		db.Exec(`DELETE FROM users WHERE id = ?`, r.user)
	})
	return r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type rpOpts struct {
	status    string
	token     bool
	next      *time.Time
	end       *time.Time
	access    *time.Time
	flagged   bool
	cycle     string     // latest billing cycle status ("" = no cycle)
	cycleNum  int        // default 1
	cycleNext *time.Time // its next_attempt_at
	closedAt  *time.Time // its updated_at (default: a day ago, i.e. settled)
	attempt   string     // status of an attempt on that cycle ("" = none)
}

func (r *rig) payment(o rpOpts) (rp uuid.UUID, cycle uuid.UUID) {
	r.t.Helper()
	rp = uuid.New()
	var token, customer *string
	if o.token {
		tk, cu := "tok_"+rp.String(), "cust_"+rp.String()
		token, customer = &tk, &cu
	}
	if o.status == "" {
		o.status = "active"
	}
	meta := `{}`
	if o.flagged {
		meta = `{"gateway_cancel_pending": true}`
	}
	must(r.t, r.db.Exec(`INSERT INTO recurring_payments (id, user_id, app_name, token_id, razorpay_customer_id, status, max_amount, frequency, next_charge_at, end_at, access_valid_until, metadata)
		VALUES (?, ?, ?, ?, ?, ?, 29900, 'monthly', ?, ?, ?, ?::jsonb)`, rp, r.user, r.app, token, customer, o.status, o.next, o.end, o.access, meta).Error)
	if o.cycle != "" {
		if o.cycleNum == 0 {
			o.cycleNum = 1
		}
		cycle = uuid.New()
		updated := r.now.Add(-24 * time.Hour)
		if o.closedAt != nil {
			updated = *o.closedAt
		}
		must(r.t, r.db.Exec(`INSERT INTO billing_cycles (id, recurring_payment_id, cycle_number, start_at, amount, status, next_attempt_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, 29900, ?, ?, ?, ?)`, cycle, rp, o.cycleNum, r.now.Add(-72*time.Hour), o.cycle, o.cycleNext, updated, updated).Error)
		if o.attempt != "" {
			must(r.t, r.db.Exec(`INSERT INTO payment_attempts (id, billing_cycle_id, attempt_number, razorpay_order_id, status, amount) VALUES (?, ?, 1, ?, ?, 29900)`,
				uuid.New(), cycle, "order_"+uuid.NewString(), o.attempt).Error)
		}
	}
	return rp, cycle
}

func ptr(t time.Time) *time.Time { return &t }

func contains(rps []models.RecurringPayment, id uuid.UUID) bool {
	for _, rp := range rps {
		if rp.ID == id {
			return true
		}
	}
	return false
}

func TestFindStaleRecurringPaymentsSelectsExactlyWhatTheCronsCanNeverPickUp(t *testing.T) {
	r := newRig(t)
	windowStart := r.now.Add(-48 * time.Hour) // the finders' look-back
	stale := r.now.Add(-10 * 24 * time.Hour)
	fresh := r.now.Add(5 * time.Hour)
	settled := r.now.Add(-time.Hour)

	h1Null, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2})                         // paid, no date at all
	h1Stale, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, next: &stale})          // paid, date behind the window
	h3, _ := r.payment(rpOpts{token: true, cycle: "failed", cycleNum: 2, next: &stale})             // failed cycle on an active payment
	h3Skipped, _ := r.payment(rpOpts{token: true, cycle: "skipped", cycleNum: 2, next: &stale})     //
	h3Cancelled, _ := r.payment(rpOpts{token: true, cycle: "cancelled", cycleNum: 2, next: &stale}) //
	h2, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, attempt: "failed"})       // open round, no retry date
	h2Stale, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, cycleNext: &stale, attempt: "failed"})
	trial, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 0, next: &stale}) // cycle 0 paid (trial) with a stale first date

	// none of these may be selected
	type excluded struct {
		name string
		id   uuid.UUID
	}
	var ex []excluded
	add := func(name string, o rpOpts, token bool) {
		o.token = token
		id, _ := r.payment(o)
		ex = append(ex, excluded{name, id})
	}
	add("date inside the window", rpOpts{cycle: "paid", cycleNum: 2, next: &fresh}, true)
	add("date in the future", rpOpts{cycle: "paid", cycleNum: 2, next: ptr(r.now.Add(100 * 24 * time.Hour))}, true)
	add("live attempt (created)", rpOpts{cycle: "pending", cycleNum: 2, attempt: "created"}, true)
	add("live attempt (pending)", rpOpts{cycle: "pending", cycleNum: 2, attempt: "pending"}, true)
	add("open round with a retry date in the window", rpOpts{cycle: "pending", cycleNum: 2, cycleNext: &fresh, attempt: "failed"}, true)
	add("flagged for token cancellation", rpOpts{cycle: "paid", cycleNum: 2, next: &stale, flagged: true}, true)
	add("no token (a one-time payment)", rpOpts{cycle: "paid", cycleNum: 0}, false)
	add("paused", rpOpts{status: "paused", cycle: "paid", cycleNum: 2, next: &stale}, true)
	add("cancelled", rpOpts{status: "cancelled", cycle: "paid", cycleNum: 2, next: &stale}, true)
	add("past its own end_at", rpOpts{cycle: "paid", cycleNum: 2, next: &stale, end: ptr(r.now.Add(-time.Hour))}, true)
	add("cycle closed a moment ago", rpOpts{cycle: "failed", cycleNum: 2, next: &stale, closedAt: ptr(r.now.Add(-5 * time.Minute))}, true)
	add("no cycle at all", rpOpts{next: &stale}, true)

	got, err := r.repo.FindStaleRecurringPayments(windowStart, settled, r.now, 100, nil)
	must(t, err)
	for name, id := range map[string]uuid.UUID{"H1 NULL date": h1Null, "H1 stale date": h1Stale, "H3 failed": h3, "H3 skipped": h3Skipped, "H3 cancelled": h3Cancelled, "H2 no retry date": h2, "H2 stale retry date": h2Stale, "trial with a stale first date": trial} {
		if !contains(got, id) {
			t.Errorf("%s must be selected", name)
		}
	}
	for _, e := range ex {
		if contains(got, e.id) {
			t.Errorf("%s must NOT be selected", e.name)
		}
	}

	// oldest first, and bounded
	limited, err := r.repo.FindStaleRecurringPayments(windowStart, settled, r.now, 2, nil)
	must(t, err)
	if len(limited) != 2 {
		t.Fatalf("limit 2 returned %d", len(limited))
	}
	// payments that were never scheduled (NULL dates) come first, then the oldest dates
	a, b := limited[0].NextChargeAt, limited[1].NextChargeAt
	if a != nil && b != nil && !a.Before(*b) {
		t.Errorf("not ordered oldest first: %v then %v", a, b)
	}
	if a != nil && b == nil {
		t.Errorf("a NULL date must come before a dated one: %v then NULL", a)
	}
}

func TestConditionalSchedulingUpdatesOnlyApplyWhileStale(t *testing.T) {
	r := newRig(t)
	windowStart := r.now.Add(-48 * time.Hour)
	stale := r.now.Add(-5 * 24 * time.Hour)
	rp, cycle := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, next: &stale, cycleNext: &stale})

	moved, err := r.repo.SetNextChargeAtIfStale(rp, r.now, windowStart)
	must(t, err)
	if !moved {
		t.Fatal("a stale date must be moved")
	}
	if moved, _ := r.repo.SetNextChargeAtIfStale(rp, r.now.Add(time.Hour), windowStart); moved {
		t.Fatal("a date that is no longer stale must be left (a concurrent move wins)")
	}
	moved, err = r.repo.SetCycleNextAttemptAtIfStale(cycle, r.now, windowStart)
	must(t, err)
	if !moved {
		t.Fatal("a stale retry date must be moved")
	}
	if moved, _ := r.repo.SetCycleNextAttemptAtIfStale(cycle, r.now.Add(time.Hour), windowStart); moved {
		t.Fatal("a retry date that is no longer stale must be left")
	}

	// only an ACTIVE payment and a PENDING cycle are touched
	cancelled, cancelledCycle := r.payment(rpOpts{token: true, status: "cancelled", cycle: "paid", cycleNum: 2, next: &stale, cycleNext: &stale})
	if moved, _ := r.repo.SetNextChargeAtIfStale(cancelled, r.now, windowStart); moved {
		t.Fatal("a cancelled payment must never be rescheduled")
	}
	if moved, _ := r.repo.SetCycleNextAttemptAtIfStale(cancelledCycle, r.now, windowStart); moved {
		t.Fatal("a closed cycle must never be given an attempt date")
	}
}

func TestPendingTokenCancellationQueryAndFlagClearKeepsUpdatedAt(t *testing.T) {
	r := newRig(t)
	flagged, _ := r.payment(rpOpts{token: true, status: "expired", flagged: true})
	cancelledFlagged, _ := r.payment(rpOpts{token: true, status: "cancelled", flagged: true})
	activeFlagged, _ := r.payment(rpOpts{token: true, status: "active", flagged: true}) // not retired: not selected
	noToken, _ := r.payment(rpOpts{token: false, status: "expired", flagged: true})     // nothing to cancel: not selected
	unflagged, _ := r.payment(rpOpts{token: true, status: "expired"})

	got, err := r.repo.FindRecurringPaymentsPendingTokenCancel(100)
	must(t, err)
	for name, want := range map[string]struct {
		id   uuid.UUID
		want bool
	}{"expired+flagged": {flagged, true}, "cancelled+flagged": {cancelledFlagged, true}, "active+flagged": {activeFlagged, false}, "no token": {noToken, false}, "expired, not flagged": {unflagged, false}} {
		if contains(got, want.id) != want.want {
			t.Errorf("%s: selected = %v, want %v", name, contains(got, want.id), want.want)
		}
	}

	// the push-eligibility query reads updated_at of expired / cancelled payments: clearing the flag must not move it
	old := r.now.Add(-40 * 24 * time.Hour)
	must(t, r.db.Exec(`UPDATE recurring_payments SET updated_at = ? WHERE id = ?`, old, flagged).Error)
	must(t, r.repo.ClearGatewayCancelPending(flagged))
	var updated time.Time
	must(t, r.db.Raw(`SELECT updated_at FROM recurring_payments WHERE id = ?`, flagged).Row().Scan(&updated))
	if updated.Sub(old).Abs() > time.Second {
		t.Fatalf("updated_at moved from %v to %v", old, updated)
	}
	var has bool
	must(t, r.db.Raw(`SELECT jsonb_exists(metadata, 'gateway_cancel_pending') FROM recurring_payments WHERE id = ?`, flagged).Row().Scan(&has))
	if has {
		t.Fatal("the flag must be gone")
	}
	if got, _ := r.repo.FindRecurringPaymentsPendingTokenCancel(100); contains(got, flagged) {
		t.Fatal("a cleared payment must not be selected again")
	}
}

func TestNewBillingCycleFinderAcceptsAnyClosedLatestCycle(t *testing.T) {
	r := newRig(t)
	windowStart, windowEnd := r.now.Add(-48*time.Hour), r.now.Add(24*time.Hour)
	due := r.now.Add(-time.Hour)
	ids := map[string]uuid.UUID{}
	for _, s := range []string{"paid", "failed", "skipped", "cancelled", "pending"} {
		ids[s], _ = r.payment(rpOpts{token: true, cycle: s, cycleNum: 2, next: &due})
	}
	got, err := r.repo.FindRecurringPaymentsForNewBillingCycle(windowStart, windowEnd)
	must(t, err)
	for s, id := range ids {
		want := s != "pending" // an open round never gets a new cycle
		if contains(got, id) != want {
			t.Errorf("latest cycle %s: selected = %v, want %v", s, contains(got, id), want)
		}
	}
}

// Access is access_valid_until plus rollingbilling.OldStackAccessGrace (cycle 0 ends a day before the first billing date), and, for a mandate that
// is still ACTIVE (a token: the retry rounds between two paid periods), up to rollingbilling.ActiveMandateAccessWindow past it.
// One-time purchases (no token, but status active for ever) get only the grace.
func TestIsSubscriptionActiveIsAccessValidUntilPlusTheActiveMandateWindow(t *testing.T) {
	day := 24 * time.Hour
	cases := []struct {
		name   string
		o      rpOpts
		endsIn time.Duration // access_valid_until relative to now; 0 = NULL
		want   bool
	}{
		{"paid cycle but NULL access_valid_until", rpOpts{token: true, cycle: "paid", cycleNum: 0}, 0, false},
		{"cancelled, paid days left", rpOpts{token: true, status: "cancelled"}, 10 * day, true},
		{"cancelled, access ended an hour ago: inside the grace", rpOpts{token: true, status: "cancelled"}, -time.Hour, true},
		{"cancelled, access ended 25 hours ago: past the grace", rpOpts{token: true, status: "cancelled"}, -25 * time.Hour, false},
		{"expired, access ended 25 hours ago", rpOpts{token: true, status: "expired"}, -25 * time.Hour, false},
		{"paused, access ended 25 hours ago", rpOpts{token: true, status: "paused"}, -25 * time.Hour, false},
		{"active, paid days left", rpOpts{token: true}, 10 * day, true},
		{"active, in a retry round (access ended 10 days ago)", rpOpts{token: true}, -10 * day, true},
		{"active, access ended just inside the window", rpOpts{token: true}, -(rollingbilling.ActiveMandateAccessWindow - day), true},
		{"active, access ended past the window (stuck, no longer charging)", rpOpts{token: true}, -(rollingbilling.ActiveMandateAccessWindow + day), false},
		{"one-time purchase, days left", rpOpts{}, 10 * day, true},
		{"one-time purchase (status active for ever), ended an hour ago: inside the grace", rpOpts{}, -time.Hour, true},
		{"one-time purchase (status active for ever), ended 25 hours ago", rpOpts{}, -25 * time.Hour, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			if c.endsIn != 0 {
				at := r.now.Add(c.endsIn)
				c.o.access = &at
			}
			r.payment(c.o)
			got, err := r.repo.IsSubscriptionActive(r.user, r.app, r.now)
			must(t, err)
			if got != c.want {
				t.Fatalf("active = %v, want %v", got, c.want)
			}
		})
	}

	r := newRig(t)
	if ok, _ := r.repo.IsSubscriptionActive(r.user, r.app, r.now); ok {
		t.Fatal("no rows: not active")
	}
	end := r.now.Add(10 * day)
	r.payment(rpOpts{token: true, status: "cancelled", access: &end})
	if ok, _ := r.repo.IsSubscriptionActive(r.user, r.app, end.Add(-time.Second)); !ok {
		t.Fatal("active just before access_valid_until")
	}
	if ok, _ := r.repo.IsSubscriptionActive(r.user, r.app, end.Add(rollingbilling.OldStackAccessGrace-time.Second)); !ok {
		t.Fatal("active inside the grace")
	}
	if ok, _ := r.repo.IsSubscriptionActive(r.user, r.app, end.Add(rollingbilling.OldStackAccessGrace)); ok {
		t.Fatal("not active at access_valid_until + grace")
	}
	if ok, _ := r.repo.IsSubscriptionActive(uuid.New(), r.app, r.now); ok {
		t.Fatal("another user is not active")
	}
}

func TestTheStaleQueryLeavesOutPaymentsTheSweeperCannotCheck(t *testing.T) {
	r := newRig(t)
	stale := r.now.Add(-10 * 24 * time.Hour)
	noCustomer, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, next: &stale})
	must(t, r.db.Exec(`UPDATE recurring_payments SET razorpay_customer_id = NULL WHERE id = ?`, noCustomer).Error)
	ok, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, next: &stale})
	got, err := r.repo.FindStaleRecurringPayments(r.now.Add(-48*time.Hour), r.now.Add(-time.Hour), r.now, 100, nil)
	must(t, err)
	if contains(got, noCustomer) {
		t.Error("a payment without a customer id cannot have its token checked: it must not take a slot in the batch")
	}
	if !contains(got, ok) {
		t.Error("a normal stale payment must still be selected")
	}
}

// The H2 heal must not give an order to a round that got a live attempt while the sweeper was waiting on Razorpay.
func TestRetryDateIsNotHealedOnARoundThatGotALiveAttempt(t *testing.T) {
	r := newRig(t)
	windowStart := r.now.Add(-48 * time.Hour)
	_, cycle := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, attempt: "failed"})
	// an attempt is created and pending at the bank
	must(t, r.db.Exec(`INSERT INTO payment_attempts (id, billing_cycle_id, attempt_number, razorpay_order_id, status, amount) VALUES (?, ?, 2, ?, 'pending', 29900)`,
		uuid.New(), cycle, "order_"+uuid.NewString()).Error)
	if moved, err := r.repo.SetCycleNextAttemptAtIfStale(cycle, r.now, windowStart); err != nil || moved {
		t.Fatalf("a round with a live attempt must not be given a retry date: moved=%v err=%v", moved, err)
	}
}

// The sweeper's writes touch only the columns they change and only while the row is still live: a payment recorded meanwhile
// (access extended, next charge moved) is not overwritten, and a payment that already ended is left alone.
func TestEndingAPaymentWritesOnlyItsOwnColumnsAndOnlyWhileLive(t *testing.T) {
	r := newRig(t)
	access := r.now.Add(40 * 24 * time.Hour)
	next := r.now.Add(7 * 24 * time.Hour)
	rp, cycle := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, access: &access, next: &next})

	closed, err := r.repo.CloseBillingCycleIfPending(nil, cycle, models.BillingCycleStatusCancelled)
	must(t, err)
	ended, err := r.repo.EndRecurringPaymentIfLive(nil, rp, models.RecurringPaymentStatusCancelled)
	must(t, err)
	if !closed || !ended {
		t.Fatalf("closed=%v ended=%v, want both", closed, ended)
	}
	var status string
	var nextAt, accessAt *time.Time
	must(t, r.db.Raw(`SELECT status, next_charge_at, access_valid_until FROM recurring_payments WHERE id = ?`, rp).
		Row().Scan(&status, &nextAt, &accessAt))
	if status != "cancelled" || nextAt != nil {
		t.Fatalf("status=%s next=%v", status, nextAt)
	}
	if accessAt == nil || accessAt.Sub(access).Abs() > time.Second {
		t.Fatalf("the access the customer paid for must not change: %v", accessAt)
	}
	var cycleStatus string
	var endAt *time.Time
	must(t, r.db.Raw(`SELECT status, end_at FROM billing_cycles WHERE id = ?`, cycle).Row().Scan(&cycleStatus, &endAt))
	if cycleStatus != "cancelled" || endAt == nil {
		t.Fatalf("the round must be closed with an end: %s %v", cycleStatus, endAt)
	}
	// already ended: a second call changes nothing
	if again, _ := r.repo.EndRecurringPaymentIfLive(nil, rp, models.RecurringPaymentStatusExpired); again {
		t.Error("a payment that already ended must not be ended again")
	}
	if again, _ := r.repo.CloseBillingCycleIfPending(nil, cycle, models.BillingCycleStatusFailed); again {
		t.Error("a round that is no longer pending must not be closed again")
	}
}

// The sweeper pages through the candidates: the ids it has already looked at and skipped are left out, an empty list leaves
// nothing out (a NOT IN over an empty list would match nothing), and the order stays oldest first.
func TestTheStaleQueryLeavesOutTheIdsTheSweeperAlreadySkipped(t *testing.T) {
	r := newRig(t)
	oldest, newer, newest := r.now.Add(-30*24*time.Hour), r.now.Add(-20*24*time.Hour), r.now.Add(-10*24*time.Hour)
	a, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, next: &oldest})
	b, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, next: &newer})
	c, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, next: &newest})
	windowStart, settled := r.now.Add(-48*time.Hour), r.now.Add(-time.Hour)

	all, err := r.repo.FindStaleRecurringPayments(windowStart, settled, r.now, 100, []uuid.UUID{})
	must(t, err)
	if !contains(all, a) || !contains(all, b) || !contains(all, c) {
		t.Fatalf("an empty exclusion list must leave nothing out, got %d rows", len(all))
	}
	rest, err := r.repo.FindStaleRecurringPayments(windowStart, settled, r.now, 100, []uuid.UUID{a})
	must(t, err)
	if contains(rest, a) || !contains(rest, b) || !contains(rest, c) {
		t.Fatalf("only the excluded id must be left out")
	}
	page, err := r.repo.FindStaleRecurringPayments(windowStart, settled, r.now, 1, []uuid.UUID{a})
	must(t, err)
	if len(page) != 1 || page[0].ID != b {
		t.Fatalf("the next page after the skipped oldest row must start with the next oldest one")
	}
}

// Marking a payment paused writes only the status and only while it is in one of the given statuses.
func TestSetRecurringPaymentStatusIfOnlyMovesAPaymentThatIsStillInTheGivenStatus(t *testing.T) {
	r := newRig(t)
	access, next := r.now.Add(40*24*time.Hour), r.now.Add(7*24*time.Hour)
	rp, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, access: &access, next: &next})
	active := []models.RecurringPaymentStatus{models.RecurringPaymentStatusActive}

	moved, err := r.repo.SetRecurringPaymentStatusIf(rp, active, models.RecurringPaymentStatusPaused)
	must(t, err)
	if !moved {
		t.Fatal("an active payment must be marked paused")
	}
	var status string
	var nextAt, accessAt *time.Time
	must(t, r.db.Raw(`SELECT status, next_charge_at, access_valid_until FROM recurring_payments WHERE id = ?`, rp).Row().Scan(&status, &nextAt, &accessAt))
	if status != "paused" || nextAt == nil || accessAt == nil {
		t.Fatalf("only the status changes: status=%s next=%v access=%v", status, nextAt, accessAt)
	}
	if again, _ := r.repo.SetRecurringPaymentStatusIf(rp, active, models.RecurringPaymentStatusPaused); again {
		t.Error("a payment that is no longer active must not be moved again")
	}
}

// The payments whose attempt is due for debit tonight: active, with a token, an open round and a live attempt due by the cutoff.
func TestTheDebitDueQuerySelectsOnlyActivePaymentsWithALiveAttemptDueByTheCutoff(t *testing.T) {
	r := newRig(t)
	due, later := r.now.Add(2*time.Hour), r.now.Add(30*time.Hour)
	want, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, cycleNext: &due, attempt: "created"})
	pending, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, cycleNext: &due, attempt: "pending"})
	notYet, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, cycleNext: &later, attempt: "created"})
	failedAttempt, _ := r.payment(rpOpts{token: true, cycle: "pending", cycleNum: 2, cycleNext: &due, attempt: "failed"})
	paused, _ := r.payment(rpOpts{status: "paused", token: true, cycle: "pending", cycleNum: 2, cycleNext: &due, attempt: "created"})
	noToken, _ := r.payment(rpOpts{cycle: "pending", cycleNum: 2, cycleNext: &due, attempt: "created"})
	closedCycle, _ := r.payment(rpOpts{token: true, cycle: "paid", cycleNum: 2, cycleNext: &due, attempt: "created"})

	got, err := r.repo.FindActiveRecurringPaymentsWithAttemptDueBefore(r.now.Add(6 * time.Hour))
	must(t, err)
	for name, id := range map[string]uuid.UUID{"created": want, "pending": pending} {
		if !contains(got, id) {
			t.Errorf("a %s attempt due by the cutoff must be selected", name)
		}
	}
	for name, id := range map[string]uuid.UUID{"due after the cutoff": notYet, "failed attempt": failedAttempt, "paused payment": paused, "no token": noToken, "closed cycle": closedCycle} {
		if contains(got, id) {
			t.Errorf("%s must NOT be selected", name)
		}
	}
}

// Metadata is merged and the cancel flag (with its first-try time) removed without touching anything else, updated_at included.
func TestMergingMetadataAndClearingTheCancelFlagTouchOnlyMetadata(t *testing.T) {
	r := newRig(t)
	rp, _ := r.payment(rpOpts{status: "expired", token: true, flagged: true, cycle: "failed", cycleNum: 1})
	old := r.now.Add(-30 * 24 * time.Hour)
	must(t, r.db.Exec(`UPDATE recurring_payments SET updated_at = ?, metadata = metadata || '{"keep": "me"}' WHERE id = ?`, old, rp).Error)

	must(t, r.repo.MergeRecurringPaymentMetadata(rp, map[string]any{rollingbilling.GatewayCancelFirstTriedKey: "2026-12-04T19:25:00Z", rollingbilling.SweeperMarkKey: rollingbilling.HealMark("1:9", 2, r.now)}))
	got, err := r.repo.FindRecurringPaymentByID(rp)
	must(t, err)
	if got.Metadata["keep"] != "me" || rollingbilling.HealsWithoutProgress(got.Metadata, "1:9", r.now) != 2 {
		t.Fatalf("merge must keep the other keys and be readable: %v", got.Metadata)
	}
	if _, ok := rollingbilling.CancelFirstTried(got.Metadata); !ok {
		t.Fatalf("first-try time missing: %v", got.Metadata)
	}

	must(t, r.repo.ClearGatewayCancelPending(rp))
	got, err = r.repo.FindRecurringPaymentByID(rp)
	must(t, err)
	if _, ok := got.Metadata[rollingbilling.GatewayCancelPendingKey]; ok {
		t.Fatalf("flag must be gone: %v", got.Metadata)
	}
	if _, ok := got.Metadata[rollingbilling.GatewayCancelFirstTriedKey]; ok || got.Metadata["keep"] != "me" {
		t.Fatalf("the first-try time goes with the flag and the rest stays: %v", got.Metadata)
	}
	if got.UpdatedAt.Sub(old).Abs() > time.Second {
		t.Errorf("updated_at must not move, got %v", got.UpdatedAt)
	}
}

// The flagged tokens are taken never-tried first, then least recently tried, so ones that stay flagged cannot hold the front of
// the queue and keep newly retired tokens from ever being cancelled.
func TestTheCancelQueueTakesTurns(t *testing.T) {
	r := newRig(t)
	flagged := func(lastTried string, updated time.Duration) uuid.UUID {
		id, _ := r.payment(rpOpts{status: "expired", token: true, flagged: true})
		must(t, r.db.Exec(`UPDATE recurring_payments SET updated_at = ? WHERE id = ?`, r.now.Add(updated), id).Error)
		if lastTried != "" {
			must(t, r.repo.MergeRecurringPaymentMetadata(id, map[string]any{rollingbilling.GatewayCancelLastTriedKey: lastTried}))
		}
		return id
	}
	triedRecently := flagged("2026-12-04T23:50:00Z", -90*24*time.Hour) // the oldest row, but tried last
	triedEarlier := flagged("2026-12-04T19:25:00Z", -60*24*time.Hour)
	neverTried := flagged("", -time.Hour) // the newest row

	got, err := r.repo.FindRecurringPaymentsPendingTokenCancel(1000)
	must(t, err)
	pos := map[uuid.UUID]int{}
	for i, rp := range got {
		pos[rp.ID] = i
	}
	if !(pos[neverTried] < pos[triedEarlier] && pos[triedEarlier] < pos[triedRecently]) {
		t.Fatalf("order: never tried=%d, earlier=%d, recent=%d", pos[neverTried], pos[triedEarlier], pos[triedRecently])
	}
}
