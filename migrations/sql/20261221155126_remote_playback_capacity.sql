-- +goose Up
-- An accepted offer owns a slot until the corresponding start claims it.
-- A short lease covers the time from admission to lifecycle publication.
CREATE TABLE playback_remote_capacity (
    user_id integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    slot_id uuid PRIMARY KEY,
    operation_id uuid,
    source_session_id uuid,
    login_id text,
    file_id bigint,
    attempt_id text UNIQUE,
    session_id uuid UNIQUE,
    transcode boolean NOT NULL DEFAULT false,
    expires_at timestamptz NOT NULL
);
CREATE INDEX playback_remote_capacity_user ON playback_remote_capacity(user_id, expires_at);
CREATE INDEX playback_remote_live_by_user ON playback_session_lifecycle(user_id) WHERE state <> 'stopped';

-- +goose Down
DROP INDEX playback_remote_live_by_user;
DROP TABLE playback_remote_capacity;
