-- +goose Up
ALTER TABLE movie_match_queue ADD COLUMN extra_attempts integer NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE movie_match_queue DROP COLUMN extra_attempts;
