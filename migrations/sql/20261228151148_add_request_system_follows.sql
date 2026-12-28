-- +goose Up
CREATE TABLE request_system_follows (
    -- Opaque notice ID keeps the record ID out of the follower's inbox.
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    record_id text NOT NULL REFERENCES request_system_records(id) ON DELETE CASCADE,
    user_id integer NOT NULL,
    profile_id text NOT NULL,
    PRIMARY KEY (record_id, user_id, profile_id),
    FOREIGN KEY (user_id, profile_id) REFERENCES user_profiles(user_id, id) ON DELETE CASCADE
);
CREATE INDEX request_system_follows_profile_idx ON request_system_follows (user_id, profile_id);

-- Carry over only the original follower's own profile and an open record.
INSERT INTO request_system_follows (record_id, user_id, profile_id)
SELECT r.id, p.user_id, p.id
FROM request_system_archive a
JOIN request_system_records r ON r.id = a.record_id
JOIN user_profiles p ON p.user_id = a.follower_user_id AND p.id = a.follower_profile_id
WHERE a.kind = 'follow' AND r.phase IN ('waiting', 'working', 'attention');

-- +goose Down
DROP TABLE request_system_follows;
