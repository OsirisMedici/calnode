-- +goose Up
-- Preserve the exact slot sent to the pinned provider until the event ID
-- reaches its booking seat or the retired-event cleanup queue. Older rows
-- cannot tell us what time was actually sent. Leave those unmarked.
ALTER TABLE booking_calendar_targets ADD COLUMN attempted_start TEXT;
ALTER TABLE booking_calendar_targets ADD COLUMN attempted_end TEXT;
ALTER TABLE booking_calendar_targets ADD COLUMN attempted_at TEXT;
CREATE INDEX pending_calendar_attempts ON booking_calendar_targets(attempted_at)
    WHERE attempted_at IS NOT NULL;

-- +goose Down
DROP INDEX pending_calendar_attempts;
ALTER TABLE booking_calendar_targets DROP COLUMN attempted_at;
ALTER TABLE booking_calendar_targets DROP COLUMN attempted_end;
ALTER TABLE booking_calendar_targets DROP COLUMN attempted_start;
