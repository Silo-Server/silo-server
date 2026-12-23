-- +goose Up
ALTER TABLE admin_playback_history ADD COLUMN media_transport TEXT;
COMMENT ON COLUMN admin_playback_history.media_transport IS
    'Path the media of the play''s last plan used: regular or direct (Silo Direct); NULL means unknown.';

-- +goose Down
ALTER TABLE admin_playback_history DROP COLUMN media_transport;
