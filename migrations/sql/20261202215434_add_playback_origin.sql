-- What a play came from: NULL for a play started from the library, which is
-- every row written before this column and every start that does not say,
-- and 'tv' for one a client started from a TV channel. It is a label the
-- client declares on playback start; nothing is decided by it.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE admin_playback_history
    ADD COLUMN IF NOT EXISTS origin TEXT;

ALTER TABLE playback_sessions_sync
    ADD COLUMN IF NOT EXISTS origin TEXT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE playback_sessions_sync
    DROP COLUMN IF EXISTS origin;

ALTER TABLE admin_playback_history
    DROP COLUMN IF EXISTS origin;
-- +goose StatementEnd
