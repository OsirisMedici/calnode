-- +goose Up
-- Reassignment retires only the replaced seat's calendar event. Keep the
-- original destination until deletion succeeds, even across a restart.
CREATE TABLE retired_host_events (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 booking_id TEXT NOT NULL,
 user_id TEXT NOT NULL,
 event_id TEXT NOT NULL,
 calendar_id TEXT NOT NULL,
 provider TEXT NOT NULL,
 UNIQUE(booking_id,user_id)
);

-- +goose Down
DROP TABLE retired_host_events;
