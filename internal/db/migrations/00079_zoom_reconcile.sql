-- +goose Up
-- One row per mint attempt. The original host owns the meeting even after
-- reassignment. A row without a provider ID is never a request to create.
CREATE TABLE zoom_booking_sync (
    booking_id TEXT PRIMARY KEY REFERENCES bookings(id) ON DELETE CASCADE,
    owner_id TEXT NOT NULL,
    pending INTEGER NOT NULL DEFAULT 0,
    lease_until INTEGER NOT NULL DEFAULT 0,
    last_attempt INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX zoom_booking_pending ON zoom_booking_sync(last_attempt) WHERE pending > 0;
-- Existing meetings predate owner stamps. Keep the previously used host
-- and re-apply cancellations (a delete of an absent meeting is successful).
INSERT INTO zoom_booking_sync(booking_id,owner_id,pending)
SELECT id,host_id,status='cancelled' FROM bookings WHERE zoom_meeting_id <> '';

-- Mark work in the booking transaction, even if dispatch never starts.
-- A second edit during a provider call increments the version, preventing
-- the older acknowledgement from clearing newer work.
-- +goose StatementBegin
CREATE TRIGGER zoom_booking_changed AFTER UPDATE OF start_at,end_at,status ON bookings
WHEN (NEW.start_at <> OLD.start_at OR NEW.end_at <> OLD.end_at OR NEW.status <> OLD.status)
 AND (NEW.zoom_meeting_id <> '' OR EXISTS (SELECT 1 FROM zoom_booking_sync WHERE booking_id=NEW.id))
BEGIN
    INSERT INTO zoom_booking_sync(booking_id,owner_id,pending) VALUES(NEW.id,OLD.host_id,1)
    ON CONFLICT(booking_id) DO UPDATE SET pending=pending+1,last_attempt=0;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER zoom_booking_changed;
DROP TABLE zoom_booking_sync;
