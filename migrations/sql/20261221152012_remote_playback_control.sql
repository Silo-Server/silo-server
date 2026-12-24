-- +goose Up
-- One bounded roster per viewer. Each live player still owns a separate v3 attempt.
CREATE TABLE playback_remote_profiles (
    user_id integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    revision bigint NOT NULL DEFAULT 0,
    roster jsonb NOT NULL DEFAULT '{}',
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, profile_id)
);

-- +goose Down
DROP TABLE playback_remote_profiles;
