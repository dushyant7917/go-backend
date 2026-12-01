-- +goose Up
-- +goose StatementBegin

-- idx_phone_otp_lookup / idx_email_otp_lookup index exactly the columns of the UNIQUE(...) constraints on the same
-- tables (the upsert's ON CONFLICT target and every lookup use those unique indexes), so they never get picked and only
-- add a write on every OTP request.
DROP INDEX IF EXISTS idx_phone_otp_lookup;
DROP INDEX IF EXISTS idx_email_otp_lookup;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

CREATE INDEX IF NOT EXISTS idx_phone_otp_lookup ON phone_otp(app_name, country_code, phone);
CREATE INDEX IF NOT EXISTS idx_email_otp_lookup ON email_otp(app_name, email);

-- +goose StatementEnd
