-- +goose Up
-- +goose StatementBegin

-- 'bimonthly' and 'daily' are not offered any more: they are removed from the API validation of both billing systems
-- (a daily plan cannot fit the retry ladder), so the CHECK constraints stop admitting them. Adding a constraint
-- validates every existing row, so this fails (and nothing changes) if a row still holds either value: move such rows
-- to another frequency first.
ALTER TABLE recurring_payments DROP CONSTRAINT IF EXISTS recurring_payments_frequency_check;
ALTER TABLE recurring_payments ADD CONSTRAINT recurring_payments_frequency_check
    CHECK (frequency IN ('weekly', 'fortnightly', 'monthly', 'quarterly', 'half_yearly', 'yearly', 'as_presented'));

ALTER TABLE autopay_mandates DROP CONSTRAINT IF EXISTS ck_autopay_mandates_billing_frequency_valid;
ALTER TABLE autopay_mandates ADD CONSTRAINT ck_autopay_mandates_billing_frequency_valid
    CHECK (billing_frequency IN ('weekly','fortnightly','monthly','quarterly','half_yearly','yearly'));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE autopay_mandates DROP CONSTRAINT IF EXISTS ck_autopay_mandates_billing_frequency_valid;
ALTER TABLE autopay_mandates ADD CONSTRAINT ck_autopay_mandates_billing_frequency_valid
    CHECK (billing_frequency IN ('daily','weekly','fortnightly','bimonthly','monthly','quarterly','half_yearly','yearly'));

ALTER TABLE recurring_payments DROP CONSTRAINT IF EXISTS recurring_payments_frequency_check;
ALTER TABLE recurring_payments ADD CONSTRAINT recurring_payments_frequency_check
    CHECK (frequency IN ('daily', 'weekly', 'fortnightly', 'bimonthly', 'monthly', 'quarterly', 'half_yearly', 'yearly', 'as_presented'));

-- +goose StatementEnd
