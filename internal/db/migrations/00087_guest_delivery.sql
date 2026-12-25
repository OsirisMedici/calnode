-- +goose Up
-- A recovered conference should wake existing jobs immediately, without
-- creating another invite or bringing scheduled reminders forward.
-- +goose StatementBegin
CREATE TRIGGER wake_guest_conference_jobs AFTER UPDATE OF location_value ON bookings
WHEN NEW.status='confirmed' AND NEW.invite_delivery='calnode'
 AND NEW.location_type IN ('google_meet','teams','zoom')
 AND NEW.location_value IS NOT OLD.location_value AND COALESCE(NEW.location_value,'')<>''
BEGIN
    UPDATE jobs SET run_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
    WHERE status='pending' AND type='guest.invite' AND last_error='guest meeting link is pending'
      AND (json_extract(payload,'$.attendee_id'),json_extract(payload,'$.revision')) IN (
        SELECT g.attendee_id,g.revision FROM guest_invites g JOIN booking_attendees a ON a.id=g.attendee_id
        WHERE a.booking_id=NEW.id AND a.is_organizer=0
      );
END;
-- +goose StatementEnd

-- A guest's reply applied to the old time. Do not let an old decline
-- silently suppress reminders for the replacement invitation.
-- +goose StatementBegin
CREATE TRIGGER reset_guest_rsvp_on_move AFTER UPDATE OF start_at,end_at ON bookings
WHEN NEW.start_at<>OLD.start_at OR NEW.end_at<>OLD.end_at
BEGIN
    UPDATE booking_attendees SET rsvp_status='needs-action',rsvp_at=NULL
    WHERE booking_id=NEW.id AND is_organizer=0
      AND id IN (SELECT attendee_id FROM guest_invites);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER reset_guest_rsvp_on_move;
DROP TRIGGER wake_guest_conference_jobs;
