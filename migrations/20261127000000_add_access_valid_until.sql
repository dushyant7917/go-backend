-- +goose Up
-- +goose StatementBegin

-- Rolling billing: how long a user can use the app is now stored on the mandate (access_valid_until) and extended by
-- every successful debit, instead of being derived from billing-cycle windows. SCHEMA ONLY: nothing reads these columns
-- until the new code is deployed; the data backfill is scripts/sql/rolling_billing_cutover (run by hand, in order).

ALTER TABLE autopay_mandates ADD COLUMN IF NOT EXISTS access_valid_until TIMESTAMP WITH TIME ZONE;
ALTER TABLE recurring_payments ADD COLUMN IF NOT EXISTS access_valid_until TIMESTAMP WITH TIME ZONE;

-- days of access granted by the successful debit of the cycle (audit)
ALTER TABLE autopay_billing_cycles ADD COLUMN IF NOT EXISTS access_days INTEGER NOT NULL DEFAULT 0;
ALTER TABLE billing_cycles ADD COLUMN IF NOT EXISTS access_days INTEGER NOT NULL DEFAULT 0;

-- the subscription-status query: one row per user and app that still has access
CREATE INDEX IF NOT EXISTS idx_autopay_mandates_user_id_app_name_access_valid_until
    ON autopay_mandates(user_id, app_name, access_valid_until) WHERE deleted_at IS NULL AND access_valid_until IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_recurring_payments_user_id_app_name_access_valid_until
    ON recurring_payments(user_id, app_name, access_valid_until) WHERE deleted_at IS NULL AND access_valid_until IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS idx_recurring_payments_user_id_app_name_access_valid_until;
DROP INDEX IF EXISTS idx_autopay_mandates_user_id_app_name_access_valid_until;
ALTER TABLE billing_cycles DROP COLUMN IF EXISTS access_days;
ALTER TABLE autopay_billing_cycles DROP COLUMN IF EXISTS access_days;
ALTER TABLE recurring_payments DROP COLUMN IF EXISTS access_valid_until;
ALTER TABLE autopay_mandates DROP COLUMN IF EXISTS access_valid_until;

-- +goose StatementEnd
