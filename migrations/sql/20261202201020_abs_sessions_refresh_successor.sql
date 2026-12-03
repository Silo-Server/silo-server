-- +goose Up
-- A rotated Audiobookshelf-compatible refresh token records the JTI of the
-- refresh token that replaced it, and every token issued for one sign-in
-- (including rotated refresh tokens and grace-period access tokens) shares a
-- durable family_id so ending a sign-in or logging out revokes the whole family.
ALTER TABLE abs_sessions
    ADD COLUMN replaced_by text,
    ADD COLUMN family_id text;

-- +goose Down
ALTER TABLE abs_sessions
    DROP COLUMN IF EXISTS family_id,
    DROP COLUMN IF EXISTS replaced_by;
