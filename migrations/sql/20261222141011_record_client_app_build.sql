-- The build of the app behind a play, a refused start and a registered device,
-- as the client reported it (X-Silo-Client-Build): one app version ships as
-- many builds. A refused start and a device also keep the app version, which
-- they did not record. Rows written before these columns existed, and clients
-- that report none, leave them NULL or empty. The per-user SQLite store adds
-- the user_devices columns in its schema v42.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE admin_playback_history
    ADD COLUMN IF NOT EXISTS client_build TEXT;

ALTER TABLE playback_start_refusals
    ADD COLUMN IF NOT EXISTS client_version TEXT,
    ADD COLUMN IF NOT EXISTS client_build TEXT;

ALTER TABLE user_devices
    ADD COLUMN IF NOT EXISTS client_version TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS client_build TEXT NOT NULL DEFAULT '';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE user_devices
    DROP COLUMN IF EXISTS client_build,
    DROP COLUMN IF EXISTS client_version;

ALTER TABLE playback_start_refusals
    DROP COLUMN IF EXISTS client_build,
    DROP COLUMN IF EXISTS client_version;

ALTER TABLE admin_playback_history
    DROP COLUMN IF EXISTS client_build;
-- +goose StatementEnd
