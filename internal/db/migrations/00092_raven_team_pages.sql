-- +goose Up
-- A published team page accepts bookings only for people Raven has agreed to.
-- Rows stay after someone leaves the team so their bookings still sync, but only
-- people in the latest agreed team are offered new ones.
CREATE TABLE raven_page_hosts (
    event_type_id TEXT NOT NULL REFERENCES raven_fixed_pages(event_type_id) ON DELETE CASCADE,
    host_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    offered INTEGER NOT NULL DEFAULT 1 CHECK (offered IN (0,1)),
    PRIMARY KEY (event_type_id, host_id)
);

-- Any published page keeps the routing it was published with. Fixed pages
-- stay fixed as before, and team pages cannot change into another kind. A team
-- page can move to another owner on the team, so its first owner can leave.
DROP TRIGGER raven_fixed_identity;
-- +goose StatementBegin
CREATE TRIGGER raven_fixed_identity BEFORE UPDATE OF user_id,slug,duration_minutes,routing_mode,price_cents ON event_types
WHEN ((NEW.user_id<>OLD.user_id AND NOT EXISTS (SELECT 1 FROM raven_page_hosts WHERE event_type_id=OLD.id AND host_id=NEW.user_id AND offered=1))
    OR NEW.slug<>OLD.slug OR NEW.duration_minutes<>OLD.duration_minutes
    OR NEW.routing_mode<>OLD.routing_mode OR NEW.price_cents<>0)
 AND EXISTS (SELECT 1 FROM raven_fixed_pages WHERE event_type_id=OLD.id)
BEGIN
  SELECT RAISE(ABORT, 'raven_fixed_page');
END;
-- +goose StatementEnd

-- Replacing a co-host changes only host_generation on the booking itself.
DROP TRIGGER raven_booking_changed;
-- +goose StatementBegin
CREATE TRIGGER raven_booking_changed AFTER UPDATE OF start_at,end_at,status,location_value,meeting_link,host_id,event_type_id,host_generation ON bookings BEGIN
 INSERT INTO raven_booking_changes(booking_id) VALUES(NEW.id)
 ON CONFLICT(booking_id) DO UPDATE SET seq=excluded.seq;
END;
-- +goose StatementEnd

-- +goose Down
-- The earlier version can only protect fixed pages. Release team pages so they
-- can still be edited or unpublished. Raven must share them again afterwards.
DELETE FROM raven_fixed_pages WHERE event_type_id IN (SELECT event_type_id FROM raven_page_hosts);
DROP TRIGGER raven_booking_changed;
-- +goose StatementBegin
CREATE TRIGGER raven_booking_changed AFTER UPDATE OF start_at,end_at,status,location_value,meeting_link,host_id,event_type_id ON bookings BEGIN
 INSERT INTO raven_booking_changes(booking_id) VALUES(NEW.id)
 ON CONFLICT(booking_id) DO UPDATE SET seq=excluded.seq;
END;
-- +goose StatementEnd
DROP TRIGGER raven_fixed_identity;
-- +goose StatementBegin
CREATE TRIGGER raven_fixed_identity BEFORE UPDATE OF user_id,slug,duration_minutes,routing_mode,price_cents ON event_types
WHEN (NEW.user_id<>OLD.user_id OR NEW.slug<>OLD.slug OR NEW.duration_minutes<>OLD.duration_minutes
    OR NEW.routing_mode<>'fixed' OR NEW.price_cents<>0)
 AND EXISTS (SELECT 1 FROM raven_fixed_pages WHERE event_type_id=OLD.id)
BEGIN
  SELECT RAISE(ABORT, 'raven_fixed_page');
END;
-- +goose StatementEnd
DROP TABLE raven_page_hosts;
