-- +goose Up
-- A booking may receive its first conference after invitations went out.
-- A replacement URL is never authorization to forward a different meeting.
ALTER TABLE bookings ADD COLUMN link_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE bookings ADD COLUMN invite_sequence INTEGER NOT NULL DEFAULT 0;
ALTER TABLE booking_hosts ADD COLUMN link_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE booking_calendar_targets ADD COLUMN missing_location INTEGER NOT NULL DEFAULT 0;

-- Only an actually delivered linkless message grants permission for a
-- follow-up. Neither a guest URL nor an email address belongs in job payloads.
CREATE TABLE booking_link_mail (
    booking_id TEXT PRIMARY KEY REFERENCES bookings(id) ON DELETE CASCADE,
    attendee_id TEXT NOT NULL REFERENCES booking_attendees(id) ON DELETE CASCADE,
    revision TEXT NOT NULL,
    host_id TEXT NOT NULL,
    organizer TEXT NOT NULL,
    mode TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'waiting' CHECK(state IN ('waiting','sending','sent'))
);

CREATE INDEX pending_calendar_location ON booking_hosts(booking_id) WHERE link_pending=1;

-- +goose StatementBegin
CREATE TRIGGER conference_mail_ready AFTER INSERT ON booking_link_mail
BEGIN
    INSERT INTO jobs(id,type,payload,run_at)
    SELECT lower(hex(randomblob(16))),'conference.invite',
       json_object('booking_id',NEW.booking_id,'revision',NEW.revision),
       CASE WHEN COALESCE(location_value,'')='' THEN start_at ELSE strftime('%Y-%m-%dT%H:%M:%SZ','now') END
    FROM bookings WHERE id=NEW.booking_id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER conference_link_changed AFTER UPDATE OF location_value ON bookings
WHEN COALESCE(NEW.location_value,'')<>COALESCE(OLD.location_value,'')
 AND NEW.location_type IN ('zoom','google_meet','teams')
BEGIN
    UPDATE bookings SET link_revision=link_revision+1 WHERE id=NEW.id;
    UPDATE booking_hosts SET link_pending=1
    WHERE booking_id=NEW.id AND COALESCE(external_event_id,'')<>''
      AND NEW.status='confirmed' AND COALESCE(OLD.location_value,'')='' AND NEW.location_value<>''
      AND EXISTS(SELECT 1 FROM booking_calendar_targets t WHERE t.booking_id=NEW.id AND t.user_id=booking_hosts.user_id
         AND t.event_id=booking_hosts.external_event_id AND t.add_meet=0);
    UPDATE jobs SET run_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
    WHERE type='conference.invite' AND status='pending' AND json_extract(iif(json_valid(payload),payload,'{}'),'$.booking_id')=NEW.id;
END;
-- +goose StatementEnd

-- If a meeting moved during an uncertain create, the same provider ID
-- must first reach its new time.
-- +goose StatementBegin
CREATE TRIGGER conference_zoom_ready AFTER UPDATE OF pending ON zoom_booking_sync
WHEN OLD.pending>0 AND NEW.pending=0
BEGIN
    UPDATE jobs SET run_at=strftime('%Y-%m-%dT%H:%M:%SZ','now')
    WHERE type='conference.invite' AND status='pending' AND last_error='guest meeting link is pending'
      AND json_extract(iif(json_valid(payload),payload,'{}'),'$.booking_id')=NEW.booking_id;
END;
-- +goose StatementEnd

-- A conference can arrive while a host's creation call is still in flight.
-- +goose StatementBegin
CREATE TRIGGER conference_event_attached AFTER UPDATE OF external_event_id ON booking_hosts
WHEN COALESCE(OLD.external_event_id,'')='' AND COALESCE(NEW.external_event_id,'')<>''
BEGIN
    UPDATE booking_hosts SET link_pending=1 WHERE booking_id=NEW.booking_id AND user_id=NEW.user_id
    AND EXISTS(SELECT 1 FROM booking_calendar_targets t JOIN bookings b ON b.id=t.booking_id
      WHERE t.booking_id=NEW.booking_id AND t.user_id=NEW.user_id AND t.event_id=NEW.external_event_id
        AND t.add_meet=0 AND t.missing_location=1 AND b.status='confirmed' AND b.link_revision=1);
END;
-- +goose StatementEnd

-- A same-second move or cancellation must supersede a recovered invitation.
-- +goose StatementBegin
CREATE TRIGGER advance_invite_sequence AFTER UPDATE OF start_at,end_at,status,host_id ON bookings
WHEN NEW.start_at<>OLD.start_at OR NEW.end_at<>OLD.end_at OR NEW.status<>OLD.status OR NEW.host_id<>OLD.host_id
BEGIN
    UPDATE bookings SET invite_sequence=MAX(invite_sequence+1,COALESCE(unixepoch(OLD.updated_at),0)+1,COALESCE(unixepoch(NEW.updated_at),0)) WHERE id=NEW.id;
    DELETE FROM booking_link_mail WHERE booking_id=NEW.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER conference_recipient_changed AFTER UPDATE OF email,is_organizer ON booking_attendees
WHEN NEW.email<>OLD.email OR NEW.is_organizer<>OLD.is_organizer
BEGIN
    DELETE FROM booking_link_mail WHERE attendee_id=NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER conference_recipient_changed;
DROP TRIGGER advance_invite_sequence;
DROP TRIGGER conference_event_attached;
DROP TRIGGER conference_zoom_ready;
DROP TRIGGER conference_link_changed;
DROP TRIGGER conference_mail_ready;
DELETE FROM jobs WHERE type='conference.invite';
DROP TABLE booking_link_mail;
DROP INDEX pending_calendar_location;
ALTER TABLE booking_calendar_targets DROP COLUMN missing_location;
ALTER TABLE booking_hosts DROP COLUMN link_pending;
ALTER TABLE bookings DROP COLUMN invite_sequence;
ALTER TABLE bookings DROP COLUMN link_revision;
