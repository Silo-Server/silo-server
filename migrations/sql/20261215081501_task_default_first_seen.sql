-- +goose Up
-- A task_schedules row would override future plugin defaults.
CREATE TABLE task_default_first_seen (
    task_key TEXT PRIMARY KEY,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE task_default_first_seen;
