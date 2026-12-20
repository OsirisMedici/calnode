-- +goose Up
CREATE TABLE raven_external_events (
 scope TEXT NOT NULL,session_key TEXT NOT NULL,host TEXT NOT NULL,
 provider TEXT NOT NULL,calendar_id TEXT NOT NULL,event_id TEXT NOT NULL,join_url TEXT NOT NULL DEFAULT '',
 start_at TEXT NOT NULL,end_at TEXT NOT NULL,state TEXT NOT NULL CHECK(state IN('active','cancelled')),
 PRIMARY KEY(scope,session_key,host)
);
CREATE TABLE raven_external_receipts (
 command_id TEXT PRIMARY KEY,scope TEXT NOT NULL,fingerprint TEXT NOT NULL,state TEXT NOT NULL,
 response TEXT NOT NULL DEFAULT '{}',created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
-- +goose Down
DROP TABLE raven_external_receipts;
DROP TABLE raven_external_events;
