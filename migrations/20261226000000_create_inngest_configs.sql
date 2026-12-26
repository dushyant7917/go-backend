-- +goose Up
-- +goose StatementBegin

-- One Inngest account (app id + event key + signing key) per app per environment. The two keys are secrets and are stored
-- encrypted (pkg/secure, ENCRYPTION_KEY); the app id is not. The unique constraint is also the index for the only lookup,
-- (app_name, environment).
CREATE TABLE IF NOT EXISTS inngest_configs (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    app_name    VARCHAR(100) NOT NULL,
    environment VARCHAR(20)  NOT NULL,
    app_id      VARCHAR(255) NOT NULL,
    event_key   TEXT         NOT NULL,
    signing_key TEXT         NOT NULL,
    is_active   BOOLEAN      NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    UNIQUE (app_name, environment)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS inngest_configs;

-- +goose StatementEnd
