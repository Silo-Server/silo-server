-- +goose Up
ALTER TABLE playback_sessions_sync ADD COLUMN media_transport TEXT;
COMMENT ON COLUMN playback_sessions_sync.media_transport IS
    'Path the session''s current plan uses for media: regular or direct (Silo Direct); NULL means unknown.';

-- +goose Down
ALTER TABLE playback_sessions_sync DROP COLUMN media_transport;
