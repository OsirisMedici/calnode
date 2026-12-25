-- +goose Up
-- Aggregate opted-in free bookings without a booking or attendee identifier,
-- network address, referrer, link token, intake answer or event timestamp.
CREATE TABLE guest_conversion_totals (
  event_type_id TEXT NOT NULL REFERENCES event_types(id) ON DELETE CASCADE,
  day TEXT NOT NULL,
  total INTEGER NOT NULL CHECK(total > 0),
  PRIMARY KEY(event_type_id,day)
) WITHOUT ROWID;

-- +goose Down
DROP TABLE guest_conversion_totals;
