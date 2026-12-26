-- +goose Up
-- Extra attendees are opt-in. The event's Calnode sender owns their invites.
ALTER TABLE event_types ADD COLUMN max_guests INTEGER NOT NULL DEFAULT 0
    CHECK(max_guests BETWEEN 0 AND 10 AND (max_guests=0 OR (invite_delivery='calnode' AND price_cents=0)));

-- Remember the last successful delivery separately for every guest. Jobs hold
-- opaque IDs only. A replacement must use the last time the recipient saw.
CREATE TABLE guest_invites (
    attendee_id TEXT PRIMARY KEY REFERENCES booking_attendees(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL DEFAULT 1,
    delivered INTEGER NOT NULL DEFAULT 0,
    last_start TEXT NOT NULL DEFAULT '',
    last_end TEXT NOT NULL DEFAULT ''
);
CREATE INDEX guest_booking_attendees ON booking_attendees(booking_id,is_organizer);
CREATE INDEX guest_recipient_limit ON booking_attendees(email COLLATE NOCASE,booking_id);

-- +goose StatementBegin
CREATE TRIGGER guest_invite_created AFTER INSERT ON guest_invites
BEGIN
    INSERT INTO jobs(id,type,payload,run_at)
    VALUES(lower(hex(randomblob(16))),'guest.invite',
        json_object('attendee_id',NEW.attendee_id,'revision',NEW.revision),
        strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER guest_invite_changed AFTER UPDATE OF revision ON guest_invites
BEGIN
    INSERT INTO jobs(id,type,payload,run_at)
    VALUES(lower(hex(randomblob(16))),'guest.invite',
        json_object('attendee_id',NEW.attendee_id,'revision',NEW.revision),
        strftime('%Y-%m-%dT%H:%M:%SZ','now'));
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER guest_invite_booking_changed AFTER UPDATE OF start_at,end_at,status ON bookings
WHEN (NEW.start_at<>OLD.start_at OR NEW.end_at<>OLD.end_at OR NEW.status<>OLD.status)
BEGIN
    UPDATE guest_invites SET revision=revision+1
    WHERE attendee_id IN (SELECT id FROM booking_attendees WHERE booking_id=NEW.id AND is_organizer=0);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER guest_invite_booking_changed;
DROP TRIGGER guest_invite_changed;
DROP TRIGGER guest_invite_created;
DROP INDEX guest_booking_attendees;
DROP INDEX guest_recipient_limit;
DROP TABLE guest_invites;
ALTER TABLE event_types DROP COLUMN max_guests;
