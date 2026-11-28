package repository

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Opt-in DB test (needs ALL migrations applied, incl. access_valid_until): set AUTOPAY_FULL_IT_DSN as in the referral test.
//
// Two groups get the push: NEW users who never subscribed, and LAPSED subscribers: users with a recurring mandate that is not
// active (cancelled, expired, paused, ...; a trial, or a trial plus payments, in either billing stack) whose access ended within
// the window (or, after a retry round, whose round was closed within it) and who have no access now. Access is
// access_valid_until (+24h grace in the old stack, none in autopay), NOT the mandate status; a user with an ACTIVE recurring mandate is left out (we are still charging them).
func TestPushEligibilityNewUsersAndLapsedSubscribers(t *testing.T) {
	dsn := os.Getenv("AUTOPAY_FULL_IT_DSN")
	if dsn == "" {
		t.Skip("AUTOPAY_FULL_IT_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}

	const app = "PushItestApp"
	cfg := uuid.New()
	if err := db.Exec(`INSERT INTO payment_gateway_configs (id, gateway, app_name, environment) VALUES (?, 'phonepe', ?, ?)`, cfg, app, "it"+cfg.String()[:8]).Error; err != nil {
		t.Fatal(err)
	}
	var all []uuid.UUID
	newUser := func(backdate bool) uuid.UUID {
		id := uuid.New()
		created := "now()"
		if backdate {
			created = "now() - interval '90 days'"
		}
		if err := db.Exec(`INSERT INTO users (id, app_name, email, metadata, created_at) VALUES (?, ?, ?, '{"push_notification_token":"ExponentPushToken[x]"}'::jsonb, `+created+`)`,
			id, app, id.String()+"@example.com").Error; err != nil {
			t.Fatal(err)
		}
		all = append(all, id)
		return id
	}
	// access: a SQL expression for access_valid_until ("NULL" for none), e.g. "now() - interval '3 days'". They return the row's id.
	autopay := func(user uuid.UUID, typ, status, access string) uuid.UUID {
		m := uuid.New()
		if err := db.Exec(`INSERT INTO autopay_mandates (id, user_id, app_name, gateway_config_id, payment_type, merchant_autopay_id, status, max_debit_amount, billing_frequency, access_valid_until)
			VALUES (?, ?, ?, ?, ?, ?, ?, 9900, 'monthly', `+access+`)`, m, user, app, cfg, typ, "ap_"+m.String(), status).Error; err != nil {
			t.Fatal(err)
		}
		return m
	}
	razorpay := func(user uuid.UUID, status, access string) uuid.UUID {
		id := uuid.New()
		if err := db.Exec(`INSERT INTO recurring_payments (id, user_id, app_name, token_id, status, max_amount, frequency, access_valid_until)
			VALUES (?, ?, ?, ?, ?, 9900, 'monthly', `+access+`)`, id, user, app, "tok_"+id.String(), status).Error; err != nil {
			t.Fatal(err)
		}
		return id
	}
	// the closed round a retirement / cancellation leaves behind: the mandate's latest cycle, closed (end_at) at closedAt
	autopayRoundClosed := func(m uuid.UUID, status, closedAt string) {
		if err := db.Exec(`INSERT INTO autopay_billing_cycles (id, autopay_mandate_id, cycle_number, start_at, end_at, amount, status)
			VALUES (?, ?, 1, now() - interval '60 days', `+closedAt+`, 9900, ?)`, uuid.New(), m, status).Error; err != nil {
			t.Fatal(err)
		}
	}
	razorpayRoundClosed := func(rp uuid.UUID, status, closedAt string) {
		if err := db.Exec(`INSERT INTO billing_cycles (id, recurring_payment_id, cycle_number, start_at, end_at, amount, status)
			VALUES (?, ?, 1, now() - interval '60 days', `+closedAt+`, 9900, ?)`, uuid.New(), rp, status).Error; err != nil {
			t.Fatal(err)
		}
	}
	touch := func(table string, id uuid.UUID) { // a routine write to the row (a bulk update, a flag cleared), which moves updated_at
		if err := db.Exec(`UPDATE `+table+` SET updated_at = now() WHERE id = ?`, id).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, u := range all {
			db.Exec(`DELETE FROM autopay_mandates WHERE user_id = ?`, u)
			db.Exec(`DELETE FROM recurring_payments WHERE user_id = ?`, u)
			db.Exec(`DELETE FROM users WHERE id = ?`, u)
		}
		db.Exec(`DELETE FROM payment_gateway_configs WHERE id = ?`, cfg)
	})

	const recent = "now() - interval '3 days'"      // access ended 3 days ago: inside the 7-day window
	const longAgo = "now() - interval '30 days'"    // ended too long ago
	const future = "now() + interval '20 days'"     // still has access
	const justEnded = "now() - interval '12 hours'" // ended 12 hours ago: lapsed in autopay (no grace), still inside the old stack's 24h grace

	want, names := map[uuid.UUID]bool{}, map[uuid.UUID]string{}
	check := func(name string, id uuid.UUID, eligible bool) {
		want[id], names[id] = eligible, name
	}

	// ---- new users (never subscribed)
	check("new, nothing", newUser(false), true)
	freshActive := newUser(false)
	autopay(freshActive, "recurring", "active", "NULL")
	check("new, active autopay mandate (mid-authorization)", freshActive, false)

	// ---- lapsed subscribers: access ended recently and none now
	autopayCancelled := newUser(true)
	autopay(autopayCancelled, "recurring", "cancelled", recent)
	check("autopay: cancelled mandate, access ended 3 days ago", autopayCancelled, true)

	autopayTrialOnly := newUser(true)
	autopay(autopayTrialOnly, "recurring", "expired", recent) // never paid a billing charge: the access was the trial
	check("autopay: trial only, ended recently", autopayTrialOnly, true)

	razorpayLapsed := newUser(true)
	razorpay(razorpayLapsed, "expired", recent)
	check("old stack: access ended 3 days ago", razorpayLapsed, true)

	pausedLapsed := newUser(true)
	autopay(pausedLapsed, "recurring", "paused", recent)
	check("paused mandate whose access ended (any status except active counts)", pausedLapsed, true)

	oldPausedLapsed := newUser(true)
	razorpay(oldPausedLapsed, "paused", recent)
	check("old stack: paused mandate whose access ended", oldPausedLapsed, true)

	// ---- retired after a retry round: the user lost access when the round was closed, not when the paid days ended
	retiredLong := newUser(true)
	m1 := autopay(retiredLong, "recurring", "expired", "now() - interval '20 days'")
	autopayRoundClosed(m1, "failed_all_attempts", "now() - interval '2 days'")
	check("autopay: paid days ended 20 days ago, retired 2 days ago after the retry round (status went false 2 days ago)", retiredLong, true)

	retiredLongOld := newUser(true)
	r1 := razorpay(retiredLongOld, "expired", "now() - interval '20 days'")
	razorpayRoundClosed(r1, "failed", "now() - interval '2 days'")
	check("old stack: same", retiredLongOld, true)

	cancelledInRound := newUser(true)
	m2 := autopay(cancelledInRound, "recurring", "cancelled", "now() - interval '20 days'")
	autopayRoundClosed(m2, "cancelled", "now() - interval '2 days'")
	check("autopay: cancelled 2 days ago in the middle of a retry round", cancelledInRound, true)

	retiredNineDaysAgo := newUser(true)
	m3 := autopay(retiredNineDaysAgo, "recurring", "expired", "now() - interval '30 days'")
	autopayRoundClosed(m3, "failed_all_attempts", "now() - interval '9 days'")
	check("autopay: retired 9 days ago: the 7 days after the status went false are over", retiredNineDaysAgo, false)

	retiredButPaidDaysRemain := newUser(true)
	m4 := autopay(retiredButPaidDaysRemain, "recurring", "expired", future)
	autopayRoundClosed(m4, "failed_all_attempts", "now() - interval '2 days'")
	check("retired 2 days ago but paid days remain: the status is still true, no push yet", retiredButPaidDaysRemain, false)

	// the regression this guards: rows lapsed months ago that were merely WRITTEN recently (the cutover touched hundreds of paused
	// rows at once) must not be pushed as if they had just lapsed
	touchedAutopay := newUser(true)
	tm := autopay(touchedAutopay, "recurring", "cancelled", longAgo)
	touch("autopay_mandates", tm)
	check("autopay: lapsed 30 days ago, row updated just now", touchedAutopay, false)
	touchedOld := newUser(true)
	tr := razorpay(touchedOld, "paused", longAgo)
	touch("recurring_payments", tr)
	check("old stack: paused and lapsed 30 days ago, row updated just now", touchedOld, false)

	// a paid cycle's end_at is not a lapse time: a mandate whose latest cycle is PAID is measured from its paid days only
	paidCycleRecentEnd := newUser(true)
	m5 := autopay(paidCycleRecentEnd, "recurring", "cancelled", longAgo)
	autopayRoundClosed(m5, "paid", "now() - interval '2 days'")
	check("autopay: latest cycle is paid (its end_at is the next round's start, not a lapse)", paidCycleRecentEnd, false)

	// ---- not eligible
	oneTime := newUser(true)
	autopay(oneTime, "one_time", "active", "now() - interval '12 hours'") // a one-time purchase is not a mandate
	check("autopay one-time purchase ended recently (not a mandate)", oneTime, false)

	oldOneTime := newUser(true) // the old stack's one-time purchase: status active, no token
	oldOneTimeID := uuid.New()
	if err := db.Exec(`INSERT INTO recurring_payments (id, user_id, app_name, status, max_amount, frequency, access_valid_until) VALUES (?, ?, ?, 'active', 9900, 'yearly', now() - interval '3 days')`, oldOneTimeID, oldOneTime, app).Error; err != nil {
		t.Fatal(err)
	}
	check("old stack one-time purchase ended recently (not a mandate)", oldOneTime, false)

	oneTimeStillValid := newUser(true) // cancelled mandate ended recently, but a one-time purchase still gives access
	autopay(oneTimeStillValid, "recurring", "cancelled", recent)
	autopay(oneTimeStillValid, "one_time", "active", future)
	check("lapsed mandate but a one-time purchase still gives access", oneTimeStillValid, false)

	cancelledButStillPaid := newUser(true)
	autopay(cancelledButStillPaid, "recurring", "cancelled", future)
	check("cancelled mandate but access runs for 20 more days (the bug this fixes)", cancelledButStillPaid, false)

	retiredButStillPaid := newUser(true)
	autopay(retiredButStillPaid, "recurring", "expired", future)
	check("retired by the ladder but access runs on", retiredButStillPaid, false)

	oldStillPaid := newUser(true)
	razorpay(oldStillPaid, "cancelled", future)
	check("old stack: cancelled but access runs on", oldStillPaid, false)

	endedLongAgo := newUser(true)
	autopay(endedLongAgo, "recurring", "expired", longAgo)
	check("access ended 30 days ago", endedLongAgo, false)

	justEndedUser := newUser(true)
	autopay(justEndedUser, "recurring", "cancelled", justEnded)
	check("autopay: access ended 12h ago (no grace)", justEndedUser, true)

	oldInsideGrace := newUser(true)
	razorpay(oldInsideGrace, "cancelled", justEnded)
	check("old stack: access ended 12h ago but its 24h grace still applies", oldInsideGrace, false)

	activeMandateLapsedAccess := newUser(true)
	autopay(activeMandateLapsedAccess, "recurring", "active", recent) // we are still charging (retry ladder)
	check("active mandate whose access has run out (a payment may be on its way)", activeMandateLapsedAccess, false)

	mixed := newUser(true) // one stack's access ended, the other's still runs
	razorpay(mixed, "expired", recent)
	autopay(mixed, "recurring", "active", future)
	check("access ended in one stack but runs on in the other", mixed, false)

	neverSubscribed := newUser(true)
	check("old user who never subscribed", neverSubscribed, false)

	users, err := NewUserRepository(db).FindUsersEligibleForPushNotification(app, 7, 7)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]bool{}
	for _, u := range users {
		got[u.ID] = true
	}
	for _, u := range all {
		if got[u] != want[u] {
			t.Errorf("%s: eligible=%v, want %v", names[u], got[u], want[u])
		}
	}
}
