-- +goose Up
CREATE TABLE raven_capacity_commands (
 command_id TEXT PRIMARY KEY, scope TEXT NOT NULL, fingerprint TEXT NOT NULL, response TEXT NOT NULL,
 created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE raven_capacity_items (
 id TEXT PRIMARY KEY, scope TEXT NOT NULL, session_key TEXT NOT NULL,
 seat_limit INTEGER NOT NULL CHECK(seat_limit BETWEEN 1 AND 10000),
 start_at TEXT NOT NULL, end_at TEXT NOT NULL CHECK(end_at>start_at)
);
CREATE TABLE raven_capacity_keys (
 item_id TEXT NOT NULL REFERENCES raven_capacity_items(id) ON DELETE CASCADE,
 capacity_key TEXT NOT NULL, capacity INTEGER NOT NULL CHECK(capacity BETWEEN 1 AND 10000),
 PRIMARY KEY(item_id,capacity_key)
);
CREATE INDEX raven_capacity_time ON raven_capacity_items(start_at,end_at);
CREATE INDEX raven_capacity_key ON raven_capacity_keys(capacity_key,item_id);

-- +goose Down
DROP TABLE raven_capacity_keys;
DROP TABLE raven_capacity_items;
DROP TABLE raven_capacity_commands;
