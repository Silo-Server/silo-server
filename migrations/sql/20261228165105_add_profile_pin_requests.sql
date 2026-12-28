-- +goose Up
-- A device waiting at a profile's PIN prompt, whose PIN is entered on a phone
-- instead. One row per login session: a new request replaces the last one, so
-- its code and id stop working. Only the code's SHA-256 is stored.
CREATE TABLE profile_pin_requests (
    auth_session_id text PRIMARY KEY REFERENCES auth_sessions(id) ON DELETE CASCADE,
    id uuid NOT NULL UNIQUE,
    user_id integer NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    -- No foreign key: profiles may live in the per-user SQLite store.
    profile_id text NOT NULL,
    code_hash text NOT NULL UNIQUE,
    device_name text NOT NULL,
    device_platform text NOT NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'failed', 'canceled')),
    -- The profile's PIN revision at the start; a changed PIN ends the request.
    pin_revision bigint NOT NULL,
    -- PIN checks begun, counted before each check.
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
    -- Checks that finished with a wrong PIN; the fifth fails the request.
    wrong_checks integer NOT NULL DEFAULT 0 CHECK (wrong_checks BETWEEN 0 AND attempts),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX profile_pin_requests_user_id_idx ON profile_pin_requests (user_id);
CREATE INDEX profile_pin_requests_expires_at_idx ON profile_pin_requests (expires_at);

-- +goose Down
DROP TABLE profile_pin_requests;
