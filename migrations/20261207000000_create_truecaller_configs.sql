-- +goose Up
-- +goose StatementBegin

-- One Truecaller OAuth client per app per environment. The client id is not a secret (it ships inside the app), so it
-- is stored as is. The unique constraint is also the index for the only lookup, (app_name, environment).
CREATE TABLE IF NOT EXISTS truecaller_configs (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    app_name    VARCHAR(100) NOT NULL,
    environment VARCHAR(20)  NOT NULL,
    client_id   VARCHAR(255) NOT NULL,
    is_active   BOOLEAN      NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    UNIQUE (app_name, environment)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS truecaller_configs;

-- +goose StatementEnd
