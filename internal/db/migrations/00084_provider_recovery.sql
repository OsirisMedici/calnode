-- +goose Up
-- Keep the account binding through reconnects and host reassignment. Neither
-- calendar_connections nor booking_hosts survives both of these operations.
CREATE TABLE booking_calendar_targets (
    booking_id TEXT NOT NULL REFERENCES bookings(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider TEXT NOT NULL,
    account_email TEXT NOT NULL,
    calendar_id TEXT NOT NULL,
    add_meet INTEGER NOT NULL,
    event_id TEXT,
    PRIMARY KEY (booking_id, user_id)
);
CREATE UNIQUE INDEX booking_calendar_target_event
    ON booking_calendar_targets(user_id, provider, event_id) WHERE event_id IS NOT NULL;

-- +goose Down
DROP TABLE booking_calendar_targets;
