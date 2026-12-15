-- +goose Up
-- When position_seconds was observed, so admin views can extrapolate a
-- playing session's position between syncs. NULL for rows synced before this
-- column existed; the next sync fills it.
ALTER TABLE playback_sessions_sync ADD COLUMN position_updated_at TIMESTAMPTZ;

-- +goose Down
ALTER TABLE playback_sessions_sync DROP COLUMN position_updated_at;
