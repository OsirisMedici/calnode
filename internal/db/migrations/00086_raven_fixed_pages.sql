-- +goose Up
-- Publishing is opt-in. Changing the event identity or assigning a different
-- host would stop Raven receiving even cancellations on its existing links.
CREATE TABLE raven_fixed_pages (
    event_type_id TEXT PRIMARY KEY NOT NULL REFERENCES event_types(id) ON DELETE RESTRICT,
    host_id TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    published_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);

-- +goose StatementBegin
CREATE TRIGGER raven_fixed_identity BEFORE UPDATE OF user_id,slug,duration_minutes,routing_mode,price_cents ON event_types
WHEN (NEW.user_id<>OLD.user_id OR NEW.slug<>OLD.slug OR NEW.duration_minutes<>OLD.duration_minutes
    OR NEW.routing_mode<>'fixed' OR NEW.price_cents<>0)
 AND EXISTS (SELECT 1 FROM raven_fixed_pages WHERE event_type_id=OLD.id)
BEGIN
  SELECT RAISE(ABORT, 'raven_fixed_page');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER raven_fixed_identity;
DROP TABLE raven_fixed_pages;
