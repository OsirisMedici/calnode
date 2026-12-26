-- +goose Up
-- Retire obsolete queued reminders in the transaction that changes the
-- reservation, including token, staff, and automatic cancellation paths.
-- +goose StatementBegin
CREATE TRIGGER retire_booking_reminders AFTER UPDATE OF start_at,status ON bookings
WHEN NEW.start_at <> OLD.start_at OR NEW.status = 'cancelled'
BEGIN
  DELETE FROM jobs WHERE type = 'reminder.send' AND status = 'pending'
    AND json_valid(payload) AND json_extract(payload,'$.booking_id') = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER retire_booking_reminders;
