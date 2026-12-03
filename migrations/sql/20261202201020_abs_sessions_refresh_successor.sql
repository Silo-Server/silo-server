-- +goose Up
-- A rotated Audiobookshelf-compatible refresh token records the JTI of the
-- refresh token that replaced it. For a short grace period after rotation the
-- old token returns that successor instead of failing, as Audiobookshelf's
-- TokenManager does, so two refreshes racing from one client both keep the
-- client signed in.
ALTER TABLE abs_sessions ADD COLUMN replaced_by text;

-- +goose Down
ALTER TABLE abs_sessions DROP COLUMN replaced_by;
