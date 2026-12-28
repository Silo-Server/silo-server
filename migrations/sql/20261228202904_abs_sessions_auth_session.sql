-- +goose Up
-- Every Audiobookshelf-compatible token records the login session its sign-in
-- opened, and is live only while that session is. No foreign key: a token
-- whose session row is gone is not live.
ALTER TABLE abs_sessions ADD COLUMN auth_session_id text;

-- Sign-ins made before the link stay signed in. Each one that can still
-- refresh gets a login session of its own, so it is listed and can be ended.
-- A sign-in is a family_id, or for tokens older than that column the rows
-- stored together, which share created_at.
CREATE TEMPORARY TABLE abs_sign_in_links ON COMMIT DROP AS
SELECT user_id, profile_id, family_id, stored_at, gen_random_uuid()::text AS auth_session_id,
       signed_in_at, expires_at
FROM (
    SELECT user_id, profile_id, family_id,
           CASE WHEN family_id IS NULL THEN created_at END AS stored_at,
           MIN(created_at) AS signed_in_at,
           MAX(COALESCE(expires_at, now() + interval '30 days')) AS expires_at
    FROM abs_sessions
    GROUP BY 1, 2, 3, 4
    HAVING bool_or(token_type = 'refresh' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now()))
) sign_ins;

-- The login sessions those sign-ins opened were never tied to them, so ending
-- one ended nothing. Nobody holds their tokens; the new sessions replace them.
UPDATE auth_sessions SET revoked_at = now()
WHERE device_name = 'abs-compat' AND revoked_at IS NULL;

INSERT INTO auth_sessions (id, user_id, device_name, created_at, expires_at)
SELECT auth_session_id, user_id, 'abs-compat', signed_in_at, expires_at
FROM abs_sign_in_links;

UPDATE abs_sessions a SET auth_session_id = l.auth_session_id
FROM abs_sign_in_links l
WHERE a.user_id = l.user_id AND a.profile_id = l.profile_id AND a.family_id = l.family_id;

UPDATE abs_sessions a SET auth_session_id = l.auth_session_id
FROM abs_sign_in_links l
WHERE a.user_id = l.user_id AND a.profile_id = l.profile_id
  AND a.family_id IS NULL AND l.family_id IS NULL AND a.created_at = l.stored_at;

-- +goose Down
ALTER TABLE abs_sessions DROP COLUMN IF EXISTS auth_session_id;
