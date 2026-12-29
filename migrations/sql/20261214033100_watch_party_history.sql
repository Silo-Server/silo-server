-- +goose Up
-- Each viewer owns a separate bookmark. We retain a group digest for
-- matching, never a list of people who watched with this profile.
CREATE TABLE watch_together_history (
    user_id integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    group_key bytea NOT NULL,
    unit_id text NOT NULL,
    content_id text NOT NULL,
    file_id integer NOT NULL,
    duration_seconds bigint NOT NULL,
    position_seconds double precision NOT NULL,
    completed boolean NOT NULL,
    hidden boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, profile_id, unit_id, group_key)
);
CREATE INDEX watch_together_history_latest
    ON watch_together_history (user_id, profile_id, updated_at DESC);

-- A private picker dismissal should never affect the Home screen or a
-- watch provider. Content IDs are per card, including individual episodes.
CREATE TABLE watch_together_dismissals (
    user_id integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    content_id text NOT NULL,
    hidden_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, profile_id, content_id)
);

-- +goose Down
DROP TABLE watch_together_dismissals;
DROP TABLE watch_together_history;
