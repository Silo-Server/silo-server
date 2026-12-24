-- +goose Up
-- A target attempt is reserved before the client posts its v3 start, so
-- playback_attempt_id cannot yet reference playback_v3_attempts. Keep old
-- memberships through finalization and across API restarts.
CREATE TABLE playback_remote_history (
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    playback_attempt_id text NOT NULL,
    viewing_id uuid NOT NULL,
    role text NOT NULL CHECK (role IN ('waiting','writer','follower','yield','yielded','finishing','retired')),
    writer_since timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (user_id, profile_id, playback_attempt_id),
    FOREIGN KEY (user_id, profile_id)
        REFERENCES playback_remote_profiles(user_id, profile_id) ON DELETE CASCADE
);

CREATE INDEX playback_remote_history_viewing_idx ON playback_remote_history(viewing_id);

-- +goose Down
DROP TABLE playback_remote_history;
