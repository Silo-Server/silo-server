-- +goose Up
-- One row a live TV session, written once it ends, for the admin insights:
-- who watched which channel and programs for how long, how the server
-- played it (copy, direct_stream, transcode) and why, and why it failed when
-- it did. A row names its channel by id and keeps the channel's name,
-- number and source kind, and each program's title, as they were when the
-- session ended: there is no foreign key on the channel, so a row outlives
-- the channel's removal and a guide refresh that replaces program rows. It
-- never holds a source address or a client address. Rows go with their
-- profile (a foreign key) and their account, as watch history does.
-- +goose StatementBegin
CREATE TABLE tv_live_history (
    session_id text PRIMARY KEY,
    user_id integer NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    profile_id text NOT NULL,
    profile_name text NOT NULL DEFAULT '',
    channel_id text NOT NULL,
    channel_name text NOT NULL DEFAULT '',
    channel_number text NOT NULL DEFAULT '',
    source_kind text NOT NULL DEFAULT '',
    programs jsonb NOT NULL DEFAULT '[]'::jsonb,
    started_at timestamptz NOT NULL,
    ended_at timestamptz NOT NULL,
    watched_seconds double precision NOT NULL DEFAULT 0,
    outcome text NOT NULL,
    end_reason text NOT NULL DEFAULT '',
    refusal text NOT NULL DEFAULT '',
    play_method text NOT NULL DEFAULT '',
    reasons jsonb NOT NULL DEFAULT '[]'::jsonb,
    -- The reasons' codes, each once, for counting without reading the JSON.
    reason_codes text[] NOT NULL DEFAULT '{}',
    replanned jsonb,
    source_facts jsonb NOT NULL DEFAULT '{}'::jsonb,
    client_name text NOT NULL DEFAULT '',
    client_version text NOT NULL DEFAULT '',
    device_id text NOT NULL DEFAULT '',
    device_platform text NOT NULL DEFAULT '',
    epochs integer NOT NULL DEFAULT 0,
    redials integer NOT NULL DEFAULT 0,
    outage_seconds double precision NOT NULL DEFAULT 0,
    bitrate_kbps integer NOT NULL DEFAULT 0,
    -- A row goes with its profile, as the other profile-owned tables do;
    -- the key also stops a row written as its profile is deleted.
    CONSTRAINT tv_live_history_profile_fk FOREIGN KEY (user_id, profile_id)
        REFERENCES user_profiles (user_id, id) ON DELETE CASCADE,
    CONSTRAINT tv_live_history_outcome_check CHECK (outcome IN ('watched', 'failed')),
    CONSTRAINT tv_live_history_time_check CHECK (ended_at >= started_at),
    CONSTRAINT tv_live_history_programs_check CHECK (jsonb_typeof(programs) = 'array'),
    CONSTRAINT tv_live_history_reasons_check CHECK (jsonb_typeof(reasons) = 'array')
);

CREATE INDEX tv_live_history_started_idx ON tv_live_history (started_at DESC, session_id DESC);
CREATE INDEX tv_live_history_user_started_idx ON tv_live_history (user_id, started_at DESC, session_id DESC);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE tv_live_history;
-- +goose StatementEnd
