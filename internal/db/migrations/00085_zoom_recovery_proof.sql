-- +goose Up
-- Legacy attempts lack evidence of the original Zoom identity and must
-- remain unverified. Never infer ownership from a reconnect or a time slot.
ALTER TABLE zoom_booking_sync ADD COLUMN recovery_proof TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE zoom_booking_sync DROP COLUMN recovery_proof;
