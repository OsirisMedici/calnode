-- +goose Up
-- One row per booking. Each change moves the booking to the tail, even
-- when several edits share a timestamp or a meeting moves into the past.
CREATE TABLE raven_booking_changes (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 booking_id TEXT NOT NULL UNIQUE REFERENCES bookings(id) ON DELETE CASCADE,
 guest_page INTEGER NOT NULL DEFAULT 0,
 answers_json TEXT NOT NULL DEFAULT '[]' CHECK(json_type(answers_json)='array')
);
CREATE INDEX raven_answers_by_booking ON booking_answers(booking_id);
INSERT INTO raven_booking_changes(booking_id) SELECT id FROM bookings ORDER BY created_at,id;
-- +goose StatementBegin
CREATE TRIGGER raven_booking_created AFTER INSERT ON bookings BEGIN
 INSERT INTO raven_booking_changes(booking_id) VALUES(NEW.id);
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER raven_booking_changed AFTER UPDATE OF start_at,end_at,status,location_value,meeting_link,host_id,event_type_id ON bookings BEGIN
 INSERT INTO raven_booking_changes(booking_id) VALUES(NEW.id)
 ON CONFLICT(booking_id) DO UPDATE SET seq=excluded.seq;
END;
-- +goose StatementEnd
-- +goose Down
DROP TRIGGER raven_booking_changed;
DROP TRIGGER raven_booking_created;
DROP INDEX raven_answers_by_booking;
DROP TABLE raven_booking_changes;
