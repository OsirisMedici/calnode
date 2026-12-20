-- +goose Up
ALTER TABLE raven_capacity_commands ADD COLUMN finalized_at TEXT;
CREATE TABLE raven_capacity_pending (
 command_id TEXT NOT NULL REFERENCES raven_capacity_commands(command_id),
 scope TEXT NOT NULL, item_id TEXT NOT NULL REFERENCES raven_capacity_items(id) ON DELETE CASCADE,
 PRIMARY KEY(command_id,item_id)
);

-- +goose Down
DROP TABLE raven_capacity_pending;
ALTER TABLE raven_capacity_commands DROP COLUMN finalized_at;
