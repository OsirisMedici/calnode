-- +goose Up
ALTER TABLE api_keys ADD COLUMN raven_only INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE api_keys DROP COLUMN raven_only;
