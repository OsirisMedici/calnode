-- +goose Up
-- Providers never reuse a deleted event ID. Count host changes so a host who
-- returns to a booking gets a new event, while retries keep the same one.
ALTER TABLE bookings ADD COLUMN host_generation INTEGER NOT NULL DEFAULT 0;
ALTER TABLE booking_calendar_targets ADD COLUMN generation INTEGER NOT NULL DEFAULT 0;

-- A guest can be told about a meeting before its link exists. Only those
-- guests get one follow-up when the link arrives.
ALTER TABLE guest_invites ADD COLUMN linkless INTEGER NOT NULL DEFAULT 0;
-- +goose StatementBegin
CREATE TRIGGER guest_link_followup AFTER UPDATE OF location_value ON bookings
WHEN NEW.status='confirmed' AND NEW.invite_delivery='calnode'
 AND NEW.location_type IN ('google_meet','teams','zoom')
 AND NEW.location_value IS NOT OLD.location_value AND COALESCE(NEW.location_value,'')<>''
BEGIN
    UPDATE guest_invites SET revision=revision+1
    WHERE linkless=1 AND delivered=revision
      AND attendee_id IN (SELECT id FROM booking_attendees WHERE booking_id=NEW.id AND is_organizer=0);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER guest_link_followup;
ALTER TABLE guest_invites DROP COLUMN linkless;
ALTER TABLE booking_calendar_targets DROP COLUMN generation;
ALTER TABLE bookings DROP COLUMN host_generation;
