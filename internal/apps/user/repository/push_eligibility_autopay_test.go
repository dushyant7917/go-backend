package repository

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// fullMigrationsDB opens the scratch database with all migrations applied, or skips the test when it is not configured.
func fullMigrationsDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("AUTOPAY_FULL_IT_DSN")
	if dsn == "" {
		t.Skip("AUTOPAY_FULL_IT_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// Opt-in DB test (needs ALL migrations applied): set AUTOPAY_FULL_IT_DSN as in the referral test.
//
// Only NEW users get the push: created within the window, with no active mandate or one-time purchase in either billing stack.
func TestPushEligibilityNewUsers(t *testing.T) {
	db := fullMigrationsDB(t)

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
	autopay := func(user uuid.UUID, typ, status string) {
		m := uuid.New()
		if err := db.Exec(`INSERT INTO autopay_mandates (id, user_id, app_name, gateway_config_id, payment_type, merchant_autopay_id, status, max_debit_amount, billing_frequency)
			VALUES (?, ?, ?, ?, ?, ?, ?, 9900, 'monthly')`, m, user, app, cfg, typ, "ap_"+m.String(), status).Error; err != nil {
			t.Fatal(err)
		}
	}
	razorpay := func(user uuid.UUID, status string) {
		id := uuid.New()
		if err := db.Exec(`INSERT INTO recurring_payments (id, user_id, app_name, token_id, status, max_amount, frequency)
			VALUES (?, ?, ?, ?, ?, 9900, 'monthly')`, id, user, app, "tok_"+id.String(), status).Error; err != nil {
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

	want, names := map[uuid.UUID]bool{}, map[uuid.UUID]string{}
	check := func(name string, id uuid.UUID, eligible bool) {
		want[id], names[id] = eligible, name
	}

	check("new, nothing", newUser(false), true)

	activeAutopay := newUser(false)
	autopay(activeAutopay, "recurring", "active")
	check("new, active autopay mandate", activeAutopay, false)

	activeOneTime := newUser(false)
	autopay(activeOneTime, "one_time", "active")
	check("new, active one-time purchase", activeOneTime, false)

	activeOld := newUser(false)
	razorpay(activeOld, "active")
	check("new, active old-stack recurring payment", activeOld, false)

	cancelled := newUser(false)
	autopay(cancelled, "recurring", "cancelled")
	check("new, cancelled mandate", cancelled, true)

	check("older than the window, nothing", newUser(true), false)

	lapsed := newUser(true)
	razorpay(lapsed, "expired")
	check("older than the window, lapsed subscriber", lapsed, false)

	users, err := NewUserRepository(db).FindUsersEligibleForPushNotification(app, "push_notification_token", 7)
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

// The apps save the Expo token under different metadata keys: only a string under the asked-for key makes a user eligible.
func TestPushEligibilityTokenKey(t *testing.T) {
	db := fullMigrationsDB(t)

	const app = "PushKeyItestApp"
	const key = "expo_push_notification_token"
	t.Cleanup(func() { db.Exec(`DELETE FROM users WHERE app_name = ?`, app) })

	insert := func(metadata string) uuid.UUID {
		id := uuid.New()
		if err := db.Exec(`INSERT INTO users (id, app_name, email, metadata) VALUES (?, ?, ?, ?::jsonb)`,
			id, app, id.String()+"@example.com", metadata).Error; err != nil {
			t.Fatal(err)
		}
		return id
	}
	want := map[uuid.UUID]bool{
		insert(`{"expo_push_notification_token":"ExponentPushToken[x]"}`): true,  // the app's own key
		insert(`{"push_notification_token":"ExponentPushToken[x]"}`):      false, // another app's key
		insert(`{"expo_push_notification_token":null}`):                   false, // key present, no token
		insert(`{}`): false,
	}

	users, err := NewUserRepository(db).FindUsersEligibleForPushNotification(app, key, 7)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]bool{}
	for _, u := range users {
		got[u.ID] = true
	}
	for id, eligible := range want {
		if got[id] != eligible {
			t.Errorf("user %s: eligible=%v, want %v", id, got[id], eligible)
		}
	}
}
