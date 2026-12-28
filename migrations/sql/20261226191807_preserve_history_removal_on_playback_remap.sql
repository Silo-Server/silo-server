-- +goose Up
-- Catalog moves can separate a session from its original profile's removal
-- cutoff. Keep the session for server reporting and preserve that removal.
ALTER TABLE admin_playback_history ADD COLUMN history_removed BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE admin_playback_history DROP COLUMN history_removed;
