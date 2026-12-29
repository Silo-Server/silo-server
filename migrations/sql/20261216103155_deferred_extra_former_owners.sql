-- +goose Up
-- Reclaimed jobs must also invalidate movies that lost extras before a crash.
ALTER TABLE movie_match_queue ADD COLUMN extra_former_owners text[] NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE movie_match_queue DROP COLUMN extra_former_owners;
