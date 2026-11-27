package models

import "time"

// A billing cycle is one charge ROUND of a recurring mandate: its first attempt at max_amount on start_at, then retries
// every 3 days down the ladder until a debit succeeds (the round is paid and the next one starts 7 days later) or the
// second consecutive attempt at the Rs 99 floor fails. end_at is NULL while the round is open and is set when it settles.
// Cycles no longer decide whether a user has access: autopay_mandates.access_valid_until does.
//
// RecurringCycleGrace is the one explicit slack the subscription-status query adds past access_valid_until, and only for
// recurring mandates: if the next round's row does not exist yet (a late or failed notice cron), a paying subscriber is
// not cut off at once. One-time payments get no grace. Wrongly deactivating a paying subscriber is worse than a day of
// access, hence the bias.
const RecurringCycleGrace = 24 * time.Hour
